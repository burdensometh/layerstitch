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

type ImportReceipt struct {
	Binding        catalog.RefBinding `json:"binding"`
	Platform       oci.Platform       `json:"platform"`
	Chain          oci.Digest         `json:"chain"`
	Layers         int                `json:"layers"`
	Selection      oci.Selection      `json:"selection"`
	WrittenObjects int                `json:"writtenObjects"`
	ReusedObjects  int                `json:"reusedObjects"`
	WrittenBytes   int64              `json:"writtenBytes"`
}

func (n *Node) Import(ctx context.Context, source oci.Source, from, tag string, platform oci.Platform, strict bool) (ImportReceipt, error) {
	if !oci.SafeName(tag) {
		return ImportReceipt{}, fmt.Errorf("invalid target image tag %q", tag)
	}
	image, metadata, selection, err := oci.Select(ctx, source, from, platform, strict)
	if err != nil {
		return ImportReceipt{Selection: selection}, err
	}
	target, err := oci.Chain(image.Diffs)
	if err != nil {
		return ImportReceipt{Selection: selection}, err
	}
	result := ImportReceipt{Platform: image.Platform, Chain: target, Layers: len(image.Layers), Selection: selection}
	err = n.Catalog.Update(ctx, func(tx *catalog.Tx) error {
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
				result.WrittenObjects++
				result.WrittenBytes += desc.Size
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

func (n *Node) ImportLayout(ctx context.Context, path, from, tag string, platform oci.Platform, strict bool) (ImportReceipt, error) {
	source, err := n.sourceLayout(path)
	if err != nil {
		return ImportReceipt{}, err
	}
	return n.Import(ctx, source, from, tag, platform, strict)
}
