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
	Tag   string
	Chain oci.Digest
}

type Receipt struct {
	Lease         catalog.ViewLease `json:"lease"`
	RootPath      string            `json:"rootPath"`
	InventoryPath string            `json:"inventoryPath"`
	Inventory     oci.Digest        `json:"inventoryDigest"`
	Entries       int               `json:"entries"`
	Mode          string            `json:"mode"`
}

// RenewRequest extends an existing view lease. Key is the caller-chosen
// idempotency key for one logical renewal: replaying the same request after a
// crash returns the stored hold without extending it again. IfTerm fences the
// call against newer holds; it is required and matches zero for a legacy v1
// token's first renewal.
type RenewRequest struct {
	Token  string
	TTL    time.Duration
	Key    string
	IfTerm uint64
}

// RenewReceipt reports the resulting hold. Migrated is true exactly when the
// stored record was an original v1 lease and this call performed its migration.
// Extended is false for an idempotent replay of an already recorded renewal.
type RenewReceipt struct {
	Receipt
	Migrated bool `json:"migrated"`
	Extended bool `json:"extended"`
	Replayed bool `json:"replayed"`
}

// CloseRequest releases a view. IfTerm, when non-nil, requires the stored hold
// to still be at that term; a late close carrying a superseded term is rejected
// instead of tearing down the renewed protection. Legacy v1 holds start at
// term zero, so a pointer lets callers fence even that first generation. A nil
// IfTerm keeps the original unfenced Close contract.
type CloseRequest struct {
	Token  string
	IfTerm *uint64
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
		return 0, fmt.Errorf("%w: invalid lease duration or clock", oci.ErrInvalid)
	}
	end := now.Add(ttl).UnixNano()
	if end <= now.UnixNano() {
		return 0, fmt.Errorf("%w: lease expiry is outside the v1 clock range", oci.ErrInvalid)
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
			Token: token, Chain: snapshot.Chain, SnapshotToken: snapshot.Token, SnapshotGeneration: snapshot.Generation,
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

// Renew extends an active lease while keeping it bound to the same physical
// root generation. A legacy v1 record is migrated in place on its first
// renewal; an expired token cannot be revived and produces ErrNotFound.
func (s Service) Renew(ctx context.Context, req RenewRequest) (RenewReceipt, error) {
	if !catalog.ValidViewToken(req.Token) {
		return RenewReceipt{}, fmt.Errorf("%w: invalid view token %q", oci.ErrInvalid, req.Token)
	}
	if !catalog.ValidRenewalKey(req.Key) {
		return RenewReceipt{}, fmt.Errorf("%w: renewal key must be 1..%d printable characters", oci.ErrInvalid, catalog.MaxRenewalKey)
	}
	var result RenewReceipt
	err := s.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		lease, ok := tx.State.Views[req.Token]
		if !ok || !lease.Active(s.now()) {
			// Expired holds are dead: renewal must never restore their liveness.
			return fmt.Errorf("%w: active view %q", oci.ErrNotFound, req.Token)
		}
		snapshot, ok := tx.State.Snapshots[lease.Chain]
		if !ok || !Matches(lease, snapshot) {
			return fmt.Errorf("%w: view references different root generation", oci.ErrInvalid)
		}
		// Idempotent replay takes precedence over term fencing: a retried
		// request resends the IfTerm observed before its first successful run.
		// Returning the stored hold means a retry never extends the lease twice.
		if !lease.Legacy() && lease.RenewalKey == req.Key {
			result.Migrated = false
			result.Extended = false
			result.Replayed = true
			receipt, err := s.receipt(snapshot, lease)
			if err != nil {
				return err
			}
			result.Receipt = receipt
			return nil
		}
		if req.IfTerm != lease.Term {
			return fmt.Errorf("%w: renewal term %d does not match current term %d", oci.ErrConflict, req.IfTerm, lease.Term)
		}
		result.Migrated = lease.Legacy()
		now := s.now()
		end, err := expiry(now, req.TTL)
		if err != nil {
			return err
		}
		lease.Term++
		lease.RenewedNS = now.UnixNano()
		lease.ExpiresNS = end
		lease.RenewalKey = req.Key
		tx.State.Views[req.Token] = lease
		if err := tx.Commit(); err != nil {
			return err
		}
		result.Extended = true
		receipt, err := s.receipt(snapshot, lease)
		if err != nil {
			return err
		}
		result.Receipt = receipt
		return nil
	})
	if err != nil {
		return RenewReceipt{}, err
	}
	return result, nil
}

func Resolve(state catalog.State, target Target) (catalog.Snapshot, error) {
	if (target.Tag == "") == (target.Chain == "") || target.Chain != "" && !target.Chain.Valid() {
		return catalog.Snapshot{}, fmt.Errorf("select one tag or chain digest")
	}
	chain := target.Chain
	if target.Tag != "" {
		var err error
		chain, err = state.ImageChain(target.Tag)
		if err != nil {
			return catalog.Snapshot{}, err
		}
	}
	root, ok := state.Snapshots[chain]
	if !ok {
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
	snapshot, ok := state.Snapshots[lease.Chain]
	if !ok || !Matches(lease, snapshot) {
		return catalog.ViewLease{}, catalog.Snapshot{}, fmt.Errorf("%w: view references different root generation", oci.ErrInvalid)
	}
	return lease, snapshot, nil
}

func Matches(lease catalog.ViewLease, snapshot catalog.Snapshot) bool {
	return lease.Chain == snapshot.Chain && lease.SnapshotToken == snapshot.Token &&
		lease.SnapshotGeneration == snapshot.Generation
}

// Close releases a view. A non-zero IfTerm fences the operation: when the hold
// has since been renewed to a newer term, the stale close is rejected with
// oci.ErrConflict and the renewed protection stays in place.
func (s Service) Close(ctx context.Context, req CloseRequest) (bool, error) {
	if !catalog.ValidViewToken(req.Token) {
		return false, fmt.Errorf("%w: invalid view token %q", oci.ErrInvalid, req.Token)
	}
	released := false
	err := s.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		lease, ok := tx.State.Views[req.Token]
		if !ok {
			return nil
		}
		if req.IfTerm != nil && *req.IfTerm != lease.Term {
			return fmt.Errorf("%w: close term %d does not match current term %d", oci.ErrConflict, *req.IfTerm, lease.Term)
		}
		delete(tx.State.Views, req.Token)
		if err := tx.Commit(); err != nil {
			return err
		}
		released = true
		return nil
	})
	return released, err
}
