package node

import (
	"context"
	"sort"

	"layerstitch/catalog"
	"layerstitch/oci"
	"layerstitch/roots"
)

type MigrateItem struct {
	Chain     oci.Digest `json:"chain"`
	Token     string     `json:"dirToken"`
	Previous  oci.Digest `json:"previousDigest,omitempty"`
	Inventory oci.Digest `json:"inventoryDigest"`
	Entries   int        `json:"entries"`
	Pages     int        `json:"pages"`
	Status    string     `json:"status"`
}

type MigrateReceipt struct {
	DryRun   bool          `json:"dryRun"`
	Migrated int           `json:"migrated"`
	Current  int           `json:"current"`
	Roots    []MigrateItem `json:"roots"`
}

// Migrate republishes historical v1 root inventories in the paged v2
// encoding, one ready root per catalog commit. Each root keeps its directory
// token, snapshot generation and view lease bindings. The pages and header
// are complete on disk before the catalog commits the new digest, and the
// historical file is removed only afterwards, so an interrupted run leaves
// either the complete historical or the complete paged inventory
// authoritative and a retry finishes the remaining roots in place.
func (n *Node) Migrate(ctx context.Context, dry bool) (MigrateReceipt, error) {
	result := MigrateReceipt{DryRun: dry, Roots: []MigrateItem{}}
	run := n.Catalog.Update
	if dry {
		run = n.Catalog.View
	}
	err := run(ctx, func(tx *catalog.Tx) error {
		chains := make([]oci.Digest, 0, len(tx.State.Snapshots))
		for chain := range tx.State.Snapshots {
			chains = append(chains, chain)
		}
		sort.Slice(chains, func(i, j int) bool { return chains[i] < chains[j] })
		for _, chain := range chains {
			if err := ctx.Err(); err != nil {
				return err
			}
			snapshot := tx.State.Snapshots[chain]
			view, err := n.Roots.OpenRoot(snapshot)
			if err != nil {
				return err
			}
			item := MigrateItem{
				Chain: chain, Token: snapshot.Token, Inventory: snapshot.Inventory,
				Entries: len(view.Inventory.Entries),
			}
			if view.Format == roots.InventoryVersion2 {
				item.Pages, item.Status = view.Pages, "current"
				if !dry {
					// Finish the cleanup of an interrupted earlier run.
					if _, err := n.Roots.RemoveLegacy(snapshot.Token); err != nil {
						return err
					}
				}
				result.Current++
				result.Roots = append(result.Roots, item)
				continue
			}
			item.Pages = roots.PageCount(len(view.Inventory.Entries))
			if dry {
				item.Status = "pending"
				result.Roots = append(result.Roots, item)
				continue
			}
			digest, pages, err := n.Roots.PublishPaged(snapshot.Token, view.Inventory)
			if err != nil {
				return err
			}
			ready, err := tx.MigrateRoot(chain, digest)
			if err != nil {
				return err
			}
			if _, err := n.Roots.RemoveLegacy(snapshot.Token); err != nil {
				return err
			}
			item.Previous, item.Inventory, item.Pages, item.Status = snapshot.Inventory, ready.Inventory, pages, "migrated"
			result.Migrated++
			result.Roots = append(result.Roots, item)
		}
		return nil
	})
	return result, err
}
