package node

import (
	"context"
	"errors"
	"fmt"

	"layerstitch/catalog"
	"layerstitch/layers"
	"layerstitch/oci"
)

type LayerReceipt struct {
	Chain             oci.Digest `json:"chain"`
	Parent            oci.Digest `json:"parent,omitempty"`
	DiffID            oci.Digest `json:"diffID,omitempty"`
	Policy            string     `json:"policy"`
	Descriptor        oci.Digest `json:"descriptor,omitempty"`
	Token             string     `json:"dirToken"`
	Inventory         oci.Digest `json:"inventoryDigest"`
	Entries           int        `json:"entries"`
	ExpandedBytes     int64      `json:"expandedBytes"`
	ParentCopiedBytes int64      `json:"parentCopiedBytes"`
	Reused            bool       `json:"reused"`
}

type UnpackReceipt struct {
	Binding catalog.RefBinding `json:"binding"`
	Chain   oci.Digest         `json:"chain"`
	Policy  string             `json:"policy"`
	Built   int                `json:"built"`
	Reused  int                `json:"reused"`
	Layers  []LayerReceipt     `json:"layers"`
}

// Unpack materializes the requested tag under the established policy for its
// ChainID. A store that only holds the epoch policy continues that variant;
// otherwise the historical v1 policy is used.
func (n *Node) Unpack(ctx context.Context, tag string) (UnpackReceipt, error) {
	return n.unpack(ctx, tag, "")
}

// UnpackPolicy materializes the requested tag under one explicit policy. Roots
// for other policies are left untouched, so both variants can coexist.
func (n *Node) UnpackPolicy(ctx context.Context, tag, policy string) (UnpackReceipt, error) {
	if policy != "" && !catalog.ValidPolicy(policy) {
		return UnpackReceipt{}, fmt.Errorf("invalid materialization policy %q", policy)
	}
	return n.unpack(ctx, tag, policy)
}

// Convert materializes the target tag again under a second policy while the
// historical v1 roots, their tokens and any active leases remain in place. The
// logical OCI ChainID is unchanged; only timestamps differ. Running it again
// resumes an interrupted conversion, since each layer reuses an already
// published root for the same policy before building a new one.
func (n *Node) Convert(ctx context.Context, tag, policy string) (UnpackReceipt, error) {
	if !catalog.ValidPolicy(policy) {
		return UnpackReceipt{}, fmt.Errorf("invalid materialization policy %q", policy)
	}
	return n.unpack(ctx, tag, catalog.NormalizePolicy(policy))
}

func (n *Node) unpack(ctx context.Context, tag, requested string) (UnpackReceipt, error) {
	result := UnpackReceipt{Layers: []LayerReceipt{}}
	err := n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		binding, image, err := tx.State.Image(tag)
		if err != nil {
			return err
		}
		result.Binding = binding
		policy := requested
		if policy == "" {
			policy = establishedPolicy(tx.State, image)
		}
		result.Policy = policy
		if len(image.Layers) == 0 {
			part, err := n.unpackLayer(ctx, tx, policy, image.Manifest.Digest, oci.EmptyChain, "", "", oci.Descriptor{})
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
			part, err := n.unpackLayer(ctx, tx, policy, image.Manifest.Digest, chain, parent, diff, desc)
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

// establishedPolicy picks the policy of an in-flight or already published root
// so a resumed operation continues the same variant instead of creating a
// parallel one. A published v1 root wins for compatibility; otherwise the newest
// attempt or root decides.
func establishedPolicy(state catalog.State, image oci.Image) string {
	chain, err := oci.Chain(image.Diffs)
	if err != nil {
		return catalog.PolicyV1
	}
	if root, ok := state.SelectRoot("", chain); ok {
		return catalog.NormalizePolicy(root.Policy)
	}
	policy := ""
	newest := uint64(0)
	for _, item := range state.Prepared {
		if item.Chain != chain || item.Manifest != image.Manifest.Digest {
			continue
		}
		if item.Generation > newest {
			newest, policy = item.Generation, catalog.NormalizePolicy(item.Policy)
		}
	}
	if policy != "" {
		return policy
	}
	return catalog.PolicyV1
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

func (n *Node) unpackLayer(ctx context.Context, tx *catalog.Tx, policy string, manifest, chain, parent, diff oci.Digest, desc oci.Descriptor) (result LayerReceipt, retErr error) {
	result = LayerReceipt{Chain: chain, Parent: parent, DiffID: diff, Policy: policy, Descriptor: desc.Digest}
	var plan layers.Plan
	if desc.Digest != "" {
		reader, err := n.Content.OpenBlob(desc)
		if err != nil {
			return result, err
		}
		plan, err = n.Decoder.Decode(ctx, desc, diff, reader, n.Roots.Scratch())
		closeErr := reader.Close()
		if err := errors.Join(err, closeErr); err != nil {
			if plan.Archive != nil {
				_ = plan.Close()
			}
			return result, err
		}
		defer func() { retErr = errors.Join(retErr, plan.Close()) }()
		result.ExpandedBytes = plan.Expanded
	}
	if prior, ok := tx.State.Root(policy, chain); ok {
		_, inventory, err := n.Roots.Read(prior)
		if err != nil {
			return result, fmt.Errorf("verify existing %s chain %s: %w", policy, chain, err)
		}
		result.Token, result.Inventory, result.Entries, result.Reused = prior.Token, prior.Inventory, len(inventory.Entries), true
		return result, nil
	}
	var previous *catalog.Snapshot
	if parent != "" {
		prior, known := tx.State.Root(policy, parent)
		if !known {
			return result, fmt.Errorf("missing %s prepared predecessor %s", policy, parent)
		}
		previous = &prior
	}
	prepared, err := tx.Prepare(policy, chain, parent, diff, manifest)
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
	return result, nil
}
