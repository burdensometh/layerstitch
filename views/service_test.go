package views_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"layerstitch/catalog"
	"layerstitch/content"
	"layerstitch/layers"
	"layerstitch/oci"
	"layerstitch/reclaim"
	"layerstitch/roots"
	"layerstitch/views"
)

const baseDiff oci.Digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
const leafDiff oci.Digest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

var (
	baseChain = baseDiff
	leafChain = oci.Extend(baseChain, leafDiff)
)

type fixtureStore struct {
	dir     string
	repo    catalog.Repository
	root    roots.Store
	objects content.Store
	now     time.Time
	clock   func() time.Time
	service views.Service
	manager reclaim.Manager
	baseTok string
	leafTok string
}

func newFixture(t *testing.T) *fixtureStore {
	t.Helper()
	dir := t.TempDir()
	repo, err := catalog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rootStore, err := roots.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	objectStore, err := content.Open(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	f := &fixtureStore{
		dir:     dir,
		repo:    repo,
		root:    rootStore,
		objects: objectStore,
		now:     start,
		baseTok: "root-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		leafTok: "root-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	f.clock = func() time.Time { return f.now }
	f.service = views.Service{Catalog: repo, Roots: rootStore, Now: f.clock}
	f.manager = reclaim.Manager{Catalog: repo, Objects: objectStore, Roots: rootStore, Now: f.clock}
	f.publishRoot(t, f.baseTok, "base payload\n")
	f.publishRoot(t, f.leafTok, "leaf payload\n")
	err = repo.Update(context.Background(), func(tx *catalog.Tx) error {
		tx.State.Snapshots[baseChain] = catalog.Snapshot{
			Chain: baseChain, DiffID: baseDiff, Policy: catalog.Policy, Token: f.baseTok,
			Inventory: f.inventoryDigest(t, f.baseTok), Generation: 1, State: "ready",
		}
		tx.State.Snapshots[leafChain] = catalog.Snapshot{
			Chain: leafChain, Parent: baseChain, DiffID: leafDiff, Policy: catalog.Policy, Token: f.leafTok,
			Inventory: f.inventoryDigest(t, f.leafTok), Generation: 1, State: "ready",
		}
		return tx.Commit()
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixtureStore) publishRoot(t *testing.T, token, payload string) {
	t.Helper()
	rootfs := filepath.Join(f.dir, "roots", token, "rootfs")
	if err := os.MkdirAll(rootfs, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "payload"), []byte(payload), 0644); err != nil {
		t.Fatal(err)
	}
	inv := roots.Inventory{
		Version: roots.InventoryVersion,
		Entries: []roots.Item{
			{Path: ".", Kind: layers.Directory, Metadata: layers.Metadata{Mode: 0755}},
			{Path: "payload", Kind: layers.File, Metadata: layers.Metadata{Mode: 0644},
				Bytes: int64(len(payload)), Digest: oci.Sum([]byte(payload))},
		},
	}
	data, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "roots", token, "inventory.v1.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *fixtureStore) inventoryDigest(t *testing.T, token string) oci.Digest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "roots", token, "inventory.v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	return roots.InventoryDigest(data)
}

func (f *fixtureStore) advance(d time.Duration) { f.now = f.now.Add(d) }

func (f *fixtureStore) openLease(t *testing.T, ttl time.Duration) views.Receipt {
	t.Helper()
	receipt, err := f.service.Open(context.Background(), views.Target{Chain: leafChain}, ttl)
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func (f *fixtureStore) rawLease(t *testing.T, token string) catalog.ViewLease {
	t.Helper()
	var lease catalog.ViewLease
	err := f.repo.View(context.Background(), func(tx *catalog.Tx) error {
		var ok bool
		lease, ok = tx.State.Views[token]
		if !ok {
			t.Fatalf("lease %s missing", token)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return lease
}

func TestRenewMigratesLegacyV1LeaseAndKeepsOriginalExpiryUntilRenewed(t *testing.T) {
	f := newFixture(t)
	lease := f.openLease(t, time.Hour)
	originalExpiry := lease.Lease.ExpiresNS
	if !lease.Lease.Legacy() {
		t.Fatalf("fresh lease should look like a legacy v1 record, got %+v", lease.Lease)
	}

	// Before renewal the v1 token is still protected by its original deadline.
	f.advance(30 * time.Minute)
	if got, err := f.service.Get(context.Background(), lease.Lease.Token); err != nil || got.Lease.ExpiresNS != originalExpiry {
		t.Fatalf("v1 token changed before renewal: %+v %v", got, err)
	}

	renewed, err := f.service.Renew(context.Background(), views.RenewRequest{
		Token: lease.Lease.Token, TTL: time.Hour, Key: "renew-1", IfTerm: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !renewed.Migrated || !renewed.Extended || renewed.Replayed {
		t.Fatalf("first renewal should migrate and extend: %+v", renewed)
	}
	if renewed.Lease.Term != 1 || renewed.Lease.RenewalKey != "renew-1" || renewed.Lease.RenewedNS != f.now.UnixNano() {
		t.Fatalf("migrated lease metadata wrong: %+v", renewed.Lease)
	}
	if renewed.Lease.ExpiresNS != f.now.Add(time.Hour).UnixNano() || renewed.Lease.ExpiresNS <= originalExpiry {
		t.Fatalf("renewal did not move expiry forward: %+v", renewed.Lease)
	}
	if renewed.Lease.CreatedNS != lease.Lease.CreatedNS {
		t.Fatal("renewal must preserve the original creation timestamp")
	}
	if renewed.RootPath != lease.RootPath {
		t.Fatal("renewal must stay bound to the same physical directory")
	}
}

func TestRenewReplayWithSameKeyDoesNotExtendAgain(t *testing.T) {
	f := newFixture(t)
	lease := f.openLease(t, time.Hour)
	req := views.RenewRequest{Token: lease.Lease.Token, TTL: time.Hour, Key: "retry-key", IfTerm: 0}
	first, err := f.service.Renew(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	firstExpiry := first.Lease.ExpiresNS

	// Simulate a client retry after the process stalled past part of the TTL.
	f.advance(20 * time.Minute)
	replay, err := f.service.Renew(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !replay.Replayed || replay.Extended || replay.Migrated {
		t.Fatalf("retry must be an idempotent replay: %+v", replay)
	}
	if replay.Lease.ExpiresNS != firstExpiry || replay.Lease.Term != 1 || replay.Lease.RenewedNS != first.Lease.RenewedNS {
		t.Fatalf("retry changed the recorded hold: first=%+v replay=%+v", first.Lease, replay.Lease)
	}

	// A distinct renewal request is a new logical operation and does extend.
	next, err := f.service.Renew(context.Background(), views.RenewRequest{
		Token: lease.Lease.Token, TTL: 30 * time.Minute, Key: "renew-2", IfTerm: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if next.Replayed || !next.Extended || next.Lease.Term != 2 || next.Lease.ExpiresNS != f.now.Add(30*time.Minute).UnixNano() {
		t.Fatalf("second renewal wrong: %+v", next)
	}
}

func TestExpiredV1TokenCannotBeRevived(t *testing.T) {
	f := newFixture(t)
	lease := f.openLease(t, time.Minute)
	f.advance(time.Minute + time.Nanosecond)
	if lease.Lease.Active(f.now) {
		t.Fatal("fixture clock should have expired the lease")
	}
	_, err := f.service.Renew(context.Background(), views.RenewRequest{
		Token: lease.Lease.Token, TTL: time.Hour, Key: "too-late", IfTerm: 0,
	})
	if !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("expired renewal expected ErrNotFound, got %v", err)
	}
	if _, err := f.service.Get(context.Background(), lease.Lease.Token); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("expired token should be unreadable, got %v", err)
	}
	// The catalog record itself is untouched: expiry never silently mutates state.
	stored := f.rawLease(t, lease.Lease.Token)
	if !stored.Legacy() || stored.ExpiresNS != lease.Lease.ExpiresNS {
		t.Fatalf("expired lease was mutated: %+v", stored)
	}
}

func TestRenewRejectsWrongTermAndStaleCloseCannotUndoNewProtection(t *testing.T) {
	f := newFixture(t)
	lease := f.openLease(t, time.Hour)
	first, err := f.service.Renew(context.Background(), views.RenewRequest{
		Token: lease.Lease.Token, TTL: time.Hour, Key: "renew-1", IfTerm: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	// A renewal carrying the superseded term is fenced off.
	_, err = f.service.Renew(context.Background(), views.RenewRequest{
		Token: lease.Lease.Token, TTL: time.Hour, Key: "rogue", IfTerm: 0,
	})
	if !errors.Is(err, oci.ErrConflict) {
		t.Fatalf("stale-term renewal expected ErrConflict, got %v", err)
	}

	// The late close was issued before the renewal and still carries term 0.
	staleTerm := uint64(0)
	released, err := f.service.Close(context.Background(), views.CloseRequest{Token: lease.Lease.Token, IfTerm: &staleTerm})
	if !errors.Is(err, oci.ErrConflict) || released {
		t.Fatalf("late close expected ErrConflict without release, got %v %v", released, err)
	}
	after, err := f.service.Get(context.Background(), lease.Lease.Token)
	if err != nil || after.Lease.Term != first.Lease.Term {
		t.Fatalf("late close damaged the renewed protection: %+v %v", after, err)
	}

	// A close matching the current term still releases the hold.
	currentTerm := first.Lease.Term
	released, err = f.service.Close(context.Background(), views.CloseRequest{Token: lease.Lease.Token, IfTerm: &currentTerm})
	if err != nil || !released {
		t.Fatalf("fenced current-term close failed: %v %v", released, err)
	}
	if _, err := f.service.Get(context.Background(), lease.Lease.Token); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("lease should be gone: %v", err)
	}
}

func TestUnfencedCloseStillWorksForLegacyCallers(t *testing.T) {
	f := newFixture(t)
	lease := f.openLease(t, time.Hour)
	if _, err := f.service.Renew(context.Background(), views.RenewRequest{
		Token: lease.Lease.Token, TTL: time.Hour, Key: "renew-1", IfTerm: 0,
	}); err != nil {
		t.Fatal(err)
	}
	// IfTerm 0 keeps the pre-renewal Close contract available.
	released, err := f.service.Close(context.Background(), views.CloseRequest{Token: lease.Lease.Token})
	if err != nil || !released {
		t.Fatalf("unfenced close failed: %v %v", released, err)
	}
}

func TestRenewedLeaseProtectsRootAndParentsAfterTagMovesAndObjectReclamation(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	lease := f.openLease(t, time.Hour)
	rootPath := lease.RootPath

	// A second consumer (a pin, standing in for the current tag binding) also
	// reaches the leaf. Renew the lease, then move the tag away by dropping the
	// pin, leaving the renewed view as the only thing keeping the roots alive.
	if err := f.repo.Update(ctx, func(tx *catalog.Tx) error {
		return tx.Pin("demo-tag", leafChain)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Renew(ctx, views.RenewRequest{Token: lease.Lease.Token, TTL: 2 * time.Hour, Key: "hold", IfTerm: 0}); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.Update(ctx, func(tx *catalog.Tx) error {
		_, err := tx.Unpin("demo-tag")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Cross the original v1 expiry in a reopened process; the renewed hold wins.
	f.advance(90 * time.Minute)
	reopenedService := views.Service{Catalog: f.repo, Roots: f.root, Now: f.clock}
	held, err := reopenedService.Get(ctx, lease.Lease.Token)
	if err != nil {
		t.Fatalf("renewed lease did not survive the original deadline: %v", err)
	}
	if held.Lease.ExpiresNS != f.now.Add(30*time.Minute).UnixNano() {
		t.Fatalf("renewed expiry not honored across processes: %+v", held.Lease)
	}

	report, err := f.manager.Collect(ctx, reclaim.Policy{})
	if err != nil {
		t.Fatalf("collection with a live lease failed: %v", err)
	}
	for _, deletion := range report.Applied {
		if deletion.Kind == "snapshot" || deletion.Kind == "retired" || deletion.Kind == "orphan-root" {
			t.Fatalf("prune removed protected root material: %+v", deletion)
		}
	}
	if _, err := os.Stat(rootPath); err != nil {
		t.Fatalf("leased leaf directory disappeared: %v", err)
	}
	parent, _, err := f.root.Paths(f.baseTok)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(parent, "payload")); err != nil {
		t.Fatalf("leased parent chain disappeared: %v", err)
	}
	// Layer-by-layer reads still resolve through the renewed receipt.
	if data, err := os.ReadFile(filepath.Join(held.RootPath, "payload")); err != nil || string(data) != "leaf payload\n" {
		t.Fatalf("leaf read after reclamation: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(parent, "payload")); err != nil || string(data) != "base payload\n" {
		t.Fatalf("parent read after reclamation: %q %v", data, err)
	}

	// Once the renewed term itself expires, normal reclamation reclaims both
	// roots. The first pass drops the expired view record; later passes retire
	// the now-unreachable snapshots and sweep their directories.
	f.advance(2 * time.Hour)
	for i := 0; i < 3; i++ {
		if _, err := f.manager.Collect(ctx, reclaim.Policy{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(rootPath); !os.IsNotExist(err) {
		t.Fatalf("leased leaf survived expiry-based reclamation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "roots", f.baseTok)); !os.IsNotExist(err) {
		t.Fatalf("leased parent chain survived expiry-based reclamation: %v", err)
	}
}

func TestRenewValidatesInputsAndUnknownTokens(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	lease := f.openLease(t, time.Hour)
	cases := []struct {
		name string
		req  views.RenewRequest
	}{
		{"missing key", views.RenewRequest{Token: lease.Lease.Token, TTL: time.Hour, IfTerm: 0}},
		{"bad token", views.RenewRequest{Token: "view-nope", TTL: time.Hour, Key: "k", IfTerm: 0}},
		{"negative ttl", views.RenewRequest{Token: lease.Lease.Token, TTL: -1, Key: "k", IfTerm: 0}},
		{"oversized ttl", views.RenewRequest{Token: lease.Lease.Token, TTL: views.MaxTTL + 1, Key: "k", IfTerm: 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.service.Renew(ctx, tc.req); !errors.Is(err, oci.ErrInvalid) {
				t.Fatalf("expected ErrInvalid, got %v", err)
			}
		})
	}
	if _, err := f.service.Renew(ctx, views.RenewRequest{Token: "view-deaddeaddeaddeaddeaddeaddeaddead", TTL: time.Hour, Key: "k"}); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("unknown token expected ErrNotFound, got %v", err)
	}
}
