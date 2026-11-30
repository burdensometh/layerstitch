package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

const maxIndexDepth = 16
const maxVisitedDescriptors = 8192

// Resolved is the result of selecting one image from a source list.
//
// Sources[0] is authoritative for reference lookup. Every source may supply
// digest-addressed objects, but a mirror entry is never consulted: a mirror's
// same-named tag may point at an entirely different image. Origins records the
// zero-based source index that supplied each selected metadata object, where
// zero is the primary source.
type Resolved struct {
	Image    Image
	Metadata map[Digest][]byte
	Origins  map[Digest]int
}

type Resolver struct {
	sources       []Source
	platform      Platform
	visits        int
	active        map[Digest]bool
	metadata      map[Digest][]byte
	origins       map[Digest]int
	metadataBytes int64
}

// Resolve selects an image using only source for reference lookup and object
// reads.
func Resolve(ctx context.Context, source Source, ref string, platform Platform) (Image, map[Digest][]byte, error) {
	resolved, err := ResolveSources(ctx, []Source{source}, ref, platform)
	if err != nil {
		return Image{}, nil, err
	}
	return resolved.Image, resolved.Metadata, nil
}

// ResolveSources selects an image from the first source and completes the
// selected manifest, config and index reads from any later source when an
// earlier read fails. Later sources are never asked for a tag or digest entry,
// and every fallback read is checked against the descriptor digest already
// chosen by the primary source.
func ResolveSources(ctx context.Context, sources []Source, ref string, platform Platform) (Resolved, error) {
	if len(sources) == 0 {
		return Resolved{}, fmt.Errorf("%w: no image source", ErrInvalid)
	}
	for _, source := range sources {
		if source == nil {
			return Resolved{}, fmt.Errorf("%w: nil image source", ErrInvalid)
		}
	}
	if err := platform.Validate(); err != nil {
		return Resolved{}, err
	}
	entry, err := sources[0].Entry(ctx, ref)
	if err != nil {
		return Resolved{}, err
	}
	r := Resolver{
		sources: sources, platform: platform, active: make(map[Digest]bool),
		metadata: make(map[Digest][]byte), origins: make(map[Digest]int),
	}
	img, found, err := r.selectImage(ctx, entry, 0)
	if err != nil {
		return Resolved{}, err
	}
	if !found {
		return Resolved{}, fmt.Errorf("%w: no image for %+v", ErrNotFound, platform)
	}
	selected := map[Digest][]byte{
		img.Manifest.Digest: r.metadata[img.Manifest.Digest],
		img.Config.Digest:   r.metadata[img.Config.Digest],
	}
	origins := map[Digest]int{
		img.Manifest.Digest: r.origins[img.Manifest.Digest],
		img.Config.Digest:   r.origins[img.Config.Digest],
	}
	return Resolved{Image: img, Metadata: selected, Origins: origins}, nil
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
	var failures []error
	for index, source := range r.sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := readMetadataFrom(ctx, source, d)
		if err != nil {
			failures = append(failures, fmt.Errorf("source %d: %w", index, err))
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				break
			}
			continue
		}
		r.metadata[d.Digest] = data
		r.origins[d.Digest] = index
		r.metadataBytes += int64(len(data))
		return data, nil
	}
	return nil, fmt.Errorf("metadata %s: %w", d.Digest, errors.Join(failures...))
}

func readMetadataFrom(ctx context.Context, source Source, d Descriptor) ([]byte, error) {
	reader, err := source.Open(ctx, d)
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
	return data, nil
}

func (r *Resolver) selectImage(ctx context.Context, d Descriptor, depth int) (Image, bool, error) {
	r.visits++
	if r.visits > maxVisitedDescriptors || depth > maxIndexDepth || r.active[d.Digest] {
		return Image{}, false, fmt.Errorf("%w: index traversal limit or cycle", ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return Image{}, false, err
	}
	if d.MediaType != IndexType && d.MediaType != ManifestType {
		return Image{}, false, nil
	}
	if d.Platform != nil && !r.platform.mayMatch(*d.Platform) {
		return Image{}, false, nil
	}
	data, err := r.read(ctx, d)
	if err != nil {
		return Image{}, false, fmt.Errorf("read %s: %w", d.Digest, err)
	}
	if d.MediaType == ManifestType {
		return r.selectManifest(ctx, d, data)
	}
	index, err := DecodeIndex(data)
	if err != nil {
		return Image{}, false, err
	}
	r.active[d.Digest] = true
	defer delete(r.active, d.Digest)
	for _, item := range index.Manifests {
		image, found, err := r.selectImage(ctx, item, depth+1)
		if err != nil || found {
			return image, found, err
		}
	}
	return Image{}, false, nil
}

func (r *Resolver) selectManifest(ctx context.Context, d Descriptor, data []byte) (Image, bool, error) {
	manifest, err := DecodeManifest(data)
	if err != nil {
		return Image{}, false, err
	}
	if manifest.Config.MediaType != ConfigType {
		return Image{}, false, nil
	}
	configData, err := r.read(ctx, manifest.Config)
	if err != nil {
		return Image{}, false, err
	}
	var advertised Platform
	if err := json.Unmarshal(configData, &advertised); err != nil {
		return Image{}, false, fmt.Errorf("image config platform: %w", err)
	}
	if d.Platform == nil && !r.platform.Matches(advertised) {
		return Image{}, false, nil
	}
	cfg, err := DecodeConfig(configData, len(manifest.Layers))
	if err != nil {
		return Image{}, false, err
	}
	if d.Platform != nil && !d.Platform.Matches(cfg.Platform) {
		return Image{}, false, fmt.Errorf("%w: conflicting index and config platform for %s", ErrInvalid, d.Digest)
	}
	if !r.platform.Matches(cfg.Platform) {
		return Image{}, false, nil
	}
	platform := cfg.Platform
	d.Platform = &platform
	image := Image{Manifest: d, Config: manifest.Config, Layers: manifest.Layers, Diffs: cfg.RootFS.DiffIDs, Platform: platform}
	return image, true, image.Validate()
}
