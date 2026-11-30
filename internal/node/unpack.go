package node

import (
	"context"
	"errors"
	"fmt"
	"io"

	"layerstitch/catalog"
	"layerstitch/layers"
	"layerstitch/oci"
)

type LayerReceipt struct {
	Chain             oci.Digest `json:"chain"`
	Parent            oci.Digest `json:"parent,omitempty"`
	DiffID            oci.Digest `json:"diffID,omitempty"`
	Descriptor        oci.Digest `json:"descriptor,omitempty"`
	Token             string     `json:"dirToken"`
	Inventory         oci.Digest `json:"inventoryDigest"`
	Entries           int        `json:"entries"`
	ExpandedBytes     int64      `json:"expandedBytes"`
	TempDiskBytes     int64      `json:"tempDiskBytes"`
	ExtraReads        int        `json:"extraReads"`
	Streaming         bool       `json:"streaming"`
	ParentCopiedBytes int64      `json:"parentCopiedBytes"`
	Reused            bool       `json:"reused"`
}

type UnpackReceipt struct {
	Binding catalog.RefBinding `json:"binding"`
	Chain   oci.Digest         `json:"chain"`
	Built   int                `json:"built"`
	Reused  int                `json:"reused"`
	Layers  []LayerReceipt     `json:"layers"`
}

func (n *Node) Unpack(ctx context.Context, tag string) (UnpackReceipt, error) {
	result := UnpackReceipt{Layers: []LayerReceipt{}}
	err := n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		binding, image, err := tx.State.Image(tag)
		if err != nil {
			return err
		}
		result.Binding = binding
		if len(image.Layers) == 0 {
			part, err := n.unpackLayer(ctx, tx, image.Manifest.Digest, oci.EmptyChain, "", "", oci.Descriptor{})
			if err != nil {
				return err
			}
			result.append(part)
			return nil
		}
		var parent oci.Digest
		for i, desc := range image.Layers {
			diff := image.Diffs[i]
			chain := oci.Extend(parent, diff)
			part, err := n.unpackLayer(ctx, tx, image.Manifest.Digest, chain, parent, diff, desc)
			if err != nil {
				return fmt.Errorf("layer %d (%s): %w", i, desc.Digest, err)
			}
			result.append(part)
			parent = chain
		}
		return nil
	})
	return result, err
}

func (r *UnpackReceipt) append(item LayerReceipt) {
	r.Layers = append(r.Layers, item)
	r.Chain = item.Chain
	if item.Reused {
		r.Reused++
	} else {
		r.Built++
	}
}

func (n *Node) unpackLayer(ctx context.Context, tx *catalog.Tx, manifest, chain, parent, diff oci.Digest, desc oci.Descriptor) (result LayerReceipt, retErr error) {
	result = LayerReceipt{Chain: chain, Parent: parent, DiffID: diff, Descriptor: desc.Digest}
	var plan layers.Plan
	streaming := false
	if desc.Digest != "" {
		// DecodeStream verifies the compressed digest, the full diffID and the
		// tar entry order in one pass without materializing the expanded tar.
		// File bytes are replayed later straight from the stored OCI blob, so a
		// ready chain still pays the verification read but writes no scratch.
		open := func() (io.ReadCloser, error) { return n.Content.OpenBlob(desc) }
		var err error
		plan, err = n.Decoder.DecodeStream(ctx, desc, diff, open)
		if err != nil {
			return result, err
		}
		defer func() { retErr = errors.Join(retErr, plan.Close()) }()
		streaming = plan.Streaming()
		result.ExpandedBytes = plan.Expanded
	}
	if prior, ok := tx.State.Snapshots[chain]; ok {
		_, inventory, err := n.Roots.Read(prior)
		if err != nil {
			return result, fmt.Errorf("verify existing chain %s: %w", chain, err)
		}
		result.Token, result.Inventory, result.Entries, result.Reused = prior.Token, prior.Inventory, len(inventory.Entries), true
		return result, nil
	}
	var previous *catalog.Snapshot
	if parent != "" {
		prior, known := tx.State.Snapshots[parent]
		if !known {
			return result, fmt.Errorf("missing prepared predecessor %s", parent)
		}
		previous = &prior
	}
	prepared, err := tx.Prepare(chain, parent, diff, manifest)
	if err != nil {
		return result, err
	}
	built, err := n.Roots.Build(ctx, prepared, previous, plan)
	if err != nil {
		return result, err
	}
	ready, err := tx.Ready(prepared, built.Inventory)
	if err != nil {
		return result, err
	}
	result.Token, result.Inventory, result.Entries, result.ParentCopiedBytes = ready.Token, ready.Inventory, built.Entries, built.CopiedBytes
	result.Streaming = streaming
	result.TempDiskBytes = built.TempBytes
	result.ExtraReads = built.ExtraReads
	return result, nil
}
