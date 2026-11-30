package node

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"layerstitch/catalog"
	"layerstitch/oci"
)

// StageReceipt describes an image imported for a tag without moving the tag.
// The live binding keeps serving the old root until Promote commits.
type StageReceipt struct {
	Tag            string                   `json:"tag"`
	Staged         catalog.PendingPromotion `json:"staged"`
	Platform       oci.Platform             `json:"platform"`
	Chain          oci.Digest               `json:"chain"`
	Layers         int                      `json:"layers"`
	WrittenObjects int                      `json:"writtenObjects"`
	ReusedObjects  int                      `json:"reusedObjects"`
	WrittenBytes   int64                    `json:"writtenBytes"`
	Ready          bool                     `json:"ready"`
}

// PromoteReceipt is the switch receipt: it names the tag generation that
// actually went live and the ChainID a view can open afterwards.
type PromoteReceipt struct {
	Tag            string             `json:"tag"`
	Binding        catalog.RefBinding `json:"binding"`
	FromGeneration uint64             `json:"fromGeneration"`
	Chain          oci.Digest         `json:"chain"`
	Platform       oci.Platform       `json:"platform"`
}

// importImageClosure verifies and stores the descriptor closure of a resolved
// image, accumulating byte accounting into the receipt.
func (n *Node) importImageClosure(ctx context.Context, tx *catalog.Tx, image oci.Image, metadata map[oci.Digest][]byte, source oci.Source, written *int, reused *int, writtenBytes *int64) error {
	seen := map[oci.Digest]bool{}
	for _, desc := range image.Closure() {
		if seen[desc.Digest] {
			continue
		}
		seen[desc.Digest] = true
		created, err := n.Content.Import(ctx, desc, func() (io.ReadCloser, error) {
			if data, ok := metadata[desc.Digest]; ok {
				return io.NopCloser(bytes.NewReader(data)), nil
			}
			return source.Open(ctx, desc)
		})
		if err != nil {
			return fmt.Errorf("import %s: %w", desc.Digest, err)
		}
		if created {
			*written++
			*writtenBytes += desc.Size
		} else {
			*reused++
		}
	}
	return nil
}

// Stage resolves and stores an image as a pending promotion for a tag. The
// tag's current binding, and therefore every view opened on it, is untouched.
func (n *Node) Stage(ctx context.Context, source oci.Source, from, tag string, platform oci.Platform) (StageReceipt, error) {
	if !oci.SafeName(tag) {
		return StageReceipt{}, fmt.Errorf("invalid target image tag %q", tag)
	}
	image, metadata, err := oci.Resolve(ctx, source, from, platform)
	if err != nil {
		return StageReceipt{}, err
	}
	chain, err := oci.Chain(image.Diffs)
	if err != nil {
		return StageReceipt{}, err
	}
	result := StageReceipt{Tag: tag, Platform: image.Platform, Chain: chain, Layers: len(image.Layers)}
	err = n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		if err := n.importImageClosure(ctx, tx, image, metadata, source, &result.WrittenObjects, &result.ReusedObjects, &result.WrittenBytes); err != nil {
			return err
		}
		var err error
		result.Staged, err = tx.Stage(tag, image)
		if err != nil {
			return err
		}
		_, result.Ready = tx.State.Snapshots[chain]
		return nil
	})
	return result, err
}

// StageLayout stages an image resolved from a local OCI Image Layout.
func (n *Node) StageLayout(ctx context.Context, path, from, tag string, platform oci.Platform) (StageReceipt, error) {
	source, err := n.sourceLayout(path)
	if err != nil {
		return StageReceipt{}, err
	}
	return n.Stage(ctx, source, from, tag, platform)
}

// UnpackStaged applies the layers of the image staged for a tag. The live tag
// continues resolving to the old root while the new root is being built.
func (n *Node) UnpackStaged(ctx context.Context, tag string) (UnpackReceipt, error) {
	return n.unpackTarget(ctx, tag, true)
}

// Promote switches a tag to its fully staged root. The observed tag generation
// must still be current, otherwise the call fails and the catalog is left
// unchanged. Existing view leases keep reading the root they were bound to.
func (n *Node) Promote(ctx context.Context, tag string) (PromoteReceipt, error) {
	var result PromoteReceipt
	err := n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		binding, staged, err := tx.Promote(tag)
		if err != nil {
			return err
		}
		image := tx.State.Images[binding.Manifest]
		chain, err := oci.Chain(image.Diffs)
		if err != nil {
			return err
		}
		result = PromoteReceipt{
			Tag: tag, Binding: binding, FromGeneration: staged.BaseGeneration,
			Chain: chain, Platform: image.Platform,
		}
		return nil
	})
	return result, err
}

// Abort discards a staged promotion without modifying the live tag.
func (n *Node) Abort(ctx context.Context, tag string) (bool, error) {
	var removed bool
	err := n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		var err error
		removed, err = tx.AbortPromotion(tag)
		return err
	})
	return removed, err
}

// PromotionStatus reports the staged candidate for a tag and whether its full
// chain is openable by ChainID.
type PromotionStatus struct {
	Tag           string                   `json:"tag"`
	Staged        catalog.PendingPromotion `json:"staged"`
	Chain         oci.Digest               `json:"chain"`
	Platform      oci.Platform             `json:"platform"`
	Ready         bool                     `json:"ready"`
	MissingPrefix []oci.Digest             `json:"missingPrefix,omitempty"`
}

func (n *Node) PromotionStatus(ctx context.Context, tag string) (PromotionStatus, error) {
	var result PromotionStatus
	err := n.Catalog.View(ctx, func(tx *catalog.Tx) error {
		staged, image, err := tx.State.Promotion(tag)
		if err != nil {
			return err
		}
		chain, err := oci.Chain(image.Diffs)
		if err != nil {
			return err
		}
		result = PromotionStatus{Tag: tag, Staged: staged, Chain: chain, Platform: image.Platform, MissingPrefix: []oci.Digest{}}
		var prefix oci.Digest
		if len(image.Diffs) == 0 {
			_, result.Ready = tx.State.Snapshots[oci.EmptyChain]
			if !result.Ready {
				result.MissingPrefix = append(result.MissingPrefix, oci.EmptyChain)
			}
			return nil
		}
		result.Ready = true
		for _, diff := range image.Diffs {
			prefix = oci.Extend(prefix, diff)
			if _, ok := tx.State.Snapshots[prefix]; !ok {
				result.Ready = false
				result.MissingPrefix = append(result.MissingPrefix, prefix)
			}
		}
		return nil
	})
	return result, err
}

// resolveTargetImage returns the image selected for an unpack operation: the
// staged candidate for the tag when staged is true, otherwise the live binding.
func resolveTargetImage(state catalog.State, tag string, staged bool) (oci.Image, error) {
	if staged {
		_, image, err := state.Promotion(tag)
		return image, err
	}
	_, image, err := state.Image(tag)
	return image, err
}
