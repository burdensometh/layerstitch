// Package node coordinates product operations across the persistent modules.
package node

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"layerstitch/catalog"
	"layerstitch/content"
	"layerstitch/internal/fsx"
	"layerstitch/layers"
	"layerstitch/oci"
	"layerstitch/reclaim"
	"layerstitch/roots"
	"layerstitch/views"
)

type Limits struct {
	MaxBlob     int64 `json:"maxBlobBytes"`
	MaxExpanded int64 `json:"maxExpandedLayerBytes"`
}

type Node struct {
	Catalog      catalog.Repository
	Content      content.Store
	Roots        roots.Store
	Decoder      layers.Decoder
	Now          func() time.Time
	BeforeLease  func(context.Context, catalog.Snapshot) error
	BeforeDelete func(context.Context, reclaim.Deletion) error
	AfterRetire  func(context.Context, catalog.Snapshot) error
	AfterDelete  func(context.Context, reclaim.Deletion) error
}

func Open(dir string, limits Limits) (*Node, error) {
	if dir == "" || limits.MaxExpanded < 0 || limits.MaxExpanded > 1<<40 {
		return nil, fmt.Errorf("invalid store path or expanded layer limit")
	}
	repo, err := catalog.Open(dir)
	if err != nil {
		return nil, err
	}
	objects, err := content.Open(repo.Directory, limits.MaxBlob)
	if err != nil {
		return nil, err
	}
	store, err := roots.Open(repo.Directory)
	if err != nil {
		return nil, err
	}
	return &Node{Catalog: repo, Content: objects, Roots: store, Decoder: layers.Decoder{MaxExpanded: limits.MaxExpanded}}, nil
}

type FallbackObject struct {
	Digest oci.Digest `json:"digest"`
	Source int        `json:"source"`
	Bytes  int64      `json:"bytes"`
}

type ImportReceipt struct {
	Binding         catalog.RefBinding `json:"binding"`
	Platform        oci.Platform       `json:"platform"`
	Chain           oci.Digest         `json:"chain"`
	Layers          int                `json:"layers"`
	WrittenObjects  int                `json:"writtenObjects"`
	ReusedObjects   int                `json:"reusedObjects"`
	WrittenBytes    int64              `json:"writtenBytes"`
	MirrorObjects   int                `json:"mirrorObjects"`
	MirrorBytes     int64              `json:"mirrorBytes"`
	MirroredObjects []FallbackObject   `json:"mirroredObjects"`
}

// Import selects an image from one source and completes it without mirrors.
func (n *Node) Import(ctx context.Context, source oci.Source, from, tag string, platform oci.Platform) (ImportReceipt, error) {
	return n.ImportSources(ctx, []oci.Source{source}, from, tag, platform)
}

// ImportSources selects one image using only the first source for reference
// lookup, then completes the selected closure from later sources by digest.
// A later source is never asked to resolve a tag or digest entry, so a mirror
// whose same-named tag points at a different image cannot change the selection.
// Each fallback read starts a fresh object read and is verified against the
// digest chosen by the primary source.
func (n *Node) ImportSources(ctx context.Context, sources []oci.Source, from, tag string, platform oci.Platform) (ImportReceipt, error) {
	if !oci.SafeName(tag) {
		return ImportReceipt{}, fmt.Errorf("invalid target image tag %q", tag)
	}
	resolved, err := oci.ResolveSources(ctx, sources, from, platform)
	if err != nil {
		return ImportReceipt{}, err
	}
	image := resolved.Image
	target, err := oci.Chain(image.Diffs)
	if err != nil {
		return ImportReceipt{}, err
	}
	result := ImportReceipt{
		Platform: image.Platform, Chain: target, Layers: len(image.Layers), MirroredObjects: []FallbackObject{},
	}
	err = n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		seen := map[oci.Digest]bool{}
		for _, desc := range image.Closure() {
			if seen[desc.Digest] {
				continue
			}
			seen[desc.Digest] = true
			created, source, err := n.Content.ImportFrom(ctx, desc, n.candidates(ctx, sources, resolved, desc))
			if err != nil {
				return fmt.Errorf("import %s: %w", desc.Digest, err)
			}
			if created {
				result.WrittenObjects++
				result.WrittenBytes += desc.Size
				if source > 0 {
					result.MirrorObjects++
					result.MirrorBytes += desc.Size
					result.MirroredObjects = append(result.MirroredObjects, FallbackObject{Digest: desc.Digest, Source: source, Bytes: desc.Size})
				}
			} else {
				result.ReusedObjects++
			}
		}
		var err error
		result.Binding, err = tx.Bind(tag, image)
		return err
	})
	return result, err
}

func (n *Node) candidates(ctx context.Context, sources []oci.Source, resolved oci.Resolved, desc oci.Descriptor) []content.Opener {
	openers := make([]content.Opener, 0, len(sources))
	for index, source := range sources {
		index, source := index, source
		openers = append(openers, func() (io.ReadCloser, error) {
			if data, ok := resolved.Metadata[desc.Digest]; ok && resolved.Origins[desc.Digest] == index {
				return io.NopCloser(bytes.NewReader(data)), nil
			}
			return source.Open(ctx, desc)
		})
	}
	return openers
}

func (n *Node) Export(ctx context.Context, destination string, tags []string) (oci.ExportReceipt, error) {
	dest, err := fsx.NewDestination(destination)
	if err != nil {
		return oci.ExportReceipt{}, err
	}
	if fsx.Within(n.Catalog.Directory, dest) || fsx.Within(dest, n.Catalog.Directory) {
		return oci.ExportReceipt{}, fmt.Errorf("export destination overlaps node store")
	}
	var result oci.ExportReceipt
	err = n.Catalog.View(ctx, func(tx *catalog.Tx) error {
		if len(tags) == 0 {
			tags = tx.State.Tags()
		}
		images := make([]oci.NamedImage, 0, len(tags))
		for _, tag := range tags {
			_, image, err := tx.State.Image(tag)
			if err != nil {
				return err
			}
			images = append(images, oci.NamedImage{Name: tag, Image: image})
		}
		var err error
		result, err = oci.Export(ctx, dest, images, n.Content.Copy)
		return err
	})
	return result, err
}

func (n *Node) Untag(ctx context.Context, tag string) (bool, error) {
	var removed bool
	err := n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		var err error
		removed, err = tx.Forget(tag)
		return err
	})
	return removed, err
}

func (n *Node) Pin(ctx context.Context, name string, target views.Target) error {
	return n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		root, err := views.Resolve(tx.State, target)
		if err != nil {
			return err
		}
		return tx.Pin(name, root.Chain)
	})
}

func (n *Node) Unpin(ctx context.Context, name string) (bool, error) {
	var removed bool
	err := n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
		var err error
		removed, err = tx.Unpin(name)
		return err
	})
	return removed, err
}

func (n *Node) ViewService() views.Service {
	return views.Service{Catalog: n.Catalog, Roots: n.Roots, Now: n.Now, BeforeLease: n.BeforeLease}
}

func (n *Node) Collector() reclaim.Manager {
	return reclaim.Manager{
		Catalog: n.Catalog, Objects: n.Content, Roots: n.Roots, Now: n.Now,
		BeforeDelete: n.BeforeDelete, AfterDelete: n.AfterDelete,
		AfterRetire: n.AfterRetire,
	}
}

func (n *Node) sourceLayout(path string) (oci.Layout, error) {
	abs, err := filepath.EvalSymlinks(path)
	if err != nil {
		return oci.Layout{}, err
	}
	abs, err = filepath.Abs(abs)
	if err != nil {
		return oci.Layout{}, err
	}
	if fsx.Within(n.Catalog.Directory, abs) || fsx.Within(abs, n.Catalog.Directory) {
		return oci.Layout{}, fmt.Errorf("source layout must be disjoint from node store")
	}
	return oci.OpenLayout(abs)
}

func (n *Node) ImportLayout(ctx context.Context, path, from, tag string, platform oci.Platform) (ImportReceipt, error) {
	source, err := n.sourceLayout(path)
	if err != nil {
		return ImportReceipt{}, err
	}
	return n.Import(ctx, source, from, tag, platform)
}

// ImportLayouts selects from the first layout and falls back to the later
// layouts by digest, never by tag. All layouts must be disjoint from the store.
func (n *Node) ImportLayouts(ctx context.Context, paths []string, from, tag string, platform oci.Platform) (ImportReceipt, error) {
	if len(paths) == 0 {
		return ImportReceipt{}, fmt.Errorf("import requires at least one local layout")
	}
	sources := make([]oci.Source, 0, len(paths))
	for _, path := range paths {
		source, err := n.sourceLayout(path)
		if err != nil {
			return ImportReceipt{}, err
		}
		sources = append(sources, source)
	}
	return n.ImportSources(ctx, sources, from, tag, platform)
}
