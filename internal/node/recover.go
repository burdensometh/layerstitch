package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"

	"layerstitch/catalog"
	"layerstitch/oci"
)

type RecoveryItem struct {
	Token       string     `json:"token"`
	Chain       oci.Digest `json:"chain"`
	Policy      string     `json:"policy"`
	Disposition string     `json:"disposition"`
	Detail      string     `json:"detail,omitempty"`
	Inventory   oci.Digest `json:"inventory,omitempty"`
}

type RecoveryReport struct {
	DryRun     bool           `json:"dryRun"`
	Generation uint64         `json:"generation"`
	Candidates []RecoveryItem `json:"candidates"`
	Adopted    int            `json:"adopted"`
}

// Recover verifies interrupted roots that completed their directory publication.
// Partial or obsolete attempts remain available for inspection or pruning.
func (n *Node) Recover(ctx context.Context, dry bool) (RecoveryReport, error) {
	result := RecoveryReport{DryRun: dry, Candidates: []RecoveryItem{}}
	run := n.Catalog.Update
	if dry {
		run = n.Catalog.View
	}
	err := run(ctx, func(tx *catalog.Tx) error {
		result.Generation = tx.State.Generation
		items := make([]catalog.PreparedUnpack, 0, len(tx.State.Prepared))
		for _, item := range tx.State.Prepared {
			items = append(items, item)
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].Generation != items[j].Generation {
				return items[i].Generation < items[j].Generation
			}
			return items[i].Token < items[j].Token
		})
		for _, item := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			r := n.recoverOne(ctx, tx, item)
			if r.Disposition == "adoptable" && !dry {
				if _, err := tx.Ready(item, r.Inventory); err != nil {
					return err
				}
				r.Disposition = "adopted"
				result.Adopted++
			}
			result.Candidates = append(result.Candidates, r)
		}
		return nil
	})
	return result, err
}

func (n *Node) recoverOne(ctx context.Context, tx *catalog.Tx, item catalog.PreparedUnpack) RecoveryItem {
	policy := catalog.NormalizePolicy(item.Policy)
	result := RecoveryItem{Token: item.Token, Chain: item.Chain, Policy: policy, Disposition: "obsolete"}
	if _, exists := tx.State.Root(policy, item.Chain); exists {
		result.Detail = "chain has a published root for this policy"
		return result
	}
	if !currentImage(tx.State, item.Manifest) {
		result.Detail = "no current tag points to the attempt's image"
		return result
	}
	result.Disposition = "incomplete"
	if item.Parent != "" {
		parent, exists := tx.State.Root(policy, item.Parent)
		if !exists {
			result.Detail = "parent is not ready for this policy"
			return result
		}
		if _, _, err := n.Roots.Read(parent); err != nil {
			result.Detail = err.Error()
			return result
		}
	}
	if err := n.verifyPreparedLayer(ctx, tx.State.Images[item.Manifest], item); err != nil {
		result.Detail = err.Error()
		return result
	}
	built, err := n.Roots.RecheckPrepared(ctx, item)
	if err != nil {
		result.Detail = err.Error()
		return result
	}
	result.Inventory = built.Inventory
	result.Disposition = "adoptable"
	return result
}

func currentImage(state catalog.State, digest oci.Digest) bool {
	for _, binding := range state.Refs {
		if binding.Manifest == digest {
			return true
		}
	}
	return false
}

func (n *Node) verifyPreparedLayer(ctx context.Context, img oci.Image, item catalog.PreparedUnpack) error {
	if len(img.Layers) == 0 && item.Chain == oci.EmptyChain {
		return nil
	}
	var parent oci.Digest
	for i, diff := range img.Diffs {
		chain := oci.Extend(parent, diff)
		if chain != item.Chain || parent != item.Parent || diff != item.DiffID {
			parent = chain
			continue
		}
		desc := img.Layers[i]
		reader, err := n.Content.OpenBlob(desc)
		if err != nil {
			return err
		}
		plan, err := n.Decoder.Decode(ctx, desc, diff, reader, os.TempDir())
		closeErr := reader.Close()
		if plan.Archive != nil {
			closeErr = errors.Join(closeErr, plan.Close())
		}
		return errors.Join(err, closeErr)
	}
	return fmt.Errorf("prepared chain no longer matches published image")
}

type RootLine struct {
	Chain      oci.Digest `json:"chain"`
	Parent     oci.Digest `json:"parent,omitempty"`
	DiffID     oci.Digest `json:"diffID,omitempty"`
	Policy     string     `json:"policy,omitempty"`
	Descriptor oci.Digest `json:"descriptor,omitempty"`
	Token      string     `json:"dirToken,omitempty"`
	Ready      bool       `json:"ready"`
}

type ChainReport struct {
	Tag        string     `json:"tag"`
	Generation uint64     `json:"generation"`
	Layers     []RootLine `json:"layers"`
}

// Chain describes the ordered relationship between raw OCI and physical roots.
func (n *Node) Chain(ctx context.Context, tag string, deep bool) (ChainReport, error) {
	report := ChainReport{Tag: tag, Layers: []RootLine{}}
	err := n.Catalog.View(ctx, func(tx *catalog.Tx) error {
		_, image, err := tx.State.Image(tag)
		if err != nil {
			return err
		}
		report.Generation = tx.State.Generation
		parent := oci.Digest("")
		for i, diff := range image.Diffs {
			desc := image.Layers[i]
			chain := oci.Extend(parent, diff)
			line := RootLine{Chain: chain, Parent: parent, DiffID: diff, Descriptor: desc.Digest}
			if ready, found := tx.State.SelectRoot("", chain); found {
				line.Token, line.Ready, line.Policy = ready.Token, true, catalog.NormalizePolicy(ready.Policy)
				if deep {
					if _, _, err := n.Roots.Read(ready); err != nil {
						return fmt.Errorf("layer %d ancestor: %w", i, err)
					}
				}
			}
			if deep {
				if err := n.Content.Copy(ctx, desc, io.Discard); err != nil {
					return fmt.Errorf("layer %d descriptor: %w", i, err)
				}
			}
			report.Layers = append(report.Layers, line)
			parent = chain
		}
		if len(image.Diffs) == 0 {
			ready, exists := tx.State.SelectRoot("", oci.EmptyChain)
			if exists && deep {
				if _, _, err := n.Roots.Read(ready); err != nil {
					return err
				}
			}
			line := RootLine{Chain: oci.EmptyChain, Ready: exists, Token: ready.Token}
			if exists {
				line.Policy = catalog.NormalizePolicy(ready.Policy)
			}
			report.Layers = append(report.Layers, line)
		}
		return nil
	})
	return report, err
}
