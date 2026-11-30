package node_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/reclaim"
)

func graphStore(t *testing.T) (*node.Node, *fixture.Data, string) {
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

func importGraph(t *testing.T, n *node.Node, path, tag, target string) node.GraphImportReceipt {
	t.Helper()
	r, err := n.ImportLayoutGraph(context.Background(), path, "", tag, platform(t, target))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func exportedObjectCount(t *testing.T, path string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(path, "blobs", "sha256"))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestGraphImportExportsCompleteMultiPlatformClosure(t *testing.T) {
	ctx := context.Background()
	n, data, path := graphStore(t)
	r := importGraph(t, n, path, "multi", "linux/amd64")
	if r.Binding.Graph != data.Top.Digest || r.Graph != data.Top.Digest {
		t.Fatalf("graph binding %+v", r)
	}
	if r.Images != 4 || len(r.Platforms) != 2 {
		t.Fatalf("graph leaves/platforms %+v", r)
	}
	if r.Binding.Manifest != data.AMD.Digest {
		t.Fatalf("bound leaf %+v", r.Binding)
	}
	stored, err := n.Content.List(ctx)
	if err != nil || len(stored) != r.WrittenObjects {
		t.Fatalf("stored %d want %d: %v", len(stored), r.WrittenObjects, err)
	}
	exportPath := filepath.Join(t.TempDir(), "graph")
	receipt, err := n.Export(ctx, exportPath, []string{"multi"})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Platforms != 2 || receipt.Indexes != 2 {
		t.Fatalf("export receipt %+v", receipt)
	}
	if got := exportedObjectCount(t, exportPath); got != r.WrittenObjects {
		t.Fatalf("export objects %d want %d", got, r.WrittenObjects)
	}
	// The top-level descriptor keeps its original bytes and gains only the tag.
	raw, err := os.ReadFile(filepath.Join(exportPath, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index oci.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if len(index.Manifests) != 1 || index.Manifests[0].Digest != data.Top.Digest ||
		index.Manifests[0].Annotations[oci.RefName] != "multi" || index.Manifests[0].Size != data.Top.Size {
		t.Fatalf("export index %+v", index)
	}
	topBytes, err := os.ReadFile(filepath.Join(exportPath, "blobs", "sha256", data.Top.Digest.Hex()))
	if err != nil || oci.Sum(topBytes) != data.Top.Digest {
		t.Fatalf("top index bytes %v", err)
	}
	// Nested index bytes, member order and annotations survive byte-for-byte.
	nested, err := os.ReadFile(filepath.Join(exportPath, "blobs", "sha256", data.Top.Digest.Hex()))
	if err != nil {
		t.Fatal(err)
	}
	if string(nested) != string(data.Objects[data.Top.Digest]) {
		t.Fatal("top index bytes changed")
	}
	var topIndex oci.Index
	if err := json.Unmarshal(data.Objects[data.Top.Digest], &topIndex); err != nil {
		t.Fatal(err)
	}
	nestedIndexes := 0
	for _, child := range topIndex.Manifests {
		if child.MediaType != oci.IndexType {
			continue
		}
		nestedIndexes++
		got, err := os.ReadFile(filepath.Join(exportPath, "blobs", "sha256", child.Digest.Hex()))
		if err != nil || string(got) != string(data.Objects[child.Digest]) {
			t.Fatalf("nested index %s bytes changed: %v", child.Digest, err)
		}
	}
	if nestedIndexes == 0 {
		t.Fatal("fixture lost its nested index")
	}
	layout, err := oci.OpenLayout(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if entry, err := layout.Entry(ctx, "multi"); err != nil || entry.Digest != data.Top.Digest {
		t.Fatalf("entry %+v %v", entry, err)
	}
	// The generated top index wraps the original graph root, so verification
	// sees that wrapper plus the two imported indexes.
	report, err := oci.VerifyLayout(ctx, exportPath)
	if err != nil || report.Manifests != 4 || report.Indexes != 3 {
		t.Fatalf("verify export %+v %v", report, err)
	}
	// Both platforms can be selected from the exported graph independently.
	for _, target := range []struct {
		platform string
		want     oci.Digest
	}{
		{"linux/amd64", data.AMD.Digest},
		{"linux/arm64/v8", data.ARM.Digest},
	} {
		other, err := node.Open(t.TempDir(), node.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := other.ImportLayoutGraph(ctx, exportPath, "", "again", platform(t, target.platform))
		if err != nil || got.Binding.Manifest != target.want || got.Images != 4 || len(got.Platforms) != 2 {
			t.Fatalf("reimport %s: %+v %v", target.platform, got, err)
		}
		if ver, err := other.VerifyImage(ctx, "again"); err != nil || ver.Indexes != 3 {
			t.Fatalf("reimport verify %+v %v", ver, err)
		}
	}
}

func TestGraphReclaimRemovesSharedClosure(t *testing.T) {
	ctx := context.Background()
	n, _, path := graphStore(t)
	r := importGraph(t, n, path, "multi", "linux/amd64")
	if _, err := n.Untag(ctx, "multi"); err != nil {
		t.Fatal(err)
	}
	report, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	// Every stored object plus the graph and each leaf image record is removed.
	if want := r.WrittenObjects + r.Images + 1; len(report.Applied) != want {
		t.Fatalf("applied %d want %d: %+v", len(report.Applied), want, report)
	}
	stored, err := n.Content.List(ctx)
	if err != nil || len(stored) != 0 {
		t.Fatalf("blobs remain %d: %v", len(stored), err)
	}
	status, err := n.Status(ctx)
	if err != nil || len(status.Tags) != 0 || status.StoredBlobs != 0 {
		t.Fatalf("status %+v %v", status, err)
	}
	// A second pass is a no-op and the catalog still validates.
	if again, err := n.Collector().Collect(ctx, reclaim.Policy{}); err != nil || len(again.Applied) != 0 {
		t.Fatalf("idempotent %+v %v", again, err)
	}
	reopened, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Status(ctx); err != nil {
		t.Fatalf("reopen %v", err)
	}
}

type failingSource struct {
	inner oci.Source
	fail  oci.Digest
}

func (s failingSource) Entry(ctx context.Context, ref string) (oci.Descriptor, error) {
	return s.inner.Entry(ctx, ref)
}

func (s failingSource) Open(ctx context.Context, d oci.Descriptor) (io.ReadCloser, error) {
	if d.Digest == s.fail {
		return nil, errors.New("controlled leaf read failure")
	}
	return s.inner.Open(ctx, d)
}

func TestGraphImportFailurePreservesOldTagAndLayout(t *testing.T) {
	ctx := context.Background()
	n, data, path := graphStore(t)
	// Start from a legacy single-platform binding so the graph replaces it.
	if _, err := n.ImportLayout(ctx, path, "amd64", "multi", platform(t, "linux/amd64")); err != nil {
		t.Fatal(err)
	}
	before, err := n.Status(ctx)
	if err != nil || len(before.Tags) != 1 || before.Tags[0].Graph != "" {
		t.Fatalf("status %+v %v", before, err)
	}
	layout, err := oci.OpenLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	source := failingSource{inner: layout, fail: data.ARM.Digest}
	if _, err := n.ImportGraph(ctx, source, "", "multi", platform(t, "linux/amd64")); err == nil {
		t.Fatal("controlled failure not reported")
	}
	after, err := n.Status(ctx)
	if err != nil || len(after.Tags) != 1 || after.Tags[0].Binding != before.Tags[0].Binding || after.Tags[0].Graph != "" {
		t.Fatalf("old tag changed %+v %v", after, err)
	}
	exportPath := filepath.Join(t.TempDir(), "legacy")
	receipt, err := n.Export(ctx, exportPath, []string{"multi"})
	if err != nil || receipt.Platforms != 1 {
		t.Fatalf("legacy export %+v %v", receipt, err)
	}
}

func TestGraphContentPublishFailurePreservesOldTag(t *testing.T) {
	ctx := context.Background()
	n, _, path := graphStore(t)
	if _, err := n.ImportLayout(ctx, path, "amd64", "multi", platform(t, "linux/amd64")); err != nil {
		t.Fatal(err)
	}
	before, err := n.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("after verifying a new CAS blob")
	n.Content.BeforePublish = func(context.Context, oci.Descriptor) error { return fault }
	if _, err := n.ImportLayoutGraph(ctx, path, "", "multi", platform(t, "linux/amd64")); !errors.Is(err, fault) {
		t.Fatalf("content fault not seen: %v", err)
	}
	after, err := n.Status(ctx)
	if err != nil || len(after.Tags) != 1 || after.Tags[0].Binding != before.Tags[0].Binding || after.Tags[0].Graph != "" {
		t.Fatalf("old tag changed %+v %v", after, err)
	}
	// No graph record leaked into the catalog, and no partial layout exists.
	if status, err := n.Status(ctx); err != nil || status.Generation != before.Generation {
		t.Fatalf("generation advanced %+v %v", status, err)
	}
}

func TestGraphPlatformSelectionRejectsMissingTarget(t *testing.T) {
	ctx := context.Background()
	n, _, path := graphStore(t)
	if _, err := n.ImportLayoutGraph(ctx, path, "", "multi", platform(t, "linux/s390x")); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("missing platform accepted: %v", err)
	}
	if status, err := n.Status(ctx); err != nil || len(status.Tags) != 0 {
		t.Fatalf("failed selection bound a tag %+v %v", status, err)
	}
}

func TestGraphSharedClosureSurvivesSecondTagThenFrees(t *testing.T) {
	ctx := context.Background()
	n, _, path := graphStore(t)
	first := importGraph(t, n, path, "one", "linux/amd64")
	second := importGraph(t, n, path, "two", "linux/arm64/v8")
	if first.Graph != second.Graph || second.WrittenObjects != 0 || second.ReusedObjects != first.WrittenObjects {
		t.Fatalf("second import reused=%d wrote=%d", second.ReusedObjects, second.WrittenObjects)
	}
	if _, err := n.Untag(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	// Dropping one tag must keep the shared closure live while the other binds.
	if report, err := n.Collector().Collect(ctx, reclaim.Policy{}); err != nil || len(report.Applied) != 0 {
		t.Fatalf("shared closure collected %+v %v", report, err)
	}
	if _, err := n.Untag(ctx, "two"); err != nil {
		t.Fatal(err)
	}
	report, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Applied) != first.WrittenObjects+first.Images+1 {
		t.Fatalf("final collection %d objects: %+v", len(report.Applied), report)
	}
	if stored, err := n.Content.List(ctx); err != nil || len(stored) != 0 {
		t.Fatalf("blobs remain %d: %v", len(stored), err)
	}
}
