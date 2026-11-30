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
	// WriteLegacyV1 publishes new inventories in the historical monolithic
	// v1 encoding instead of the paged v2 default. It stages migration
	// sources for tests and captures.
	WriteLegacyV1 bool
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

func readLimited(name string, limit int64) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("inventory read limit exceeded: %s", name)
	}
	return data, nil
}

// View is an opened root inventory: the logical entries plus the on-disk
// encoding facts needed to enumerate or verify the inventory incrementally.
type View struct {
	Root         string
	Inventory    Inventory
	Format       int
	Pages        int
	ManifestPath string
}

// OpenRoot reads the inventory of a ready root and verifies it against the
// catalog commitment. A paged header the catalog does not commit to is an
// interrupted migration attempt and the historical v1 file stays
// authoritative; a committed header makes the paged pages authoritative.
func (s Store) OpenRoot(snapshot catalog.Snapshot) (View, error) {
	base, err := s.rootPath(snapshot.Token)
	if err != nil {
		return View{}, err
	}
	root := filepath.Join(base, "rootfs")
	info, err := os.Lstat(root)
	if err != nil {
		return View{}, err
	}
	if !info.IsDir() {
		return View{}, fmt.Errorf("root filesystem is not a directory")
	}
	headerPath := filepath.Join(base, HeaderName)
	data, err := readLimited(headerPath, MaxHeader)
	switch {
	case err == nil:
		header, derr := decodeHeader(data)
		if derr == nil && InventoryDigestV2(data) == snapshot.Inventory {
			inventory, err := s.readPages(base, header)
			if err != nil {
				return View{}, err
			}
			return View{Root: root, Inventory: inventory, Format: InventoryVersion2, Pages: len(header.Pages), ManifestPath: headerPath}, nil
		}
		// Fall through: the historical v1 inventory remains authoritative.
	case errors.Is(err, fs.ErrNotExist):
	default:
		return View{}, err
	}
	legacyPath := filepath.Join(base, LegacyName)
	data, err = readLimited(legacyPath, MaxInventory)
	if err != nil {
		return View{}, err
	}
	inventory, err := decodeInventory(data, snapshot.Inventory)
	if err != nil {
		return View{}, err
	}
	return View{Root: root, Inventory: inventory, Format: InventoryVersion, Pages: 0, ManifestPath: legacyPath}, nil
}

func (s Store) readPages(base string, header Header) (Inventory, error) {
	pages := make([]Page, 0, len(header.Pages))
	for i, ref := range header.Pages {
		data, err := readLimited(filepath.Join(base, PagesDir, pageName(i)), MaxPage)
		if err != nil {
			return Inventory{}, err
		}
		page, err := decodePage(data, ref, i)
		if err != nil {
			return Inventory{}, err
		}
		pages = append(pages, page)
	}
	return assemble(header, pages)
}

func (s Store) Read(snapshot catalog.Snapshot) (string, Inventory, error) {
	view, err := s.OpenRoot(snapshot)
	if err != nil {
		return "", Inventory{}, err
	}
	return view.Root, view.Inventory, nil
}

// Header reads the paged inventory header of a root and returns it with its
// catalog commitment digest.
func (s Store) Header(token string) (Header, oci.Digest, error) {
	base, err := s.rootPath(token)
	if err != nil {
		return Header{}, "", err
	}
	data, err := readLimited(filepath.Join(base, HeaderName), MaxHeader)
	if err != nil {
		return Header{}, "", err
	}
	header, err := decodeHeader(data)
	if err != nil {
		return Header{}, "", err
	}
	return header, InventoryDigestV2(data), nil
}

// Page reads and verifies one inventory page against its header reference.
func (s Store) Page(token string, header Header, index int) (Page, error) {
	if index < 0 || index >= len(header.Pages) {
		return Page{}, fmt.Errorf("inventory page %d out of range", index)
	}
	base, err := s.rootPath(token)
	if err != nil {
		return Page{}, err
	}
	data, err := readLimited(filepath.Join(base, PagesDir, pageName(index)), MaxPage)
	if err != nil {
		return Page{}, err
	}
	return decodePage(data, header.Pages[index], index)
}

// PublishPaged writes the complete paged v2 encoding of an existing root
// inventory. Pages become durable before the atomic header commit point; the
// caller republishes the catalog digest and removes the historical v1 file
// afterwards, so an interrupted attempt never becomes authoritative.
func (s Store) PublishPaged(token string, inventory Inventory) (oci.Digest, int, error) {
	base, err := s.rootPath(token)
	if err != nil {
		return "", 0, err
	}
	return writePagedInventory(base, inventory)
}

// RemoveLegacy deletes the historical v1 inventory file of a migrated root.
func (s Store) RemoveLegacy(token string) (bool, error) {
	base, err := s.rootPath(token)
	if err != nil {
		return false, err
	}
	return deleteExisting(filepath.Join(base, LegacyName))
}

type BuildReceipt struct {
	Inventory   oci.Digest
	Entries     int
	CopiedBytes int64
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
	receipt := BuildReceipt{}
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
	if err := tree.apply(ctx, plan); err != nil {
		return receipt, err
	}
	if err := tree.finalize(ctx); err != nil {
		return receipt, err
	}
	inventory, err := Scan(ctx, root)
	if err != nil {
		return receipt, err
	}
	receipt.Entries = len(inventory.Entries)
	if s.WriteLegacyV1 {
		data, err := encodeInventory(inventory)
		if err != nil {
			return receipt, err
		}
		receipt.Inventory = InventoryDigest(data)
		if err := fsx.Atomic(filepath.Join(stage, LegacyName), data, 0600); err != nil {
			return receipt, err
		}
	} else {
		digest, _, err := writePagedInventory(stage, inventory)
		if err != nil {
			return receipt, err
		}
		receipt.Inventory = digest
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
