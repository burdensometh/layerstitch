package oci

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sort"

	"layerstitch/internal/fsx"
)

type LayoutReport struct {
	Index     Digest   `json:"index"`
	Objects   int      `json:"objects"`
	Bytes     int64    `json:"bytes"`
	Indexes   int      `json:"indexes"`
	Manifests int      `json:"manifests"`
	Unknown   []string `json:"unknownMediaTypes"`
}

type traversal struct {
	source  Layout
	report  LayoutReport
	sizes   map[Digest]int64
	kinds   map[Digest]string
	done    map[Digest]bool
	active  map[Digest]bool
	unknown map[string]bool
	visits  int
}

// VerifyLayout checks all reachable objects; platform selection is not used for
// this inspection. Unrecognized media types are verified as opaque bytes.
func VerifyLayout(ctx context.Context, directory string) (LayoutReport, error) {
	layout, err := OpenLayout(directory)
	if err != nil {
		return LayoutReport{}, err
	}
	entry, err := layout.Entry(ctx, "")
	if err != nil {
		return LayoutReport{}, err
	}
	walk := traversal{
		source: layout, report: LayoutReport{Index: entry.Digest, Unknown: []string{}},
		sizes: map[Digest]int64{}, kinds: map[Digest]string{}, done: map[Digest]bool{},
		active: map[Digest]bool{}, unknown: map[string]bool{},
	}
	err = walk.visit(ctx, entry, 0)
	for kind := range walk.unknown {
		walk.report.Unknown = append(walk.report.Unknown, kind)
	}
	sort.Strings(walk.report.Unknown)
	return walk.report, err
}

func (w *traversal) visit(ctx context.Context, d Descriptor, depth int) error {
	w.visits++
	if w.visits > maxVisitedDescriptors || depth > maxIndexDepth || w.active[d.Digest] {
		return fmt.Errorf("%w: verification traversal exceeded bounds for %s", ErrInvalid, d.Digest)
	}
	if old, exists := w.sizes[d.Digest]; exists {
		if d.Size != old {
			return fmt.Errorf("%w: conflicting size for %s", ErrInvalid, d.Digest)
		}
		if kindsConflict(w.kinds[d.Digest], d.MediaType) {
			return fmt.Errorf("%w: conflicting graph semantics for %s", ErrInvalid, d.Digest)
		}
	}
	if w.done[d.Digest] {
		return nil
	}
	w.sizes[d.Digest], w.kinds[d.Digest] = d.Size, d.MediaType
	w.active[d.Digest] = true
	defer delete(w.active, d.Digest)
	var err error
	switch d.MediaType {
	case IndexType:
		err = w.index(ctx, d, depth)
	case ManifestType:
		err = w.manifest(ctx, d, depth)
	default:
		err = w.verifyOpaque(ctx, d)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", d.Digest, err)
	}
	w.done[d.Digest] = true
	w.report.Objects++
	w.report.Bytes += d.Size
	return nil
}

func kindsConflict(first, second string) bool {
	if first == second {
		return false
	}
	return first == IndexType || first == ManifestType || second == IndexType || second == ManifestType
}

func (w *traversal) metadata(ctx context.Context, d Descriptor) ([]byte, error) {
	reader, err := w.source.Open(ctx, d)
	if err != nil {
		return nil, err
	}
	data, readErr := ReadMetadata(fsx.Reader{Context: ctx, Input: reader})
	closeErr := reader.Close()
	return data, errors.Join(readErr, closeErr, Match(d, data))
}

func (w *traversal) index(ctx context.Context, d Descriptor, depth int) error {
	data, err := w.metadata(ctx, d)
	if err != nil {
		return err
	}
	index, err := DecodeIndex(data)
	if err != nil {
		return err
	}
	for i, child := range index.Manifests {
		if err := w.visit(ctx, child, depth+1); err != nil {
			return fmt.Errorf("index member %d: %w", i, err)
		}
	}
	w.report.Indexes++
	return nil
}

func (w *traversal) manifest(ctx context.Context, d Descriptor, depth int) error {
	data, err := w.metadata(ctx, d)
	if err != nil {
		return err
	}
	m, err := DecodeManifest(data)
	if err != nil {
		return err
	}
	if m.Config.MediaType == ConfigType {
		configBytes, err := w.metadata(ctx, m.Config)
		if err != nil {
			return err
		}
		// Known runnable Linux configs carry the ordered diff vector. Other
		// platforms remain exportable OCI objects and are verified by digest.
		var header Platform
		if err := decode(configBytes, &header); err != nil {
			return err
		}
		if header.OS == "linux" {
			config, err := DecodeConfig(configBytes, len(m.Layers))
			if err != nil {
				return err
			}
			if d.Platform != nil && !d.Platform.Matches(config.Platform) {
				return fmt.Errorf("%w: mismatched index platform", ErrInvalid)
			}
		}
	}
	if err := w.visit(ctx, m.Config, depth+1); err != nil {
		return err
	}
	for i, layer := range m.Layers {
		if err := w.visit(ctx, layer, depth+1); err != nil {
			return fmt.Errorf("layer %d: %w", i, err)
		}
	}
	w.report.Manifests++
	return nil
}

func (w *traversal) verifyOpaque(ctx context.Context, d Descriptor) error {
	if d.MediaType != ConfigType && d.MediaType != GzipType && d.MediaType != TarType && d.MediaType != ZstdType {
		w.unknown[d.MediaType] = true
	}
	reader, err := w.source.Open(ctx, d)
	if err != nil {
		return err
	}
	defer reader.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(fsx.Reader{Context: ctx, Input: reader}, d.Size))
	if err != nil {
		return err
	}
	if size != d.Size || DigestFromHash(hash.Sum(nil)) != d.Digest {
		return fmt.Errorf("%w: opaque object does not match descriptor", ErrInvalid)
	}
	if n, err := io.CopyN(io.Discard, fsx.Reader{Context: ctx, Input: reader}, 1); n != 0 || err != io.EOF {
		return fmt.Errorf("%w: opaque object's length differs", ErrInvalid)
	}
	return nil
}
