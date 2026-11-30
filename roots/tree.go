package roots

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"layerstitch/internal/fsx"
	"layerstitch/layers"
	"layerstitch/oci"
)

type tree struct {
	root        string
	directories map[string]layers.Metadata
	// deferred holds hard links whose targets this layer still has to write.
	deferred []layers.Entry
}

func newTree(root string) *tree {
	return &tree{root: root, directories: map[string]layers.Metadata{".": defaultDirectory()}}
}

func defaultDirectory() layers.Metadata {
	return layers.Metadata{Mode: 0755, UID: os.Geteuid(), GID: os.Getegid()}
}

func (t *tree) target(name string) string {
	return filepath.Join(t.root, filepath.FromSlash(name))
}

func (t *tree) clone(ctx context.Context, source string, inventory Inventory) (int64, error) {
	var bytes int64
	for _, item := range inventory.Entries {
		if err := ctx.Err(); err != nil {
			return bytes, err
		}
		if err := t.parents(path.Dir(item.Path), true); err != nil {
			return bytes, err
		}
		dst := t.target(item.Path)
		switch item.Kind {
		case layers.Directory:
			if item.Path != "." {
				if err := os.Mkdir(dst, 0700); err != nil {
					return bytes, err
				}
			}
			t.directories[item.Path] = item.Metadata
		case layers.Symlink:
			if err := os.Symlink(item.Target, dst); err != nil {
				return bytes, err
			}
			if err := applyMetadata(dst, item.Kind, item.Metadata); err != nil {
				return bytes, err
			}
		case layers.File:
			if item.LinkGroup != "" && item.LinkGroup != item.Path {
				if err := os.Link(t.target(item.LinkGroup), dst); err != nil {
					return bytes, err
				}
				continue
			}
			f, err := os.Open(filepath.Join(source, item.Path))
			if err != nil {
				return bytes, err
			}
			count, err := writeFile(ctx, dst, f, item.Bytes, item.Digest, item.Metadata)
			f.Close()
			if err != nil {
				return bytes, err
			}
			bytes += count
		}
	}
	return bytes, nil
}

func (t *tree) parents(name string, create bool) error {
	if name == "." {
		return nil
	}
	prefix := ""
	for _, part := range strings.Split(name, "/") {
		prefix = path.Join(prefix, part)
		target := t.target(prefix)
		info, err := os.Lstat(target)
		if errors.Is(err, fs.ErrNotExist) && create {
			if err := os.Mkdir(target, 0700); err != nil {
				return err
			}
			t.directories[prefix] = defaultDirectory()
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: archive parent %q must be a directory", oci.ErrInvalid, prefix)
		}
	}
	return nil
}

func (t *tree) apply(ctx context.Context, plan layers.Plan) error {
	for _, whiteout := range plan.Whiteouts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := t.whiteout(whiteout); err != nil {
			return err
		}
	}
	t.deferred = t.deferred[:0]
	for _, entry := range plan.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Kind == layers.Hardlink && entry.InLayer {
			t.deferred = append(t.deferred, entry)
			continue
		}
		if err := t.applyEntry(ctx, plan, entry); err != nil {
			return fmt.Errorf("apply archive path %q: %w", entry.Path, err)
		}
	}
	// A later replacement can discard a pending link, so consume the list as
	// it is applied rather than ranging over the slice it may shrink.
	for len(t.deferred) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := t.deferred[0]
		t.deferred = t.deferred[1:]
		if err := t.applyEntry(ctx, plan, entry); err != nil {
			return fmt.Errorf("apply archive path %q: %w", entry.Path, err)
		}
	}
	return nil
}

func (t *tree) whiteout(operation layers.Whiteout) error {
	parent := path.Dir(operation.Path)
	if operation.Opaque {
		parent = operation.Path
	}
	if _, exists := t.directories[parent]; !exists {
		return nil
	}
	if err := t.parents(parent, false); err != nil {
		return err
	}
	if !operation.Opaque {
		return t.remove(operation.Path)
	}
	children, err := os.ReadDir(t.target(parent))
	if err != nil {
		return err
	}
	for _, entry := range children {
		if err := t.remove(path.Join(parent, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (t *tree) remove(name string) error {
	if name == "." {
		return fmt.Errorf("cannot remove root filesystem directory")
	}
	if err := os.RemoveAll(t.target(name)); err != nil {
		return err
	}
	for key := range t.directories {
		if key == name || strings.HasPrefix(key, name+"/") {
			delete(t.directories, key)
		}
	}
	// A replacement of this subtree also discards links waiting for a target
	// that this layer writes, matching the archive order they were applied in.
	kept := t.deferred[:0]
	for _, entry := range t.deferred {
		if entry.Path != name && !strings.HasPrefix(entry.Path, name+"/") {
			kept = append(kept, entry)
		}
	}
	t.deferred = kept
	return nil
}

func (t *tree) applyEntry(ctx context.Context, plan layers.Plan, item layers.Entry) error {
	if err := t.parents(path.Dir(item.Path), true); err != nil {
		return err
	}
	dst := t.target(item.Path)
	if item.Kind == layers.Directory {
		if _, exists := t.directories[item.Path]; !exists {
			if err := t.remove(item.Path); err != nil {
				return err
			}
			if err := os.Mkdir(dst, 0700); err != nil {
				return err
			}
		}
		t.directories[item.Path] = item.Metadata
		return nil
	}
	if err := t.remove(item.Path); err != nil {
		return err
	}
	switch item.Kind {
	case layers.File:
		src := io.NewSectionReader(plan.Archive, item.Offset, item.Size)
		_, err := writeFile(ctx, dst, src, item.Size, "", item.Metadata)
		return err
	case layers.Symlink:
		if err := os.Symlink(item.Link, dst); err != nil {
			return err
		}
		return applyMetadata(dst, item.Kind, item.Metadata)
	case layers.Hardlink:
		target := item.Resolved
		if target == "" {
			target = item.Link
		}
		if item.InLayer && target == item.Path {
			return fmt.Errorf("%w: hard link %q resolves to itself", oci.ErrInvalid, item.Path)
		}
		if err := t.parents(path.Dir(target), false); err != nil {
			return err
		}
		source := t.target(target)
		info, err := os.Lstat(source)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("hard link target must be an available regular file")
		}
		return os.Link(source, dst)
	default:
		return fmt.Errorf("unsupported entry kind %q", item.Kind)
	}
}

func writeFile(ctx context.Context, path string, src io.Reader, expected int64, digest oci.Digest, metadata layers.Metadata) (int64, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	writer := io.Writer(file)
	hash := sha256.New()
	if digest != "" {
		writer = io.MultiWriter(file, hash)
	}
	n, err := io.Copy(writer, io.LimitReader(fsx.Reader{Context: ctx, Input: src}, expected+1))
	if err != nil {
		return n, err
	}
	if n != expected || digest != "" && oci.DigestFromHash(hash.Sum(nil)) != digest {
		return n, fmt.Errorf("%w: predecessor file bytes changed", oci.ErrInvalid)
	}
	if err := applyMetadata(path, layers.File, metadata); err != nil {
		return n, err
	}
	if err := file.Sync(); err != nil {
		return n, err
	}
	return n, file.Close()
}

func (t *tree) finalize(ctx context.Context) error {
	names := make([]string, 0, len(t.directories))
	for dir := range t.directories {
		names = append(names, dir)
	}
	sort.Slice(names, func(i, j int) bool {
		if names[i] == "." {
			return false
		}
		if names[j] == "." {
			return true
		}
		return names[i] > names[j]
	})
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := t.target(name)
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		if err := applyMetadata(path, layers.Directory, t.directories[name]); err != nil {
			f.Close()
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return nil
}
