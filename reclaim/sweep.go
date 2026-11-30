package reclaim

import (
	"context"
	"fmt"

	"layerstitch/catalog"
	"layerstitch/oci"
)

func (m Manager) sweep(ctx context.Context, tx *catalog.Tx, entries []Deletion, report *Report) error {
	for _, item := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.BeforeDelete != nil {
			if err := m.BeforeDelete(ctx, item); err != nil {
				return fmt.Errorf("before %s %s: %w", item.Kind, item.ID, err)
			}
		}
		applied, err := m.apply(ctx, tx, item)
		if err != nil {
			return fmt.Errorf("apply %s %s: %w", item.Kind, item.ID, err)
		}
		if applied {
			report.Applied = append(report.Applied, item)
			report.RemovedBytes += item.Bytes
		}
		if m.AfterDelete != nil {
			if err := m.AfterDelete(ctx, item); err != nil {
				return fmt.Errorf("after %s %s: %w", item.Kind, item.ID, err)
			}
		}
	}
	return nil
}

func (m Manager) apply(ctx context.Context, tx *catalog.Tx, item Deletion) (bool, error) {
	switch item.Kind {
	case "view":
		delete(tx.State.Views, item.ID)
		return true, tx.Commit()
	case "prepared":
		delete(tx.State.Prepared, item.ID)
		return true, tx.Commit()
	case "image":
		delete(tx.State.Images, oci.Digest(item.ID))
		return true, tx.Commit()
	case "graph":
		delete(tx.State.Graphs, oci.Digest(item.ID))
		return true, tx.Commit()
	case "snapshot":
		root, err := tx.Retire(oci.Digest(item.ID))
		if err != nil {
			return false, err
		}
		if m.AfterRetire != nil {
			if err := m.AfterRetire(ctx, root); err != nil {
				return false, err
			}
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return m.removeRetired(tx, root.Token)
	case "retired":
		return m.removeRetired(tx, item.ID)
	case "orphan-root":
		return m.Roots.Remove(item.ID)
	case "unpack-stage":
		return m.Roots.RemoveStaging(item.ID)
	case "blob":
		return m.Objects.Remove(oci.Digest(item.ID), item.Bytes)
	case "content-stage":
		return m.Objects.RemoveStaging(item.ID)
	default:
		return false, fmt.Errorf("unknown deletion operation %q", item.Kind)
	}
}

func (m Manager) removeRetired(tx *catalog.Tx, token string) (bool, error) {
	for _, root := range tx.State.Snapshots {
		if root.Token == token {
			return false, fmt.Errorf("%w: retired token is still in a ready snapshot", oci.ErrInvalid)
		}
	}
	if _, err := m.Roots.Remove(token); err != nil {
		return false, err
	}
	delete(tx.State.Retired, token)
	return true, tx.Commit()
}
