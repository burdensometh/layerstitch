// Package content stores immutable, verified OCI descriptor bytes.
package content

import (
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

const DefaultMaxBlob = 1 << 30

type Store struct {
	Base          string
	MaxBlob       int64
	BeforePublish func(context.Context, oci.Descriptor) error
}

func Open(base string, maxBlob int64) (Store, error) {
	if maxBlob == 0 {
		maxBlob = DefaultMaxBlob
	}
	if maxBlob < 1 || maxBlob > 1<<40 {
		return Store{}, fmt.Errorf("invalid content size limit")
	}
	for _, dir := range []string{"blobs/sha256", "incoming"} {
		if err := fsx.EnsureDirectory(filepath.Join(base, dir), 0700); err != nil {
			return Store{}, err
		}
	}
	return Store{Base: base, MaxBlob: maxBlob}, nil
}

func (s Store) path(digest oci.Digest) (string, error) {
	if !digest.Valid() {
		return "", fmt.Errorf("%w: blob %q", oci.ErrInvalid, digest)
	}
	return filepath.Join(s.Base, "blobs", "sha256", digest.Hex()), nil
}

func (s Store) Import(ctx context.Context, desc oci.Descriptor, open func() (io.ReadCloser, error)) (bool, error) {
	created, _, err := s.ImportFrom(ctx, desc, []Opener{open})
	return created, err
}

// Opener yields a fresh reader for one immutable descriptor byte string.
type Opener func() (io.ReadCloser, error)

// ImportFrom stores one descriptor from the first candidate that yields its
// exact bytes. A candidate that fails, ends early or returns bytes with the
// wrong digest is discarded and the object is read again from the next
// candidate. source is the zero-based index of the candidate that supplied the
// bytes, and -1 when an already verified object was reused.
func (s Store) ImportFrom(ctx context.Context, desc oci.Descriptor, openers []Opener) (created bool, source int, err error) {
	if err := desc.Validate(); err != nil {
		return false, -1, err
	}
	if desc.Size > s.MaxBlob {
		return false, -1, fmt.Errorf("%w: blob %s exceeds configured limit", oci.ErrInvalid, desc.Digest)
	}
	verifyErr := s.Copy(ctx, desc, io.Discard)
	if verifyErr == nil {
		return false, -1, nil
	}
	if !errors.Is(verifyErr, fs.ErrNotExist) && !errors.Is(verifyErr, oci.ErrInvalid) {
		return false, -1, verifyErr
	}
	file, err := os.CreateTemp(filepath.Join(s.Base, "incoming"), "blob-")
	if err != nil {
		return false, -1, err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	source, err = copyFromCandidates(ctx, file, desc, openers)
	if err != nil {
		return false, -1, err
	}
	if err := file.Sync(); err != nil {
		return false, -1, err
	}
	if err := file.Close(); err != nil {
		return false, -1, err
	}
	if s.BeforePublish != nil {
		if err := s.BeforePublish(ctx, desc); err != nil {
			return false, -1, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, -1, err
	}
	target, err := s.path(desc.Digest)
	if err != nil {
		return false, -1, err
	}
	if err := os.Rename(file.Name(), target); err != nil {
		return false, -1, err
	}
	return true, source, errors.Join(fsx.SyncDir(filepath.Dir(target)), fsx.SyncDir(filepath.Join(s.Base, "incoming")))
}

func copyFromCandidates(ctx context.Context, file *os.File, desc oci.Descriptor, openers []Opener) (int, error) {
	if len(openers) == 0 {
		return -1, fmt.Errorf("%w: no source for blob %s", oci.ErrNotFound, desc.Digest)
	}
	failures := make([]error, 0, len(openers))
	for index, open := range openers {
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		// Discard any bytes left by an interrupted candidate before rereading.
		if err := file.Truncate(0); err != nil {
			return -1, err
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return -1, err
		}
		err := readCandidate(ctx, file, desc, open)
		if err == nil {
			return index, nil
		}
		failures = append(failures, fmt.Errorf("source %d: %w", index, err))
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return -1, errors.Join(failures...)
		}
	}
	return -1, fmt.Errorf("%w: blob %s unavailable from %d candidate source(s): %w",
		oci.ErrNotFound, desc.Digest, len(openers), errors.Join(failures...))
}

func readCandidate(ctx context.Context, dst io.Writer, desc oci.Descriptor, open Opener) error {
	reader, err := open()
	if err != nil {
		return err
	}
	copyErr := copyVerified(ctx, dst, reader, desc)
	if copyErr != nil {
		return errors.Join(copyErr, reader.Close())
	}
	_ = reader.Close()
	return nil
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

func (s Store) OpenBlob(desc oci.Descriptor) (*os.File, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	path, err := s.path(desc.Digest)
	if err != nil {
		return nil, err
	}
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

func (s Store) Copy(ctx context.Context, desc oci.Descriptor, dst io.Writer) error {
	file, err := s.OpenBlob(desc)
	if err != nil {
		return err
	}
	defer file.Close()
	return copyVerified(ctx, dst, file, desc)
}

type BlobInfo struct {
	Digest   oci.Digest `json:"digest"`
	Bytes    int64      `json:"bytes"`
	Modified time.Time  `json:"modified"`
}

func (s Store) List(ctx context.Context) ([]BlobInfo, error) {
	entries, err := os.ReadDir(filepath.Join(s.Base, "blobs", "sha256"))
	if err != nil {
		return nil, err
	}
	items := make([]BlobInfo, 0, len(entries))
	for _, item := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		digest := oci.Digest("sha256:" + item.Name())
		if !digest.Valid() {
			continue
		}
		info, err := item.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: unexpected store entry %s", oci.ErrInvalid, digest)
		}
		items = append(items, BlobInfo{Digest: digest, Bytes: info.Size(), Modified: info.ModTime()})
	}
	return items, nil
}

func (s Store) Remove(digest oci.Digest, expected int64) (bool, error) {
	path, err := s.path(digest)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() != expected {
		return false, fmt.Errorf("stored blob changed before deletion: %s", digest)
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	return true, fsx.SyncDir(filepath.Dir(path))
}

func (s Store) Staging() ([]string, error) {
	items, err := os.ReadDir(filepath.Join(s.Base, "incoming"))
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, item := range items {
		if item.Type().IsRegular() && strings.HasPrefix(item.Name(), "blob-") {
			names = append(names, item.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

func (s Store) RemoveStaging(name string) (bool, error) {
	if filepath.Base(name) != name || !strings.HasPrefix(name, "blob-") {
		return false, fmt.Errorf("invalid staging name")
	}
	dir := filepath.Join(s.Base, "incoming")
	err := os.Remove(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, fsx.SyncDir(dir)
}
