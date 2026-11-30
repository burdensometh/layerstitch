package content

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"layerstitch/oci"
)

func openTestStore(t *testing.T) (Store, oci.Descriptor, []byte) {
	t.Helper()
	store, err := Open(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("layerstitch sharded object payload\n")
	desc := oci.Describe(oci.GzipType, payload)
	return store, desc, payload
}

func writeBlob(t *testing.T, store Store, desc oci.Descriptor, payload []byte) {
	t.Helper()
	created, err := store.Import(context.Background(), desc, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	})
	if err != nil || !created {
		t.Fatalf("import created=%v err=%v", created, err)
	}
}

func TestImportLandsInShardedLayout(t *testing.T) {
	store, desc, payload := openTestStore(t)
	writeBlob(t, store, desc, payload)

	hex := desc.Digest.Hex()
	sharded := filepath.Join(store.Base, shardedRoot, hex[:shardWidth], hex[shardWidth:])
	if _, err := os.Stat(sharded); err != nil {
		t.Fatalf("object not in v2 shard: %v", err)
	}
	legacy := filepath.Join(store.Base, legacyDir, hex)
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy copy unexpectedly present: %v", err)
	}
	copies, err := store.PhysicalList(context.Background())
	if err != nil || len(copies) != 1 || copies[0].Layout != LayoutV2 {
		t.Fatalf("physical list %+v %v", copies, err)
	}
}

func TestReadsPreferV2AndFallBackToLegacy(t *testing.T) {
	ctx := context.Background()
	store, desc, payload := openTestStore(t)
	hex := desc.Digest.Hex()
	legacy := filepath.Join(store.Base, legacyDir, hex)
	if err := os.WriteFile(legacy, payload, 0600); err != nil {
		t.Fatal(err)
	}

	// A legacy-only object is readable through both entry points.
	f, err := store.OpenBlob(desc)
	if err != nil {
		t.Fatalf("legacy open: %v", err)
	}
	f.Close()
	var got bytes.Buffer
	if err := store.Copy(ctx, desc, &got); err != nil || !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("legacy copy %q %v", got.String(), err)
	}

	// Publish a verified v2 replica; reads now resolve it first.
	target := filepath.Join(store.Base, shardedRoot, hex[:shardWidth], hex[shardWidth:])
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, payload, 0600); err != nil {
		t.Fatal(err)
	}
	f, err = store.OpenBlob(desc)
	if err != nil {
		t.Fatal(err)
	}
	gotName := f.Name()
	f.Close()
	if gotName != target {
		t.Fatalf("expected v2 preference, opened %s", gotName)
	}

	// Corrupt the v2 replica: Copy must fall back to the readable legacy
	// original instead of serving unverified bytes.
	bad := append([]byte(nil), payload...)
	bad[0] ^= 1
	if err := os.WriteFile(target, bad, 0600); err != nil {
		t.Fatal(err)
	}
	got.Reset()
	if err := store.Copy(ctx, desc, &got); err != nil || !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("fallback to legacy failed: %v", err)
	}
}

func TestListDedupesLogicalObjectsAcrossLayouts(t *testing.T) {
	ctx := context.Background()
	store, desc, payload := openTestStore(t)
	hex := desc.Digest.Hex()
	if err := os.WriteFile(filepath.Join(store.Base, legacyDir, hex), payload, 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(store.Base, shardedRoot, hex[:shardWidth], hex[shardWidth:])
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, payload, 0600); err != nil {
		t.Fatal(err)
	}
	items, err := store.List(ctx)
	if err != nil || len(items) != 1 || items[0].Digest != desc.Digest || items[0].Bytes != desc.Size {
		t.Fatalf("logical list %+v %v", items, err)
	}
	copies, err := store.PhysicalList(ctx)
	if err != nil || len(copies) != 2 {
		t.Fatalf("physical copies %+v %v", copies, err)
	}
}

func TestMigrateMovesLegacyIntoShardsAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	store, first, p1 := openTestStore(t)
	second := oci.Describe(oci.TarType, []byte("second object bytes"))
	for _, item := range []struct {
		desc oci.Descriptor
		data []byte
	}{{first, p1}, {second, []byte("second object bytes")}} {
		legacy := filepath.Join(store.Base, legacyDir, item.desc.Digest.Hex())
		if err := os.WriteFile(legacy, item.data, 0600); err != nil {
			t.Fatal(err)
		}
	}

	report, err := store.Migrate(ctx, false)
	if err != nil || report.Examined != 2 || report.Moved != 2 || report.LegacyLeft != 0 {
		t.Fatalf("migration %+v %v", report, err)
	}
	for _, item := range report.Items {
		if item.State != stateMoved || item.FromLayout != LayoutV1 || item.ToLayout != LayoutV2 {
			t.Fatalf("unexpected item %+v", item)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(store.Base, legacyDir)); len(entries) != 0 {
		t.Fatalf("legacy originals remain: %v", entries)
	}
	// Every object remains readable from its shard with identical bytes.
	for _, item := range []struct {
		desc oci.Descriptor
		data []byte
	}{{first, p1}, {second, []byte("second object bytes")}} {
		var buf bytes.Buffer
		if err := store.Copy(ctx, item.desc, &buf); err != nil || !bytes.Equal(buf.Bytes(), item.data) {
			t.Fatalf("post-migration read %v", err)
		}
	}

	// Repeating the migration creates no new logical objects and moves nothing.
	again, err := store.Migrate(ctx, false)
	if err != nil || again.Examined != 0 || again.Moved != 0 || len(again.Items) != 0 {
		t.Fatalf("repeat migration %+v %v", again, err)
	}
}

func TestMigrateDryRunChangesNothing(t *testing.T) {
	ctx := context.Background()
	store, desc, payload := openTestStore(t)
	legacy := filepath.Join(store.Base, legacyDir, desc.Digest.Hex())
	if err := os.WriteFile(legacy, payload, 0600); err != nil {
		t.Fatal(err)
	}
	report, err := store.Migrate(ctx, true)
	if err != nil || !report.DryRun || report.Planned != 1 || report.Moved != 0 || report.LegacyLeft != 1 {
		t.Fatalf("dry run %+v %v", report, err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("dry run mutated store: %v", err)
	}
	if copies, _ := store.PhysicalList(ctx); len(copies) != 1 || copies[0].Layout != LayoutV1 {
		t.Fatalf("dry run created shards: %+v", copies)
	}
}

func TestMigrateResumesAfterInterruption(t *testing.T) {
	ctx := context.Background()
	store, desc, payload := openTestStore(t)
	hex := desc.Digest.Hex()
	legacy := filepath.Join(store.Base, legacyDir, hex)
	if err := os.WriteFile(legacy, payload, 0600); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("interrupted before original removal")
	store.BeforeMove = func(oci.Digest) error { return stop }

	if _, err := store.Migrate(ctx, false); !errors.Is(err, stop) {
		t.Fatalf("expected interruption, got %v", err)
	}
	// The verified replica exists and the readable original is untouched.
	target := filepath.Join(store.Base, shardedRoot, hex[:shardWidth], hex[shardWidth:])
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("v2 replica missing after interruption: %v", err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("legacy original must survive interruption: %v", err)
	}
	var buf bytes.Buffer
	if err := store.Copy(ctx, desc, &buf); err != nil || !bytes.Equal(buf.Bytes(), payload) {
		t.Fatalf("object not readable during mixed phase: %v", err)
	}

	// Reopen-style resume: a fresh Store without the fault finishes the move.
	reopened, err := Open(store.Base, store.MaxBlob)
	if err != nil {
		t.Fatal(err)
	}
	report, err := reopened.Migrate(ctx, false)
	if err != nil || report.Moved != 1 || report.Verified != 1 {
		t.Fatalf("resume %+v %v", report, err)
	}
	if report.Items[0].State != stateMoved {
		t.Fatalf("resume item %+v", report.Items[0])
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy original not removed on resume: %v", err)
	}
}

func TestUnverifiedShardedReplicaCannotReplaceOriginal(t *testing.T) {
	ctx := context.Background()
	store, desc, payload := openTestStore(t)
	hex := desc.Digest.Hex()
	legacy := filepath.Join(store.Base, legacyDir, hex)
	if err := os.WriteFile(legacy, payload, 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(store.Base, shardedRoot, hex[:shardWidth], hex[shardWidth:])
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), payload...)
	bad[0] ^= 1
	if err := os.WriteFile(target, bad, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, false); !errors.Is(err, oci.ErrInvalid) {
		t.Fatalf("migration accepted corrupt replica: %v", err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("readable original was removed despite corrupt replica: %v", err)
	}
	// Reads still serve the verified original.
	var buf bytes.Buffer
	if err := store.Copy(ctx, desc, &buf); err != nil || !bytes.Equal(buf.Bytes(), payload) {
		t.Fatalf("original no longer readable: %v", err)
	}
	// VerifyPhysical reports the bad replica while the original stays readable.
	if err := store.VerifyPhysical(ctx, desc); err == nil {
		t.Fatal("expected verification failure for corrupt replica")
	}
}

func TestRemoveDeletesAllPhysicalReplicasByDigest(t *testing.T) {
	ctx := context.Background()
	store, desc, payload := openTestStore(t)
	hex := desc.Digest.Hex()
	legacy := filepath.Join(store.Base, legacyDir, hex)
	if err := os.WriteFile(legacy, payload, 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(store.Base, shardedRoot, hex[:shardWidth], hex[shardWidth:])
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, payload, 0600); err != nil {
		t.Fatal(err)
	}
	removed, err := store.Remove(desc.Digest, desc.Size)
	if err != nil || !removed {
		t.Fatalf("remove %v %v", removed, err)
	}
	for _, path := range []string{legacy, target} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("replica remains: %s", path)
		}
	}
	if _, err := os.Stat(filepath.Dir(target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("emptied shard directory remains: %s", filepath.Dir(target))
	}
	if items, _ := store.List(ctx); len(items) != 0 {
		t.Fatalf("logical object remains listed: %+v", items)
	}
	// Removing again is a no-op without error.
	again, err := store.Remove(desc.Digest, desc.Size)
	if err != nil || again {
		t.Fatalf("idempotent remove %v %v", again, err)
	}
}

func TestRemoveRefusesChangedReplica(t *testing.T) {
	store, desc, payload := openTestStore(t)
	hex := desc.Digest.Hex()
	target := filepath.Join(store.Base, shardedRoot, hex[:shardWidth], hex[shardWidth:])
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, payload, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Remove(desc.Digest, desc.Size+1); err == nil {
		t.Fatal("expected size mismatch to abort removal")
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("replica deleted despite mismatch: %v", err)
	}
}

func TestRemoveKeepsShardDirectoryHoldingAnotherObject(t *testing.T) {
	ctx := context.Background()
	store, first, p1 := openTestStore(t)
	// Brute-force a second payload whose digest shares the first shard prefix.
	var second oci.Descriptor
	var p2 []byte
	for i := 0; ; i++ {
		candidate := []byte("same shard neighbor bytes " + strconv.Itoa(i))
		d := oci.Describe(oci.TarType, candidate)
		if d.Digest.Hex()[:shardWidth] == first.Digest.Hex()[:shardWidth] {
			second, p2 = d, candidate
			break
		}
	}
	writeBlob(t, store, first, p1)
	writeBlob(t, store, second, p2)
	shard := filepath.Join(store.Base, shardedRoot, first.Digest.Hex()[:shardWidth])
	if _, err := store.Remove(first.Digest, first.Size); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(shard); err != nil || !info.IsDir() {
		t.Fatalf("shared shard directory removed: %v", err)
	}
	// The neighbor object is still readable.
	var buf bytes.Buffer
	if err := store.Copy(ctx, second, &buf); err != nil || !bytes.Equal(buf.Bytes(), p2) {
		t.Fatalf("neighbor object lost: %v", err)
	}
	// Removing the last object empties the shard directory.
	if _, err := store.Remove(second.Digest, second.Size); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shard); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shard directory not removed after last object: %v", err)
	}
}

func TestMigrationStagingCleanup(t *testing.T) {
	ctx := context.Background()
	store, _, _ := openTestStore(t)
	stage := filepath.Join(store.Base, stagingDir)
	for _, name := range []string{"move-abc", "blob-xyz"} {
		if err := os.WriteFile(filepath.Join(stage, name), []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	names, err := store.Staging()
	if err != nil || len(names) != 2 {
		t.Fatalf("staging %+v %v", names, err)
	}
	if sort.Strings(names); names[0] != "blob-xyz" || names[1] != "move-abc" {
		t.Fatalf("unexpected staging names %+v", names)
	}
	if _, err := store.RemoveStaging("move-abc"); err != nil {
		t.Fatal(err)
	}
	if remaining, _ := store.Staging(); len(remaining) != 1 || remaining[0] != "blob-xyz" {
		t.Fatalf("staging cleanup %+v", remaining)
	}
	if _, err := store.RemoveStaging("../escape"); err == nil {
		t.Fatal("accepted invalid staging name")
	}
	// Context plumbing stays exercised through a normal listing.
	if _, err := store.PhysicalList(ctx); err != nil {
		t.Fatal(err)
	}
}
