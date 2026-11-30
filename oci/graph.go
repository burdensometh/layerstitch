package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Graph is a complete OCI object graph rooted at a single top-level index or
// manifest descriptor. Objects holds every reachable descriptor in traversal
// order with duplicate digests collapsed, and Images holds the recognized
// Linux leaf images. Object bytes are not part of the graph record; they live
// in the content store and remain byte-identical to their source encodings.
type Graph struct {
	Top     Descriptor   `json:"top"`
	Objects []Descriptor `json:"objects"`
	Images  []Image      `json:"images"`
}

func (g Graph) Validate() error {
	if err := g.Top.Validate(); err != nil {
		return err
	}
	if g.Top.MediaType != IndexType && g.Top.MediaType != ManifestType {
		return fmt.Errorf("%w: graph root has unsupported media type %q", ErrInvalid, g.Top.MediaType)
	}
	if len(g.Objects) == 0 || len(g.Objects) > maxVisitedDescriptors {
		return fmt.Errorf("%w: graph object count", ErrInvalid)
	}
	seen := make(map[Digest]Descriptor, len(g.Objects))
	for _, desc := range g.Objects {
		if err := desc.Validate(); err != nil {
			return err
		}
		if previous, exists := seen[desc.Digest]; exists {
			if previous.Size != desc.Size || kindsConflict(previous.MediaType, desc.MediaType) {
				return fmt.Errorf("%w: conflicting graph descriptors for %s", ErrInvalid, desc.Digest)
			}
			continue
		}
		seen[desc.Digest] = desc
	}
	top, exists := seen[g.Top.Digest]
	if !exists || top.Size != g.Top.Size || kindsConflict(top.MediaType, g.Top.MediaType) {
		return fmt.Errorf("%w: graph root %s is not part of its object closure", ErrInvalid, g.Top.Digest)
	}
	images := map[Digest]bool{}
	for _, image := range g.Images {
		if err := image.Validate(); err != nil {
			return err
		}
		if images[image.Manifest.Digest] {
			return fmt.Errorf("%w: duplicate graph image %s", ErrInvalid, image.Manifest.Digest)
		}
		images[image.Manifest.Digest] = true
		for _, desc := range image.Closure() {
			known, exists := seen[desc.Digest]
			if !exists || known.Size != desc.Size || kindsConflict(known.MediaType, desc.MediaType) {
				return fmt.Errorf("%w: image object %s is not part of the graph closure", ErrInvalid, desc.Digest)
			}
		}
	}
	return nil
}

// Platforms reports the distinct platforms in selection (traversal) order.
func (g Graph) Platforms() []Platform {
	platforms := make([]Platform, 0, len(g.Images))
	seen := map[Platform]bool{}
	for _, image := range g.Images {
		if !seen[image.Platform] {
			seen[image.Platform] = true
			platforms = append(platforms, image.Platform)
		}
	}
	return platforms
}

// ResolveGraph expands the complete object graph starting at ref. Unlike
// Resolve, no platform selection is applied: every nested index is preserved,
// every recognized Linux leaf is recorded, and unknown media types remain in
// the closure as opaque objects.
func ResolveGraph(ctx context.Context, source Source, ref string) (Graph, map[Digest][]byte, error) {
	entry, err := source.Entry(ctx, ref)
	if err != nil {
		return Graph{}, nil, err
	}
	if entry.MediaType != IndexType && entry.MediaType != ManifestType {
		return Graph{}, nil, fmt.Errorf("%w: graph root %q", ErrUnsupported, entry.MediaType)
	}
	r := &graphResolver{
		source: source, metadata: map[Digest][]byte{}, known: map[Digest]Descriptor{},
		objects: []Descriptor{}, images: []Image{}, imageSeen: map[Digest]bool{},
		done: map[Digest]bool{}, active: map[Digest]bool{},
	}
	if err := r.visit(ctx, entry, 0); err != nil {
		return Graph{}, nil, err
	}
	graph := Graph{Top: entry, Objects: r.objects, Images: r.images}
	if err := graph.Validate(); err != nil {
		return Graph{}, nil, err
	}
	return graph, r.metadata, nil
}

// ResolveAll is an alias for ResolveGraph.
func ResolveAll(ctx context.Context, source Source, ref string) (Graph, map[Digest][]byte, error) {
	return ResolveGraph(ctx, source, ref)
}

type graphResolver struct {
	source        Source
	metadata      map[Digest][]byte
	metadataBytes int64
	known         map[Digest]Descriptor
	objects       []Descriptor
	images        []Image
	imageSeen     map[Digest]bool
	done          map[Digest]bool
	active        map[Digest]bool
	visits        int
}

func (r *graphResolver) read(ctx context.Context, d Descriptor) ([]byte, error) {
	if data, known := r.metadata[d.Digest]; known {
		return data, Match(d, data)
	}
	if d.Size > MaxMetadata {
		return nil, fmt.Errorf("%w: descriptor %s metadata too large", ErrInvalid, d.Digest)
	}
	if d.Size+r.metadataBytes > 64<<20 {
		return nil, fmt.Errorf("%w: graph resolver metadata budget exceeded", ErrInvalid)
	}
	reader, err := r.source.Open(ctx, d)
	if err != nil {
		return nil, err
	}
	data, readErr := ReadMetadata(reader)
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, err
	}
	if err := Match(d, data); err != nil {
		return nil, err
	}
	r.metadata[d.Digest] = data
	r.metadataBytes += int64(len(data))
	return data, nil
}

// record collapses duplicate digests while keeping the first descriptor in
// traversal order. Structural media type conflicts make the graph invalid.
func (r *graphResolver) record(d Descriptor) (bool, error) {
	if err := d.Validate(); err != nil {
		return false, err
	}
	if previous, exists := r.known[d.Digest]; exists {
		if previous.Size != d.Size || kindsConflict(previous.MediaType, d.MediaType) {
			return false, fmt.Errorf("%w: conflicting graph descriptors for %s", ErrInvalid, d.Digest)
		}
		return false, nil
	}
	r.known[d.Digest] = d
	r.objects = append(r.objects, d)
	return true, nil
}

func (r *graphResolver) visit(ctx context.Context, d Descriptor, depth int) error {
	r.visits++
	if r.visits > maxVisitedDescriptors || depth > maxIndexDepth {
		return fmt.Errorf("%w: graph traversal limit or cycle", ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Unknown index members remain in the closure as opaque, descriptor-addressed
	// objects. Their bytes are verified when stored, but they are not traversed.
	if d.MediaType != IndexType && d.MediaType != ManifestType {
		_, err := r.record(d)
		return err
	}
	// The source may be a DAG: the same manifest can appear under several
	// indexes. Traverse each digest once while keeping first-seen order.
	if r.done[d.Digest] {
		return nil
	}
	if r.active[d.Digest] {
		return fmt.Errorf("%w: graph cycle through %s", ErrInvalid, d.Digest)
	}
	data, err := r.read(ctx, d)
	if err != nil {
		return fmt.Errorf("read %s: %w", d.Digest, err)
	}
	r.active[d.Digest] = true
	defer delete(r.active, d.Digest)
	if d.MediaType == ManifestType {
		if _, err := r.record(d); err != nil {
			return err
		}
		if err := r.manifest(ctx, d, data); err != nil {
			return err
		}
		r.done[d.Digest] = true
		return nil
	}
	index, err := DecodeIndex(data)
	if err != nil {
		return err
	}
	if _, err := r.record(d); err != nil {
		return err
	}
	for _, child := range index.Manifests {
		if err := r.visit(ctx, child, depth+1); err != nil {
			return fmt.Errorf("index member %s: %w", child.Digest, err)
		}
	}
	r.done[d.Digest] = true
	return nil
}

func (r *graphResolver) manifest(ctx context.Context, d Descriptor, data []byte) error {
	manifest, err := DecodeManifest(data)
	if err != nil {
		return err
	}
	if _, err := r.record(manifest.Config); err != nil {
		return err
	}
	for _, layer := range manifest.Layers {
		if _, err := r.record(layer); err != nil {
			return err
		}
	}
	if manifest.Config.MediaType != ConfigType {
		return nil
	}
	configData, err := r.read(ctx, manifest.Config)
	if err != nil {
		return err
	}
	var header Platform
	if err := json.Unmarshal(configData, &header); err != nil {
		return fmt.Errorf("%w: image config platform: %w", ErrInvalid, err)
	}
	// Non-Linux configs remain exportable opaque objects. Linux configs must
	// carry a valid platform and a diffID vector matching the manifest.
	if header.OS != "linux" {
		return nil
	}
	config, err := DecodeConfig(configData, len(manifest.Layers))
	if err != nil {
		return err
	}
	if d.Platform != nil && !d.Platform.Matches(config.Platform) {
		return fmt.Errorf("%w: conflicting index and config platform for %s", ErrInvalid, d.Digest)
	}
	platform := config.Platform
	d.Platform = &platform
	if r.imageSeen[d.Digest] {
		return nil
	}
	// A manifest reached without a platform descriptor may be recorded a second
	// time with its resolved platform; keep the first resolved leaf only.
	r.imageSeen[d.Digest] = true
	r.images = append(r.images, Image{
		Manifest: d, Config: manifest.Config, Layers: manifest.Layers,
		Diffs: config.RootFS.DiffIDs, Platform: platform,
	})
	return nil
}
