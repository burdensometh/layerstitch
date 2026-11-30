// Package roots constructs private roots, then publishes immutable directory tokens.
package roots

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"syscall"

	"layerstitch/internal/fsx"
	"layerstitch/layers"
	"layerstitch/oci"
)

const InventoryVersion = 1
const MaxInventory = 64 << 20

type Item struct {
	Path      string          `json:"path"`
	Kind      layers.Kind     `json:"kind"`
	Metadata  layers.Metadata `json:"metadata"`
	Bytes     int64           `json:"bytes,omitempty"`
	Digest    oci.Digest      `json:"digest,omitempty"`
	Target    string          `json:"target,omitempty"`
	LinkGroup string          `json:"linkGroup,omitempty"`
}

type Inventory struct {
	Version int    `json:"version"`
	Entries []Item `json:"entries"`
}

type inode struct {
	device uint64
	number uint64
}

type fileWitness struct {
	path   string
	digest oci.Digest
}

func InventoryDigest(bytes []byte) oci.Digest {
	prefixed := sha256.New()
	io.WriteString(prefixed, "layerstitch/root-inventory/v1\x00")
	prefixed.Write(bytes)
	return oci.DigestFromHash(prefixed.Sum(nil))
}

func (i Inventory) Validate() error {
	if i.Version != InventoryVersion && i.Version != InventoryVersion2 || len(i.Entries) == 0 ||
		len(i.Entries) > layers.MaxEntries || i.Entries[0].Path != "." || i.Entries[0].Kind != layers.Directory {
		return fmt.Errorf("invalid root inventory")
	}
	return validateEntries(i.Entries)
}

// entryShape checks the per-kind field rules that do not reference other
// entries, so it also applies to a single page of the sequence.
func entryShape(item Item, path string) error {
	switch item.Kind {
	case layers.File:
		if !item.Digest.Valid() || item.Bytes < 0 || item.Target != "" {
			return fmt.Errorf("invalid file entry %q", path)
		}
	case layers.Symlink:
		if item.Target == "" || item.Bytes != 0 || item.Digest != "" || item.LinkGroup != "" {
			return fmt.Errorf("invalid symbolic link entry %q", path)
		}
	case layers.Directory:
		if item.Target != "" || item.Bytes != 0 || item.Digest != "" || item.LinkGroup != "" {
			return fmt.Errorf("invalid directory entry %q", path)
		}
	default:
		return fmt.Errorf("unsupported inventory entry type %q", item.Kind)
	}
	return nil
}

// validatePageEntries checks one page in isolation. Parent directories and
// hard-link witnesses may live on other pages, so those invariants are only
// checked on the reassembled sequence by validateEntries.
func validatePageEntries(items []Item) error {
	last := ""
	for _, item := range items {
		path, err := layers.Path(item.Path)
		if err != nil || path != item.Path || last != "" && last != "." && last >= item.Path ||
			item.Metadata.Mode > 07777 || item.Metadata.UID < 0 || item.Metadata.GID < 0 {
			return fmt.Errorf("invalid inventory entry %q", item.Path)
		}
		if err := entryShape(item, path); err != nil {
			return err
		}
		last = path
	}
	return nil
}

func validateEntries(entries []Item) error {
	known := map[string]Item{}
	last := ""
	for _, item := range entries {
		path, err := layers.Path(item.Path)
		if err != nil || path != item.Path || last != "" && last != "." && last >= item.Path ||
			item.Metadata.Mode > 07777 || item.Metadata.UID < 0 || item.Metadata.GID < 0 {
			return fmt.Errorf("invalid inventory entry %q", item.Path)
		}
		if path != "." && known[filepath.Dir(path)].Kind != layers.Directory {
			return fmt.Errorf("invalid parent for %q", path)
		}
		if err := entryShape(item, path); err != nil {
			return err
		}
		if item.Kind == layers.File && item.LinkGroup != "" && item.LinkGroup != path {
			target := known[item.LinkGroup]
			if target.Kind != layers.File || target.Digest != item.Digest || target.Bytes != item.Bytes || target.LinkGroup != item.LinkGroup {
				return fmt.Errorf("invalid hard link group at %q", path)
			}
		}
		known[path] = item
		last = path
	}
	return nil
}

// SameEntries reports whether two inventories record the identical entry
// sequence, independent of the on-disk encoding version.
func SameEntries(a, b Inventory) bool {
	return reflect.DeepEqual(a.Entries, b.Entries)
}

func Scan(ctx context.Context, root string) (Inventory, error) {
	inventory := Inventory{Version: InventoryVersion, Entries: []Item{}}
	files := map[inode]fileWitness{}
	err := filepath.WalkDir(root, func(name string, dirent fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(inventory.Entries) >= layers.MaxEntries {
			return fmt.Errorf("root inventory entry limit exceeded")
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		info, err := dirent.Info()
		if err != nil {
			return err
		}
		item, err := inspect(ctx, name, filepath.ToSlash(relative), info, files)
		if err != nil {
			return err
		}
		inventory.Entries = append(inventory.Entries, item)
		return nil
	})
	if err != nil {
		return Inventory{}, err
	}
	order(inventory.Entries)
	return inventory, inventory.Validate()
}

func inspect(ctx context.Context, name, relative string, info fs.FileInfo, files map[inode]fileWitness) (Item, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Item{}, fmt.Errorf("inventory requires Linux stat metadata")
	}
	meta, err := readMetadata(name, info, stat)
	if err != nil {
		return Item{}, err
	}
	item := Item{Path: relative, Metadata: meta}
	switch {
	case info.IsDir():
		item.Kind = layers.Directory
	case info.Mode()&fs.ModeSymlink != 0:
		item.Kind = layers.Symlink
		item.Target, err = os.Readlink(name)
	case info.Mode().IsRegular():
		item.Kind = layers.File
		item.Bytes = info.Size()
		key := inode{device: uint64(stat.Dev), number: stat.Ino}
		if w, ok := files[key]; ok {
			item.LinkGroup, item.Digest = w.path, w.digest
			break
		}
		item.Digest, err = hashFile(ctx, name)
		if stat.Nlink > 1 {
			item.LinkGroup = relative
			files[key] = fileWitness{path: relative, digest: item.Digest}
		}
	default:
		err = fmt.Errorf("unsupported filesystem object at %q", relative)
	}
	return item, err
}

func hashFile(ctx context.Context, name string) (oci.Digest, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, fsx.Reader{Context: ctx, Input: f}); err != nil {
		return "", err
	}
	return oci.DigestFromHash(hash.Sum(nil)), nil
}

func encodeInventory(value Inventory) ([]byte, error) {
	if value.Version != InventoryVersion {
		return nil, fmt.Errorf("invalid v1 inventory version")
	}
	if err := value.Validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(value)
	if len(data) > MaxInventory {
		return nil, fmt.Errorf("encoded inventory limit exceeded")
	}
	return data, err
}

func decodeInventory(data []byte, digest oci.Digest) (Inventory, error) {
	if InventoryDigest(data) != digest {
		return Inventory{}, fmt.Errorf("%w: inventory digest differs from catalog", oci.ErrInvalid)
	}
	var inventory Inventory
	err := json.Unmarshal(data, &inventory)
	if err != nil {
		return Inventory{}, err
	}
	canonical, err := encodeInventory(inventory)
	if err != nil || !bytes.Equal(canonical, data) {
		return Inventory{}, errors.Join(err, fmt.Errorf("%w: root inventory encoding", oci.ErrInvalid))
	}
	return inventory, nil
}
