// Package content stores immutable, verified OCI descriptor bytes.
//
// Two on-disk layouts coexist:
//
//   - LayoutV1 is the historical single-directory flat store at
//     blobs/sha256/<64 hex>; existing stores keep serving reads from it.
//   - LayoutV2 is the sharded store at objects/v2/sha256/<2 hex>/<62 hex>,
//     used for every new object and populated by migration.
//
// Reads resolve v2 first and fall back to v1, so an object is readable while a
// verified v2 replica exists next to its untouched v1 original. Every lookup
// re-verifies descriptor size and digest, so an unverified replica can never be
// served in place of a readable original.
package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"layerstitch/internal/fsx"
	"layerstitch/oci"
)

const (
	DefaultMaxBlob = 1 << 30

	LayoutV1 = "v1-flat"
	LayoutV2 = "v2-sharded"

	legacyDir   = "blobs/sha256"
	shardedRoot = "objects/v2/sha256"
	stagingDir  = "incoming"
	shardWidth  = 2
)

type Store struct {
	Base          string
	MaxBlob       int64
	BeforePublish func(context.Context, oci.Descriptor) error
	// BeforeMove, when set, runs after a migrated v2 replica has been verified
	// and published but before the v1 original is removed. Test hook.
	BeforeMove func(oci.Digest) error
}

func Open(base string, maxBlob int64) (Store, error) {
	if maxBlob == 0 {
		maxBlob = DefaultMaxBlob
	}
	if maxBlob < 1 || maxBlob > 1<<40 {
		return Store{}, fmt.Errorf("invalid content size limit")
	}
	// The legacy directory is kept for reopened v1 stores; new shard
	// directories are created on demand under objects/v2.
	for _, dir := range []string{legacyDir, stagingDir} {
		if err := fsx.EnsureDirectory(filepath.Join(base, dir), 0700); err != nil {
			return Store{}, err
		}
	}
	return Store{Base: base, MaxBlob: maxBlob}, nil
}

func (s Store) legacyPath(digest oci.Digest) (string, error) {
	if !digest.Valid() {
		return "", fmt.Errorf("%w: blob %q", oci.ErrInvalid, digest)
	}
	return filepath.Join(s.Base, legacyDir, digest.Hex()), nil
}

// shardPath returns the v2 sharded location of a digest.
func (s Store) shardPath(digest oci.Digest) (string, error) {
	if !digest.Valid() {
		return "", fmt.Errorf("%w: blob %q", oci.ErrInvalid, digest)
	}
	hex := digest.Hex()
	return filepath.Join(s.Base, shardedRoot, hex[:shardWidth], hex[shardWidth:]), nil
}

func (s Store) ensureShard(digest oci.Digest) (string, error) {
	path, err := s.shardPath(digest)
	if err != nil {
		return "", err
	}
	if err := fsx.EnsureDirectory(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	return path, nil
}

func (s Store) Import(ctx context.Context, desc oci.Descriptor, open func() (io.ReadCloser, error)) (bool, error) {
	if err := desc.Validate(); err != nil {
		return false, err
	}
	if desc.Size > s.MaxBlob {
		return false, fmt.Errorf("%w: blob %s exceeds configured limit", oci.ErrInvalid, desc.Digest)
	}
	verifyErr := s.Copy(ctx, desc, io.Discard)
	if verifyErr == nil {
		return false, nil
	}
	if !errors.Is(verifyErr, fs.ErrNotExist) && !errors.Is(verifyErr, oci.ErrNotFound) &&
		!errors.Is(verifyErr, oci.ErrInvalid) {
		return false, verifyErr
	}
	reader, err := open()
	if err != nil {
		return false, err
	}
	defer reader.Close()
	incoming := filepath.Join(s.Base, stagingDir)
	file, err := os.CreateTemp(incoming, "blob-")
	if err != nil {
		return false, err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := copyVerified(ctx, file, reader, desc); err != nil {
		return false, err
	}
	if err := file.Sync(); err != nil {
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	if s.BeforePublish != nil {
		if err := s.BeforePublish(ctx, desc); err != nil {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	target, err := s.ensureShard(desc.Digest)
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(target); err == nil {
		// Another writer published the same content-addressed object first.
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := os.Rename(file.Name(), target); err != nil {
		return false, err
	}
	return true, errors.Join(fsx.SyncDir(filepath.Dir(target)), fsx.SyncDir(incoming))
}

func copyVerified(ctx context.Context, dst io.Writer, src io.Reader, d oci.Descriptor) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(fsx.Reader{Context: ctx, Input: src}, d.Size))
	if err != nil {
		return err
	}
	if n != d.Size || oci.DigestFromHash(hash.Sum(nil)) != d.Digest {
		return fmt.Errorf("%w: descriptor %s does not match received size or digest", oci.ErrInvalid, d.Digest)
	}
	var extra [1]byte
	nExtra, err := io.ReadFull(fsx.Reader{Context: ctx, Input: src}, extra[:])
	if nExtra != 0 {
		return fmt.Errorf("%w: extra bytes for %s", oci.ErrInvalid, d.Digest)
	}
	if err != io.EOF {
		return err
	}
	return nil
}

// openAt opens a physical copy and checks its type and length against desc.
func openAt(path string, desc oci.Descriptor) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != desc.Size {
		f.Close()
		return nil, fmt.Errorf("%w: stored blob %s has unexpected type or length", oci.ErrInvalid, desc.Digest)
	}
	return f, nil
}

// locations returns the physical locations to consult for a digest, v2 first.
// Missing directories or entries are simply absent from the result.
func (s Store) locations(digest oci.Digest) ([]string, error) {
	sharded, err := s.shardPath(digest)
	if err != nil {
		return nil, err
	}
	legacy, err := s.legacyPath(digest)
	if err != nil {
		return nil, err
	}
	return []string{sharded, legacy}, nil
}

// OpenBlob opens the preferred readable physical copy (v2, then v1). The
// returned bytes are re-verified by Copy before they are trusted.
func (s Store) OpenBlob(desc oci.Descriptor) (*os.File, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	paths, err := s.locations(desc.Digest)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, path := range paths {
		f, err := openAt(path, desc)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("%w: blob %s", oci.ErrNotFound, desc.Digest)
}

// Copy streams the object's bytes while re-verifying size and digest. If the
// preferred physical copy is missing or fails verification, the other layout is
// consulted, so a verified readable replica is always preferred over an
// unverified or corrupt one. Each candidate is verified through an isolated
// buffer: bytes from a failed replica never reach dst.
func (s Store) Copy(ctx context.Context, desc oci.Descriptor, dst io.Writer) error {
	if err := desc.Validate(); err != nil {
		return err
	}
	paths, err := s.locations(desc.Digest)
	if err != nil {
		return err
	}
	var lastErr error
	for _, path := range paths {
		file, err := openAt(path, desc)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			lastErr = err
			continue
		}
		var verified bytes.Buffer
		copyErr := copyVerified(ctx, &verified, file, desc)
		closeErr := file.Close()
		if copyErr != nil || closeErr != nil {
			lastErr = errors.Join(copyErr, closeErr)
			continue
		}
		if _, err := dst.Write(verified.Bytes()); err != nil {
			return err
		}
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("%w: blob %s", oci.ErrNotFound, desc.Digest)
}

type BlobInfo struct {
	Digest   oci.Digest `json:"digest"`
	Bytes    int64      `json:"bytes"`
	Modified time.Time  `json:"modified"`
}

// PhysicalCopy describes one physical replica of a logical object.
type PhysicalCopy struct {
	Digest   oci.Digest
	Layout   string
	Bytes    int64
	Modified time.Time
}

func readCopyDir(dir, layout string) ([]PhysicalCopy, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	copies := make([]PhysicalCopy, 0, len(entries))
	for _, item := range entries {
		if layout == LayoutV2 && item.IsDir() {
			shard := item.Name()
			if len(shard) != shardWidth || !isHex(shard) {
				return nil, fmt.Errorf("%w: unexpected shard directory %s", oci.ErrInvalid, shard)
			}
			children, err := readShardDir(filepath.Join(dir, shard), shard)
			if err != nil {
				return nil, err
			}
			copies = append(copies, children...)
			continue
		}
		replica, err := physicalCopy(item, layout, item.Name())
		if err != nil {
			return nil, err
		}
		copies = append(copies, replica)
	}
	return copies, nil
}

// readShardDir reads the leaf files of a v2 shard; prefix is the two-hex-digit
// shard name prepended to each 62-hex-digit file name to form the full digest.
func readShardDir(dir, prefix string) ([]PhysicalCopy, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	copies := make([]PhysicalCopy, 0, len(entries))
	for _, item := range entries {
		replica, err := physicalCopy(item, LayoutV2, prefix+item.Name())
		if err != nil {
			return nil, err
		}
		copies = append(copies, replica)
	}
	return copies, nil
}

func physicalCopy(item os.DirEntry, layout, hex string) (PhysicalCopy, error) {
	digest := oci.Digest("sha256:" + hex)
	if !digest.Valid() {
		return PhysicalCopy{}, fmt.Errorf("%w: unexpected store entry %s", oci.ErrInvalid, item.Name())
	}
	info, err := item.Info()
	if err != nil {
		return PhysicalCopy{}, err
	}
	if !info.Mode().IsRegular() {
		return PhysicalCopy{}, fmt.Errorf("%w: unexpected store entry %s", oci.ErrInvalid, digest)
	}
	return PhysicalCopy{Digest: digest, Layout: layout, Bytes: info.Size(), Modified: info.ModTime()}, nil
}

func isHex(value string) bool {
	for _, r := range value {
		if !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// PhysicalList enumerates every physical replica in both layouts.
func (s Store) PhysicalList(ctx context.Context) ([]PhysicalCopy, error) {
	v1, err := readCopyDir(filepath.Join(s.Base, legacyDir), LayoutV1)
	if err != nil {
		return nil, err
	}
	v2, err := readCopyDir(filepath.Join(s.Base, shardedRoot), LayoutV2)
	if err != nil {
		return nil, err
	}
	copies := append(v1, v2...)
	sort.Slice(copies, func(i, j int) bool {
		if copies[i].Digest != copies[j].Digest {
			return copies[i].Digest < copies[j].Digest
		}
		return copies[i].Layout < copies[j].Layout
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return copies, nil
}

// List enumerates logical objects: one entry per digest across both layouts.
// Bytes must agree across replicas; the newest modification time is reported so
// grace windows keep a freshly migrated object until it settles.
func (s Store) List(ctx context.Context) ([]BlobInfo, error) {
	copies, err := s.PhysicalList(ctx)
	if err != nil {
		return nil, err
	}
	items := []BlobInfo{}
	for _, replica := range copies {
		if n := len(items); n > 0 && items[n-1].Digest == replica.Digest {
			if items[n-1].Bytes != replica.Bytes {
				return nil, fmt.Errorf("%w: conflicting replica sizes for %s", oci.ErrInvalid, replica.Digest)
			}
			if replica.Modified.After(items[n-1].Modified) {
				items[n-1].Modified = replica.Modified
			}
			continue
		}
		items = append(items, BlobInfo{Digest: replica.Digest, Bytes: replica.Bytes, Modified: replica.Modified})
	}
	return items, nil
}

// VerifyPhysical re-verifies every physical replica of a descriptor against
// its size and digest. The readable original stays accessible even when another
// replica fails; each failed replica is reported separately.
func (s Store) VerifyPhysical(ctx context.Context, desc oci.Descriptor) error {
	if err := desc.Validate(); err != nil {
		return err
	}
	paths, err := s.locations(desc.Digest)
	if err != nil {
		return err
	}
	var failures []error
	checked := 0
	for _, path := range paths {
		file, err := openAt(path, desc)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		checked++
		if err := copyVerified(ctx, io.Discard, file, desc); err != nil {
			failures = append(failures, fmt.Errorf("verify %s: %w", path, err))
		}
		failures = append(failures, file.Close())
	}
	failures = compact(failures)
	if checked == 0 {
		return fmt.Errorf("%w: blob %s", oci.ErrNotFound, desc.Digest)
	}
	return errors.Join(failures...)
}

func compact(errs []error) []error {
	out := errs[:0]
	for _, err := range errs {
		if err != nil {
			out = append(out, err)
		}
	}
	return out
}

// Remove deletes every physical replica of the digest once the digest has lost
// its last logical reference. Each replica is checked against expected first;
// a size mismatch aborts before any deletion. Missing replicas are not errors.
// An emptied v2 shard directory is removed as well.
func (s Store) Remove(digest oci.Digest, expected int64) (bool, error) {
	paths, err := s.locations(digest)
	if err != nil {
		return false, err
	}
	removed := false
	var synced []string
	var emptiedShards []string
	for _, path := range paths {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, err
		}
		if !info.Mode().IsRegular() || info.Size() != expected {
			return removed, fmt.Errorf("stored blob changed before deletion: %s", digest)
		}
		if err := os.Remove(path); err != nil {
			return removed, err
		}
		dir := filepath.Dir(path)
		synced = append(synced, dir)
		if strings.HasPrefix(dir, filepath.Join(s.Base, shardedRoot)+string(filepath.Separator)) {
			emptiedShards = append(emptiedShards, dir)
		}
		removed = true
	}
	var syncErr error
	for _, dir := range synced {
		syncErr = errors.Join(syncErr, fsx.SyncDir(dir))
	}
	// Remove now-empty shard directories; the emptiness check guarantees this
	// never deletes another object's replica.
	for _, shard := range emptiedShards {
		entries, err := os.ReadDir(shard)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			syncErr = errors.Join(syncErr, err)
			continue
		}
		if len(entries) != 0 {
			continue
		}
		if err := os.Remove(shard); err != nil && !errors.Is(err, fs.ErrNotExist) {
			syncErr = errors.Join(syncErr, err)
			continue
		}
		syncErr = errors.Join(syncErr, fsx.SyncDir(filepath.Dir(shard)))
	}
	return removed, syncErr
}

// Staging reports interrupted import (blob-) and migration (move-) temp files.
func (s Store) Staging() ([]string, error) {
	items, err := os.ReadDir(filepath.Join(s.Base, stagingDir))
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, item := range items {
		if item.Type().IsRegular() &&
			(strings.HasPrefix(item.Name(), "blob-") || strings.HasPrefix(item.Name(), "move-")) {
			names = append(names, item.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

func (s Store) RemoveStaging(name string) (bool, error) {
	if filepath.Base(name) != name ||
		!(strings.HasPrefix(name, "blob-") || strings.HasPrefix(name, "move-")) {
		return false, fmt.Errorf("invalid staging name")
	}
	dir := filepath.Join(s.Base, stagingDir)
	err := os.Remove(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, fsx.SyncDir(dir)
}
