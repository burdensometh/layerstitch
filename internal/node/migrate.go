package node

import (
	"context"

	"layerstitch/catalog"
	"layerstitch/content"
)

// MigrationReport wraps the content-store migration receipt with the catalog
// generation under which the pass ran. The migration takes the writer lock so
// it is serialized with imports and collection.
type MigrationReport struct {
	Generation uint64 `json:"generation"`
	content.MigrationReport
}

// MigrateObjects moves legacy v1 flat objects into the v2 sharded layout. The
// pass is resumable and idempotent: reopening after an interruption continues
// with the remaining v1 entries, and repeating it creates no additional
// logical objects. Unverified replicas never replace a readable original.
func (n *Node) MigrateObjects(ctx context.Context, dryRun bool) (MigrationReport, error) {
	var result MigrationReport
	run := n.Catalog.Update
	if dryRun {
		run = n.Catalog.View
	}
	err := run(ctx, func(tx *catalog.Tx) error {
		result.Generation = tx.State.Generation
		report, err := n.Content.Migrate(ctx, dryRun)
		if err != nil {
			return err
		}
		result.MigrationReport = report
		return nil
	})
	return result, err
}
