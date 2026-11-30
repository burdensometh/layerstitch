package node_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/views"
)

// The standard fixture materializes 31 logical bytes in each base root and
// 24 in each top root; the top root links app/hard to app/value and the
// group is charged once.
const (
	baseRootBytes = 31
	topRootBytes  = 24
	imageBytes    = baseRootBytes + topRootBytes
)

func rootDir(n *node.Node, token string) string {
	return filepath.Join(n.Catalog.Directory, "roots", token)
}

func assertEvicted(t *testing.T, report *node.BudgetReport, limit, before, after int64) {
	t.Helper()
	if report == nil || report.Limit != limit || report.Before != before || report.After != after {
		t.Fatalf("budget report %+v, want limit %d before %d after %d", report, limit, before, after)
	}
	if after > limit && report.Shortfall != after-limit {
		t.Fatalf("shortfall %+v, want %d", report, after-limit)
	}
}

func TestBudgetEvictsIdleImageRootsButKeepsContent(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	n.RootBudget = 79
	amd := importImage(t, n, path, "amd64", "amd", "linux/amd64")
	importImage(t, n, path, "arm64", "arm", "linux/arm64/v8")
	cold, err := n.Unpack(ctx, "amd")
	if err != nil {
		t.Fatal(err)
	}
	assertEvicted(t, cold.Budget, 79, imageBytes, imageBytes)
	if len(cold.Budget.Evicted) != 0 {
		t.Fatalf("unexpected eviction %+v", cold.Budget.Evicted)
	}
	oldTokens := []string{cold.Layers[0].Token, cold.Layers[1].Token}
	oldChains := []oci.Digest{cold.Layers[0].Chain, cold.Layers[1].Chain}
	oldInventory := cold.Layers[1].Inventory

	grown, err := n.Unpack(ctx, "arm")
	if err != nil {
		t.Fatal(err)
	}
	assertEvicted(t, grown.Budget, 79, 2*imageBytes, imageBytes)
	if len(grown.Budget.Evicted) != 2 ||
		grown.Budget.Evicted[0] != (node.EvictedRoot{Chain: oldChains[1], Token: oldTokens[1], Bytes: topRootBytes}) ||
		grown.Budget.Evicted[1] != (node.EvictedRoot{Chain: oldChains[0], Token: oldTokens[0], Bytes: baseRootBytes}) {
		t.Fatalf("eviction order %+v", grown.Budget.Evicted)
	}
	for _, token := range oldTokens {
		assertMissing(t, rootDir(n, token))
	}
	for _, layer := range grown.Layers {
		if _, err := os.Stat(rootDir(n, layer.Token)); err != nil {
			t.Fatalf("retained root %s: %v", layer.Token, err)
		}
	}
	status, err := n.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, summary := range status.Tags {
		if summary.Binding.Tag == "amd" && summary.Ready || summary.Binding.Tag == "arm" && !summary.Ready {
			t.Fatalf("unexpected readiness %+v", summary)
		}
	}

	// The evicted tag keeps its OCI closure: verification and an offline
	// export still work without any materialized root.
	if _, err := n.VerifyImage(ctx, "amd"); err != nil {
		t.Fatalf("verify evicted tag: %v", err)
	}
	exported := filepath.Join(t.TempDir(), "layout")
	if _, err := n.Export(ctx, exported, []string{"amd"}); err != nil {
		t.Fatalf("export evicted tag: %v", err)
	}
	verifyOCI(t, exported, data.AMD.Digest)

	// Re-unpacking restores the original ChainID and an equivalent inventory
	// under fresh directory tokens, evicting the now-idle arm roots.
	rebuilt, err := n.Unpack(ctx, "amd")
	if err != nil || rebuilt.Built != 2 || rebuilt.Chain != amd.Chain {
		t.Fatalf("rebuild %+v %v", rebuilt, err)
	}
	if rebuilt.Layers[1].Inventory != oldInventory {
		t.Fatalf("inventory %s, want equivalent %s", rebuilt.Layers[1].Inventory, oldInventory)
	}
	for i, token := range oldTokens {
		if rebuilt.Layers[i].Token == token {
			t.Fatalf("old directory generation %s reclaimed", token)
		}
		assertMissing(t, rootDir(n, token))
	}
	assertEvicted(t, rebuilt.Budget, 79, 2*imageBytes, imageBytes)
	if len(rebuilt.Budget.Evicted) != 2 ||
		rebuilt.Budget.Evicted[0].Chain != grown.Layers[1].Chain || rebuilt.Budget.Evicted[1].Chain != grown.Layers[0].Chain {
		t.Fatalf("eviction of idle roots %+v", rebuilt.Budget.Evicted)
	}
	for _, layer := range grown.Layers {
		assertMissing(t, rootDir(n, layer.Token))
	}
	recovery, err := n.Recover(ctx, false)
	if err != nil || len(recovery.Candidates) != 0 {
		t.Fatalf("old generation adoptable %+v %v", recovery, err)
	}
	audit, err := n.Collector().Audit(ctx, true)
	if err != nil || !audit.Healthy {
		t.Fatalf("audit after eviction %+v %v", audit, err)
	}
}

func TestBudgetRetainsActiveView(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	now := fixture.Time
	n.Now = func() time.Time { return now }
	n.RootBudget = imageBytes
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	importImage(t, n, path, "arm64", "other", "linux/arm64/v8")
	cold, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	held, err := n.Unpack(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	assertEvicted(t, held.Budget, imageBytes, 2*imageBytes, 2*imageBytes)
	if len(held.Budget.Evicted) != 0 || held.Budget.Shortfall != imageBytes {
		t.Fatalf("view did not retain roots %+v", held.Budget)
	}
	if _, err := n.Inspect(ctx, views.Target{Tag: "app"}, true); err != nil {
		t.Fatalf("leased root lost: %v", err)
	}
	if _, err := n.ViewService().Close(ctx, view.Lease.Token); err != nil {
		t.Fatal(err)
	}
	released, err := n.Unpack(ctx, "other")
	if err != nil || released.Reused != 2 {
		t.Fatalf("warm unpack %+v %v", released, err)
	}
	assertEvicted(t, released.Budget, imageBytes, 2*imageBytes, imageBytes)
	if len(released.Budget.Evicted) != 2 || released.Budget.Evicted[0].Chain != cold.Layers[1].Chain {
		t.Fatalf("closed view still retaining %+v", released.Budget.Evicted)
	}
	assertMissing(t, view.RootPath)
}

func TestBudgetRetainsPinnedAncestry(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	n.RootBudget = 60
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	importImage(t, n, path, "arm64", "other", "linux/arm64/v8")
	cold, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Pin(ctx, "keep", views.Target{Tag: "app"}); err != nil {
		t.Fatal(err)
	}
	held, err := n.Unpack(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	assertEvicted(t, held.Budget, 60, 2*imageBytes, 2*imageBytes)
	if len(held.Budget.Evicted) != 0 || held.Budget.Shortfall != 2*imageBytes-60 {
		t.Fatalf("pin did not retain ancestry %+v", held.Budget)
	}
	for _, layer := range cold.Layers {
		if _, err := os.Stat(rootDir(n, layer.Token)); err != nil {
			t.Fatalf("pinned root %s: %v", layer.Token, err)
		}
	}
	if _, err := n.Unpin(ctx, "keep"); err != nil {
		t.Fatal(err)
	}
	released, err := n.Unpack(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	assertEvicted(t, released.Budget, 60, 2*imageBytes, imageBytes)
	if len(released.Budget.Evicted) != 2 ||
		released.Budget.Evicted[0].Chain != cold.Layers[1].Chain || released.Budget.Evicted[1].Chain != cold.Layers[0].Chain {
		t.Fatalf("unpinned chain not evicted leaf first %+v", released.Budget.Evicted)
	}
}

func TestBudgetEmptyImageStaysWithinBudget(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	n.RootBudget = 1
	importImage(t, n, path, "empty", "scratch", "linux/amd64")
	value, err := n.Unpack(ctx, "scratch")
	if err != nil || value.Chain != oci.EmptyChain {
		t.Fatalf("empty unpack %+v %v", value, err)
	}
	assertEvicted(t, value.Budget, 1, 0, 0)
	if len(value.Budget.Evicted) != 0 {
		t.Fatalf("zero-charge root evicted %+v", value.Budget.Evicted)
	}
}

func TestBudgetLimitValidation(t *testing.T) {
	for _, limit := range []int64{-1, 1<<40 + 1} {
		if _, err := node.Open(filepath.Join(t.TempDir(), "store"), node.Limits{MaxRoots: limit}); err == nil {
			t.Fatalf("budget %d accepted", limit)
		}
	}
}
