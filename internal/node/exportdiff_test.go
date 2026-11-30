package node_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/views"
)

// ownedEntry describes one tar member owned by the test process, so unpack
// applies metadata without ownership changes on any host.
type ownedEntry struct {
	Name   string
	Kind   byte
	Data   string
	Link   string
	Mode   int64
	Xattrs map[string]string
}

func ownedArchive(t testing.TB, entries []ownedEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	out := tar.NewWriter(&buf)
	for _, e := range entries {
		kind := e.Kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		mode := e.Mode
		if mode == 0 {
			mode = 0644
		}
		header := &tar.Header{
			Typeflag: kind, Name: e.Name, Linkname: e.Link, Mode: mode,
			ModTime: fixture.Time, Format: tar.FormatPAX, Xattrs: e.Xattrs,
			Uid: os.Geteuid(), Gid: os.Getegid(),
		}
		if kind == tar.TypeReg {
			header.Size = int64(len(e.Data))
		}
		if err := out.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := out.Write([]byte(e.Data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type ownedImage struct {
	unpack node.UnpackReceipt
	layers []oci.Descriptor
	diffs  []oci.Digest
	blobs  map[oci.Digest][]byte
}

func importOwnedImage(t testing.TB, n *node.Node, tag string, payloads ...[]byte) ownedImage {
	t.Helper()
	d := fixture.New()
	image := ownedImage{layers: []oci.Descriptor{}, diffs: []oci.Digest{}, blobs: map[oci.Digest][]byte{}}
	for _, payload := range payloads {
		desc := d.Put(oci.TarType, payload)
		image.layers = append(image.layers, desc)
		image.diffs = append(image.diffs, oci.Sum(payload))
		image.blobs[desc.Digest] = payload
	}
	d.Top = d.Index(d.Manifest(platform(t, "linux/amd64"), image.layers, image.diffs))
	dir := filepath.Join(t.TempDir(), "layout")
	if err := d.Write(dir); err != nil {
		t.Fatal(err)
	}
	importImage(t, n, dir, "", tag, "linux/amd64")
	r, err := n.Unpack(context.Background(), tag)
	if err != nil {
		t.Fatal(err)
	}
	image.unpack = r
	return image
}

// stitchLayers builds a base/overlay pair whose root-to-root delta exercises
// content and mode changes, directory metadata with several xattrs, removed
// subtrees, a directory replaced by a file, a symlink, and three hard-link
// shapes: a new group, a member joining an inherited head, and a regrouped
// head after its former head is removed.
func stitchLayers(t testing.TB) (base, overlay []byte) {
	base = ownedArchive(t, []ownedEntry{
		{Name: "app", Kind: tar.TypeDir, Mode: 0755},
		{Name: "app/arch", Data: "amd64\n"},
		{Name: "app/value", Data: "old\n"},
		{Name: "app/remove/file", Data: "delete\n"},
		{Name: "app/opaque/old", Data: "hide\n"},
		{Name: "app/switch/prior", Data: "obsolete\n"},
		{Name: "keep/head", Data: "shared\n"},
		{Name: "grp/a", Data: "team\n"},
		{Name: "grp/b", Kind: tar.TypeLink, Link: "grp/a"},
	})
	overlay = ownedArchive(t, []ownedEntry{
		{Name: ".", Kind: tar.TypeDir, Mode: 0711},
		{Name: "app/value", Data: "new\n", Mode: 0755},
		{Name: "app/.wh.remove"},
		{Name: "app/opaque/new", Data: "keep\n"},
		{Name: "app/opaque/.wh..wh..opq"},
		{Name: "app/opaque", Kind: tar.TypeDir, Mode: 0751, Xattrs: map[string]string{"user.a": "1", "user.b": "2", "user.c": "3"}},
		{Name: "app/link", Kind: tar.TypeSymlink, Link: "value", Mode: 0777},
		{Name: "app/hard", Kind: tar.TypeLink, Link: "app/value"},
		{Name: "app/switch", Data: "ordinary\n"},
		{Name: "keep/member", Kind: tar.TypeLink, Link: "keep/head"},
		{Name: "grp/.wh.a"},
		{Name: "grp/c", Kind: tar.TypeLink, Link: "grp/b"},
	})
	return base, overlay
}

func openStore(t testing.TB) *node.Node {
	t.Helper()
	n, err := node.Open(t.TempDir(), node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestExportDiffStitchesParentToChild(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	base, overlay := stitchLayers(t)
	image := importOwnedImage(t, n, "app", base, overlay)
	parent := image.unpack.Layers[0].Chain
	child := image.unpack.Chain
	want := image.unpack.Layers[1].Inventory

	dest := filepath.Join(t.TempDir(), "diff")
	receipt, err := n.ExportDiff(ctx, views.Target{Chain: parent}, views.Target{Chain: child}, dest, "delta")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Parent != parent || receipt.Chain != child {
		t.Fatalf("diff export roots %+v", receipt)
	}
	if !receipt.DiffID.Valid() || !receipt.Manifest.Valid() || !receipt.Index.Valid() ||
		receipt.Entries != 11 || receipt.Whiteouts != 3 || receipt.Objects != 3 {
		t.Fatalf("diff export %+v", receipt)
	}
	layerBytes, err := os.ReadFile(filepath.Join(dest, "blobs", "sha256", receipt.DiffID.Hex()))
	if err != nil || oci.Sum(layerBytes) != receipt.DiffID || int64(len(layerBytes)) != receipt.Layer.Size {
		t.Fatalf("exported layer bytes %v", err)
	}
	report, err := oci.VerifyLayout(ctx, dest)
	if err != nil || report.Manifests != 1 || report.Objects != 4 {
		t.Fatalf("verify diff layout %+v %v", report, err)
	}

	// Stitch the exported layer on top of the recorded base layer: the
	// rebuilt root must carry the child's exact inventory.
	d := fixture.New()
	stitched := []oci.Descriptor{
		d.Put(image.layers[0].MediaType, image.blobs[image.layers[0].Digest]),
		d.Put(oci.TarType, layerBytes),
	}
	d.Top = d.Index(d.Manifest(platform(t, "linux/amd64"), stitched, []oci.Digest{image.diffs[0], receipt.DiffID}))
	layout := filepath.Join(t.TempDir(), "stitched")
	if err := d.Write(layout); err != nil {
		t.Fatal(err)
	}
	importImage(t, n, layout, "", "stitched", "linux/amd64")
	rebuilt, err := n.Unpack(ctx, "stitched")
	if err != nil || !rebuilt.Layers[0].Reused || rebuilt.Layers[1].Inventory != want {
		t.Fatalf("stitched unpack %+v %v", rebuilt, err)
	}
	inspection, err := n.Inspect(ctx, views.Target{Tag: "stitched"}, true)
	if err != nil || !inspection.Verified {
		t.Fatalf("stitched inspect %+v %v", inspection, err)
	}

	view, err := n.ViewService().Open(ctx, views.Target{Tag: "stitched"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	root := view.RootPath
	read(t, filepath.Join(root, "app", "value"), "new\n")
	info, err := os.Stat(filepath.Join(root, "app", "value"))
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("execute bits %+v %v", info, err)
	}
	if info, err := os.Stat(root); err != nil || info.Mode().Perm() != 0711 {
		t.Fatalf("root directory mode %+v %v", info, err)
	}
	x, err := os.Stat(filepath.Join(root, "app", "hard"))
	if err != nil || !os.SameFile(x, info) {
		t.Fatalf("hard link group lost: %v", err)
	}
	head, err := os.Stat(filepath.Join(root, "keep", "head"))
	if err != nil {
		t.Fatal(err)
	}
	member, err := os.Stat(filepath.Join(root, "keep", "member"))
	if err != nil || !os.SameFile(head, member) {
		t.Fatalf("inherited hard link head lost: %v", err)
	}
	gb, err := os.Stat(filepath.Join(root, "grp", "b"))
	if err != nil {
		t.Fatal(err)
	}
	gc, err := os.Stat(filepath.Join(root, "grp", "c"))
	if err != nil || !os.SameFile(gb, gc) {
		t.Fatalf("regrouped hard links lost: %v", err)
	}
	read(t, filepath.Join(root, "grp", "b"), "team\n")
	dir := filepath.Join(root, "app", "opaque")
	dinfo, err := os.Stat(dir)
	if err != nil || dinfo.Mode().Perm() != 0751 || !dinfo.ModTime().Equal(fixture.Time) {
		t.Fatalf("directory metadata %+v %v", dinfo, err)
	}
	for key, want := range map[string]string{"user.a": "1", "user.b": "2", "user.c": "3"} {
		buf := make([]byte, 16)
		size, err := syscall.Getxattr(dir, key, buf)
		if err != nil || string(buf[:size]) != want {
			t.Fatalf("xattr %s=%q %v", key, buf[:size], err)
		}
	}
	link, err := os.Readlink(filepath.Join(root, "app", "link"))
	if err != nil || link != "value" {
		t.Fatalf("symlink %q %v", link, err)
	}
	read(t, filepath.Join(root, "app", "switch"), "ordinary\n")
	assertMissing(t, filepath.Join(root, "app", "remove"))
	assertMissing(t, filepath.Join(root, "app", "opaque", "old"))
	// app/switch is now a regular file, so its former child cannot resolve.
	if _, err := os.Lstat(filepath.Join(root, "app", "switch", "prior")); !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("app/switch/prior should be absent: %v", err)
	}
	assertMissing(t, filepath.Join(root, "grp", "a"))
}

func TestExportDiffIsDeterministic(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	base, overlay := stitchLayers(t)
	image := importOwnedImage(t, n, "app", base, overlay)
	from := views.Target{Chain: image.unpack.Layers[0].Chain}
	to := views.Target{Chain: image.unpack.Chain}
	dir := t.TempDir()
	first, err := n.ExportDiff(ctx, from, to, filepath.Join(dir, "one"), "delta")
	if err != nil {
		t.Fatal(err)
	}
	second, err := n.ExportDiff(ctx, from, to, filepath.Join(dir, "two"), "delta")
	if err != nil {
		t.Fatal(err)
	}
	if first.DiffID != second.DiffID || first.Manifest != second.Manifest || first.Index != second.Index ||
		first.Layer.Digest != second.Layer.Digest || first.Layer.Size != second.Layer.Size ||
		first.Entries != second.Entries || first.Bytes != second.Bytes {
		t.Fatalf("nondeterministic export\n%+v\n%+v", first, second)
	}
	blobs, err := os.ReadDir(filepath.Join(dir, "one", "blobs", "sha256"))
	if err != nil || len(blobs) != 3 {
		t.Fatalf("exported blobs %v %v", blobs, err)
	}
	for _, entry := range blobs {
		a, err := os.ReadFile(filepath.Join(dir, "one", "blobs", "sha256", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "two", "blobs", "sha256", entry.Name()))
		if err != nil || !bytes.Equal(a, b) {
			t.Fatalf("blob %s differs between exports", entry.Name())
		}
	}
	for _, name := range []string{"index.json", "oci-layout"} {
		a, err := os.ReadFile(filepath.Join(dir, "one", name))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "two", name))
		if err != nil || !bytes.Equal(a, b) {
			t.Fatalf("%s differs between exports", name)
		}
	}
}

func TestExportDiffRequiresAdjacentRoots(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	one := ownedArchive(t, []ownedEntry{{Name: "one", Data: "1\n"}})
	two := ownedArchive(t, []ownedEntry{{Name: "two", Data: "2\n"}})
	three := ownedArchive(t, []ownedEntry{{Name: "three", Data: "3\n"}})
	image := importOwnedImage(t, n, "app", one, two, three)
	c1 := image.unpack.Layers[0].Chain
	c2 := image.unpack.Layers[1].Chain
	c3 := image.unpack.Chain
	out := filepath.Join(t.TempDir(), "out")
	for _, pair := range [][2]oci.Digest{{c2, c2}, {c2, c1}, {c1, c3}, {c3, c2}} {
		_, err := n.ExportDiff(ctx, views.Target{Chain: pair[0]}, views.Target{Chain: pair[1]}, out, "delta")
		if err == nil || !strings.Contains(err.Error(), "adjacent") {
			t.Fatalf("pair %s -> %s: %v", pair[0], pair[1], err)
		}
		assertMissing(t, out)
	}
	missing := oci.Sum([]byte("no such root"))
	if _, err := n.ExportDiff(ctx, views.Target{Chain: c1}, views.Target{Chain: missing}, out, "delta"); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("unknown root: %v", err)
	}

	// The reserved empty root parents every first layer, and the exported
	// single-layer image is directly importable.
	importOwnedImage(t, n, "scratch")
	full := filepath.Join(t.TempDir(), "full")
	receipt, err := n.ExportDiff(ctx, views.Target{Chain: oci.EmptyChain}, views.Target{Chain: c1}, full, "full")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Entries != 1 || receipt.Whiteouts != 0 {
		t.Fatalf("empty-root diff export %+v", receipt)
	}
	fresh := openStore(t)
	importImage(t, fresh, full, "full", "rebuilt", "linux/amd64")
	rebuilt, err := fresh.Unpack(ctx, "rebuilt")
	if err != nil || rebuilt.Layers[0].Inventory != image.unpack.Layers[0].Inventory {
		t.Fatalf("rebuilt first layer %+v %v", rebuilt, err)
	}
}

func TestExportDiffFailureKeepsRootsAndLeases(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	base, overlay := stitchLayers(t)
	image := importOwnedImage(t, n, "app", base, overlay)
	lease, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	from := views.Target{Chain: image.unpack.Layers[0].Chain}
	to := views.Target{Chain: image.unpack.Chain}
	dir := t.TempDir()
	dest := filepath.Join(dir, "diff")

	fault := errors.New("diff publish stopped")
	n.BeforeDiffPublish = func(context.Context) error { return fault }
	if _, err := n.ExportDiff(ctx, from, to, dest, "delta"); !errors.Is(err, fault) {
		t.Fatalf("fault not seen: %v", err)
	}
	assertMissing(t, dest)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".layerstitch-") {
			t.Fatalf("stale staging directory %s", entry.Name())
		}
	}
	status, err := n.Status(ctx)
	if err != nil || status.Snapshots != 2 || len(status.Views) != 1 {
		t.Fatalf("catalog changed by failed export %+v %v", status, err)
	}
	if _, err := n.ViewService().Get(ctx, lease.Lease.Token); err != nil {
		t.Fatalf("lease lost after failed export: %v", err)
	}
	if _, err := n.Inspect(ctx, views.Target{Tag: "app"}, true); err != nil {
		t.Fatalf("root lost after failed export: %v", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	stopped := filepath.Join(dir, "cancelled")
	if _, err := n.ExportDiff(cancelled, from, to, stopped, "delta"); err == nil {
		t.Fatal("cancelled export succeeded")
	}
	assertMissing(t, stopped)

	n.BeforeDiffPublish = nil
	if _, err := n.ExportDiff(ctx, from, to, dest, "delta"); err != nil {
		t.Fatalf("retry after fault: %v", err)
	}
}

func TestExportDiffDetectsRootMutation(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	base, overlay := stitchLayers(t)
	image := importOwnedImage(t, n, "app", base, overlay)
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(view.RootPath, "app", "opaque", "new"), []byte("XXXX\n"), 0644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "diff")
	_, err = n.ExportDiff(ctx, views.Target{Chain: image.unpack.Layers[0].Chain}, views.Target{Chain: image.unpack.Chain}, dest, "delta")
	if err == nil || !errors.Is(err, oci.ErrInvalid) {
		t.Fatalf("mutated root exported: %v", err)
	}
	assertMissing(t, dest)
}
