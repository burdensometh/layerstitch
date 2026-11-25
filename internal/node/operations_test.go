package node_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"layerstitch/catalog"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/reclaim"
	"layerstitch/views"
)

func TestRecoverPublishedCandidateAndIndependentDelta(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	fault := errors.New("after root sync")
	var staged catalog.PreparedUnpack
	n.Roots.BeforeReady = func(_ context.Context, p catalog.PreparedUnpack) error {
		staged = p
		return fault
	}
	if _, err := n.Unpack(ctx, "app"); !errors.Is(err, fault) {
		t.Fatal(err)
	}
	reopened, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := reopened.Recover(ctx, true)
	if err != nil || len(preview.Candidates) != 1 || preview.Candidates[0].Disposition != "adoptable" || preview.Adopted != 0 {
		t.Fatalf("preview %+v %v", preview, err)
	}
	report, err := reopened.Recover(ctx, false)
	if err != nil || report.Adopted != 1 {
		t.Fatalf("recover %+v %v", report, err)
	}
	cold, err := reopened.Unpack(ctx, "app")
	if err != nil || cold.Built != 1 || cold.Reused != 1 || cold.Layers[0].Token != staged.Token {
		t.Fatalf("unpack after recover %+v %v", cold, err)
	}
	delta, err := reopened.Compare(ctx, views.Target{Chain: staged.Chain}, views.Target{Tag: "app"})
	if err != nil || delta.Added == 0 || delta.Removed == 0 || delta.Modified == 0 {
		t.Fatalf("inventory delta %+v %v", delta, err)
	}
	found := false
	for _, entry := range delta.Entries {
		if entry.Path == "app/opaque/old" && entry.Change == "removed" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing opaque deletion in computed delta")
	}
}

func TestLeaseFailureIsAtomicAndSweepContinues(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("controlled stop")
	n.BeforeLease = func(context.Context, catalog.Snapshot) error { return stop }
	if _, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	status, err := n.Status(ctx)
	if err != nil || len(status.Views) != 0 {
		t.Fatalf("failed view persisted %+v %v", status, err)
	}
	if _, err := n.Untag(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	n.AfterDelete = func(_ context.Context, d reclaim.Deletion) error {
		if d.Kind == "snapshot" {
			return stop
		}
		return nil
	}
	part, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if !errors.Is(err, stop) || len(part.Applied) == 0 || len(part.Applied) >= len(part.Planned) {
		t.Fatalf("partial %+v %v", part, err)
	}
	fresh, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Collector().Collect(ctx, reclaim.Policy{}); err != nil {
		t.Fatal(err)
	}
	again, err := fresh.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil || len(again.Applied) != 0 {
		t.Fatalf("idempotent collection %+v %v", again, err)
	}
	status, err = fresh.Status(ctx)
	if err != nil || status.Snapshots != 0 || status.StoredBlobs != 0 {
		t.Fatalf("not reclaimed %+v %v", status, err)
	}
}

func TestLayoutAndStoreAuditObserveDifferentFacts(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	closure, err := oci.VerifyLayout(ctx, path)
	if err != nil || closure.Manifests != 4 || closure.Indexes != 2 || len(closure.Unknown) != 1 {
		t.Fatalf("layout %+v %v", closure, err)
	}
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	root, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	audit, err := n.Collector().Audit(ctx, true)
	if err != nil || !audit.Healthy || audit.Roots.Live != 2 || audit.Roots.Shared != 2 || audit.Blobs.Live != 4 {
		t.Fatalf("audit %+v %v", audit, err)
	}
	if err := os.WriteFile(filepath.Join(lease.RootPath, "app", "value"), []byte("BAD\n"), 0755); err != nil {
		t.Fatal(err)
	}
	deep, err := n.Collector().Audit(ctx, true)
	if err != nil || deep.Healthy || len(deep.Issues) != 1 || deep.Issues[0].ID != root.Layers[1].Token {
		t.Fatalf("audit altered root %+v %v", deep, err)
	}
	if _, err := n.VerifyImage(ctx, "app"); err != nil {
		t.Fatalf("OCI objects should still verify: %v", err)
	}
}

func TestEmptyImageUnpacksAndReuses(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "empty", "scratch", "linux/amd64")
	for i := 0; i < 2; i++ {
		value, err := n.Unpack(ctx, "scratch")
		if err != nil || value.Chain != oci.EmptyChain || len(value.Layers) != 1 || value.Layers[0].Entries != 1 || value.Reused != i {
			t.Fatalf("empty unpack %+v %v", value, err)
		}
	}
}

func TestRetiredTokenCannotDeleteRebuiltChain(t *testing.T) {
	ctx := context.Background()
	n, _, input := nodeWithFixture(t)
	importImage(t, n, input, "amd64", "app", "linux/amd64")
	old, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.Untag(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("after retirement commit")
	n.AfterRetire = func(_ context.Context, root catalog.Snapshot) error {
		if root.Chain != old.Chain {
			t.Fatalf("retirement order %+v, expected children first", root)
		}
		return stop
	}
	if _, err := n.Collector().Collect(ctx, reclaim.Policy{}); !errors.Is(err, stop) {
		t.Fatalf("retirement boundary: %v", err)
	}
	oldPath := filepath.Join(n.Catalog.Directory, "roots", old.Layers[1].Token)
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatal(err)
	}
	fresh, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	importImage(t, fresh, input, "amd64", "app", "linux/amd64")
	rebuilt, err := fresh.Unpack(ctx, "app")
	if err != nil || rebuilt.Chain != old.Chain || rebuilt.Layers[1].Token == old.Layers[1].Token {
		t.Fatalf("rebuild %+v %v", rebuilt, err)
	}
	if _, err := fresh.Collector().Collect(ctx, reclaim.Policy{}); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, oldPath)
	if _, err := fresh.Inspect(ctx, views.Target{Tag: "app"}, true); err != nil {
		t.Fatalf("new root was lost: %v", err)
	}
}
