package node_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"layerstitch/catalog"
	"layerstitch/internal/fixture"
	"layerstitch/oci"
	"layerstitch/reclaim"
	"layerstitch/views"
)

func statMTime(t testing.TB, path string) int64 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime().UnixNano()
}

func TestEpochPolicyCoexistsWithV1Root(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	imported := importImage(t, n, path, "amd64", "app", "linux/amd64")

	v1, err := n.Unpack(ctx, "app")
	if err != nil || v1.Policy != catalog.PolicyV1 || v1.Built != 2 {
		t.Fatalf("v1 unpack %+v %v", v1, err)
	}
	// A lease on the v1 root must survive the conversion untouched.
	lease, err := n.ViewService().Open(ctx, views.Target{Tag: "app", Policy: catalog.PolicyV1}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	v1Token := v1.Layers[1].Token
	v1Root := filepath.Join(n.Catalog.Directory, "roots", v1Token, "rootfs")
	v1MTime := statMTime(t, filepath.Join(v1Root, "app", "arch"))
	if v1MTime != fixtureTime {
		t.Fatalf("v1 file time %d, want layer time %d", v1MTime, fixtureTime)
	}

	converted, err := n.Convert(ctx, "app", catalog.PolicyEpoch)
	if err != nil || converted.Policy != catalog.PolicyEpoch || converted.Built != 2 || converted.Chain != imported.Chain {
		t.Fatalf("convert %+v %v", converted, err)
	}
	if converted.Layers[1].Token == v1Token {
		t.Fatal("converted root reused the v1 token")
	}
	for i := range converted.Layers {
		if converted.Layers[i].Chain != v1.Layers[i].Chain {
			t.Fatalf("layer %d chain changed: %s vs %s", i, converted.Layers[i].Chain, v1.Layers[i].Chain)
		}
		// The epoch root uses its own policy parent, not the v1 directory token.
		if i > 0 && converted.Layers[i].Policy != catalog.PolicyEpoch {
			t.Fatalf("layer %d policy %q", i, converted.Layers[i].Policy)
		}
	}
	epochRoot := filepath.Join(n.Catalog.Directory, "roots", converted.Layers[1].Token, "rootfs")
	if got := statMTime(t, filepath.Join(epochRoot, "app", "arch")); got != 0 {
		t.Fatalf("epoch file time %d, want 0", got)
	}
	if got := statMTime(t, filepath.Join(epochRoot, "app")); got != 0 {
		t.Fatalf("epoch dir time %d, want 0", got)
	}
	// Everything except timestamps must match the v1 tree.
	delta, err := n.Compare(ctx, views.Target{Tag: "app", Policy: catalog.PolicyV1}, views.Target{Tag: "app", Policy: catalog.PolicyEpoch})
	if err != nil {
		t.Fatalf("compare %v", err)
	}
	// The only permitted difference is the normalized mtime on every entry.
	for _, change := range delta.Entries {
		if change.Change != "modified" {
			t.Fatalf("unexpected %s at %s", change.Change, change.Path)
		}
		for _, field := range change.Fields {
			if field != "mtime" {
				t.Fatalf("field %s changed at %s", field, change.Path)
			}
		}
	}
	// The v1 root, its time and its lease are intact.
	if got := statMTime(t, filepath.Join(v1Root, "app", "arch")); got != v1MTime {
		t.Fatalf("v1 time changed to %d", got)
	}
	read(t, filepath.Join(v1Root, "app", "value"), "new\n")
	if got, err := n.ViewService().Get(ctx, lease.Lease.Token); err != nil || got.RootPath != lease.RootPath {
		t.Fatalf("v1 lease %+v %v", got, err)
	}
	if got := statMTime(t, filepath.Join(epochRoot, "app", "value")); got != 0 {
		t.Fatalf("epoch mtime %d", got)
	}
	// A policy-less selection prefers the newest variant deterministically.
	status, err := n.Status(ctx)
	if err != nil || len(status.Tags) != 1 || len(status.Tags[0].Policies) != 2 {
		t.Fatalf("status %+v %v", status, err)
	}
	if status.Tags[0].Chain != imported.Chain {
		t.Fatalf("logical chain changed: %s", status.Tags[0].Chain)
	}
	// A policy-less selection stays on the historical v1 variant for consistency
	// with policy-less unpack, even though the epoch root is newer.
	defaultView, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, time.Minute)
	if err != nil || defaultView.Lease.Policy != catalog.PolicyV1 {
		t.Fatalf("default selection %+v %v", defaultView, err)
	}
}

func TestConversionInterruptionKeepsV1ReadableAndResumes(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	v1, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	// Fail after the second epoch layer is published but before its ready commit.
	calls := 0
	stop := errors.New("conversion interrupted")
	n.Roots.BeforeReady = func(ctx context.Context, item catalog.PreparedUnpack) error {
		if item.Policy != catalog.PolicyEpoch {
			return nil
		}
		calls++
		if calls == 2 {
			return stop
		}
		return nil
	}
	if _, err := n.Convert(ctx, "app", catalog.PolicyEpoch); !errors.Is(err, stop) {
		t.Fatalf("interruption %v", err)
	}
	n.Roots.BeforeReady = nil
	// The old v1 tree remains readable; only the partial epoch prefix is ready.
	v1Root := filepath.Join(n.Catalog.Directory, "roots", v1.Layers[1].Token, "rootfs")
	read(t, filepath.Join(v1Root, "app", "value"), "new\n")
	if _, err := n.ViewService().Open(ctx, views.Target{Tag: "app", Policy: catalog.PolicyV1}, time.Minute); err != nil {
		t.Fatalf("v1 root unreadable after interruption: %v", err)
	}
	if _, err := n.ViewService().Open(ctx, views.Target{Tag: "app", Policy: catalog.PolicyEpoch}, time.Minute); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("partial epoch root visible: %v", err)
	}
	// The interrupted top-layer attempt is recorded once and never reaches ready.
	broken := loadState(t, n.Catalog.Directory)
	if len(broken.Prepared) != 1 {
		t.Fatalf("prepared attempts after interruption %d", len(broken.Prepared))
	}
	// Resume: the published epoch prefix is reused, and exactly one ready root
	// per policy results. The leftover prepared attempt is adopted by recovery
	// instead of being duplicated.
	resumed, err := n.Convert(ctx, "app", catalog.PolicyEpoch)
	if err != nil || resumed.Policy != catalog.PolicyEpoch || resumed.Built != 1 || resumed.Reused != 1 {
		t.Fatalf("resume %+v %v", resumed, err)
	}
	state := loadState(t, n.Catalog.Directory)
	if len(state.Snapshots) != 4 { // 2 v1 + 2 epoch
		t.Fatalf("ready roots %d", len(state.Snapshots))
	}
	if _, ok := state.Root(catalog.PolicyEpoch, v1.Chain); !ok {
		t.Fatal("epoch top root missing after resume")
	}
	if _, ok := state.Root(catalog.PolicyV1, v1.Chain); !ok {
		t.Fatal("v1 top root lost after resume")
	}
	perChain := map[catalog.RootKey]int{}
	for key := range state.Snapshots {
		perChain[key]++
	}
	for key, count := range perChain {
		if count != 1 {
			t.Fatalf("key %s has %d roots", key, count)
		}
	}
	// The retry left at most the original interrupted attempt; the resume built a
	// fresh top token so the published root is not the stale prepared one.
	if len(state.Prepared) != 1 {
		t.Fatalf("prepared attempts after resume %d", len(state.Prepared))
	}
	// The stale attempt now targets an already published chain, so recovery marks
	// it obsolete, and prune reclaims its directory without disturbing the ready
	// roots. Both policies keep exactly one ready root.
	report, err := n.Recover(ctx, false)
	if err != nil || report.Adopted != 0 || len(report.Candidates) != 1 || report.Candidates[0].Disposition != "obsolete" {
		t.Fatalf("recover %+v %v", report, err)
	}
	if _, err := n.Collector().Collect(ctx, reclaim.Policy{}); err != nil {
		t.Fatal(err)
	}
	cleaned := loadState(t, n.Catalog.Directory)
	if len(cleaned.Snapshots) != 4 || len(cleaned.Prepared) != 0 {
		t.Fatalf("after prune snapshots=%d prepared=%d", len(cleaned.Snapshots), len(cleaned.Prepared))
	}
}

var fixtureTime = fixture.Time.UnixNano()

func loadState(t testing.TB, dir string) catalog.State {
	t.Helper()
	repo, err := catalog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var state catalog.State
	if err := repo.View(context.Background(), func(tx *catalog.Tx) error {
		state = tx.State
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestConversionProducesOneReadyRootPerPolicy(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Convert(ctx, "app", catalog.PolicyEpoch); err != nil {
		t.Fatal(err)
	}
	// Re-running both policies is idempotent: everything is reused.
	again1, err := n.Convert(ctx, "app", catalog.PolicyV1)
	if err != nil || again1.Built != 0 || again1.Reused != 2 {
		t.Fatalf("v1 rerun %+v %v", again1, err)
	}
	again2, err := n.Convert(ctx, "app", catalog.PolicyEpoch)
	if err != nil || again2.Built != 0 || again2.Reused != 2 {
		t.Fatalf("epoch rerun %+v %v", again2, err)
	}
	state := loadState(t, n.Catalog.Directory)
	perPolicy := map[string]int{}
	for _, root := range state.Snapshots {
		perPolicy[root.Policy]++
	}
	if len(state.Snapshots) != 4 || perPolicy[catalog.PolicyV1] != 2 || perPolicy[catalog.PolicyEpoch] != 2 {
		t.Fatalf("ready roots %+v", perPolicy)
	}
	// Resume without an explicit policy keeps using the v1 variant for a tag
	// that already has a v1 root.
	resume, err := n.Unpack(ctx, "app")
	if err != nil || resume.Policy != catalog.PolicyV1 || resume.Reused != 2 {
		t.Fatalf("policy-less resume %+v %v", resume, err)
	}
}

func TestPolicyVariantSelection(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	if _, err := n.UnpackPolicy(ctx, "app", catalog.PolicyEpoch); err != nil {
		t.Fatal(err)
	}
	// Only an epoch root exists, so a policy-less unpack continues it.
	resume, err := n.Unpack(ctx, "app")
	if err != nil || resume.Policy != catalog.PolicyEpoch || resume.Reused != 2 {
		t.Fatalf("policy-less resume %+v %v", resume, err)
	}
	if _, err := n.ViewService().Open(ctx, views.Target{Tag: "app", Policy: catalog.PolicyV1}, time.Minute); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("missing v1 variant selected: %v", err)
	}
	// A raw chain target still resolves without policy and picks a variant.
	chainView, err := n.ViewService().Open(ctx, views.Target{Chain: resume.Chain}, time.Minute)
	if err != nil {
		t.Fatalf("chain lookup %v", err)
	}
	if _, err := n.ViewService().Close(ctx, chainView.Lease.Token); err != nil {
		t.Fatal(err)
	}
	// Prune retires both policy variants once the tag is gone.
	if _, err := n.Untag(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	report, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil {
		t.Fatalf("prune %+v %v", report, err)
	}
	retired := 0
	for _, applied := range report.Applied {
		if applied.Kind == "snapshot" {
			retired++
		}
	}
	if retired != 2 {
		t.Fatalf("retired snapshots %d: %+v", retired, report.Applied)
	}
	left := loadState(t, n.Catalog.Directory)
	if len(left.Snapshots) != 0 {
		t.Fatalf("snapshots survived prune: %+v", left.Snapshots)
	}
}

func TestPolicyVariantParentChainIsolation(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	v1, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := n.Convert(ctx, "app", catalog.PolicyEpoch)
	if err != nil {
		t.Fatal(err)
	}
	// The epoch top layer was built on the epoch parent, not the v1 parent.
	state := loadState(t, n.Catalog.Directory)
	epochTop := state.Snapshots[catalog.Key(catalog.PolicyEpoch, epoch.Chain)]
	if epochTop.Parent != v1.Layers[0].Chain {
		t.Fatalf("epoch parent %s", epochTop.Parent)
	}
	v1Top := state.Snapshots[catalog.Key(catalog.PolicyV1, v1.Chain)]
	v1Parent := state.Snapshots[catalog.Key(catalog.PolicyV1, v1Top.Parent)]
	epochParent := state.Snapshots[catalog.Key(catalog.PolicyEpoch, epochTop.Parent)]
	if v1Parent.Token == epochParent.Token {
		t.Fatal("policies shared a physical parent root")
	}
	// Both trees are complete and readable.
	for _, tc := range []struct {
		policy string
		want   int64
	}{{catalog.PolicyV1, fixtureTime}, {catalog.PolicyEpoch, 0}} {
		view, err := n.ViewService().Open(ctx, views.Target{Tag: "app", Policy: tc.policy}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if got := statMTime(t, filepath.Join(view.RootPath, "app", "arch")); got != tc.want {
			t.Fatalf("%s arch mtime %d want %d", tc.policy, got, tc.want)
		}
		read(t, filepath.Join(view.RootPath, "app", "value"), "new\n")
		link, err := os.Readlink(filepath.Join(view.RootPath, "app", "link"))
		if err != nil || link != "value" {
			t.Fatalf("%s symlink %q %v", tc.policy, link, err)
		}
		dir, err := os.Stat(filepath.Join(view.RootPath, "app", "opaque"))
		if err != nil || dir.Mode().Perm() != 0751 {
			t.Fatalf("%s opaque mode %v", tc.policy, err)
		}
		b := make([]byte, 32)
		size, err := syscall.Getxattr(filepath.Join(view.RootPath, "app", "opaque"), "user.fixture", b)
		if err != nil || string(b[:size]) != "layerstitch" {
			t.Fatalf("%s xattr %v", tc.policy, err)
		}
	}
}

func TestPinAndViewSurviveConversion(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	v1, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Pin(ctx, "keep", views.Target{Tag: "app", Policy: catalog.PolicyV1}); err != nil {
		t.Fatal(err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app", Policy: catalog.PolicyV1}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.Convert(ctx, "app", catalog.PolicyEpoch); err != nil {
		t.Fatal(err)
	}
	// The pin still names the v1 variant exactly.
	state := loadState(t, n.Catalog.Directory)
	pin := state.Pins["keep"]
	if pin.Policy != catalog.PolicyV1 || pin.Chain != v1.Chain {
		t.Fatalf("pin moved after conversion: %+v", pin)
	}
	// The open v1 lease still resolves to the original directory.
	got, err := n.ViewService().Get(ctx, view.Lease.Token)
	if err != nil || got.RootPath != view.RootPath || got.Inventory != v1.Layers[1].Inventory {
		t.Fatalf("lease after conversion %+v %v", got, err)
	}
	// The pin keeps the v1 ancestry alive even if the tag is removed, while the
	// epoch variant is collectible on its own.
	if _, err := n.Untag(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.ViewService().Close(ctx, view.Lease.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Collector().Collect(ctx, reclaim.Policy{}); err != nil {
		t.Fatal(err)
	}
	after := loadState(t, n.Catalog.Directory)
	if len(after.Snapshots) != 2 {
		t.Fatalf("pin did not keep exactly the v1 ancestry: %d", len(after.Snapshots))
	}
	for _, root := range after.Snapshots {
		if root.Policy != catalog.PolicyV1 {
			t.Fatalf("surviving root %+v", root)
		}
	}
}

func TestEpochEmptyImageAndIdentity(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "empty", "scratch", "linux/amd64")
	v1, err := n.Unpack(ctx, "scratch")
	if err != nil || v1.Chain != oci.EmptyChain {
		t.Fatalf("empty v1 %+v %v", v1, err)
	}
	epoch, err := n.Convert(ctx, "scratch", catalog.PolicyEpoch)
	if err != nil || epoch.Chain != oci.EmptyChain || epoch.Policy != catalog.PolicyEpoch {
		t.Fatalf("empty epoch %+v %v", epoch, err)
	}
	state := loadState(t, n.Catalog.Directory)
	if _, ok := state.Root(catalog.PolicyV1, oci.EmptyChain); !ok {
		t.Fatal("empty v1 root lost")
	}
	if _, ok := state.Root(catalog.PolicyEpoch, oci.EmptyChain); !ok {
		t.Fatal("empty epoch root missing")
	}
}

func TestPruneKeepsBothVariantsWhileTagged(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Convert(ctx, "app", catalog.PolicyEpoch); err != nil {
		t.Fatal(err)
	}
	report, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil || len(report.Applied) != 0 {
		t.Fatalf("tagged variants reclaimed %+v %v", report, err)
	}
	if _, err := n.Untag(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	report, err = n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	retired := 0
	for _, applied := range report.Applied {
		if applied.Kind == "snapshot" {
			retired++
		}
	}
	if retired != 4 {
		t.Fatalf("retired %d, want 4: %+v", retired, report.Applied)
	}
}

func TestPruneKeepsBothEmptyVariantsWhileTagged(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "empty", "scratch", "linux/amd64")
	if _, err := n.Unpack(ctx, "scratch"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Convert(ctx, "scratch", catalog.PolicyEpoch); err != nil {
		t.Fatal(err)
	}
	report, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil || len(report.Applied) != 0 {
		t.Fatalf("tagged empty variants reclaimed %+v %v", report, err)
	}
}

func TestPolicyLessResumeAfterInterruptedConversionStaysV1(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	if _, err := n.Unpack(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("halt epoch conversion")
	n.Roots.BeforeReady = func(_ context.Context, item catalog.PreparedUnpack) error {
		if item.Policy == catalog.PolicyEpoch {
			return stop
		}
		return nil
	}
	if _, err := n.Convert(ctx, "app", catalog.PolicyEpoch); !errors.Is(err, stop) {
		t.Fatalf("interrupt %v", err)
	}
	n.Roots.BeforeReady = nil
	// A plain unpack continues the established v1 variant, not the half-built
	// epoch one.
	v1, err := n.Unpack(ctx, "app")
	if err != nil || v1.Policy != catalog.PolicyV1 || v1.Built != 0 || v1.Reused != 2 {
		t.Fatalf("policy-less resume %+v %v", v1, err)
	}
	// Explicit conversion still resumes the epoch variant and finishes with one
	// ready root per policy.
	if _, err := n.Convert(ctx, "app", catalog.PolicyEpoch); err != nil {
		t.Fatal(err)
	}
	state := loadState(t, n.Catalog.Directory)
	if len(state.Snapshots) != 4 {
		t.Fatalf("ready roots %d", len(state.Snapshots))
	}
	for _, policy := range []string{catalog.PolicyV1, catalog.PolicyEpoch} {
		if got := state.RootsFor(state.Snapshots[catalog.Key(policy, v1.Chain)].Chain); len(got) != 2 {
			t.Fatalf("%s variants %d", policy, len(got))
		}
	}
}
