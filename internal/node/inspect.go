package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"layerstitch/catalog"
	"layerstitch/oci"
	"layerstitch/roots"
	"layerstitch/views"
)

type TagSummary struct {
	Binding  catalog.RefBinding `json:"binding"`
	Platform oci.Platform       `json:"platform"`
	Chain    oci.Digest         `json:"chain"`
	Layers   int                `json:"layers"`
	Ready    bool               `json:"ready"`
	Staged   *StagedSummary     `json:"staged,omitempty"`
}

// StagedSummary describes the candidate waiting to replace a tag's root.
type StagedSummary struct {
	Manifest       oci.Digest `json:"manifest"`
	BaseGeneration uint64     `json:"baseGeneration"`
	Chain          oci.Digest `json:"chain"`
	Ready          bool       `json:"ready"`
}

type Status struct {
	Version     int                   `json:"version"`
	Generation  uint64                `json:"generation"`
	Tags        []TagSummary          `json:"tags"`
	Snapshots   int                   `json:"snapshots"`
	Prepared    int                   `json:"prepared"`
	Retired     int                   `json:"retired"`
	Promotions  int                   `json:"promotions"`
	StoredBlobs int                   `json:"storedBlobs"`
	StoredBytes int64                 `json:"storedBytes"`
	Views       []catalog.ViewLease   `json:"views"`
	Pins        map[string]oci.Digest `json:"pins"`
}

func (n *Node) Status(ctx context.Context) (Status, error) {
	s := Status{Tags: []TagSummary{}, Views: []catalog.ViewLease{}}
	err := n.Catalog.View(ctx, func(tx *catalog.Tx) error {
		state := tx.State
		s.Version, s.Generation = state.Version, state.Generation
		s.Snapshots, s.Prepared, s.Retired = len(state.Snapshots), len(state.Prepared), len(state.Retired)
		s.Promotions, s.Pins = len(state.Promotions), state.Pins
		for _, tag := range state.Tags() {
			binding, image, _ := state.Image(tag)
			chain, err := oci.Chain(image.Diffs)
			if err != nil {
				return err
			}
			_, ready := state.Snapshots[chain]
			summary := TagSummary{Binding: binding, Platform: image.Platform, Chain: chain, Layers: len(image.Layers), Ready: ready}
			if staged, ok := state.Promotions[tag]; ok {
				candidate := state.Images[staged.Manifest]
				stagedChain, err := oci.Chain(candidate.Diffs)
				if err != nil {
					return err
				}
				_, stagedReady := state.Snapshots[stagedChain]
				summary.Staged = &StagedSummary{
					Manifest: staged.Manifest, BaseGeneration: staged.BaseGeneration,
					Chain: stagedChain, Ready: stagedReady,
				}
			}
			s.Tags = append(s.Tags, summary)
		}
		for _, lease := range state.Views {
			s.Views = append(s.Views, lease)
		}
		sort.Slice(s.Views, func(i, j int) bool { return s.Views[i].Token < s.Views[j].Token })
		objects, err := n.Content.List(ctx)
		if err != nil {
			return err
		}
		s.StoredBlobs = len(objects)
		for _, object := range objects {
			s.StoredBytes += object.Bytes
		}
		return nil
	})
	return s, err
}

type Inspection struct {
	Snapshot  catalog.Snapshot `json:"snapshot"`
	Inventory roots.Inventory  `json:"inventory"`
	Verified  bool             `json:"verified"`
}

func (n *Node) Inspect(ctx context.Context, target views.Target, deep bool) (Inspection, error) {
	var result Inspection
	err := n.Catalog.View(ctx, func(tx *catalog.Tx) error {
		snapshot, err := views.Resolve(tx.State, target)
		if err != nil {
			return err
		}
		root, inventory, err := n.Roots.Read(snapshot)
		if err != nil {
			return err
		}
		result = Inspection{Snapshot: snapshot, Inventory: inventory}
		if !deep {
			return nil
		}
		actual, err := roots.Scan(ctx, root)
		if err != nil {
			return err
		}
		bytes, err := json.Marshal(actual)
		if err != nil {
			return err
		}
		if roots.InventoryDigest(bytes) != snapshot.Inventory {
			return fmt.Errorf("%w: actual root differs from inventory", oci.ErrInvalid)
		}
		result.Verified = true
		return nil
	})
	return result, err
}

type VerifyReport struct {
	Tag     string     `json:"tag"`
	Objects int        `json:"objects"`
	Bytes   int64      `json:"bytes"`
	Chain   oci.Digest `json:"chain"`
}

func (n *Node) VerifyImage(ctx context.Context, tag string) (VerifyReport, error) {
	result := VerifyReport{Tag: tag}
	err := n.Catalog.View(ctx, func(tx *catalog.Tx) error {
		_, img, err := tx.State.Image(tag)
		if err != nil {
			return err
		}
		result.Chain, err = oci.Chain(img.Diffs)
		if err != nil {
			return err
		}
		var manifest, config bytes.Buffer
		seen := map[oci.Digest]bool{}
		for _, desc := range img.Closure() {
			if seen[desc.Digest] {
				continue
			}
			seen[desc.Digest] = true
			var out io.Writer = io.Discard
			switch desc.Digest {
			case img.Manifest.Digest:
				out = &manifest
			case img.Config.Digest:
				out = &config
			}
			if err := n.Content.Copy(ctx, desc, out); err != nil {
				return fmt.Errorf("verify %s: %w", desc.Digest, err)
			}
			result.Objects++
			result.Bytes += desc.Size
		}
		m, err := oci.DecodeManifest(manifest.Bytes())
		if err != nil {
			return err
		}
		c, err := oci.DecodeConfig(config.Bytes(), len(m.Layers))
		if err != nil {
			return err
		}
		if !sameDescriptor(m.Config, img.Config) || len(m.Layers) != len(img.Layers) || c.Platform != img.Platform {
			return fmt.Errorf("%w: catalog manifest bindings differ", oci.ErrInvalid)
		}
		for i, d := range m.Layers {
			if !sameDescriptor(d, img.Layers[i]) || c.RootFS.DiffIDs[i] != img.Diffs[i] {
				return fmt.Errorf("%w: catalog layer binding differs at index %d", oci.ErrInvalid, i)
			}
		}
		return nil
	})
	return result, err
}

func sameDescriptor(a, b oci.Descriptor) bool {
	return a.Digest == b.Digest && a.Size == b.Size && a.MediaType == b.MediaType
}
