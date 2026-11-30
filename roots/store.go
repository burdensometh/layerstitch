package roots

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"layerstitch/catalog"
	"layerstitch/internal/fsx"
	"layerstitch/layers"
	"layerstitch/oci"
)

type Store struct {
	Base        string
	BeforeReady func(context.Context, catalog.PreparedUnpack) error
}

func Open(base string) (Store, error) {
	for _, name := range []string{"roots", "unpack"} {
		if err := fsx.EnsureDirectory(filepath.Join(base, name), 0700); err != nil {
			return Store{}, err
		}
	}
	return Store{Base: base}, nil
}

func order(items []Item) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Path == "." {
			return items[j].Path != "."
		}
		if items[j].Path == "." {
			return false
		}
		return items[i].Path < items[j].Path
	})
	// WalkDir visits lexicographic components. Scalar order can place a
	// different sibling before a hard link's first witness. Canonicalize the group.
	groups := map[string]string{}
	for _, item := range items {
		if item.LinkGroup != "" && groups[item.LinkGroup] == "" {
			groups[item.LinkGroup] = item.Path
		}
	}
	for i := range items {
		if group := items[i].LinkGroup; group != "" {
			items[i].LinkGroup = groups[group]
		}
	}
}

func (s Store) rootPath(token string) (string, error) {
	if !catalog.ValidRootToken(token) {
		return "", fmt.Errorf("invalid root token")
	}
	return filepath.Join(s.Base, "roots", token), nil
}

func (s Store) Paths(token string) (string, string, error) {
	base, err := s.rootPath(token)
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(base, "rootfs")
	info, err := os.Lstat(path)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("root filesystem is not a directory")
	}
	return path, filepath.Join(base, "inventory.v1.json"), nil
}

func (s Store) Read(snapshot catalog.Snapshot) (string, Inventory, error) {
	root, path, err := s.Paths(snapshot.Token)
	if err != nil {
		return "", Inventory{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", Inventory{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxInventory+1))
	if err != nil {
		return "", Inventory{}, err
	}
	if len(data) > MaxInventory {
		return "", Inventory{}, fmt.Errorf("inventory read limit exceeded")
	}
	inventory, err := decodeInventory(data, snapshot.Inventory)
	return root, inventory, err
}

type BuildReceipt struct {
	Inventory   oci.Digest
	Entries     int
	CopiedBytes int64
	TempBytes   int64
	ExtraReads  int
}

func (s Store) Build(ctx context.Context, prepared catalog.PreparedUnpack, parent *catalog.Snapshot, plan layers.Plan) (BuildReceipt, error) {
	dest, err := s.rootPath(prepared.Token)
	if err != nil {
		return BuildReceipt{}, err
	}
	stage := filepath.Join(s.Base, "unpack", prepared.Token)
	if err := os.Mkdir(stage, 0700); err != nil {
		return BuildReceipt{}, err
	}
	defer os.RemoveAll(stage)
	root := filepath.Join(stage, "rootfs")
	if err := os.Mkdir(root, 0700); err != nil {
		return BuildReceipt{}, err
	}
	tree := newTree(root)
	receipt := BuildReceipt{TempBytes: plan.TemporaryBytes()}
	if parent != nil {
		source, inventory, err := s.Read(*parent)
		if err != nil {
			return receipt, fmt.Errorf("predecessor %s: %w", parent.Chain, err)
		}
		receipt.CopiedBytes, err = tree.clone(ctx, source, inventory)
		if err != nil {
			return receipt, err
		}
	}
	// A streamed plan was verified without an expanded tar on disk. Replay it
	// only when file contents must be moved; metadata-only layers apply from
	// the already-parsed entry list without another descriptor read.
	if plan.Streaming() && plan.HasFileEntries() {
		err = tree.applyStream(ctx, plan)
	} else {
		err = tree.apply(ctx, plan)
	}
	if err != nil {
		return receipt, err
	}
	receipt.ExtraReads = plan.ExtraReads()
	if err := tree.finalize(ctx); err != nil {
		return receipt, err
	}
	inventory, err := Scan(ctx, root)
	if err != nil {
		return receipt, err
	}
	data, err := encodeInventory(inventory)
	if err != nil {
		return receipt, err
	}
	receipt.Inventory, receipt.Entries = InventoryDigest(data), len(inventory.Entries)
	if err := fsx.Atomic(filepath.Join(stage, "inventory.v1.json"), data, 0600); err != nil {
		return receipt, err
	}
	if err := fsx.PublishDirectory(ctx, stage, dest); err != nil {
		return receipt, err
	}
	if err := fsx.SyncDir(filepath.Dir(stage)); err != nil {
		return receipt, err
	}
	if s.BeforeReady != nil {
		if err := s.BeforeReady(ctx, prepared); err != nil {
			return receipt, err
		}
	}
	return receipt, nil
}

type Object struct {
	Token    string    `json:"token"`
	Modified time.Time `json:"modified"`
}

func (s Store) List(ctx context.Context) ([]Object, error) {
	path := filepath.Join(s.Base, "roots")
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	objects := make([]Object, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !catalog.ValidRootToken(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("root %s is not a directory", entry.Name())
		}
		objects = append(objects, Object{Token: entry.Name(), Modified: info.ModTime()})
	}
	return objects, nil
}

func (s Store) Remove(token string) (bool, error) {
	name, err := s.rootPath(token)
	if err != nil {
		return false, err
	}
	return deleteExisting(name)
}

func deleteExisting(name string) (bool, error) {
	if _, err := os.Lstat(name); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if err := os.RemoveAll(name); err != nil {
		return false, err
	}
	return true, fsx.SyncDir(filepath.Dir(name))
}

func (s Store) Scratch() string { return filepath.Join(s.Base, "unpack") }

func (s Store) Staging() ([]string, error) {
	entries, err := os.ReadDir(s.Scratch())
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, item := range entries {
		if item.IsDir() && catalog.ValidRootToken(item.Name()) ||
			item.Type().IsRegular() && strings.HasPrefix(item.Name(), "layer-") && strings.HasSuffix(item.Name(), ".tar") {
			names = append(names, item.Name())
		}
	}
	return names, nil
}

func (s Store) RemoveStaging(name string) (bool, error) {
	if filepath.Base(name) != name || !catalog.ValidRootToken(name) && !(strings.HasPrefix(name, "layer-") && strings.HasSuffix(name, ".tar")) {
		return false, fmt.Errorf("invalid staging name")
	}
	return deleteExisting(filepath.Join(s.Scratch(), name))
}
