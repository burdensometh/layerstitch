package roots

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"layerstitch/catalog"
	"layerstitch/layers"
	"layerstitch/oci"
)

func pagedTestEntries(files int) []Item {
	entries := []Item{
		{Path: ".", Kind: layers.Directory, Metadata: layers.Metadata{Mode: 0755}},
		{Path: "aaa", Kind: layers.File, Metadata: layers.Metadata{Mode: 0644}, Bytes: 1, Digest: oci.Sum([]byte("x")), LinkGroup: "aaa"},
		{Path: "dir", Kind: layers.Directory, Metadata: layers.Metadata{Mode: 0750, Xattrs: map[string]string{"user.probe": "eWVz"}}},
	}
	for i := 0; i < files; i++ {
		entries = append(entries, Item{
			Path: fmt.Sprintf("dir/f%05d", i), Kind: layers.File, Metadata: layers.Metadata{Mode: 0644},
			Bytes: 2, Digest: oci.Sum([]byte(fmt.Sprintf("f%05d", i))),
		})
	}
	entries = append(entries,
		Item{Path: "link", Kind: layers.Symlink, Metadata: layers.Metadata{Mode: 0777}, Target: "aaa"},
		Item{Path: "zzz", Kind: layers.File, Metadata: layers.Metadata{Mode: 0644}, Bytes: 1, Digest: oci.Sum([]byte("x")), LinkGroup: "aaa"},
	)
	return entries
}

func writeRoot(t *testing.T, files int) (Inventory, string, oci.Digest, int) {
	t.Helper()
	inventory := Inventory{Version: InventoryVersion, Entries: pagedTestEntries(files)}
	if err := inventory.Validate(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	digest, pages, err := writePagedInventory(dir, inventory)
	if err != nil {
		t.Fatal(err)
	}
	return inventory, dir, digest, pages
}

func TestPagedRoundTrip(t *testing.T) {
	inventory, dir, digest, pages := writeRoot(t, 2*PageEntries+5)
	if pages != 3 {
		t.Fatalf("expected 3 pages, got %d", pages)
	}
	if want, err := inventory.DigestV2(); err != nil || want != digest {
		t.Fatalf("logical digest %s != %s: %v", want, digest, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, HeaderName))
	if err != nil {
		t.Fatal(err)
	}
	header, err := decodeHeader(data)
	if err != nil || InventoryDigestV2(data) != digest {
		t.Fatalf("header %+v %v", header, err)
	}
	if header.Entries != len(inventory.Entries) || len(header.Pages) != 3 {
		t.Fatalf("header totals %+v", header)
	}
	counts := []int{PageEntries, PageEntries, len(inventory.Entries) - 2*PageEntries}
	for i, ref := range header.Pages {
		if ref.Entries != counts[i] || !ref.Digest.Valid() || ref.Bytes <= 0 {
			t.Fatalf("page reference %d %+v", i, ref)
		}
		raw, err := os.ReadFile(filepath.Join(dir, PagesDir, pageName(i)))
		if err != nil {
			t.Fatal(err)
		}
		page, err := decodePage(raw, ref, i)
		if err != nil || page.Index != i || len(page.Entries) != ref.Entries {
			t.Fatalf("page %d %+v %v", i, page, err)
		}
	}
	store := Store{Base: t.TempDir()}
	reassembled, err := store.readPages(dir, header)
	if err != nil || !SameEntries(reassembled, inventory) || reassembled.Version != InventoryVersion2 {
		t.Fatalf("reassembled %+v %v", reassembled.Version, err)
	}
}

func TestPagedLinkGroupSpansPages(t *testing.T) {
	inventory, dir, _, _ := writeRoot(t, PageEntries)
	header, err := decodeHeader(mustRead(t, filepath.Join(dir, HeaderName)))
	if err != nil {
		t.Fatal(err)
	}
	if len(header.Pages) != 2 {
		t.Fatalf("expected 2 pages, got %d", len(header.Pages))
	}
	// The first witness "aaa" sits on page 0 while member "zzz" closes page 1.
	first, err := decodePage(mustRead(t, filepath.Join(dir, PagesDir, pageName(0))), header.Pages[0], 0)
	if err != nil {
		t.Fatal(err)
	}
	last, err := decodePage(mustRead(t, filepath.Join(dir, PagesDir, pageName(1))), header.Pages[1], 1)
	if err != nil {
		t.Fatal(err)
	}
	if first.Entries[1].Path != "aaa" || first.Entries[1].LinkGroup != "aaa" {
		t.Fatalf("first witness %+v", first.Entries[1])
	}
	tail := last.Entries[len(last.Entries)-1]
	if tail.Path != "zzz" || tail.LinkGroup != "aaa" {
		t.Fatalf("cross-page member %+v", tail)
	}
	// Page-local validation tolerates the dangling group reference; the full
	// sequence validation resolves it.
	if err := validatePageEntries(last.Entries); err != nil {
		t.Fatalf("page-local validation rejected cross-page group: %v", err)
	}
	broken := Inventory{Version: InventoryVersion, Entries: append([]Item{}, last.Entries...)}
	broken.Entries[0] = Item{Path: ".", Kind: layers.Directory, Metadata: layers.Metadata{Mode: 0755}}
	if err := broken.Validate(); err == nil {
		t.Fatal("full validation accepted a link group without its witness")
	}
	if err := inventory.Validate(); err != nil {
		t.Fatalf("full sequence rejected cross-page group: %v", err)
	}
}

func TestPagedTamperRejected(t *testing.T) {
	_, dir, digest, _ := writeRoot(t, 10)
	header, err := decodeHeader(mustRead(t, filepath.Join(dir, HeaderName)))
	if err != nil {
		t.Fatal(err)
	}
	pagePath := filepath.Join(dir, PagesDir, pageName(0))
	raw := mustRead(t, pagePath)
	raw[len(raw)/2] ^= 1
	if err := os.WriteFile(pagePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := decodePage(mustRead(t, pagePath), header.Pages[0], 0); !errors.Is(err, oci.ErrInvalid) {
		t.Fatalf("tampered page accepted: %v", err)
	}
	store := Store{Base: t.TempDir()}
	if _, err := store.readPages(dir, header); !errors.Is(err, oci.ErrInvalid) {
		t.Fatalf("tampered page set accepted: %v", err)
	}
	headerPath := filepath.Join(dir, HeaderName)
	bad := mustRead(t, headerPath)
	bad[len(bad)/2] ^= 1
	if _, err := decodeHeader(bad); !errors.Is(err, oci.ErrInvalid) {
		t.Fatalf("tampered header accepted: %v", err)
	}
	if InventoryDigestV2(bad) == digest {
		t.Fatal("tampered header kept its digest")
	}
}

func mustRead(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLegacyEncodingStillVerifies(t *testing.T) {
	inventory := Inventory{Version: InventoryVersion, Entries: pagedTestEntries(3)}
	data, err := encodeInventory(inventory)
	if err != nil {
		t.Fatal(err)
	}
	digest := InventoryDigest(data)
	decoded, err := decodeInventory(data, digest)
	if err != nil || !SameEntries(decoded, inventory) {
		t.Fatalf("legacy decode %+v %v", decoded.Version, err)
	}
	if _, err := decodeInventory(data, oci.Sum(data)); err == nil {
		t.Fatal("legacy digest confusion accepted")
	}
	paged := Inventory{Version: InventoryVersion2, Entries: inventory.Entries}
	if _, err := encodeInventory(paged); err == nil {
		t.Fatal("v1 encoder accepted a v2 inventory")
	}
	if _, err := paged.Digest(); err == nil {
		t.Fatal("v1 digest accepted a v2 inventory")
	}
	if _, err := paged.DigestV2(); err != nil {
		t.Fatalf("v2 digest rejected a v2 inventory: %v", err)
	}
}

func TestStoreDetectsAuthoritativeEncoding(t *testing.T) {
	base := t.TempDir()
	store, err := Open(base)
	if err != nil {
		t.Fatal(err)
	}
	token := "root-" + strings.Repeat("a", 32)
	if !catalog.ValidRootToken(token) {
		t.Fatal("test token rejected")
	}
	dir := filepath.Join(base, "roots", token)
	if err := os.MkdirAll(filepath.Join(dir, "rootfs"), 0700); err != nil {
		t.Fatal(err)
	}
	inventory := Inventory{Version: InventoryVersion, Entries: pagedTestEntries(1)}
	legacyData, err := encodeInventory(inventory)
	if err != nil {
		t.Fatal(err)
	}
	legacyDigest := InventoryDigest(legacyData)
	snapshot := catalog.Snapshot{Token: token, Inventory: legacyDigest}

	// Historical v1 root.
	if err := os.WriteFile(filepath.Join(dir, LegacyName), legacyData, 0600); err != nil {
		t.Fatal(err)
	}
	view, err := store.OpenRoot(snapshot)
	if err != nil || view.Format != InventoryVersion || view.Pages != 0 || !SameEntries(view.Inventory, inventory) {
		t.Fatalf("v1 view %+v %v", view, err)
	}
	if filepath.Base(view.ManifestPath) != LegacyName {
		t.Fatalf("v1 manifest path %q", view.ManifestPath)
	}

	// Interrupted migration: complete pages and header that the catalog does
	// not commit to stay ignored.
	pagedDigest, pages, err := store.PublishPaged(token, inventory)
	if err != nil || pages != 1 {
		t.Fatalf("publish %s %d %v", pagedDigest, pages, err)
	}
	view, err = store.OpenRoot(snapshot)
	if err != nil || view.Format != InventoryVersion {
		t.Fatalf("uncommitted header became authoritative %+v %v", view, err)
	}

	// Committed migration: the catalog now commits to the paged header.
	snapshot.Inventory = pagedDigest
	view, err = store.OpenRoot(snapshot)
	if err != nil || view.Format != InventoryVersion2 || view.Pages != 1 || !SameEntries(view.Inventory, inventory) {
		t.Fatalf("v2 view %+v %v", view, err)
	}
	if filepath.Base(view.ManifestPath) != HeaderName {
		t.Fatalf("v2 manifest path %q", view.ManifestPath)
	}
	header, digest, err := store.Header(token)
	if err != nil || digest != pagedDigest || len(header.Pages) != 1 {
		t.Fatalf("header %+v %s %v", header, digest, err)
	}
	page, err := store.Page(token, header, 0)
	if err != nil || len(page.Entries) != len(inventory.Entries) {
		t.Fatalf("page %+v %v", page, err)
	}
	if _, err := store.Page(token, header, 1); err == nil {
		t.Fatal("out-of-range page accepted")
	}

	// Removing the historical file leaves the paged root fully readable.
	removed, err := store.RemoveLegacy(token)
	if err != nil || !removed {
		t.Fatalf("remove legacy %v %v", removed, err)
	}
	view, err = store.OpenRoot(snapshot)
	if err != nil || view.Format != InventoryVersion2 {
		t.Fatalf("migrated root unreadable: %+v %v", view, err)
	}
	if removed, err := store.RemoveLegacy(token); err != nil || removed {
		t.Fatalf("second remove %v %v", removed, err)
	}
}
