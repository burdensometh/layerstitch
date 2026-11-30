package node_test

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"layerstitch/catalog"
	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/roots"
	"layerstitch/views"
)

// owned marks fixture entries with the current process identity so unpack
// applies metadata without chown permission.
func owned(entries []fixture.Entry) []fixture.Entry {
	for i := range entries {
		entries[i].UID = os.Geteuid()
		entries[i].GID = os.Getegid()
	}
	return entries
}

func importOwned(t testing.TB, n *node.Node, tag string, entries []fixture.Entry) node.ImportReceipt {
	t.Helper()
	return importImage(t, n, writeOwnedLayout(t, entries), "", tag, "linux/amd64")
}

// writeOwnedLayout builds a single-platform image layout whose layers need
// no chown permission to unpack.
func writeOwnedLayout(t testing.TB, layers ...[]fixture.Entry) string {
	t.Helper()
	d := fixture.New()
	descs := make([]oci.Descriptor, 0, len(layers))
	diffs := make([]oci.Digest, 0, len(layers))
	for _, entries := range layers {
		raw, err := fixture.Archive(owned(entries))
		if err != nil {
			t.Fatal(err)
		}
		descs = append(descs, d.Put(oci.TarType, raw))
		diffs = append(diffs, oci.Sum(raw))
	}
	d.Top = d.Index(d.Manifest(platform(t, "linux/amd64"), descs, diffs))
	path := filepath.Join(t.TempDir(), "layout")
	if err := d.Write(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func pagedNode(t testing.TB) *node.Node {
	t.Helper()
	n, err := node.Open(filepath.Join(t.TempDir(), "store"), node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func sampleTree() []fixture.Entry {
	return []fixture.Entry{
		{Name: "etc", Kind: tar.TypeDir, Mode: 0755, Xattrs: map[string]string{"user.fixture": "layerstitch"}},
		{Name: "etc/motd", Data: "hello\n", Mode: 0644},
		{Name: "etc/link", Kind: tar.TypeSymlink, Link: "motd"},
		{Name: "etc/hard", Kind: tar.TypeLink, Link: "etc/motd"},
	}
}

func TestNewRootsPublishPagedInventory(t *testing.T) {
	ctx := context.Background()
	n := pagedNode(t)
	importOwned(t, n, "app", sampleTree())
	cold, err := n.Unpack(ctx, "app")
	if err != nil || cold.Built != 1 {
		t.Fatalf("cold unpack %+v %v", cold, err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if view.Format != roots.InventoryVersion2 || view.Pages != 1 || view.Entries != 5 {
		t.Fatalf("view receipt %+v", view)
	}
	if base := filepath.Base(view.InventoryPath); base != roots.HeaderName {
		t.Fatalf("inventory manifest %q", base)
	}
	rootDir := filepath.Dir(view.InventoryPath)
	if _, err := os.Lstat(filepath.Join(rootDir, roots.LegacyName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy inventory present: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(rootDir, roots.PagesDir, "000000.json")); err != nil {
		t.Fatalf("page file missing: %v", err)
	}
	pages, err := n.ViewService().Pages(ctx, view.Lease.Token)
	if err != nil || pages.Format != roots.InventoryVersion2 || len(pages.Pages) != 1 || pages.Entries != view.Entries {
		t.Fatalf("page list %+v %v", pages, err)
	}
	if !pages.Pages[0].Digest.Valid() || pages.Pages[0].Entries != view.Entries {
		t.Fatalf("page reference %+v", pages.Pages[0])
	}
	page, err := n.ViewService().Page(ctx, view.Lease.Token, 0)
	if err != nil || page.Digest != pages.Pages[0].Digest || len(page.Items) != view.Entries {
		t.Fatalf("page %+v %v", page, err)
	}
	inspection, err := n.Inspect(ctx, views.Target{Tag: "app"}, true)
	if err != nil || !inspection.Verified || inspection.Format != roots.InventoryVersion2 || inspection.Pages != 1 {
		t.Fatalf("inspection %+v %v", inspection, err)
	}
	if !reflect.DeepEqual(page.Items, inspection.Inventory.Entries) {
		t.Fatal("page concatenation differs from inspected inventory")
	}
	groups := map[string]string{}
	for _, item := range inspection.Inventory.Entries {
		groups[item.Path] = item.LinkGroup
	}
	// The canonical group name is the lexicographically first member.
	if groups["etc/motd"] != "etc/hard" || groups["etc/hard"] != "etc/hard" {
		t.Fatalf("link group not preserved %+v", groups)
	}
	warm, err := n.Unpack(ctx, "app")
	if err != nil || warm.Reused != 1 || warm.Layers[0].Inventory != cold.Layers[0].Inventory {
		t.Fatalf("warm unpack %+v %v", warm, err)
	}
}

func TestPagedInventorySpansPagesAndLinkGroups(t *testing.T) {
	ctx := context.Background()
	n := pagedNode(t)
	entries := []fixture.Entry{
		{Name: "aaa", Data: "shared\n"},
		{Name: "dir", Kind: tar.TypeDir, Mode: 0755},
	}
	for i := 0; i < roots.PageEntries+76; i++ {
		entries = append(entries, fixture.Entry{Name: fmt.Sprintf("dir/f%05d", i), Data: "x"})
	}
	entries = append(entries, fixture.Entry{Name: "zzz", Kind: tar.TypeLink, Link: "aaa"})
	importOwned(t, n, "app", entries)
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if view.Pages != 2 || view.Entries != roots.PageEntries+80 {
		t.Fatalf("view receipt %+v", view)
	}
	pages, err := n.ViewService().Pages(ctx, view.Lease.Token)
	if err != nil || len(pages.Pages) != 2 {
		t.Fatalf("page list %+v %v", pages, err)
	}
	if pages.Pages[0].Entries != roots.PageEntries || pages.Pages[1].Entries != 80 {
		t.Fatalf("page split %+v", pages.Pages)
	}
	first, err := n.ViewService().Page(ctx, view.Lease.Token, 0)
	if err != nil || len(first.Items) != roots.PageEntries {
		t.Fatalf("first page %+v %v", first, err)
	}
	last, err := n.ViewService().Page(ctx, view.Lease.Token, 1)
	if err != nil || len(last.Items) != 80 {
		t.Fatalf("last page %+v %v", last, err)
	}
	// The hard-link group opens on page 0 and closes on page 1.
	if first.Items[1].Path != "aaa" || first.Items[1].LinkGroup != "aaa" {
		t.Fatalf("group witness %+v", first.Items[1])
	}
	tail := last.Items[len(last.Items)-1]
	if tail.Path != "zzz" || tail.LinkGroup != "aaa" {
		t.Fatalf("cross-page group member %+v", tail)
	}
	// Cross-page concatenation matches the physical root entry by entry.
	joined := append(append([]roots.Item{}, first.Items...), last.Items...)
	inspection, err := n.Inspect(ctx, views.Target{Tag: "app"}, true)
	if err != nil || !inspection.Verified {
		t.Fatalf("inspection %+v %v", inspection, err)
	}
	if !reflect.DeepEqual(joined, inspection.Inventory.Entries) {
		t.Fatal("page concatenation differs from physical root inventory")
	}
	if _, err := n.ViewService().Page(ctx, view.Lease.Token, 2); err == nil {
		t.Fatal("out-of-range page accepted")
	}
}

func TestMigrateLegacyRootsPreservesViews(t *testing.T) {
	ctx := context.Background()
	n := pagedNode(t)
	n.Roots.WriteLegacyV1 = true
	importOwned(t, n, "app", sampleTree())
	cold, err := n.Unpack(ctx, "app")
	if err != nil || cold.Built != 1 {
		t.Fatalf("legacy unpack %+v %v", cold, err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if view.Format != roots.InventoryVersion || view.Pages != 0 {
		t.Fatalf("legacy view %+v", view)
	}
	// Historical v1 inventories verify by their original bytes and digest.
	legacyBytes, err := os.ReadFile(view.InventoryPath)
	if err != nil {
		t.Fatal(err)
	}
	if roots.InventoryDigest(legacyBytes) != view.Inventory {
		t.Fatal("historical v1 bytes do not match the catalog digest")
	}
	if _, err := n.ViewService().Pages(ctx, view.Lease.Token); !errors.Is(err, oci.ErrUnsupported) {
		t.Fatalf("paged enumeration of a v1 view: %v", err)
	}
	dry, err := n.Migrate(ctx, true)
	if err != nil || len(dry.Roots) != 1 || dry.Roots[0].Status != "pending" || dry.Migrated != 0 {
		t.Fatalf("dry migrate %+v %v", dry, err)
	}
	if dry.Roots[0].Pages != 1 || dry.Roots[0].Inventory != view.Inventory {
		t.Fatalf("dry projection %+v", dry.Roots[0])
	}
	if held, err := n.ViewService().Get(ctx, view.Lease.Token); err != nil || held.Format != roots.InventoryVersion {
		t.Fatalf("dry run changed the root %+v %v", held, err)
	}
	receipt, err := n.Migrate(ctx, false)
	if err != nil || receipt.Migrated != 1 || receipt.Current != 0 || len(receipt.Roots) != 1 {
		t.Fatalf("migrate %+v %v", receipt, err)
	}
	item := receipt.Roots[0]
	if item.Status != "migrated" || item.Previous != view.Inventory || item.Inventory == item.Previous || item.Pages != 1 {
		t.Fatalf("migrated item %+v", item)
	}
	rootDir := filepath.Dir(view.InventoryPath)
	if _, err := os.Lstat(filepath.Join(rootDir, roots.LegacyName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy file remains: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(rootDir, roots.HeaderName)); err != nil {
		t.Fatalf("paged header missing: %v", err)
	}
	// The lease issued before migration stays bound to the same root.
	held, err := n.ViewService().Get(ctx, view.Lease.Token)
	if err != nil {
		t.Fatal(err)
	}
	if held.RootPath != view.RootPath || held.Format != roots.InventoryVersion2 || held.Pages != 1 {
		t.Fatalf("held view %+v", held)
	}
	if held.Lease.SnapshotToken != view.Lease.SnapshotToken || held.Lease.SnapshotGeneration != view.Lease.SnapshotGeneration {
		t.Fatalf("lease binding changed %+v", held.Lease)
	}
	read(t, filepath.Join(view.RootPath, "etc", "motd"), "hello\n")
	pages, err := n.ViewService().Pages(ctx, view.Lease.Token)
	if err != nil || len(pages.Pages) != 1 {
		t.Fatalf("pages of migrated view %+v %v", pages, err)
	}
	page, err := n.ViewService().Page(ctx, view.Lease.Token, 0)
	if err != nil {
		t.Fatal(err)
	}
	inspection, err := n.Inspect(ctx, views.Target{Tag: "app"}, true)
	if err != nil || !inspection.Verified || inspection.Snapshot.Inventory != item.Inventory {
		t.Fatalf("inspection %+v %v", inspection, err)
	}
	if !reflect.DeepEqual(page.Items, inspection.Inventory.Entries) {
		t.Fatal("migrated pages differ from physical root")
	}
	warm, err := n.Unpack(ctx, "app")
	if err != nil || warm.Reused != 1 || warm.Layers[0].Inventory != item.Inventory {
		t.Fatalf("warm unpack after migrate %+v %v", warm, err)
	}
	again, err := n.Migrate(ctx, false)
	if err != nil || again.Migrated != 0 || again.Current != 1 || again.Roots[0].Status != "current" {
		t.Fatalf("idempotent migrate %+v %v", again, err)
	}
}

func TestMigrateInterruptedPublishesOnlyComplete(t *testing.T) {
	ctx := context.Background()
	n := pagedNode(t)
	n.Roots.WriteLegacyV1 = true
	importOwned(t, n, "app", sampleTree())
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	lease, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("interrupted catalog commit")
	n.Catalog.BeforeCommit = func(context.Context, catalog.State) error { return boom }
	if _, err := n.Migrate(ctx, false); !errors.Is(err, boom) {
		t.Fatalf("migration fault not seen: %v", err)
	}
	rootDir := filepath.Dir(lease.InventoryPath)
	headerPath := filepath.Join(rootDir, roots.HeaderName)
	if _, err := os.Lstat(headerPath); err != nil {
		t.Fatalf("interrupted migration left no header: %v", err)
	}
	// The catalog never committed the paged digest: the historical inventory
	// stays authoritative and the lease keeps reading the v1 root.
	stuck, err := n.ViewService().Get(ctx, lease.Lease.Token)
	if err != nil || stuck.Format != roots.InventoryVersion || stuck.Inventory != lease.Inventory {
		t.Fatalf("uncommitted migration leaked %+v %v", stuck, err)
	}
	// Garbage pages without a committed header are equally inert.
	if err := os.Remove(headerPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, roots.PagesDir, "000000.json"), []byte("garbage"), 0600); err != nil {
		t.Fatal(err)
	}
	if stuck, err := n.ViewService().Get(ctx, lease.Lease.Token); err != nil || stuck.Format != roots.InventoryVersion {
		t.Fatalf("garbage pages became authoritative %+v %v", stuck, err)
	}
	// After a restart the retry finishes the same root directory and lease.
	reopened, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := reopened.Migrate(ctx, false)
	if err != nil || receipt.Migrated != 1 {
		t.Fatalf("retry %+v %v", receipt, err)
	}
	held, err := reopened.ViewService().Get(ctx, lease.Lease.Token)
	if err != nil {
		t.Fatal(err)
	}
	if held.RootPath != lease.RootPath || held.Format != roots.InventoryVersion2 ||
		held.Lease.SnapshotGeneration != lease.Lease.SnapshotGeneration {
		t.Fatalf("retry changed the lease binding %+v", held)
	}
	if _, err := os.Lstat(filepath.Join(rootDir, roots.LegacyName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy file remains after retry: %v", err)
	}
	inspection, err := reopened.Inspect(ctx, views.Target{Tag: "app"}, true)
	if err != nil || !inspection.Verified {
		t.Fatalf("inspection after retry %+v %v", inspection, err)
	}
}

func TestMigrateRemovesStaleLegacyFile(t *testing.T) {
	ctx := context.Background()
	n := pagedNode(t)
	n.Roots.WriteLegacyV1 = true
	importOwned(t, n, "app", sampleTree())
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	legacyBytes, err := os.ReadFile(view.InventoryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.Migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	// A crash between the catalog commit and the cleanup leaves the
	// historical file behind; the paged inventory stays authoritative.
	legacyPath := filepath.Join(filepath.Dir(view.InventoryPath), roots.LegacyName)
	if err := os.WriteFile(legacyPath, legacyBytes, 0600); err != nil {
		t.Fatal(err)
	}
	held, err := n.ViewService().Get(ctx, view.Lease.Token)
	if err != nil || held.Format != roots.InventoryVersion2 {
		t.Fatalf("stale legacy file took over %+v %v", held, err)
	}
	receipt, err := n.Migrate(ctx, false)
	if err != nil || receipt.Migrated != 0 || receipt.Current != 1 {
		t.Fatalf("cleanup migrate %+v %v", receipt, err)
	}
	if _, err := os.Lstat(legacyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale legacy file not cleaned: %v", err)
	}
}

func TestRecoveredLegacyCandidateMigrates(t *testing.T) {
	ctx := context.Background()
	n := pagedNode(t)
	n.Roots.WriteLegacyV1 = true
	importOwned(t, n, "app", sampleTree())
	stop := errors.New("after publish")
	n.Roots.BeforeReady = func(context.Context, catalog.PreparedUnpack) error { return stop }
	if _, err := n.Unpack(ctx, "app"); !errors.Is(err, stop) {
		t.Fatalf("fault not seen: %v", err)
	}
	n.Roots.BeforeReady = nil
	report, err := n.Recover(ctx, false)
	if err != nil || report.Adopted != 1 {
		t.Fatalf("recover %+v %v", report, err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil || view.Format != roots.InventoryVersion {
		t.Fatalf("recovered view %+v %v", view, err)
	}
	receipt, err := n.Migrate(ctx, false)
	if err != nil || receipt.Migrated != 1 {
		t.Fatalf("migrate recovered %+v %v", receipt, err)
	}
	held, err := n.ViewService().Get(ctx, view.Lease.Token)
	if err != nil || held.Format != roots.InventoryVersion2 {
		t.Fatalf("recovered view after migrate %+v %v", held, err)
	}
	if _, err := n.Inspect(ctx, views.Target{Tag: "app"}, true); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveredPagedCandidateAndCompare(t *testing.T) {
	ctx := context.Background()
	n := pagedNode(t)
	path := writeOwnedLayout(t,
		[]fixture.Entry{
			{Name: "app", Kind: tar.TypeDir, Mode: 0755},
			{Name: "app/data", Data: "base\n"},
		},
		[]fixture.Entry{
			{Name: "app/data", Data: "updated\n", Mode: 0644},
			{Name: "app/extra", Data: "new\n"},
		},
	)
	importImage(t, n, path, "", "app", "linux/amd64")
	stop := errors.New("after second publish")
	calls := 0
	n.Roots.BeforeReady = func(context.Context, catalog.PreparedUnpack) error {
		calls++
		if calls == 2 {
			return stop
		}
		return nil
	}
	if _, err := n.Unpack(ctx, "app"); !errors.Is(err, stop) {
		t.Fatalf("fault not seen: %v", err)
	}
	n.Roots.BeforeReady = nil
	reopened, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	report, err := reopened.Recover(ctx, false)
	if err != nil || report.Adopted != 1 {
		t.Fatalf("recover %+v %v", report, err)
	}
	cold, err := reopened.Unpack(ctx, "app")
	if err != nil || cold.Reused != 2 || cold.Built != 0 {
		t.Fatalf("unpack after paged recover %+v %v", cold, err)
	}
	// The adopted candidate was published in the paged encoding.
	top, err := reopened.Inspect(ctx, views.Target{Tag: "app"}, true)
	if err != nil || !top.Verified || top.Format != roots.InventoryVersion2 {
		t.Fatalf("adopted root %+v %v", top, err)
	}
	base, err := reopened.Inspect(ctx, views.Target{Chain: cold.Layers[0].Chain}, true)
	if err != nil || !base.Verified || base.Format != roots.InventoryVersion2 {
		t.Fatalf("base root %+v %v", base, err)
	}
	// The delta stays bound to the paged catalog commitments.
	delta, err := reopened.Compare(ctx, views.Target{Chain: cold.Layers[0].Chain}, views.Target{Tag: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if delta.Before != base.Snapshot.Inventory || delta.After != top.Snapshot.Inventory {
		t.Fatalf("delta identities %+v", delta)
	}
	if delta.Added != 1 || delta.Modified != 1 || delta.Removed != 0 {
		t.Fatalf("delta %+v", delta)
	}
}

func TestAuditDeepDetectsPhysicalDrift(t *testing.T) {
	ctx := context.Background()
	n := pagedNode(t)
	importOwned(t, n, "app", sampleTree())
	cold, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	audit, err := n.Collector().Audit(ctx, true)
	if err != nil || !audit.Healthy {
		t.Fatalf("audit %+v %v", audit, err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(view.RootPath, "etc", "motd"), []byte("drift\n"), 0644); err != nil {
		t.Fatal(err)
	}
	drift, err := n.Collector().Audit(ctx, true)
	if err != nil || drift.Healthy || len(drift.Issues) != 1 {
		t.Fatalf("drift audit %+v %v", drift, err)
	}
	if drift.Issues[0].Kind != "root" || drift.Issues[0].ID != cold.Layers[0].Token {
		t.Fatalf("drift issue %+v", drift.Issues[0])
	}
}
