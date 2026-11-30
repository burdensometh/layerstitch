package node

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"layerstitch/catalog"
	"layerstitch/internal/fsx"
	"layerstitch/oci"
	"layerstitch/roots"
	"layerstitch/views"
)

// DiffExportReceipt describes a published single-layer delta layout.
type DiffExportReceipt struct {
	Destination string         `json:"destination"`
	Parent      oci.Digest     `json:"parent"`
	Chain       oci.Digest     `json:"chain"`
	DiffID      oci.Digest     `json:"diffID"`
	Layer       oci.Descriptor `json:"layer"`
	Manifest    oci.Digest     `json:"manifest"`
	Index       oci.Digest     `json:"index"`
	Entries     int            `json:"entries"`
	Whiteouts   int            `json:"whiteouts"`
	Objects     int            `json:"objects"`
	Bytes       int64          `json:"bytes"`
}

// ExportDiff publishes a new OCI layout whose single generated tar layer
// transforms the ready parent root into the ready child root. The pair must
// be adjacent on one image chain. The layer bytes, diffID and manifest digest
// are deterministic for a given pair. The export only reads the catalog and
// roots, and the layout appears by atomic rename, so cancellation or a write
// failure leaves both source roots, leases and the destination untouched.
func (n *Node) ExportDiff(ctx context.Context, from, to views.Target, destination, tag string) (DiffExportReceipt, error) {
	if !oci.SafeName(tag) {
		return DiffExportReceipt{}, fmt.Errorf("invalid export label %q", tag)
	}
	dest, err := fsx.NewDestination(destination)
	if err != nil {
		return DiffExportReceipt{}, err
	}
	if fsx.Within(n.Catalog.Directory, dest) || fsx.Within(dest, n.Catalog.Directory) {
		return DiffExportReceipt{}, fmt.Errorf("export destination overlaps node store")
	}
	var result DiffExportReceipt
	err = n.Catalog.View(ctx, func(tx *catalog.Tx) error {
		parent, err := views.Resolve(tx.State, from)
		if err != nil {
			return err
		}
		child, err := views.Resolve(tx.State, to)
		if err != nil {
			return err
		}
		if !adjacentRoots(parent, child) {
			return fmt.Errorf("roots %s and %s are not adjacent on one image chain", parent.Chain, child.Chain)
		}
		platform, err := chainPlatform(tx.State, child.Chain)
		if err != nil {
			return err
		}
		_, base, err := n.Roots.Read(parent)
		if err != nil {
			return err
		}
		target, next, err := n.Roots.Read(child)
		if err != nil {
			return err
		}
		stage, err := os.MkdirTemp(filepath.Dir(dest), ".layerstitch-diff-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		layerPath := filepath.Join(stage, "layer.tar")
		layer, stats, err := writeDiffLayer(ctx, layerPath, target, base, next)
		if err != nil {
			return err
		}
		image, blobs, err := diffImage(platform, layer)
		if err != nil {
			return err
		}
		if n.BeforeDiffPublish != nil {
			if err := n.BeforeDiffPublish(ctx); err != nil {
				return err
			}
		}
		copyBlob := func(ctx context.Context, d oci.Descriptor, w io.Writer) error {
			switch data, ok := blobs[d.Digest]; {
			case ok:
				_, err := w.Write(data)
				return err
			case d.Digest == layer.Digest:
				return copyDiffLayer(ctx, w, layerPath)
			default:
				return fmt.Errorf("unexpected diff export object %s", d.Digest)
			}
		}
		receipt, err := oci.Export(ctx, dest, []oci.NamedImage{{Name: tag, Image: image}}, copyBlob)
		if err != nil {
			return err
		}
		result = DiffExportReceipt{
			Destination: receipt.Destination, Parent: parent.Chain, Chain: child.Chain,
			DiffID: layer.Digest, Layer: layer, Manifest: image.Manifest.Digest, Index: receipt.Index,
			Entries: stats.Entries, Whiteouts: stats.Whiteouts, Objects: receipt.Objects, Bytes: receipt.Bytes,
		}
		return nil
	})
	return result, err
}

// adjacentRoots reports whether child extends parent by exactly one layer.
// The reserved empty root parents every first layer.
func adjacentRoots(parent, child catalog.Snapshot) bool {
	if child.Chain == parent.Chain {
		return false
	}
	if child.Parent == parent.Chain {
		return true
	}
	return child.Parent == "" && parent.Chain == oci.EmptyChain
}

// chainPlatform finds the platform of a stored image containing the chain.
// Images are considered in digest order so the choice is deterministic.
func chainPlatform(state catalog.State, chain oci.Digest) (oci.Platform, error) {
	keys := make([]oci.Digest, 0, len(state.Images))
	for key := range state.Images {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, key := range keys {
		image := state.Images[key]
		if len(image.Diffs) == 0 {
			if chain == oci.EmptyChain {
				return image.Platform, nil
			}
			continue
		}
		var prefix oci.Digest
		for _, diff := range image.Diffs {
			prefix = oci.Extend(prefix, diff)
			if prefix == chain {
				return image.Platform, nil
			}
		}
	}
	return oci.Platform{}, fmt.Errorf("no stored image records chain %s for a platform", chain)
}

func writeDiffLayer(ctx context.Context, path, root string, parent, child roots.Inventory) (oci.Descriptor, roots.DeltaStats, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return oci.Descriptor{}, roots.DeltaStats{}, err
	}
	hash := sha256.New()
	stats, err := roots.WriteDelta(ctx, io.MultiWriter(f, hash), root, parent, child)
	if err != nil {
		f.Close()
		return oci.Descriptor{}, stats, err
	}
	if err := f.Close(); err != nil {
		return oci.Descriptor{}, stats, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return oci.Descriptor{}, stats, err
	}
	layer := oci.Descriptor{MediaType: oci.TarType, Digest: oci.DigestFromHash(hash.Sum(nil)), Size: info.Size()}
	return layer, stats, nil
}

// diffImage builds the deterministic single-layer image for a delta export
// and returns the generated config and manifest bytes keyed by digest.
func diffImage(platform oci.Platform, layer oci.Descriptor) (oci.Image, map[oci.Digest][]byte, error) {
	configBytes, err := json.Marshal(oci.ImageConfig{
		Platform: platform,
		RootFS:   oci.RootFS{Type: "layers", DiffIDs: []oci.Digest{layer.Digest}},
	})
	if err != nil {
		return oci.Image{}, nil, err
	}
	config := oci.Describe(oci.ConfigType, configBytes)
	manifestBytes, err := json.Marshal(oci.Manifest{
		SchemaVersion: 2, MediaType: oci.ManifestType, Config: config, Layers: []oci.Descriptor{layer},
	})
	if err != nil {
		return oci.Image{}, nil, err
	}
	manifest := oci.Describe(oci.ManifestType, manifestBytes)
	manifest.Platform = &platform
	image := oci.Image{
		Manifest: manifest, Config: config, Layers: []oci.Descriptor{layer},
		Diffs: []oci.Digest{layer.Digest}, Platform: platform,
	}
	if err := image.Validate(); err != nil {
		return oci.Image{}, nil, err
	}
	return image, map[oci.Digest][]byte{config.Digest: configBytes, manifest.Digest: manifestBytes}, nil
}

func copyDiffLayer(ctx context.Context, w io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, fsx.Reader{Context: ctx, Input: f})
	return err
}
