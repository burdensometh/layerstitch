// Package views binds read-only consumers to an immutable root directory token.
package views

import (
	"context"
	"fmt"
	"time"

	"layerstitch/catalog"
	"layerstitch/oci"
	"layerstitch/roots"
)

const DefaultTTL = 30 * time.Minute
const MaxTTL = 30 * 24 * time.Hour

type Service struct {
	Catalog     catalog.Repository
	Roots       roots.Store
	Now         func() time.Time
	BeforeLease func(context.Context, catalog.Snapshot) error
}

type Target struct {
	Tag    string
	Chain  oci.Digest
	Policy string
}

type Receipt struct {
	Lease         catalog.ViewLease `json:"lease"`
	RootPath      string            `json:"rootPath"`
	InventoryPath string            `json:"inventoryPath"`
	Inventory     oci.Digest        `json:"inventoryDigest"`
	Entries       int               `json:"entries"`
	Mode          string            `json:"mode"`
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func expiry(now time.Time, ttl time.Duration) (int64, error) {
	if ttl == 0 {
		ttl = DefaultTTL
	}
	if ttl < 0 || ttl > MaxTTL || now.UnixNano() <= 0 {
		return 0, fmt.Errorf("invalid lease duration or clock")
	}
	end := now.Add(ttl).UnixNano()
	if end <= now.UnixNano() {
		return 0, fmt.Errorf("lease expiry is outside the v1 clock range")
	}
	return end, nil
}

func (s Service) Open(ctx context.Context, target Target, ttl time.Duration) (Receipt, error) {
	var result Receipt
	err := s.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		snapshot, err := Resolve(tx.State, target)
		if err != nil {
			return err
		}
		if s.BeforeLease != nil {
			if err := s.BeforeLease(ctx, snapshot); err != nil {
				return err
			}
		}
		token, err := catalog.Token("view")
		if err != nil {
			return err
		}
		now := s.now()
		end, err := expiry(now, ttl)
		if err != nil {
			return err
		}
		lease := catalog.ViewLease{
			Token: token, Chain: snapshot.Chain, Policy: catalog.NormalizePolicy(snapshot.Policy),
			SnapshotToken: snapshot.Token, SnapshotGeneration: snapshot.Generation,
			CreatedNS: now.UnixNano(), ExpiresNS: end,
		}
		result, err = s.receipt(snapshot, lease)
		if err != nil {
			return err
		}
		tx.State.Views[token] = lease
		return tx.Commit()
	})
	if err != nil {
		return Receipt{}, err
	}
	return result, nil
}

func Resolve(state catalog.State, target Target) (catalog.Snapshot, error) {
	if (target.Tag == "") == (target.Chain == "") || target.Chain != "" && !target.Chain.Valid() {
		return catalog.Snapshot{}, fmt.Errorf("select one tag or chain digest")
	}
	if target.Policy != "" && !catalog.ValidPolicy(target.Policy) {
		return catalog.Snapshot{}, fmt.Errorf("invalid materialization policy %q", target.Policy)
	}
	chain := target.Chain
	if target.Tag != "" {
		var err error
		chain, err = state.ImageChain(target.Tag)
		if err != nil {
			return catalog.Snapshot{}, err
		}
	}
	root, ok := state.SelectRoot(target.Policy, chain)
	if !ok {
		if target.Policy != "" {
			return catalog.Snapshot{}, fmt.Errorf("%w: no ready %s snapshot %s", oci.ErrNotFound, target.Policy, chain)
		}
		return catalog.Snapshot{}, fmt.Errorf("%w: no ready snapshot %s", oci.ErrNotFound, chain)
	}
	return root, nil
}

func (s Service) receipt(snapshot catalog.Snapshot, lease catalog.ViewLease) (Receipt, error) {
	root, inventory, err := s.Roots.Read(snapshot)
	if err != nil {
		return Receipt{}, err
	}
	_, inventoryPath, err := s.Roots.Paths(snapshot.Token)
	if err != nil {
		return Receipt{}, err
	}
	return Receipt{
		Lease: lease, RootPath: root, InventoryPath: inventoryPath, Inventory: snapshot.Inventory,
		Entries: len(inventory.Entries), Mode: "read-only-mount-source",
	}, nil
}

func (s Service) Get(ctx context.Context, token string) (Receipt, error) {
	var result Receipt
	err := s.Catalog.View(ctx, func(tx *catalog.Tx) error {
		lease, snapshot, err := s.active(tx.State, token)
		if err != nil {
			return err
		}
		result, err = s.receipt(snapshot, lease)
		return err
	})
	return result, err
}

func (s Service) active(state catalog.State, token string) (catalog.ViewLease, catalog.Snapshot, error) {
	lease, ok := state.Views[token]
	if !ok || !lease.Active(s.now()) {
		return catalog.ViewLease{}, catalog.Snapshot{}, fmt.Errorf("%w: active view %q", oci.ErrNotFound, token)
	}
	snapshot, ok := state.Root(lease.Policy, lease.Chain)
	if !ok || !Matches(lease, snapshot) {
		return catalog.ViewLease{}, catalog.Snapshot{}, fmt.Errorf("%w: view references different root generation", oci.ErrInvalid)
	}
	return lease, snapshot, nil
}

func Matches(lease catalog.ViewLease, snapshot catalog.Snapshot) bool {
	return lease.Chain == snapshot.Chain && catalog.NormalizePolicy(lease.Policy) == catalog.NormalizePolicy(snapshot.Policy) &&
		lease.SnapshotToken == snapshot.Token && lease.SnapshotGeneration == snapshot.Generation
}

func (s Service) Close(ctx context.Context, token string) (bool, error) {
	released := false
	err := s.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		if _, ok := tx.State.Views[token]; !ok {
			return nil
		}
		delete(tx.State.Views, token)
		if err := tx.Commit(); err != nil {
			return err
		}
		released = true
		return nil
	})
	return released, err
}
