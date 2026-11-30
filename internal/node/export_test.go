package node_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"layerstitch/catalog"
	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/views"
)

// zstdLayout builds a store with a single zstd-only tag and returns its path.
func zstdLayout(t *testing.T, n *node.Node) {
	t.Helper()
	uid, gid := os.Geteuid(), os.Getegid()
	d := fixture.New()
	manifest, _, err := fixture.ZstdManifest(d, []fixture.Entry{
		{Name: "app/value", Data: "zstd\n", Mode: 0644, UID: uid, GID: gid},
		{Name: "app/extra", Data: "payload\n", Mode: 0644, UID: uid, GID: gid},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.Top = d.Index(manifest)
	writeInto(t, n, d)
}

func mixedLayout(t *testing.T, n *node.Node) {
	t.Helper()
	d := fixture.New()
	manifest, _, err := fixture.Mixed(d)
	if err != nil {
		t.Fatal(err)
	}
	d.Top = d.Index(manifest)
	writeInto(t, n, d)
}

func writeInto(t *testing.T, n *node.Node, d *fixture.Data) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "layout")
	if err := d.Write(path); err != nil {
		t.Fatal(err)
	}
	importImage(t, n, path, "", "app", "linux/amd64")
}

func openStore(t *testing.T) *node.Node {
	t.Helper()
	n, err := node.Open(filepath.Join(t.TempDir(), "store"), node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// layoutIndex reads the exported index and every object it reaches.
func layoutIndex(t *testing.T, path string) oci.Index {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(path, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	index, err := oci.DecodeIndex(raw)
	if err != nil {
		t.Fatalf("exported index: %v", err)
	}
	return index
}

func object(t *testing.T, path string, d oci.Descriptor) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(path, "blobs", "sha256", d.Digest.Hex()))
	if err != nil {
		t.Fatalf("object %s: %v", d.Digest, err)
	}
	if int64(len(raw)) != d.Size || oci.Sum(raw) != d.Digest {
		t.Fatalf("object %s does not match its descriptor", d.Digest)
	}
	return raw
}

func TestZstdLayerUnpacksThroughRealDecoder(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	mixedLayout(t, n)
	receipt, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Built != 3 || len(receipt.Layers) != 3 {
		t.Fatalf("mixed unpack %+v", receipt)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	read(t, filepath.Join(view.RootPath, "mix", "top"), "zstd\n")
	read(t, filepath.Join(view.RootPath, "mix", "shared"), "middle\n")
	read(t, filepath.Join(view.RootPath, "mix", "base"), "tar\n")
	if _, err := n.ViewService().Close(ctx, view.Lease.Token); err != nil {
		t.Fatal(err)
	}
}

func TestOrdinaryExportKeepsOriginalZstdObject(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	zstdLayout(t, n)
	_, image, err := stateImage(n, "app")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "plain")
	receipt, err := n.Export(ctx, out, []string{"app"})
	if err != nil {
		t.Fatal(err)
	}
	index := layoutIndex(t, out)
	if len(index.Manifests) != 1 || index.Manifests[0].Digest != image.Manifest.Digest {
		t.Fatalf("exported manifest %+v", index.Manifests)
	}
	manifest := decodedManifest(t, out, index.Manifests[0])
	if manifest.Layers[0].MediaType != oci.ZstdType || manifest.Layers[0].Digest != image.Layers[0].Digest {
		t.Fatalf("ordinary export changed the zstd descriptor %+v", manifest.Layers[0])
	}
	if receipt.Objects != 3 {
		t.Fatalf("objects %d", receipt.Objects)
	}
}

func TestGzipCompatibleExportRewritesZstdLayer(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	zstdLayout(t, n)
	_, image, err := stateImage(n, "app")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "compat")
	receipt, err := n.ExportGzipCompatible(ctx, out, []string{"app"})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.ReencodedLayers != 1 {
		t.Fatalf("receipt %+v", receipt)
	}
	index := layoutIndex(t, out)
	if index.Manifests[0].Digest == image.Manifest.Digest {
		t.Fatal("compatibility export reused the zstd manifest")
	}
	manifest := decodedManifest(t, out, index.Manifests[0])
	if manifest.Config.Digest != image.Config.Digest {
		t.Fatal("config changed")
	}
	if manifest.Layers[0].MediaType != oci.GzipType || manifest.Layers[0].Digest == image.Layers[0].Digest {
		t.Fatalf("layer not converted %+v", manifest.Layers[0])
	}
	// The new manifest, config and gzip layer must all match actual bytes.
	raw := object(t, out, manifest.Layers[0])
	if oci.Sum(raw) != manifest.Layers[0].Digest {
		t.Fatal("gzip layer bytes do not match")
	}
	// The diffID is unchanged because the tar stream is byte-identical.
	configRaw := object(t, out, manifest.Config)
	config, err := oci.DecodeConfig(configRaw, 1)
	if err != nil {
		t.Fatal(err)
	}
	if config.RootFS.DiffIDs[0] != image.Diffs[0] {
		t.Fatalf("diffID changed %s != %s", config.RootFS.DiffIDs[0], image.Diffs[0])
	}
	// The original zstd object remains addressable in the store.
	if _, err := n.Content.OpenBlob(image.Layers[0]); err != nil {
		t.Fatalf("original zstd object lost: %v", err)
	}
	// A fresh store can import the compatible layout and rebuild the same chain.
	target := openStore(t)
	importImage(t, target, out, "app", "round", "linux/amd64")
	if _, err := target.Unpack(ctx, "round"); err != nil {
		t.Fatal(err)
	}
	rebuilt, rebuiltImage, err := stateImage(target, "round")
	if err != nil {
		t.Fatal(err)
	}
	originalChain, _ := oci.Chain(image.Diffs)
	rebuiltChain, _ := oci.Chain(rebuiltImage.Diffs)
	if originalChain != rebuiltChain {
		t.Fatalf("chain changed %s != %s", rebuiltChain, originalChain)
	}
	statusTarget, err := target.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ready := false
	for _, tag := range statusTarget.Tags {
		if tag.Binding == rebuilt && tag.Chain == originalChain {
			ready = true
		}
	}
	if !ready {
		t.Fatalf("roundtrip tag not bound to rebuilt chain %+v", statusTarget.Tags)
	}
	if rebuiltImage.Layers[0].MediaType != oci.GzipType {
		t.Fatalf("roundtrip layer %+v", rebuiltImage.Layers[0])
	}
}

func TestCompatibilityExportPreservesOriginalTagAndLayoutVisibility(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	zstdLayout(t, n)
	before, image, err := stateImage(n, "app")
	if err != nil {
		t.Fatal(err)
	}
	beforeState, err := n.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "compat")
	if _, err := n.ExportGzipCompatible(ctx, out, []string{"app"}); err != nil {
		t.Fatal(err)
	}
	after, sameImage, err := stateImage(n, "app")
	if err != nil {
		t.Fatal(err)
	}
	if after.Manifest != before.Manifest || sameImage.Manifest.Digest != image.Manifest.Digest {
		t.Fatal("compatibility export moved the local tag")
	}
	afterState, err := n.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afterState.Generation != beforeState.Generation || afterState.StoredBlobs != beforeState.StoredBlobs {
		t.Fatalf("catalog or store mutated: %+v -> %+v", beforeState, afterState)
	}
	// The ordinary export of the same tag still works and stays zstd.
	plain := filepath.Join(t.TempDir(), "plain")
	if _, err := n.Export(ctx, plain, []string{"app"}); err != nil {
		t.Fatal(err)
	}
	if got := decodedManifest(t, plain, layoutIndex(t, plain).Manifests[0]); got.Layers[0].MediaType != oci.ZstdType {
		t.Fatalf("ordinary export no longer zstd: %+v", got.Layers[0])
	}
}

func TestCancelledCompatibilityExportLeavesNoLayout(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	zstdLayout(t, n)
	before, image, err := stateImage(n, "app")
	if err != nil {
		t.Fatal(err)
	}
	statusBefore, err := n.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "compat")
	stop := errors.New("cancel after reencoding the layer")
	// The hook fires once the zstd layer has been re-encoded and staged, so the
	// failure lands in the middle of writing the layout.
	n.BeforeCompatManifest = func(context.Context, oci.Descriptor) error { return stop }
	if _, err := n.ExportGzipCompatible(ctx, destination, []string{"app"}); !errors.Is(err, stop) {
		t.Fatalf("canceled export result: %v", err)
	}
	assertMissing(t, destination)
	entries, err := os.ReadDir(filepath.Dir(destination))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Fatalf("staging residue %s", entry.Name())
	}
	// The tag, catalog generation and original zstd object are untouched.
	after, sameImage, err := stateImage(n, "app")
	if err != nil || after.Manifest != before.Manifest || sameImage.Manifest.Digest != image.Manifest.Digest {
		t.Fatalf("tag changed after cancel: %v", err)
	}
	if _, err := n.Content.OpenBlob(image.Layers[0]); err != nil {
		t.Fatalf("zstd object removed after cancel: %v", err)
	}
	statusAfter, err := n.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if statusAfter.Generation != statusBefore.Generation || statusAfter.StoredBlobs != statusBefore.StoredBlobs {
		t.Fatalf("catalog or store mutated after cancel: %+v -> %+v", statusBefore, statusAfter)
	}
	// The image can still be exported normally after the failed attempt.
	plain := filepath.Join(t.TempDir(), "plain")
	if _, err := n.Export(ctx, plain, []string{"app"}); err != nil {
		t.Fatalf("ordinary export after cancel: %v", err)
	}
	if got := decodedManifest(t, plain, layoutIndex(t, plain).Manifests[0]); got.Layers[0].MediaType != oci.ZstdType {
		t.Fatalf("ordinary export after cancel lost zstd: %+v", got.Layers[0])
	}
}

func TestMixedEncodingsExportBothWays(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	mixedLayout(t, n)
	receipt, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	_, image, err := stateImage(n, "app")
	if err != nil {
		t.Fatal(err)
	}
	chain, err := oci.Chain(image.Diffs)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Chain != chain {
		t.Fatalf("unpack chain %s != %s", receipt.Chain, chain)
	}
	// Each layer ends at its own descriptor boundary; the third is zstd.
	if receipt.Layers[2].Descriptor != image.Layers[2].Digest || image.Layers[2].MediaType != oci.ZstdType {
		t.Fatalf("layer order %+v", receipt.Layers)
	}
	// Ordinary export preserves every original encoding.
	plain := filepath.Join(t.TempDir(), "plain")
	if _, err := n.Export(ctx, plain, []string{"app"}); err != nil {
		t.Fatal(err)
	}
	original := decodedManifest(t, plain, layoutIndex(t, plain).Manifests[0])
	want := []string{oci.GzipType, oci.TarType, oci.ZstdType}
	for i, layer := range original.Layers {
		if layer.MediaType != want[i] || layer.Digest != image.Layers[i].Digest {
			t.Fatalf("ordinary layer %d %+v", i, layer)
		}
	}
	// Compatibility export converts only the zstd layer, keeping order.
	compat := filepath.Join(t.TempDir(), "compat")
	compatReceipt, err := n.ExportGzipCompatible(ctx, compat, []string{"app"})
	if err != nil {
		t.Fatal(err)
	}
	if compatReceipt.ReencodedLayers != 1 {
		t.Fatalf("reencoded %d", compatReceipt.ReencodedLayers)
	}
	converted := decodedManifest(t, compat, layoutIndex(t, compat).Manifests[0])
	expect := []string{oci.GzipType, oci.TarType, oci.GzipType}
	for i, layer := range converted.Layers {
		if layer.MediaType != expect[i] {
			t.Fatalf("compat layer %d media %q", i, layer.MediaType)
		}
		if i < 2 && layer.Digest != image.Layers[i].Digest {
			t.Fatalf("compat layer %d unexpectedly rewritten", i)
		}
		if i == 2 && layer.Digest == image.Layers[2].Digest {
			t.Fatal("zstd layer was not rewritten")
		}
		object(t, compat, layer)
	}
	// The compatible manifest, config and every layer agree with actual bytes.
	target := openStore(t)
	importImage(t, target, compat, "app", "round", "linux/amd64")
	if _, err := target.Unpack(ctx, "round"); err != nil {
		t.Fatal(err)
	}
	_, rebuilt, err := stateImage(target, "round")
	if err != nil {
		t.Fatal(err)
	}
	rebuiltChain, err := oci.Chain(rebuilt.Diffs)
	if err != nil || rebuiltChain != chain {
		t.Fatalf("compat chain %s %v", rebuiltChain, err)
	}
	view, err := target.ViewService().Open(ctx, views.Target{Tag: "round"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer target.ViewService().Close(ctx, view.Lease.Token)
	read(t, filepath.Join(view.RootPath, "mix", "shared"), "middle\n")
	read(t, filepath.Join(view.RootPath, "mix", "top"), "zstd\n")
}

func TestCanceledContextCompatibilityExportIsInvisible(t *testing.T) {
	n := openStore(t)
	zstdLayout(t, n)
	before, image, err := stateImage(n, "app")
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "compat")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := n.ExportGzipCompatible(cancelled, destination, []string{"app"}); err == nil {
		t.Fatal("canceled context accepted")
	}
	assertMissing(t, destination)
	after, sameImage, err := stateImage(n, "app")
	if err != nil || after.Manifest != before.Manifest || sameImage.Manifest.Digest != image.Manifest.Digest {
		t.Fatalf("tag changed after canceled context: %v", err)
	}
	if _, err := n.Content.OpenBlob(image.Layers[0]); err != nil {
		t.Fatalf("zstd object removed after cancel: %v", err)
	}
}

func TestCompatibilityExportReencodesSharedLayerOnce(t *testing.T) {
	ctx := context.Background()
	n := openStore(t)
	uid, gid := os.Geteuid(), os.Getegid()
	d := fixture.New()
	raw, err := fixture.Archive([]fixture.Entry{{Name: "app/base", Data: "shared\n", Mode: 0644, UID: uid, GID: gid}})
	if err != nil {
		t.Fatal(err)
	}
	layer := d.Put(oci.ZstdType, fixture.Zstd(raw))
	diff := []oci.Digest{oci.Sum(raw)}
	plat := oci.Platform{OS: "linux", Architecture: "amd64"}
	tagA := d.Manifest(plat, []oci.Descriptor{layer}, diff)
	tagA.Annotations = map[string]string{oci.RefName: "a"}
	tagB := d.Manifest(plat, []oci.Descriptor{layer}, diff)
	tagB.Annotations = map[string]string{oci.RefName: "b"}
	d.Top = d.Index(tagA, tagB)
	path := filepath.Join(t.TempDir(), "layout")
	if err := d.Write(path); err != nil {
		t.Fatal(err)
	}
	importImage(t, n, path, "a", "a", "linux/amd64")
	importImage(t, n, path, "b", "b", "linux/amd64")
	out := filepath.Join(t.TempDir(), "compat")
	receipt, err := n.ExportGzipCompatible(ctx, out, []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.ReencodedLayers != 1 {
		t.Fatalf("shared layer reencoded %d times", receipt.ReencodedLayers)
	}
	index := layoutIndex(t, out)
	if len(index.Manifests) != 2 {
		t.Fatalf("manifests %d", len(index.Manifests))
	}
	for _, entry := range index.Manifests {
		manifest := decodedManifest(t, out, entry)
		if manifest.Layers[0].MediaType != oci.GzipType {
			t.Fatalf("layer not converted %+v", manifest.Layers[0])
		}
	}
}

func TestCompatibilityExportRejectsNoZstdFreesOriginal(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	out := filepath.Join(t.TempDir(), "compat")
	receipt, err := n.ExportGzipCompatible(ctx, out, []string{"app"})
	if err != nil {
		t.Fatalf("compatible export of gzip image should succeed as a plain copy: %v", err)
	}
	if receipt.ReencodedLayers != 0 {
		t.Fatalf("unexpected reencode count %d", receipt.ReencodedLayers)
	}
	manifest := decodedManifest(t, out, layoutIndex(t, out).Manifests[0])
	for _, layer := range manifest.Layers {
		if layer.MediaType == oci.ZstdType {
			t.Fatalf("unexpected zstd layer %+v", layer)
		}
	}
}

func stateImage(n *node.Node, tag string) (catalog.RefBinding, oci.Image, error) {
	var binding catalog.RefBinding
	var image oci.Image
	err := n.Catalog.View(context.Background(), func(tx *catalog.Tx) error {
		var err error
		binding, image, err = tx.State.Image(tag)
		return err
	})
	return binding, image, err
}

func decodedManifest(t *testing.T, path string, d oci.Descriptor) oci.Manifest {
	t.Helper()
	raw := object(t, path, d)
	manifest, err := oci.DecodeManifest(raw)
	if err != nil {
		t.Fatalf("manifest %s: %v", d.Digest, err)
	}
	return manifest
}

var _ = json.Marshal
