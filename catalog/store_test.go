package catalog_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"layerstitch/catalog"
	"layerstitch/internal/fixture"
	"layerstitch/oci"
)

func openRepo(t *testing.T) catalog.Repository {
	t.Helper()
	repo, err := catalog.Open(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func fixtureImage(t *testing.T, ref string, platform oci.Platform) oci.Image {
	t.Helper()
	data, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	layoutPath := filepath.Join(t.TempDir(), "layout")
	if err := data.Write(layoutPath); err != nil {
		t.Fatal(err)
	}
	layout, err := oci.OpenLayout(layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	image, _, err := oci.Resolve(context.Background(), layout, ref, platform)
	if err != nil {
		t.Fatal(err)
	}
	return image
}

// publishReadyRoots registers ready snapshots for every chain of an image,
// mirroring what node.Unpack commits once a physical root is published.
func publishReadyRoots(t *testing.T, repo catalog.Repository, image oci.Image) {
	t.Helper()
	ctx := context.Background()
	var parent oci.Digest
	chains := []oci.Digest{}
	if len(image.Diffs) == 0 {
		chains = append(chains, oci.EmptyChain)
	}
	for _, diff := range image.Diffs {
		chains = append(chains, oci.Extend(parent, diff))
		parent = chains[len(chains)-1]
	}
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		parent = ""
		for i, chain := range chains {
			diff := oci.Digest("")
			if len(image.Diffs) > 0 {
				diff = image.Diffs[i]
			}
			token := "root-" + chain.Hex()[:32]
			tx.State.Snapshots[chain] = catalog.Snapshot{
				Chain: chain, Parent: parent, DiffID: diff, Policy: catalog.Policy,
				Token: token, Inventory: oci.Sum([]byte("inventory-" + string(chain))),
				Generation: tx.State.Generation + 1, State: "ready",
			}
			parent = chain
		}
		return tx.Commit()
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStageKeepsLiveBindingAndPromoteSwitchesOnce(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t)
	platform := oci.Platform{OS: "linux", Architecture: "amd64"}
	amd := fixtureImage(t, "amd64", platform)

	var first catalog.RefBinding
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		var err error
		first, err = tx.Bind("app", amd)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	armPlatform := oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}
	arm := fixtureImage(t, "multi", armPlatform)
	if amd.Manifest.Digest == arm.Manifest.Digest {
		t.Fatal("fixture platforms share a manifest")
	}

	// Staging stores the candidate but leaves the live binding untouched.
	var staged catalog.PendingPromotion
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		var err error
		staged, err = tx.Stage("app", arm)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if staged.BaseGeneration != first.Generation || staged.Manifest != arm.Manifest.Digest {
		t.Fatalf("staged record %+v", staged)
	}
	err := repo.View(ctx, func(tx *catalog.Tx) error {
		binding, _, err := tx.State.Image("app")
		if err != nil || binding.Manifest != amd.Manifest.Digest {
			t.Fatalf("live tag moved during staging: %+v %v", binding, err)
		}
		pending, candidate, err := tx.State.Promotion("app")
		if err != nil || pending.Manifest != arm.Manifest.Digest || candidate.Manifest.Digest != arm.Manifest.Digest {
			t.Fatalf("promotion lookup %+v %v", pending, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// The catalog reopens with the staged record intact.
	reopened, err := catalog.Open(repo.Directory)
	if err != nil {
		t.Fatal(err)
	}
	err = reopened.View(ctx, func(tx *catalog.Tx) error {
		if !tx.State.HasPromotion("app") || len(tx.State.PendingTags()) != 1 {
			t.Fatal("staged promotion lost across reopen")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// First promotion wins and advances the tag exactly one generation.
	publishReadyRoots(t, repo, arm)
	var switched catalog.RefBinding
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		var err error
		switched, _, err = tx.Promote("app")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if switched.Manifest != arm.Manifest.Digest || switched.Generation <= first.Generation {
		t.Fatalf("promote binding %+v", switched)
	}

	// The consumed promotion is gone; a second promotion cannot succeed.
	err = repo.Update(ctx, func(tx *catalog.Tx) error {
		_, _, err := tx.Promote("app")
		return err
	})
	if !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("repeat promote: %v", err)
	}
	err = repo.View(ctx, func(tx *catalog.Tx) error {
		binding, _, err := tx.State.Image("app")
		if err != nil || binding.Manifest != arm.Manifest.Digest || tx.State.HasPromotion("app") {
			t.Fatalf("post-promote state %+v %v", binding, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPromoteRejectsStaleBaseGeneration(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t)
	amd := fixtureImage(t, "amd64", oci.Platform{OS: "linux", Architecture: "amd64"})
	arm := fixtureImage(t, "multi", oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"})

	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		_, err := tx.Bind("app", amd)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		_, err := tx.Stage("app", arm)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Another writer publishes a new generation directly before the switch.
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		_, err := tx.Bind("app", arm)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err := repo.View(ctx, func(tx *catalog.Tx) error {
		if tx.State.HasPromotion("app") {
			t.Fatal("direct bind must invalidate an older staged promotion")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Re-stage so a candidate with a stale base can be constructed manually.
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		_, err := tx.Stage("app", amd)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		pending := tx.State.Promotions["app"]
		pending.BaseGeneration = 1
		tx.State.Promotions["app"] = pending
		return tx.Commit()
	}); err != nil {
		t.Fatal(err)
	}
	err = repo.Update(ctx, func(tx *catalog.Tx) error {
		_, _, err := tx.Promote("app")
		return err
	})
	if !errors.Is(err, catalog.ErrGenerationConflict) {
		t.Fatalf("expected generation conflict, got %v", err)
	}

	// The failed switch must leave the live binding untouched.
	err = repo.View(ctx, func(tx *catalog.Tx) error {
		binding, _, err := tx.State.Image("app")
		if err != nil || binding.Manifest != arm.Manifest.Digest {
			t.Fatalf("failed promote mutated tag: %+v %v", binding, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPromoteRequiresReadyRootAndAbortDiscardsCandidate(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t)
	arm := fixtureImage(t, "multi", oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"})

	// Staging an image for a tag that does not exist: base generation zero.
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		_, err := tx.Stage("fresh", arm)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err := repo.Update(ctx, func(tx *catalog.Tx) error {
		_, _, err := tx.Promote("fresh")
		return err
	})
	if !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("promote without ready root: %v", err)
	}

	var aborted bool
	if err := repo.Update(ctx, func(tx *catalog.Tx) error {
		var err error
		aborted, err = tx.AbortPromotion("fresh")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !aborted {
		t.Fatal("abort did not remove the staged promotion")
	}
	err = repo.View(ctx, func(tx *catalog.Tx) error {
		if tx.State.HasPromotion("fresh") {
			t.Fatal("aborted promotion still present")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
