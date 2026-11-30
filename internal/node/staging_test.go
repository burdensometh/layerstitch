package node_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"layerstitch/catalog"
	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/reclaim"
	"layerstitch/views"
)

// ownedArchive builds a tar stream whose headers carry the test process
// identity, so replay does not require CAP_CHOWN in a restricted sandbox.
func ownedArchive(entries map[string]string) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	uid := os.Getuid()
	gid := os.Getgid()
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sortStrings(names)
	for _, name := range names {
		header := &tar.Header{
			Typeflag: tar.TypeReg, Name: name, Mode: 0644, Uid: uid, Gid: gid,
			ModTime: fixture.Time, Format: tar.FormatPAX, Size: int64(len(entries[name])),
		}
		if err := tw.WriteHeader(header); err != nil {
			panic(err)
		}
		if _, err := tw.Write([]byte(entries[name])); err != nil {
			panic(err)
		}
	}
	if err := tw.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func sortStrings(values []string) {
	for i := 0; i < len(values); i++ {
		for j := i + 1; j < len(values); j++ {
			if values[j] < values[i] {
				values[i], values[j] = values[j], values[i]
			}
		}
	}
}

// singleLayerLayout writes a one-layer OCI layout and returns its directory
// and the resulting image chain.
func singleLayerLayout(t *testing.T, dir, ref string, entries map[string]string) (string, oci.Digest) {
	t.Helper()
	layerBytes := ownedArchive(entries)
	d := fixture.New()
	layer := d.Put(oci.TarType, layerBytes)
	diff := oci.Sum(layerBytes)
	platform := oci.Platform{OS: "linux", Architecture: "amd64"}
	manifest := d.Manifest(platform, []oci.Descriptor{layer}, []oci.Digest{diff})
	d.Top = d.Index(withTag(manifest, ref))
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := d.Write(dir); err != nil {
		t.Fatal(err)
	}
	return dir, diff
}

func withTag(desc oci.Descriptor, name string) oci.Descriptor {
	desc.Annotations = map[string]string{oci.RefName: name}
	return desc
}

func openNode(t *testing.T) *node.Node {
	t.Helper()
	n, err := node.Open(filepath.Join(t.TempDir(), "store"), node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestStagedPromotionKeepsOldRootThenSwitchesAtomically(t *testing.T) {
	ctx := context.Background()
	n := openNode(t)
	base := filepath.Join(t.TempDir(), "layouts")
	oldPath, oldDiff := singleLayerLayout(t, filepath.Join(base, "old"), "img", map[string]string{"app/arch": "amd64\n"})
	newPath, newDiff := singleLayerLayout(t, filepath.Join(base, "new"), "img", map[string]string{"app/arch": "arm64\n"})
	if oldDiff == newDiff {
		t.Fatal("test layers must differ")
	}

	importImage(t, n, oldPath, "img", "app", "linux/amd64")
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	oldView, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Staging the new image and building its root must not move the live tag.
	staged, err := n.StageLayout(ctx, newPath, "img", "app", platform(t, "linux/amd64"))
	if err != nil {
		t.Fatal(err)
	}
	if staged.Staged.BaseGeneration == 0 || staged.Chain != newDiff || staged.Ready {
		t.Fatalf("stage receipt %+v", staged)
	}
	midView, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Hour)
	if err != nil || midView.RootPath != oldView.RootPath {
		t.Fatalf("tag moved before promotion: %+v %v", midView, err)
	}
	status, err := n.PromotionStatus(ctx, "app")
	if err != nil || status.Ready || len(status.MissingPrefix) != 1 {
		t.Fatalf("status before unpack %+v %v", status, err)
	}

	unpacked, err := n.UnpackStaged(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if !unpacked.Staged || unpacked.Chain != newDiff || unpacked.Built != 1 {
		t.Fatalf("staged unpack %+v", unpacked)
	}
	status, err = n.PromotionStatus(ctx, "app")
	if err != nil || !status.Ready || len(status.MissingPrefix) != 0 {
		t.Fatalf("status after unpack %+v %v", status, err)
	}

	// The new chain is openable by ChainID before the tag switches.
	chainView, err := n.ViewService().Open(ctx, views.Target{Chain: newDiff}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	read(t, filepath.Join(chainView.RootPath, "app", "arch"), "arm64\n")

	// Promotion is the single switch point.
	receipt, err := n.Promote(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Binding.Manifest != staged.Staged.Manifest || receipt.Chain != newDiff ||
		receipt.FromGeneration != staged.Staged.BaseGeneration || receipt.Binding.Generation <= staged.Staged.BaseGeneration {
		t.Fatalf("promote receipt %+v", receipt)
	}

	// A view opened on the tag after the switch reads the new root.
	newView, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if newView.RootPath == oldView.RootPath {
		t.Fatal("new view still points at the old root directory")
	}
	read(t, filepath.Join(newView.RootPath, "app", "arch"), "arm64\n")
	// The lease taken before the switch still reads the original root.
	held, err := n.ViewService().Get(ctx, oldView.Lease.Token)
	if err != nil || held.RootPath != oldView.RootPath {
		t.Fatalf("old view rebound: %+v %v", held, err)
	}
	read(t, filepath.Join(oldView.RootPath, "app", "arch"), "amd64\n")
	if _, err := n.ViewService().Get(ctx, midView.Lease.Token); err != nil {
		t.Fatal(err)
	}
}

func TestTwoOperatorsOnSameBaseGenerationOnlyOnePromotes(t *testing.T) {
	ctx := context.Background()
	base := filepath.Join(t.TempDir(), "layouts")
	firstPath, _ := singleLayerLayout(t, filepath.Join(base, "old"), "img", map[string]string{"app/arch": "v1\n"})
	secondPath, _ := singleLayerLayout(t, filepath.Join(base, "new-a"), "img", map[string]string{"app/arch": "v2\n"})
	thirdPath, _ := singleLayerLayout(t, filepath.Join(base, "new-b"), "img", map[string]string{"app/arch": "v3\n"})

	// Two independent processes open the same store directory.
	operatorA := openNode(t)
	importImage(t, operatorA, firstPath, "img", "app", "linux/amd64")
	if _, err := operatorA.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	operatorB, err := node.Open(operatorA.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}

	// Operator B stages its candidate first, rooted at the current tag generation.
	stagedB, err := operatorB.StageLayout(ctx, thirdPath, "img", "app", platform(t, "linux/amd64"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := operatorB.UnpackStaged(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	baseGeneration := stagedB.Staged.BaseGeneration

	// Operator A then stages its own candidate from the same observed generation
	// and builds its root. The live tag never moves, so both candidates share G1.
	stagedA, err := operatorA.StageLayout(ctx, secondPath, "img", "app", platform(t, "linux/amd64"))
	if err != nil {
		t.Fatal(err)
	}
	if stagedA.Staged.BaseGeneration != baseGeneration {
		t.Fatalf("A observed a different base generation: %d vs %d", stagedA.Staged.BaseGeneration, baseGeneration)
	}
	if _, err := operatorA.UnpackStaged(ctx, "app"); err != nil {
		t.Fatal(err)
	}

	// A wins the switch.
	win, err := operatorA.Promote(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if win.FromGeneration != baseGeneration {
		t.Fatalf("winning receipt base %d, want %d", win.FromGeneration, baseGeneration)
	}

	// B's process kept its own staged record. On reload it writes that record
	// back; the image closure and root are still present in the store.
	operatorB, err = node.Open(operatorA.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	err = operatorB.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		tx.State.Promotions["app"] = stagedB.Staged
		return tx.Commit()
	})
	if err != nil {
		t.Fatal(err)
	}
	// B's switch is rejected: the tag moved since B observed it.
	if _, err := operatorB.Promote(ctx, "app"); !errors.Is(err, catalog.ErrGenerationConflict) {
		t.Fatalf("expected generation conflict, got %v", err)
	}
	// The rejected candidate stays recorded until B explicitly aborts it.
	if _, err := operatorB.Abort(ctx, "app"); err != nil {
		t.Fatal(err)
	}

	// Exactly one publication landed: the live tag is A's generation and B's
	// failed attempt left no extra tag binding.
	reopened, err := node.Open(operatorA.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	status, err := reopened.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Tags) != 1 || status.Tags[0].Binding.Generation <= baseGeneration ||
		status.Tags[0].Binding.Manifest != stagedA.Staged.Manifest || status.Tags[0].Staged != nil {
		t.Fatalf("unexpected post-conflict status %+v", status.Tags)
	}
	view, err := reopened.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	read(t, filepath.Join(view.RootPath, "app", "arch"), "v2\n")
}

func TestAbortAndReclaimTreatsStagedCandidateAsLiveUntilDiscarded(t *testing.T) {
	ctx := context.Background()
	n := openNode(t)
	base := filepath.Join(t.TempDir(), "layouts")
	oldPath, _ := singleLayerLayout(t, filepath.Join(base, "old"), "img", map[string]string{"app/arch": "v1\n"})
	newPath, _ := singleLayerLayout(t, filepath.Join(base, "new"), "img", map[string]string{"app/arch": "v2\n"})
	importImage(t, n, oldPath, "img", "app", "linux/amd64")
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.StageLayout(ctx, newPath, "img", "app", platform(t, "linux/amd64")); err != nil {
		t.Fatal(err)
	}
	if _, err := n.UnpackStaged(ctx, "app"); err != nil {
		t.Fatal(err)
	}

	// While staged, neither the candidate closure nor its built root is collectable.
	preview, err := n.Collector().Collect(ctx, reclaim.Policy{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range preview.Planned {
		if item.Kind == "blob" || item.Kind == "snapshot" {
			t.Fatalf("staged content planned for deletion: %+v", item)
		}
	}
	audit, err := n.Collector().Audit(ctx, false)
	if err != nil || !audit.Healthy || audit.Promotions != 1 {
		t.Fatalf("audit %+v %v", audit, err)
	}

	// Abort releases the candidate; pruning then removes its exclusive objects.
	aborted, err := n.Abort(ctx, "app")
	if err != nil || !aborted {
		t.Fatalf("abort %v %v", aborted, err)
	}
	again, err := n.Abort(ctx, "app")
	if err != nil || again {
		t.Fatalf("idempotent abort %v %v", again, err)
	}
	report, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, item := range report.Applied {
		kinds[item.Kind]++
	}
	if kinds["snapshot"] != 1 || kinds["blob"] == 0 {
		t.Fatalf("reclaim after abort %+v", report.Applied)
	}
	if _, err := n.Promote(ctx, "app"); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("promote after abort: %v", err)
	}

	// The live tag and its root are untouched by the whole sequence.
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	read(t, filepath.Join(view.RootPath, "app", "arch"), "v1\n")
}

func TestPromoteWithoutReadyRootFailsAndTagStays(t *testing.T) {
	ctx := context.Background()
	n := openNode(t)
	base := filepath.Join(t.TempDir(), "layouts")
	oldPath, _ := singleLayerLayout(t, filepath.Join(base, "old"), "img", map[string]string{"app/arch": "v1\n"})
	newPath, _ := singleLayerLayout(t, filepath.Join(base, "new"), "img", map[string]string{"app/arch": "v2\n"})
	importImage(t, n, oldPath, "img", "app", "linux/amd64")
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.StageLayout(ctx, newPath, "img", "app", platform(t, "linux/amd64")); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Promote(ctx, "app"); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("promote before unpack: %v", err)
	}
	held, err := n.ViewService().Get(ctx, view.Lease.Token)
	if err != nil || held.RootPath != view.RootPath {
		t.Fatalf("failed promote disturbed the live view: %+v %v", held, err)
	}
}
