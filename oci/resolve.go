package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

const maxIndexDepth = 16
const maxVisitedDescriptors = 8192

// frame is one pending index on the iterative selection stack. Keeping the
// walk explicit avoids recursive frame growth across nested indexes.
type frame struct {
	descriptor Descriptor
	depth      int
	active     bool
}

// Resolved is the low-allocation result of selecting an image. Metadata bytes
// are borrowed from the resolver's read cache and stay valid for the lifetime
// of the Resolve call; production import consumes them immediately.
type Resolved struct {
	Image    Image
	Manifest []byte
	Config   []byte
}

// Metadata returns the two pre-read metadata objects without allocating a
// map. The closure lookup in Import falls back to opening the source for any
// other descriptor (layer blobs are never pre-read during selection).
func (r Resolved) Metadata(digest Digest) ([]byte, bool) {
	switch digest {
	case r.Image.Manifest.Digest:
		return r.Manifest, true
	case r.Image.Config.Digest:
		return r.Config, true
	default:
		return nil, false
	}
}

type Resolver struct {
	source        Source
	platform      Platform
	visits        int
	active        map[Digest]bool
	metadata      map[Digest][]byte
	metadataBytes int64
}

// ResolveReader selects the image for platform and returns its manifest and
// config bytes directly. It performs the same selection as Resolve but avoids
// the per-call result map allocation on the production import path.
func ResolveReader(ctx context.Context, source Source, ref string, platform Platform) (Resolved, error) {
	if err := platform.Validate(); err != nil {
		return Resolved{}, err
	}
	entry, err := source.Entry(ctx, ref)
	if err != nil {
		return Resolved{}, err
	}
	r := Resolver{
		source:   source,
		platform: platform,
		active:   make(map[Digest]bool),
		metadata: make(map[Digest][]byte),
	}
	image, found, err := r.selectImage(ctx, entry, 0)
	if err != nil {
		return Resolved{}, err
	}
	if !found {
		return Resolved{}, fmt.Errorf("%w: no image for %+v", ErrNotFound, platform)
	}
	return Resolved{
		Image:    image,
		Manifest: r.metadata[image.Manifest.Digest],
		Config:   r.metadata[image.Config.Digest],
	}, nil
}

// Resolve keeps the frozen entry-point signature. It selects through
// ResolveReader and reboxes the two pre-read metadata objects into the map
// contract used by existing callers.
func Resolve(ctx context.Context, source Source, ref string, platform Platform) (Image, map[Digest][]byte, error) {
	resolved, err := ResolveReader(ctx, source, ref, platform)
	if err != nil {
		return Image{}, nil, err
	}
	selected := map[Digest][]byte{
		resolved.Image.Manifest.Digest: resolved.Manifest,
		resolved.Image.Config.Digest:   resolved.Config,
	}
	return resolved.Image, selected, nil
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

// selectImage returns the first matching image in the same left-to-right,
// depth-first order as the frozen recursive resolver. Index members are
// streamed so rejected platform candidates are never fully decoded.
func (r *Resolver) selectImage(ctx context.Context, entry Descriptor, depth int) (Image, bool, error) {
	stack := make([]frame, 0, 4)
	stack = append(stack, frame{descriptor: entry, depth: depth})
	for len(stack) > 0 {
		// Depth-first: pop the last pushed frame; an index pushes its members
		// in reverse so the first document member is processed first.
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if current.active {
			delete(r.active, current.descriptor.Digest)
			continue
		}
		d := current.descriptor
		r.visits++
		if r.visits > maxVisitedDescriptors || current.depth > maxIndexDepth || r.active[d.Digest] {
			return Image{}, false, fmt.Errorf("%w: index traversal limit or cycle", ErrInvalid)
		}
		if err := ctx.Err(); err != nil {
			return Image{}, false, err
		}
		if d.MediaType != IndexType && d.MediaType != ManifestType {
			continue
		}
		if d.Platform != nil && !r.platform.mayMatch(*d.Platform) {
			continue
		}
		data, err := r.read(ctx, d)
		if err != nil {
			return Image{}, false, fmt.Errorf("read %s: %w", d.Digest, err)
		}
		if d.MediaType == ManifestType {
			image, found, err := r.selectManifest(ctx, d, data)
			if err != nil || found {
				return image, found, err
			}
			continue
		}
		r.active[d.Digest] = true
		// Members must be visited in document order, so collect them in a
		// stack-local append and push in reverse below. The marker frame frees
		// the active entry once the whole subtree has been processed.
		members := make([]Descriptor, 0, 4)
		err = scanIndexMembers(data, r.platform, func(member Descriptor) error {
			members = append(members, member)
			return nil
		})
		if err != nil {
			return Image{}, false, err
		}
		// Reserve the marker plus member slots in one growth instead of one
		// append per member. The marker sits beneath the member frames; the
		// members are reversed for LIFO so the first document member pops first.
		stack = append(stack, frame{descriptor: d, depth: current.depth, active: true})
		head := len(stack)
		stack = append(stack, make([]frame, len(members))...)
		for i, member := range members {
			stack[head+len(members)-1-i] = frame{descriptor: member, depth: current.depth + 1}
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
