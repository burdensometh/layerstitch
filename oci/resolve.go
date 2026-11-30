package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

const maxIndexDepth = 16
const maxVisitedDescriptors = 8192

// Selection outcomes recorded in Selection.Outcome.
const (
	SelectionSelected  = "selected"
	SelectionNone      = "none"
	SelectionAmbiguous = "ambiguous"
)

// Candidate summarizes one distinct manifest leaf that satisfied the request.
type Candidate struct {
	Manifest Digest   `json:"manifest"`
	Platform Platform `json:"platform"`
}

// Selection explains how a platform request mapped to stored manifests,
// including requests that failed. Candidates lists each distinct matching
// manifest digest in index traversal order; repeated references to one
// digest count once.
type Selection struct {
	Requested  Platform    `json:"requested"`
	Strict     bool        `json:"strict"`
	Outcome    string      `json:"outcome,omitempty"`
	Selected   Digest      `json:"selected,omitempty"`
	Candidates []Candidate `json:"candidates,omitempty"`
}

type Resolver struct {
	source        Source
	platform      Platform
	strict        bool
	visits        int
	active        map[Digest]bool
	done          map[Digest]bool
	matches       []Image
	metadata      map[Digest][]byte
	metadataBytes int64
}

// Resolve selects the first matching image in index order.
func Resolve(ctx context.Context, source Source, ref string, platform Platform) (Image, map[Digest][]byte, error) {
	image, metadata, _, err := Select(ctx, source, ref, platform, false)
	return image, metadata, err
}

// Select resolves ref and reports how the platform request mapped to stored
// manifests. Lenient mode keeps the historical first match in index order.
// Strict mode requires exactly one distinct matching manifest: repeated
// references to one digest count once and several distinct matches fail with
// ErrAmbiguous, while no match fails with ErrNotFound. An explicit request
// variant only accepts leaves whose config variant is identical. The
// Selection describes the outcome whenever resolution itself ran.
func Select(ctx context.Context, source Source, ref string, platform Platform, strict bool) (Image, map[Digest][]byte, Selection, error) {
	selection := Selection{Requested: platform, Strict: strict}
	if err := platform.Validate(); err != nil {
		return Image{}, nil, selection, err
	}
	entry, err := source.Entry(ctx, ref)
	if err != nil {
		return Image{}, nil, selection, err
	}
	r := Resolver{
		source: source, platform: platform, strict: strict,
		active: make(map[Digest]bool), done: make(map[Digest]bool), metadata: make(map[Digest][]byte),
	}
	if err := r.selectImage(ctx, entry, 0); err != nil {
		return Image{}, nil, selection, err
	}
	seen := make(map[Digest]bool)
	var candidates []Image
	for _, image := range r.matches {
		if seen[image.Manifest.Digest] {
			continue
		}
		seen[image.Manifest.Digest] = true
		candidates = append(candidates, image)
		selection.Candidates = append(selection.Candidates, Candidate{Manifest: image.Manifest.Digest, Platform: image.Platform})
	}
	switch {
	case len(candidates) == 0:
		selection.Outcome = SelectionNone
		return Image{}, nil, selection, fmt.Errorf("%w: no image for %+v", ErrNotFound, platform)
	case strict && len(candidates) > 1:
		selection.Outcome = SelectionAmbiguous
		return Image{}, nil, selection, fmt.Errorf("%w: %d manifests match %+v", ErrAmbiguous, len(candidates), platform)
	}
	image := candidates[0]
	selection.Outcome = SelectionSelected
	selection.Selected = image.Manifest.Digest
	metadata := map[Digest][]byte{
		image.Manifest.Digest: r.metadata[image.Manifest.Digest],
		image.Config.Digest:   r.metadata[image.Config.Digest],
	}
	return image, metadata, selection, nil
}

func (r *Resolver) read(ctx context.Context, d Descriptor) ([]byte, error) {
	if bytes, known := r.metadata[d.Digest]; known {
		return bytes, Match(d, bytes)
	}
	if d.Size > MaxMetadata {
		return nil, fmt.Errorf("%w: descriptor %s metadata too large", ErrInvalid, d.Digest)
	}
	if d.Size+r.metadataBytes > 64<<20 {
		return nil, fmt.Errorf("%w: resolver metadata budget exceeded", ErrInvalid)
	}
	reader, err := r.source.Open(ctx, d)
	if err != nil {
		return nil, err
	}
	bytes, readErr := ReadMetadata(reader)
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, err
	}
	if err := Match(d, bytes); err != nil {
		return nil, err
	}
	r.metadata[d.Digest] = bytes
	r.metadataBytes += int64(len(bytes))
	return bytes, nil
}

func (r *Resolver) selectImage(ctx context.Context, d Descriptor, depth int) error {
	r.visits++
	if r.visits > maxVisitedDescriptors || depth > maxIndexDepth || r.active[d.Digest] {
		return fmt.Errorf("%w: index traversal limit or cycle", ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.MediaType != IndexType && d.MediaType != ManifestType {
		return nil
	}
	if r.done[d.Digest] {
		return nil
	}
	if d.Platform != nil && !r.platform.mayMatch(*d.Platform) {
		return nil
	}
	data, err := r.read(ctx, d)
	if err != nil {
		return fmt.Errorf("read %s: %w", d.Digest, err)
	}
	if d.MediaType == ManifestType {
		if err := r.selectManifest(ctx, d, data); err != nil {
			return err
		}
		r.done[d.Digest] = true
		return nil
	}
	index, err := DecodeIndex(data)
	if err != nil {
		return err
	}
	r.active[d.Digest] = true
	defer delete(r.active, d.Digest)
	for _, item := range index.Manifests {
		if err := r.selectImage(ctx, item, depth+1); err != nil {
			return err
		}
		if !r.strict && len(r.matches) > 0 {
			return nil
		}
	}
	r.done[d.Digest] = true
	return nil
}

func (r *Resolver) selectManifest(ctx context.Context, d Descriptor, data []byte) error {
	manifest, err := DecodeManifest(data)
	if err != nil {
		return err
	}
	if manifest.Config.MediaType != ConfigType {
		return nil
	}
	configData, err := r.read(ctx, manifest.Config)
	if err != nil {
		return err
	}
	var advertised Platform
	if err := json.Unmarshal(configData, &advertised); err != nil {
		return fmt.Errorf("image config platform: %w", err)
	}
	if d.Platform == nil && !r.platform.Matches(advertised) {
		return nil
	}
	cfg, err := DecodeConfig(configData, len(manifest.Layers))
	if err != nil {
		return err
	}
	if d.Platform != nil && !d.Platform.Matches(cfg.Platform) {
		return fmt.Errorf("%w: conflicting index and config platform for %s", ErrInvalid, d.Digest)
	}
	if !r.platform.Matches(cfg.Platform) {
		return nil
	}
	platform := cfg.Platform
	d.Platform = &platform
	image := Image{Manifest: d, Config: manifest.Config, Layers: manifest.Layers, Diffs: cfg.RootFS.DiffIDs, Platform: platform}
	if err := image.Validate(); err != nil {
		return err
	}
	r.matches = append(r.matches, image)
	return nil
}
