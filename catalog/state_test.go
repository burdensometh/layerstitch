package catalog_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"layerstitch/catalog"
	"layerstitch/oci"
)

// legacyCatalog mirrors a catalog.v1.json written by the original v1
// implementation, where view leases carry only the six original fields.
const legacyCatalog = `{
  "version": 1,
  "generation": 4,
  "refs": {},
  "images": {},
  "snapshots": {
    "sha256:1111111111111111111111111111111111111111111111111111111111111111": {
      "chain": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
      "diffID": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
      "policy": "linux-copy-v1",
      "dirToken": "root-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "inventoryDigest": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
      "generation": 1,
      "state": "ready"
    }
  },
  "prepared": {},
  "retired": {},
  "views": {
    "view-cccccccccccccccccccccccccccccccc": {
      "token": "view-cccccccccccccccccccccccccccccccc",
      "chain": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
      "snapshotToken": "root-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "snapshotGeneration": 1,
      "createdNS": 1000,
      "expiresNS": 2000
    }
  },
  "pins": {}
}`

func TestLegacyV1LeaseLoadsAndReportsLegacy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "catalog.v1.json"), []byte(legacyCatalog), 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := catalog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const token = "view-cccccccccccccccccccccccccccccccc"
	err = repo.View(context.Background(), func(tx *catalog.Tx) error {
		lease, ok := tx.State.Views[token]
		if !ok {
			t.Fatal("legacy lease missing after load")
		}
		if !lease.Legacy() {
			t.Fatalf("loaded lease should be recognized as legacy: %+v", lease)
		}
		if lease.ExpiresNS != 2000 || lease.CreatedNS != 1000 {
			t.Fatalf("original timing not preserved: %+v", lease)
		}
		if lease.Active(time.Unix(0, 1500)) != true || lease.Active(time.Unix(0, 2000)) != false {
			t.Fatal("legacy Active boundary semantics changed")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("legacy catalog rejected: %v", err)
	}
}

func TestMigratedLeaseRoundTripsThroughStrictValidation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "catalog.v1.json"), []byte(legacyCatalog), 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := catalog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const token = "view-cccccccccccccccccccccccccccccccc"
	err = repo.Update(context.Background(), func(tx *catalog.Tx) error {
		lease := tx.State.Views[token]
		if !lease.Legacy() {
			t.Fatal("precondition: lease starts legacy")
		}
		lease.Term = 1
		lease.RenewedNS = 1500
		lease.ExpiresNS = 3000
		lease.RenewalKey = "renew-1"
		tx.State.Views[token] = lease
		return tx.Commit()
	})
	if err != nil {
		t.Fatalf("migration commit rejected: %v", err)
	}
	// Reopen from disk: DisallowUnknownFields plus Validate must accept it.
	reopened, err := catalog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = reopened.View(context.Background(), func(tx *catalog.Tx) error {
		lease := tx.State.Views[token]
		if lease.Legacy() || lease.Term != 1 || lease.RenewalKey != "renew-1" || lease.ExpiresNS != 3000 {
			t.Fatalf("migrated lease did not round-trip: %+v", lease)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("reopen of migrated catalog failed: %v", err)
	}
}

func TestMalformedMigratedLeaseIsRejected(t *testing.T) {
	base := oci.Digest("sha256:1111111111111111111111111111111111111111111111111111111111111111")
	cases := map[string]catalog.ViewLease{
		"term without renewal time": {
			Token: "view-cccccccccccccccccccccccccccccccc", Chain: base,
			SnapshotToken: "root-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SnapshotGeneration: 1,
			CreatedNS: 1000, ExpiresNS: 3000, Term: 1, RenewalKey: "k",
		},
		"renewed before created": {
			Token: "view-cccccccccccccccccccccccccccccccc", Chain: base,
			SnapshotToken: "root-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SnapshotGeneration: 1,
			CreatedNS: 1000, ExpiresNS: 3000, Term: 1, RenewedNS: 900, RenewalKey: "k",
		},
		"expiry not after renewal": {
			Token: "view-cccccccccccccccccccccccccccccccc", Chain: base,
			SnapshotToken: "root-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SnapshotGeneration: 1,
			CreatedNS: 1000, ExpiresNS: 1500, Term: 1, RenewedNS: 1500, RenewalKey: "k",
		},
		"empty renewal key": {
			Token: "view-cccccccccccccccccccccccccccccccc", Chain: base,
			SnapshotToken: "root-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SnapshotGeneration: 1,
			CreatedNS: 1000, ExpiresNS: 3000, Term: 1, RenewedNS: 1500,
		},
	}
	for name, lease := range cases {
		t.Run(name, func(t *testing.T) {
			state := validState(lease)
			if err := state.Validate(); err == nil {
				t.Fatalf("expected rejection for %s", name)
			}
		})
	}
}

func TestValidRenewalKeyBoundaries(t *testing.T) {
	if catalog.ValidRenewalKey("") {
		t.Fatal("empty key must be invalid")
	}
	long := make([]byte, catalog.MaxRenewalKey+1)
	for i := range long {
		long[i] = 'a'
	}
	if catalog.ValidRenewalKey(string(long)) {
		t.Fatal("oversized key must be invalid")
	}
	for _, bad := range []string{"has space", "quote\"inside", "back\\slash"} {
		if catalog.ValidRenewalKey(bad) {
			t.Fatalf("key %q must be invalid", bad)
		}
	}
	if !catalog.ValidRenewalKey("renew-2026_01.x") {
		t.Fatal("ordinary printable key should be valid")
	}
}

func validState(lease catalog.ViewLease) catalog.State {
	base := oci.Digest("sha256:1111111111111111111111111111111111111111111111111111111111111111")
	return catalog.State{
		Version: catalog.Version, Generation: 2,
		Refs: map[string]catalog.RefBinding{}, Images: map[oci.Digest]oci.Image{},
		Snapshots: map[oci.Digest]catalog.Snapshot{
			base: {
				Chain: base, DiffID: base, Policy: catalog.Policy, Token: "root-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Inventory: base, Generation: 1, State: "ready",
			},
		},
		Prepared: map[string]catalog.PreparedUnpack{}, Retired: map[string]catalog.Snapshot{},
		Views: map[string]catalog.ViewLease{lease.Token: lease}, Pins: map[string]oci.Digest{},
	}
}
