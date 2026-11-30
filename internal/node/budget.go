package node

import (
	"context"
	"fmt"
	"time"

	"layerstitch/catalog"
	"layerstitch/oci"
)

// EvictedRoot records one ready snapshot released under budget pressure.
type EvictedRoot struct {
	Chain oci.Digest `json:"chain"`
	Token string     `json:"dirToken"`
	Bytes int64      `json:"bytes"`
}

// BudgetReport describes one materialized-root budget enforcement pass.
type BudgetReport struct {
	Limit     int64         `json:"limitBytes"`
	Before    int64         `json:"beforeBytes"`
	After     int64         `json:"afterBytes"`
	Shortfall int64         `json:"shortfallBytes,omitempty"`
	Evicted   []EvictedRoot `json:"evicted"`
}

func (n *Node) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

// enforceBudget releases the earliest-ready evictable leaf roots until the
// materialized charge fits the configured budget. The chain being published,
// pinned chains, and chains bound to an active view, plus all their
// ancestors, are retained. OCI objects and image bindings are never touched,
// so every tag stays exportable and can be unpacked again later.
func (n *Node) enforceBudget(ctx context.Context, tx *catalog.Tx, protect oci.Digest) (BudgetReport, error) {
	report := BudgetReport{Limit: n.RootBudget, Evicted: []EvictedRoot{}}
	charge := map[oci.Digest]int64{}
	var total int64
	for chain, snapshot := range tx.State.Snapshots {
		_, inventory, err := n.Roots.Read(snapshot)
		if err != nil {
			return report, fmt.Errorf("charge root %s: %w", chain, err)
		}
		charge[chain] = inventory.LogicalBytes()
		total += charge[chain]
	}
	report.Before = total
	keep := protectedRoots(tx.State, protect, n.now())
	for total > n.RootBudget {
		victim, ok := evictableLeaf(tx.State, keep)
		if !ok {
			break
		}
		snapshot := tx.State.Snapshots[victim]
		if err := n.evict(ctx, tx, snapshot); err != nil {
			report.After = total
			return report, err
		}
		total -= charge[victim]
		report.Evicted = append(report.Evicted, EvictedRoot{Chain: victim, Token: snapshot.Token, Bytes: charge[victim]})
	}
	report.After = total
	if total > n.RootBudget {
		report.Shortfall = total - n.RootBudget
	}
	return report, nil
}

// protectedRoots marks the given chain and every pinned or actively viewed
// chain together with their ancestry: a root depended on by a retained
// descendant must be kept.
func protectedRoots(state catalog.State, protect oci.Digest, now time.Time) map[oci.Digest]bool {
	keep := map[oci.Digest]bool{}
	mark := func(chain oci.Digest) {
		for count := 0; chain != "" && count < oci.MaxLayers && !keep[chain]; count++ {
			keep[chain] = true
			chain = state.Snapshots[chain].Parent
		}
	}
	mark(protect)
	for _, chain := range state.Pins {
		mark(chain)
	}
	for _, lease := range state.Views {
		if lease.Active(now) {
			mark(lease.Chain)
		}
	}
	return keep
}

// evictableLeaf selects the earliest-ready leaf snapshot that no retained
// view, pin, or descendant depends on.
func evictableLeaf(state catalog.State, keep map[oci.Digest]bool) (oci.Digest, bool) {
	children := map[oci.Digest]bool{}
	for _, snapshot := range state.Snapshots {
		if snapshot.Parent != "" {
			children[snapshot.Parent] = true
		}
	}
	var victim oci.Digest
	var generation uint64
	found := false
	for chain, snapshot := range state.Snapshots {
		if keep[chain] || children[chain] {
			continue
		}
		if !found || snapshot.Generation < generation || snapshot.Generation == generation && chain < victim {
			victim, generation, found = chain, snapshot.Generation, true
		}
	}
	return victim, found
}

// evict retires one ready snapshot and removes its directory token through
// the same committed lifecycle as collection, so the old directory
// generation can never be adopted or claimed again.
func (n *Node) evict(ctx context.Context, tx *catalog.Tx, snapshot catalog.Snapshot) error {
	retired, err := tx.Retire(snapshot.Chain)
	if err != nil {
		return err
	}
	if n.AfterRetire != nil {
		if err := n.AfterRetire(ctx, retired); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, ready := range tx.State.Snapshots {
		if ready.Token == retired.Token {
			return fmt.Errorf("%w: retired token is still in a ready snapshot", oci.ErrInvalid)
		}
	}
	if _, err := n.Roots.Remove(retired.Token); err != nil {
		return err
	}
	delete(tx.State.Retired, retired.Token)
	return tx.Commit()
}
