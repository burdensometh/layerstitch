package node

import (
	"context"
	"errors"
	"fmt"

	"layerstitch/catalog"
	"layerstitch/layers"
	"layerstitch/oci"
)

type LinkLayer struct {
	Index      int               `json:"index"`
	DiffID     oci.Digest        `json:"diffID,omitempty"`
	Descriptor oci.Digest        `json:"descriptor,omitempty"`
	Links      []layers.HardLink `json:"links"`
}

type LinkReport struct {
	Tag    string      `json:"tag"`
	Chain  oci.Digest  `json:"chain"`
	Layers []LinkLayer `json:"layers"`
}

// Links decodes the image layers and explains each hard link's grouping
// without constructing a root. A linking entry that names a later regular
// file of its own layer resolves to that file instead of the archive path.
func (n *Node) Links(ctx context.Context, tag string) (LinkReport, error) {
	report := LinkReport{Tag: tag, Layers: []LinkLayer{}}
	err := n.Catalog.View(ctx, func(tx *catalog.Tx) error {
		_, image, err := tx.State.Image(tag)
		if err != nil {
			return err
		}
		report.Chain, err = oci.Chain(image.Diffs)
		if err != nil {
			return err
		}
		for i, desc := range image.Layers {
			if err := ctx.Err(); err != nil {
				return err
			}
			diff := image.Diffs[i]
			reader, err := n.Content.OpenBlob(desc)
			if err != nil {
				return err
			}
			plan, decodeErr := n.Decoder.Decode(ctx, desc, diff, reader, n.Roots.Scratch())
			closeErr := reader.Close()
			if plan.Archive != nil {
				closeErr = errors.Join(closeErr, plan.Close())
			}
			if err := errors.Join(decodeErr, closeErr); err != nil {
				return fmt.Errorf("layer %d: %w", i, err)
			}
			item := LinkLayer{Index: i, DiffID: diff, Descriptor: desc.Digest, Links: plan.HardLinks()}
			report.Layers = append(report.Layers, item)
		}
		return nil
	})
	return report, err
}
