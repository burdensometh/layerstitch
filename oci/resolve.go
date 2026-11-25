package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

const maxIndexDepth = 16
const maxVisitedDescriptors = 8192

type Resolver struct {
	source        Source
	platform      Platform
	visits        int
	active        map[Digest]bool
	metadata      map[Digest][]byte
	metadataBytes int64
}

func Resolve(ctx context.Context, source Source, ref string, platform Platform) (Image, map[Digest][]byte, error) {
	if err := platform.Validate(); err != nil {
		return Image{}, nil, err
	}
	entry, err := source.Entry(ctx, ref)
	if err != nil {
		return Image{}, nil, err
	}
	r := Resolver{source: source, platform: platform, active: make(map[Digest]bool), metadata: make(map[Digest][]byte)}
	img, found, err := r.selectImage(ctx, entry, 0)
	if err != nil {
		return Image{}, nil, err
	}
	if !found {
		return Image{}, nil, fmt.Errorf("%w: no image for %+v", ErrNotFound, platform)
	}
	selected := map[Digest][]byte{
		img.Manifest.Digest: r.metadata[img.Manifest.Digest],
		img.Config.Digest:   r.metadata[img.Config.Digest],
	}
	return img, selected, nil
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
