package node_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/reclaim"
)

// shardPath returns the on-disk v2 shard location of a digest under a store.
func shardPath(storeDir string, digest oci.Digest) string {
	hex := digest.Hex()
	return filepath.Join(storeDir, "objects", "v2", "sha256", hex[:2], hex[2:])
}

func legacyPath(storeDir string, digest oci.Digest) string {
	return filepath.Join(storeDir, "blobs", "sha256", digest.Hex())
}

func importOnly(t *testing.T) (*node.Node, string) {
	t.Helper()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	return n, path
}

// relocateToLegacy moves the given object's physical copy into the v1 flat
// layout, simulating a reopened historical store.
func relocateToLegacy(t *testing.T, n *node.Node, digest oci.Digest, size int64) {
	t.Helper()
	ctx := context.Background()
	var buf bytes.Buffer
	desc := oci.Descriptor{MediaType: "application/octet-stream", Digest: digest, Size: size}
	if err := n.Content.Copy(ctx, desc, &buf); err != nil {
		t.Fatal(err)
	}
	legacy := legacyPath(n.Catalog.Directory, digest)
	if err := os.MkdirAll(filepath.Dir(legacy), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(shardPath(n.Catalog.Directory, digest)); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateMovesV1StoreAndKeepsObjectsReadable(t *testing.T) {
	ctx := context.Background()
	n, _ := importOnly(t)

	preview, err := n.MigrateObjects(ctx, true)
	if err != nil || !preview.DryRun || preview.Moved != 0 {
		t.Fatalf("dry run %+v %v", preview, err)
	}

	// Turn the fresh sharded store into a genuinely historical v1 store: copy
	// every object back to the flat layout and remove the shards.
	objects, err := n.Content.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	legacyCount := len(objects)
	for _, obj := range objects {
		relocateToLegacy(t, n, obj.Digest, obj.Bytes)
	}
	status, err := n.Status(ctx)
	if err != nil || status.LegacyObjects != legacyCount || status.ShardedObjects != 0 {
		t.Fatalf("historical layout counts %+v %v", status, err)
	}

	// The historical layout verifies before migration.
	if _, err := n.VerifyImage(ctx, "app"); err != nil {
		t.Fatalf("legacy reads failed: %v", err)
	}

	report, err := n.MigrateObjects(ctx, false)
	if err != nil || report.Moved != legacyCount || report.LegacyLeft != 0 || report.Generation == 0 {
		t.Fatalf("migration %+v %v", report, err)
	}
	for _, obj := range objects {
		if _, err := os.Stat(shardPath(n.Catalog.Directory, obj.Digest)); err != nil {
			t.Fatalf("shard missing for %s: %v", obj.Digest, err)
		}
		if _, err := os.Stat(legacyPath(n.Catalog.Directory, obj.Digest)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy original remains for %s", obj.Digest)
		}
	}

	// All objects remain readable and the image still verifies after migration.
	if _, err := n.VerifyImage(ctx, "app"); err != nil {
		t.Fatalf("post-migration verify: %v", err)
	}
	status, err = n.Status(ctx)
	if err != nil || status.ShardedObjects != legacyCount || status.LegacyObjects != 0 {
		t.Fatalf("post-migration counts %+v %v", status, err)
	}

	// A second pass is a no-op: no additional logical objects, no moves.
	again, err := n.MigrateObjects(ctx, false)
	if err != nil || again.Examined != 0 || again.Moved != 0 {
		t.Fatalf("idempotent migration %+v %v", again, err)
	}
}

func TestMigrateReopensAndContinues(t *testing.T) {
	ctx := context.Background()
	n, _ := importOnly(t)
	objects, err := n.Content.List(ctx)
	if err != nil || len(objects) < 2 {
		t.Fatal(err)
	}

	// Relocate two objects back into the legacy layout.
	for _, obj := range objects[:2] {
		relocateToLegacy(t, n, obj.Digest, obj.Bytes)
	}

	// Interrupt after the first replica is published but before original removal.
	stop := errors.New("controlled migration interruption")
	calls := 0
	n.Content.BeforeMove = func(oci.Digest) error {
		calls++
		return stop
	}
	if _, err := n.MigrateObjects(ctx, false); !errors.Is(err, stop) {
		t.Fatalf("expected interruption: %v", err)
	}
	if calls != 1 {
		t.Fatalf("hook calls = %d, want 1", calls)
	}
	// During the mixed phase both copies of the interrupted object coexist and
	// reads still succeed.
	if _, err := n.VerifyImage(ctx, "app"); err != nil {
		t.Fatalf("mixed-phase reads failed: %v", err)
	}

	// Reopen the store like a fresh process and finish the migration. The first
	// object already had a verified replica when interrupted; the second still
	// needed publishing. Both legacy originals must end up removed.
	reopened, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	report, err := reopened.MigrateObjects(ctx, false)
	if err != nil || report.LegacyLeft != 0 || report.Examined != 2 {
		t.Fatalf("resumed migration %+v %v", report, err)
	}
	// One object already had a verified replica from the interrupted run (its
	// original is removed now), the other was published and removed in this run.
	if report.Moved != 2 || report.Verified != 1 {
		t.Fatalf("resume accounting moved=%d verified=%d", report.Moved, report.Verified)
	}
	for _, obj := range objects[:2] {
		if _, err := os.Stat(legacyPath(n.Catalog.Directory, obj.Digest)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy original remains for %s", obj.Digest)
		}
		if _, err := os.Stat(shardPath(n.Catalog.Directory, obj.Digest)); err != nil {
			t.Fatalf("shard missing for %s", obj.Digest)
		}
	}
	if _, err := reopened.VerifyImage(ctx, "app"); err != nil {
		t.Fatalf("reads after resume: %v", err)
	}
}

func TestReclaimReconcilesLogicalDigestsAcrossMixedLayouts(t *testing.T) {
	ctx := context.Background()
	n, path := importOnly(t)
	importImage(t, n, path, "arm64", "arm", "linux/arm64/v8")

	// Force a genuinely mixed store by sending one object back to legacy, then
	// migrating so the store holds sharded objects with a known prior history.
	objects, err := n.Content.List(ctx)
	if err != nil || len(objects) == 0 {
		t.Fatal(err)
	}
	relocateToLegacy(t, n, objects[0].Digest, objects[0].Bytes)
	if _, err := n.MigrateObjects(ctx, false); err != nil {
		t.Fatal(err)
	}

	audit, err := n.Collector().Audit(ctx, true)
	if err != nil || !audit.Healthy || audit.LegacyObjects != 0 || audit.ShardedObjects != len(objects) {
		t.Fatalf("post-migration audit %+v %v", audit, err)
	}

	// Untag one image and prune: live objects stay readable, and only objects
	// that lost their last logical reference are removed, by logical digest.
	if _, err := n.Untag(ctx, "arm"); err != nil {
		t.Fatal(err)
	}
	report, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil {
		t.Fatalf("mixed prune: %v", err)
	}
	for _, deletion := range report.Applied {
		if deletion.Kind == "blob" {
			if _, err := os.Stat(shardPath(n.Catalog.Directory, oci.Digest(deletion.ID))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("pruned blob replica remains: %s", deletion.ID)
			}
		}
	}
	if _, err := n.VerifyImage(ctx, "app"); err != nil {
		t.Fatalf("live image lost readable object: %v", err)
	}
	// A second prune has nothing left to do.
	again, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil || len(again.Applied) != 0 {
		t.Fatalf("idempotent prune %+v %v", again, err)
	}
}

func TestExportedOCIBytesAndDigestsSurviveMigration(t *testing.T) {
	ctx := context.Background()
	n, _ := importOnly(t)
	before := filepath.Join(t.TempDir(), "before")
	if _, err := n.Export(ctx, before, []string{"app"}); err != nil {
		t.Fatal(err)
	}
	objects, err := n.Content.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range objects {
		relocateToLegacy(t, n, obj.Digest, obj.Bytes)
	}
	if _, err := n.MigrateObjects(ctx, false); err != nil {
		t.Fatal(err)
	}
	after := filepath.Join(t.TempDir(), "after")
	if _, err := n.Export(ctx, after, []string{"app"}); err != nil {
		t.Fatal(err)
	}
	if !directoriesEqual(t, before, after) {
		t.Fatal("exported OCI bytes and digests differ after migration")
	}
}

func TestMigrationStagingIsSweptAndAuditReportsLayouts(t *testing.T) {
	ctx := context.Background()
	n, _ := importOnly(t)
	stage := filepath.Join(n.Catalog.Directory, "incoming")
	if err := os.WriteFile(filepath.Join(stage, "move-interrupted"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	audit, err := n.Collector().Audit(ctx, false)
	if err != nil || audit.ContentStaging != 1 {
		t.Fatalf("audit staging %+v %v", audit, err)
	}
	report, err := n.Collector().Collect(ctx, reclaim.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, deletion := range report.Applied {
		if deletion.Kind == "content-stage" && deletion.ID == "move-interrupted" {
			if deletion.Reason != "interrupted-migration" {
				t.Fatalf("staging reason %q", deletion.Reason)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("migration staging not swept: %+v", report.Applied)
	}
	if _, err := os.Stat(filepath.Join(stage, "move-interrupted")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staging file remains after prune")
	}
}

func TestDeepAuditReportsCorruptReplicaButKeepsOriginalReadable(t *testing.T) {
	ctx := context.Background()
	n, _ := importOnly(t)
	objects, err := n.Content.List(ctx)
	if err != nil || len(objects) == 0 {
		t.Fatal(err)
	}
	// Create a mixed-layout object: a good v1 original plus a corrupt v2 replica.
	obj := objects[0]
	relocateToLegacy(t, n, obj.Digest, obj.Bytes)
	shard := shardPath(n.Catalog.Directory, obj.Digest)
	if err := os.MkdirAll(filepath.Dir(shard), 0700); err != nil {
		t.Fatal(err)
	}
	bad := make([]byte, obj.Bytes)
	if _, err := rand.Read(bad); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shard, bad, 0600); err != nil {
		t.Fatal(err)
	}

	audit, err := n.Collector().Audit(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if audit.Healthy {
		t.Fatal("expected unhealthy audit for corrupt replica")
	}
	if audit.LegacyObjects == 0 || audit.ShardedObjects == 0 {
		t.Fatalf("expected mixed layout counts, got legacy=%d sharded=%d", audit.LegacyObjects, audit.ShardedObjects)
	}
	// Exactly one issue for this logical digest, not one per physical replica.
	issues := 0
	for _, issue := range audit.Issues {
		if issue.ID == string(obj.Digest) {
			issues++
		}
	}
	if issues != 1 {
		t.Fatalf("expected one issue for %s, got %d: %+v", obj.Digest, issues, audit.Issues)
	}
	// The verified v1 original keeps the object fully readable.
	desc := oci.Descriptor{MediaType: "application/octet-stream", Digest: obj.Digest, Size: obj.Bytes}
	var buf bytes.Buffer
	if err := n.Content.Copy(ctx, desc, &buf); err != nil || int64(buf.Len()) != obj.Bytes {
		t.Fatalf("readable original lost: %v", err)
	}
}

func directoriesEqual(t *testing.T, a, b string) bool {
	t.Helper()
	items := func(root string) map[string][]byte {
		out := map[string][]byte{}
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[rel] = raw
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	left, right := items(a), items(b)
	if len(left) != len(right) {
		return false
	}
	for rel, raw := range left {
		other, ok := right[rel]
		if !ok || !bytes.Equal(raw, other) {
			return false
		}
	}
	return true
}
