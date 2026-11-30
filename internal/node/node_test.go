package node_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"layerstitch/catalog"
	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/reclaim"
	"layerstitch/views"
)

func nodeWithFixture(t testing.TB) (*node.Node, *fixture.Data, string) {
	t.Helper()
	data, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	path := filepath.Join(folder, "layout")
	if err := data.Write(path); err != nil {
		t.Fatal(err)
	}
	n, err := node.Open(filepath.Join(folder, "store"), node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return n, data, path
}

func platform(t testing.TB, value string) oci.Platform {
	t.Helper()
	target, err := oci.ParsePlatform(value)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func importImage(t testing.TB, n *node.Node, path, ref, tag, target string) node.ImportReceipt {
	t.Helper()
	r, err := n.ImportLayout(context.Background(), path, ref, tag, platform(t, target), false)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func read(t testing.TB, path, expected string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != expected {
		t.Fatalf("%s read %q, want %q: %v", path, b, expected, err)
	}
}

func assertMissing(t testing.TB, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s should be absent: %v", path, err)
	}
}

func TestPullLayoutUnpackAndRootMetadata(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	source := httptest.NewServer(data.Registry())
	defer source.Close()
	registry, err := oci.OpenRegistry(source.URL, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	r, err := n.Import(ctx, registry, "stable", "app", platform(t, "linux/amd64"), false)
	if err != nil || r.Binding.Manifest != data.AMD.Digest || r.WrittenObjects != 4 {
		t.Fatalf("registry import %+v %v", r, err)
	}
	layout := importImage(t, n, path, "multi", "arm", "linux/arm64/v8")
	if layout.Binding.Manifest != data.ARM.Digest || layout.Chain == r.Chain {
		t.Fatalf("wrong ARM selection %+v", layout)
	}
	cold, err := n.Unpack(ctx, "app")
	if err != nil || cold.Built != 2 || cold.Chain != r.Chain {
		t.Fatalf("cold %+v %v", cold, err)
	}
	warm, err := n.Unpack(ctx, "app")
	if err != nil || warm.Reused != 2 || warm.Layers[1].Inventory != cold.Layers[1].Inventory {
		t.Fatalf("warm %+v %v", warm, err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	root := view.RootPath
	read(t, filepath.Join(root, "app", "arch"), "amd64\n")
	read(t, filepath.Join(root, "app", "value"), "new\n")
	read(t, filepath.Join(root, "app", "opaque", "new"), "keep\n")
	read(t, filepath.Join(root, "app", "switch"), "ordinary\n")
	assertMissing(t, filepath.Join(root, "app", "remove"))
	assertMissing(t, filepath.Join(root, "app", "opaque", "old"))
	assertMissing(t, filepath.Join(root, "app", ".wh.value"))
	link, err := os.Readlink(filepath.Join(root, "app", "link"))
	if err != nil || link != "value" {
		t.Fatalf("symlink %q %v", link, err)
	}
	x, err := os.Stat(filepath.Join(root, "app", "hard"))
	if err != nil {
		t.Fatal(err)
	}
	y, err := os.Stat(filepath.Join(root, "app", "value"))
	if err != nil || !os.SameFile(x, y) || y.Mode().Perm() != 0755 {
		t.Fatalf("hard link or mode mismatch: %v", err)
	}
	dir := filepath.Join(root, "app", "opaque")
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0751 || !info.ModTime().Equal(fixture.Time) {
		t.Fatalf("directory metadata %+v %v", info, err)
	}
	b := make([]byte, 64)
	size, err := syscall.Getxattr(dir, "user.fixture", b)
	if err != nil || string(b[:size]) != "layerstitch" {
		t.Fatalf("xattr not applied: %v", err)
	}
	inspection, err := n.Inspect(ctx, views.Target{Tag: "app"}, true)
	if err != nil || !inspection.Verified || inspection.Snapshot.Inventory != view.Inventory {
		t.Fatalf("deep inventory %+v %v", inspection, err)
	}
	parent, err := n.ViewService().Open(ctx, views.Target{Chain: cold.Layers[0].Chain}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	read(t, filepath.Join(parent.RootPath, "app", "value"), "old\n")
	read(t, filepath.Join(parent.RootPath, "app", "opaque", "old"), "hide\n")
}

func TestCompressionAliasesSameChainButSeparateOCIClosures(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	a := importImage(t, n, path, "amd64", "a", "linux/amd64")
	b := importImage(t, n, path, "alias", "b", "linux/amd64")
	if a.Chain != b.Chain || a.Binding.Manifest == b.Binding.Manifest {
		t.Fatalf("encoding identities %+v %+v", a, b)
	}
	first, err := n.Unpack(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := n.Unpack(ctx, "b")
	if err != nil || second.Reused != 2 || second.Layers[0].Token != first.Layers[0].Token || second.Layers[0].Descriptor == first.Layers[0].Descriptor {
		t.Fatalf("shared logical identity %+v %v", second, err)
	}
	if _, err := n.Untag(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	result, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil || result.LiveRoots != 2 || result.LiveBlobs != 4 {
		t.Fatalf("collection %+v %v", result, err)
	}
	exportPath := filepath.Join(t.TempDir(), "layout")
	if _, err := n.Export(ctx, exportPath, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	verifyOCI(t, exportPath, data.Alias.Digest)
	target, err := node.Open(t.TempDir(), node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	importImage(t, target, exportPath, "b", "roundtrip", "linux/amd64")
	if reopened, err := target.Unpack(ctx, "roundtrip"); err != nil || reopened.Chain != a.Chain {
		t.Fatalf("reimport %+v %v", reopened, err)
	}
}

func verifyOCI(t *testing.T, path string, expected oci.Digest) {
	t.Helper()
	var index struct{ Manifests []oci.Descriptor }
	raw, err := os.ReadFile(filepath.Join(path, "index.json"))
	if err != nil || json.Unmarshal(raw, &index) != nil || len(index.Manifests) != 1 || index.Manifests[0].Digest != expected {
		t.Fatalf("index %s %v", raw, err)
	}
	lookup := func(d oci.Descriptor) []byte {
		raw, err := os.ReadFile(filepath.Join(path, "blobs", "sha256", d.Digest.Hex()))
		if err != nil || int64(len(raw)) != d.Size || oci.Sum(raw) != d.Digest {
			t.Fatalf("exported descriptor %+v %v", d, err)
		}
		return raw
	}
	var manifest oci.Manifest
	if err := json.Unmarshal(lookup(index.Manifests[0]), &manifest); err != nil {
		t.Fatal(err)
	}
	lookup(manifest.Config)
	for _, desc := range manifest.Layers {
		lookup(desc)
	}
}

func TestViewStaysBoundToOldGeneration(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	now := fixture.Time
	n.Now = func() time.Time { return now }
	a := importImage(t, n, path, "amd64", "stable", "linux/amd64")
	if _, err := n.Unpack(ctx, "stable"); err != nil {
		t.Fatal(err)
	}
	v, err := n.ViewService().Open(ctx, views.Target{Tag: "stable"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	other := importImage(t, n, path, "arm64", "stable", "linux/arm64/v8")
	if other.Chain == a.Chain {
		t.Fatal("different parents shared chain")
	}
	if _, err := n.Unpack(ctx, "stable"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Collector().Collect(ctx, reclaim.Policy{}); err != nil {
		t.Fatal(err)
	}
	reopen, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	reopen.Now = n.Now
	leased, err := reopen.ViewService().Get(ctx, v.Lease.Token)
	if err != nil || leased.RootPath != v.RootPath || leased.Lease.Chain != a.Chain {
		t.Fatalf("old view %+v %v", leased, err)
	}
	read(t, filepath.Join(v.RootPath, "app", "arch"), "amd64\n")
	now = now.Add(time.Hour)
	if _, err := reopen.Collector().Collect(ctx, reclaim.Policy{}); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, v.RootPath)
	if _, err := reopen.ViewService().Get(ctx, v.Lease.Token); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("get expired view: %v", err)
	}
	if _, err := reopen.Inspect(ctx, views.Target{Tag: "stable"}, true); err != nil {
		t.Fatal(err)
	}
}

func TestImportFailurePreservesOldTag(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	a := importImage(t, n, path, "amd64", "stable", "linux/amd64")
	fault := errors.New("after verifying new CAS blob")
	n.Content.BeforePublish = func(context.Context, oci.Descriptor) error { return fault }
	_, err := n.ImportLayout(ctx, path, "arm64", "stable", platform(t, "linux/arm64/v8"), false)
	if !errors.Is(err, fault) {
		t.Fatalf("fault not seen: %v", err)
	}
	stat, err := n.Status(ctx)
	if err != nil || len(stat.Tags) != 1 || stat.Tags[0].Binding != a.Binding || stat.Tags[0].Binding.Manifest != data.AMD.Digest {
		t.Fatalf("old publication changed %+v %v", stat, err)
	}
}

func TestStrictImportFailureKeepsTagAndExportAfterReopen(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	a := importImage(t, n, path, "amd64", "stable", "linux/amd64")
	// An ambiguous strict selection fails without moving the existing tag.
	ambiguous, err := n.ImportLayout(ctx, path, "", "stable", platform(t, "linux/amd64"), true)
	if !errors.Is(err, oci.ErrAmbiguous) || ambiguous.Selection.Outcome != oci.SelectionAmbiguous ||
		len(ambiguous.Selection.Candidates) != 3 {
		t.Fatalf("ambiguous receipt %+v: %v", ambiguous, err)
	}
	// A selection with no match fails differently from an ambiguous one.
	none, err := n.ImportLayout(ctx, path, "", "stable", platform(t, "linux/ppc64le"), true)
	if !errors.Is(err, oci.ErrNotFound) || errors.Is(err, oci.ErrAmbiguous) ||
		none.Selection.Outcome != oci.SelectionNone || len(none.Selection.Candidates) != 0 {
		t.Fatalf("no-match receipt %+v: %v", none, err)
	}
	stat, err := n.Status(ctx)
	if err != nil || len(stat.Tags) != 1 || stat.Tags[0].Binding != a.Binding || stat.Tags[0].Binding.Manifest != data.AMD.Digest {
		t.Fatalf("old publication changed %+v %v", stat, err)
	}
	// After a restart the original manifest still exports.
	reopen, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "layout")
	if _, err := reopen.Export(ctx, out, []string{"stable"}); err != nil {
		t.Fatal(err)
	}
	verifyOCI(t, out, data.AMD.Digest)
}

func TestStrictPullReceiptExplainsSelection(t *testing.T) {
	ctx := context.Background()
	n, data, _ := nodeWithFixture(t)
	source := httptest.NewServer(data.Registry())
	defer source.Close()
	registry, err := oci.OpenRegistry(source.URL, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	ambiguous, err := n.Import(ctx, registry, "stable", "app", platform(t, "linux/amd64"), true)
	if !errors.Is(err, oci.ErrAmbiguous) || ambiguous.Selection.Outcome != oci.SelectionAmbiguous ||
		len(ambiguous.Selection.Candidates) != 3 || ambiguous.Selection.Candidates[0].Manifest != data.AMD.Digest {
		t.Fatalf("ambiguous pull receipt %+v: %v", ambiguous, err)
	}
	selected, err := n.Import(ctx, registry, "stable", "app", platform(t, "linux/arm64/v8"), true)
	if err != nil || selected.Binding.Manifest != data.ARM.Digest ||
		selected.Selection.Outcome != oci.SelectionSelected || selected.Selection.Selected != data.ARM.Digest ||
		len(selected.Selection.Candidates) != 1 {
		t.Fatalf("strict pull receipt %+v: %v", selected, err)
	}
	lenient, err := n.Import(ctx, registry, "stable", "first", platform(t, "linux/amd64"), false)
	if err != nil || lenient.Binding.Manifest != data.AMD.Digest ||
		lenient.Selection.Outcome != oci.SelectionSelected || lenient.Selection.Strict ||
		lenient.Selection.Selected != data.AMD.Digest {
		t.Fatalf("lenient pull receipt %+v: %v", lenient, err)
	}
}

func TestReadyFailureAndReclaim(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	r := importImage(t, n, path, "amd64", "app", "linux/amd64")
	stop := errors.New("directory published before ready")
	candidate := catalog.PreparedUnpack{}
	n.Roots.BeforeReady = func(_ context.Context, item catalog.PreparedUnpack) error {
		candidate = item
		return stop
	}
	if _, err := n.Unpack(ctx, "app"); !errors.Is(err, stop) {
		t.Fatalf("fault not seen: %v", err)
	}
	if _, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("partial root visible: %v", err)
	}
	old := filepath.Join(n.Catalog.Directory, "roots", candidate.Token, "rootfs")
	read(t, filepath.Join(old, "app", "value"), "old\n")
	n.Roots.BeforeReady = nil
	done, err := n.Unpack(ctx, "app")
	if err != nil || done.Chain != r.Chain || done.Layers[0].Token == candidate.Token {
		t.Fatalf("retry %+v %v", done, err)
	}
	report, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil || len(report.Applied) != 2 {
		t.Fatalf("orphan cleanup %+v %v", report, err)
	}
	assertMissing(t, old)
	if _, err := n.Inspect(ctx, views.Target{Tag: "app"}, true); err != nil {
		t.Fatal(err)
	}
}

func TestDiffIDIncompatibleAliasDoesNotReuseSnapshot(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "ok", "linux/amd64")
	if _, err := n.Unpack(ctx, "ok"); err != nil {
		t.Fatal(err)
	}
	payload, err := fixture.Archive([]fixture.Entry{{Name: "different", Data: "different"}})
	if err != nil {
		t.Fatal(err)
	}
	d := fixture.New()
	layer := d.Put(oci.TarType, payload)
	d.Top = d.Index(d.Manifest(platform(t, "linux/amd64"), []oci.Descriptor{layer}, data.AMDDiffs[:1]))
	bad := filepath.Join(t.TempDir(), "bad")
	if err := d.Write(bad); err != nil {
		t.Fatal(err)
	}
	importImage(t, n, bad, "", "bad", "linux/amd64")
	if _, err := n.Unpack(ctx, "bad"); !errors.Is(err, oci.ErrInvalid) {
		t.Fatalf("aliased mismatched diffID accepted: %v", err)
	}
}

func TestPhysicalStoreCorruptionDoesNotPublishLayout(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	sub := filepath.Join(n.Catalog.Directory, "blobs", "sha256")
	entries, err := os.ReadDir(sub)
	if err != nil || len(entries) == 0 {
		t.Fatal(err)
	}
	name := filepath.Join(sub, entries[0].Name())
	value, err := os.ReadFile(name)
	if err != nil || len(value) == 0 {
		t.Fatal(err)
	}
	value[0] ^= 1
	if err := os.WriteFile(name, value, 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "layout")
	if _, err := n.Export(ctx, out, nil); !errors.Is(err, oci.ErrInvalid) {
		t.Fatalf("bad CAS exported: %v", err)
	}
	assertMissing(t, out)
}

func TestUnknownLayerIsOpaqueUntilUnpack(t *testing.T) {
	ctx := context.Background()
	d := fixture.New()
	layer := d.Put("application/vnd.oci.image.layer.v1.tar+future", []byte("unknown bytes"))
	d.Top = d.Index(d.Manifest(platform(t, "linux/amd64"), []oci.Descriptor{layer}, []oci.Digest{oci.Sum([]byte("tar"))}))
	dir := t.TempDir()
	path := filepath.Join(dir, "layout")
	if err := d.Write(path); err != nil {
		t.Fatal(err)
	}
	n, err := node.Open(filepath.Join(dir, "store"), node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	importImage(t, n, path, "", "opaque", "linux/amd64")
	if _, err := n.VerifyImage(ctx, "opaque"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Unpack(ctx, "opaque"); !errors.Is(err, oci.ErrUnsupported) {
		t.Fatalf("unsupported layer got %v", err)
	}
	if _, err := n.Export(ctx, filepath.Join(dir, "export"), nil); err != nil {
		t.Fatal(err)
	}
}

func TestGzipFooterAndTarByteIdentity(t *testing.T) {
	raw, err := fixture.Archive([]fixture.Entry{{Name: "f", Kind: tar.TypeReg, Data: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, make([]byte, 512)...)
	first, err := fixture.Gzip(raw[:1024], "first")
	if err != nil {
		t.Fatal(err)
	}
	last, err := fixture.Gzip(raw[1024:], "last")
	if err != nil {
		t.Fatal(err)
	}
	valid := append(first, last...)
	bad := append([]byte(nil), valid...)
	bad[len(bad)-8] ^= 1
	for _, pair := range []struct {
		name string
		body []byte
		ok   bool
	}{
		{"multistream", valid, true}, {"bad-footer", bad, false},
	} {
		t.Run(pair.name, func(t *testing.T) {
			ctx := context.Background()
			n, _, _ := nodeWithFixture(t)
			plan, err := n.Decoder.Decode(ctx, oci.Describe(oci.GzipType, pair.body), oci.Sum(raw), bytes.NewReader(pair.body), n.Roots.Scratch())
			if pair.ok {
				if err != nil || len(plan.Entries) != 1 || plan.Expanded != int64(len(raw)) {
					t.Fatalf("decode %+v %v", plan, err)
				}
				defer plan.Close()
				out := make([]byte, 5)
				_, err := plan.Archive.ReadAt(out, plan.Entries[0].Offset)
				if err != nil && err != io.EOF || string(out) != "hello" {
					t.Fatalf("read offset %q %v", out, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "checksum") {
				t.Fatalf("unexpected footer result %v", err)
			}
		})
	}
}
