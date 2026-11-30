package layers

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"layerstitch/internal/fsx"
	"layerstitch/oci"
)

// streamSource keeps the means to read the verified descriptor again. The
// first pass checks identity and entry order; the replay pass moves entry
// bytes straight into the destination tree.
type streamSource struct {
	open       func() (io.ReadCloser, error)
	descriptor oci.Descriptor
	limit      int64
	extraReads int
}

// Streaming reports whether the plan must be applied through Replay instead
// of the fully materialized Archive.
func (p Plan) Streaming() bool { return p.stream != nil }

// ExtraReads reports how many additional descriptor reads the replay needed.
func (p Plan) ExtraReads() int {
	if p.stream == nil {
		return 0
	}
	return p.stream.extraReads
}

// TemporaryBytes reports the intermediate scratch bytes the plan wrote. A
// streamed plan never materializes the expanded tar, so this stays zero.
func (p Plan) TemporaryBytes() int64 { return p.tempBytes }

// HasFileEntries reports whether replay is required to move file contents.
func (p Plan) HasFileEntries() bool {
	for _, entry := range p.Entries {
		if entry.Kind == File {
			return true
		}
	}
	return false
}

// DecodeStream verifies a compressed layer without materializing its expanded
// tar. The opener must return a fresh reader over the same stored descriptor
// each time it is called; the second read happens during Replay.
func (d Decoder) DecodeStream(ctx context.Context, descriptor oci.Descriptor, want oci.Digest, open func() (io.ReadCloser, error)) (Plan, error) {
	if err := descriptor.Validate(); err != nil {
		return Plan{}, err
	}
	if !want.Valid() {
		return Plan{}, fmt.Errorf("%w: invalid expected diffID", oci.ErrInvalid)
	}
	if open == nil {
		return Plan{}, fmt.Errorf("%w: layer source is required", oci.ErrInvalid)
	}
	limit := d.MaxExpanded
	if limit <= 0 {
		limit = DefaultExpanded
	}
	source, err := open()
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{DiffID: want, Entries: []Entry{}, Whiteouts: []Whiteout{}}
	scanErr := scanVerified(ctx, descriptor, want, source, limit, &plan)
	closeErr := source.Close()
	if err := errors.Join(scanErr, closeErr); err != nil {
		return Plan{}, err
	}
	if d.AfterDecode != nil {
		if err := d.AfterDecode(ctx, descriptor); err != nil {
			return Plan{}, err
		}
	}
	plan.stream = &streamSource{open: open, descriptor: descriptor, limit: limit}
	return plan, nil
}

type byteCounter struct {
	bytes int64
}

func (c *byteCounter) Write(value []byte) (int, error) {
	c.bytes += int64(len(value))
	return len(value), nil
}

func scanVerified(ctx context.Context, descriptor oci.Descriptor, want oci.Digest, source io.Reader, limit int64, plan *Plan) error {
	raw := fsx.Reader{Context: ctx, Input: source}
	encoded := sha256.New()
	compressed := &io.LimitedReader{R: io.TeeReader(raw, encoded), N: descriptor.Size}
	payload, closePayload, err := decompressed(descriptor, compressed)
	if err != nil {
		return err
	}
	if closePayload != nil {
		defer closePayload()
	}
	diff := sha256.New()
	counter := &byteCounter{}
	expanded := io.TeeReader(io.LimitReader(payload, limit+1), io.MultiWriter(diff, counter))
	if err := scanTar(ctx, tar.NewReader(expanded), plan); err != nil {
		return err
	}
	if err := drainZeroPadding(ctx, expanded); err != nil {
		return err
	}
	plan.Expanded = counter.bytes
	if plan.Expanded > limit {
		return fmt.Errorf("%w: expanded layer exceeds %d bytes", oci.ErrInvalid, limit)
	}
	if compressed.N != 0 || oci.DigestFromHash(encoded.Sum(nil)) != descriptor.Digest {
		return fmt.Errorf("%w: stored descriptor %s has different bytes", oci.ErrInvalid, descriptor.Digest)
	}
	var extra [1]byte
	if count, err := io.ReadFull(raw, extra[:]); count != 0 || err != io.EOF {
		return fmt.Errorf("%w: unexpected bytes after descriptor %s", oci.ErrInvalid, descriptor.Digest)
	}
	if actual := oci.DigestFromHash(diff.Sum(nil)); actual != want {
		return fmt.Errorf("%w: diffID expected %s got %s", oci.ErrInvalid, want, actual)
	}
	return ctx.Err()
}

func decompressed(descriptor oci.Descriptor, src io.Reader) (io.Reader, func() error, error) {
	switch descriptor.MediaType {
	case oci.TarType:
		return src, nil, nil
	case oci.GzipType:
		gz, err := gzip.NewReader(src)
		if err != nil {
			return nil, nil, fmt.Errorf("gzip header: %w", err)
		}
		return gz, gz.Close, nil
	default:
		return nil, nil, fmt.Errorf("%w: layer media type %q", oci.ErrUnsupported, descriptor.MediaType)
	}
}

func scanTar(ctx context.Context, reader *tar.Reader, plan *Plan) error {
	return scanEntries(ctx, reader, func(_ string, _ *tar.Header, entry *Entry, file io.Reader) error {
		if file != nil {
			// Discard file bodies; the replay pass will read them from the
			// descriptor again rather than from an expanded archive.
			if _, err := io.Copy(io.Discard, file); err != nil {
				return err
			}
		}
		return nil
	}, plan)
}

// A concatenated second tar is not a single OCI changeset; zero block padding is.
func drainZeroPadding(ctx context.Context, src io.Reader) error {
	buf := make([]byte, 32768)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(buf)
		for _, b := range buf[:n] {
			if b != 0 {
				return fmt.Errorf("%w: nonzero bytes after tar end", oci.ErrInvalid)
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// Replay reads the stored descriptor again and calls apply for each verified
// entry in archive order. Whiteout headers are skipped because the caller has
// already applied the recorded whiteouts; file entries receive a bounded
// reader over their data.
func (p Plan) Replay(ctx context.Context, apply func(Entry, io.Reader) error) error {
	stream := p.stream
	if stream == nil || stream.open == nil {
		return fmt.Errorf("layer plan is not replayable")
	}
	source, err := stream.open()
	if err != nil {
		return err
	}
	stream.extraReads++
	defer source.Close()
	raw := fsx.Reader{Context: ctx, Input: source}
	encoded := sha256.New()
	compressed := &io.LimitedReader{R: io.TeeReader(raw, encoded), N: stream.descriptor.Size}
	payload, closePayload, err := decompressed(stream.descriptor, compressed)
	if err != nil {
		return err
	}
	if closePayload != nil {
		defer closePayload()
	}
	reader := tar.NewReader(io.LimitReader(payload, stream.limit+1))
	index := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read layer tar: %w", err)
		}
		name, err := Path(h.Name)
		if err != nil {
			return err
		}
		if strings.HasPrefix(path.Base(name), ".wh.") {
			continue
		}
		if index >= len(p.Entries) || p.Entries[index].Path != name {
			return fmt.Errorf("%w: layer replay differs from verified archive", oci.ErrInvalid)
		}
		entry := p.Entries[index]
		index++
		if entry.Kind == File {
			if err := apply(entry, io.LimitReader(reader, entry.Size)); err != nil {
				return err
			}
		} else if err := apply(entry, nil); err != nil {
			return err
		}
	}
	if index != len(p.Entries) {
		return fmt.Errorf("%w: layer replay differs from verified archive", oci.ErrInvalid)
	}
	// Consume the remaining padding so the compressed footer and descriptor
	// bytes are checked against the first pass.
	if _, err := io.Copy(io.Discard, payload); err != nil {
		return fmt.Errorf("decompress %s: %w", stream.descriptor.Digest, err)
	}
	if compressed.N != 0 || oci.DigestFromHash(encoded.Sum(nil)) != stream.descriptor.Digest {
		return fmt.Errorf("%w: stored descriptor %s has different bytes", oci.ErrInvalid, stream.descriptor.Digest)
	}
	var extra [1]byte
	if count, err := io.ReadFull(raw, extra[:]); count != 0 || err != io.EOF {
		return fmt.Errorf("%w: unexpected bytes after descriptor %s", oci.ErrInvalid, stream.descriptor.Digest)
	}
	return ctx.Err()
}
