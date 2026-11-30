package node

import (
	"context"

	"layerstitch/catalog"
	"layerstitch/roots"
	"layerstitch/views"
)

func (n *Node) Compare(ctx context.Context, left, right views.Target) (roots.Delta, error) {
	var delta roots.Delta
	err := n.Catalog.View(ctx, func(tx *catalog.Tx) error {
		from, err := views.Resolve(tx.State, left)
		if err != nil {
			return err
		}
		to, err := views.Resolve(tx.State, right)
		if err != nil {
			return err
		}
		_, a, err := n.Roots.Read(from)
		if err != nil {
			return err
		}
		_, b, err := n.Roots.Read(to)
		if err != nil {
			return err
		}
		delta, err = roots.Compare(ctx, a, b, from.Inventory, to.Inventory)
		if err != nil {
			return err
		}
		return delta.ValidateIdentity(from.Inventory, to.Inventory)
	})
	return delta, err
}
