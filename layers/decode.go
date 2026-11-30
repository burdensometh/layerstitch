// Package layers verifies uncompressed OCI layer identity and parses the changeset.
package layers

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"

	"layerstitch/internal/fsx"
	"layerstitch/internal/zstd"
	"layerstitch/oci"
)

const DefaultExpanded = 2 << 30
const MaxEntries = 100000

type Decoder struct {
	MaxExpanded int64
	AfterDecode func(context.Context, oci.Descriptor) error
}

type Plan struct {
	Archive   *os.File
	DiffID    oci.Digest
	Expanded  int64
	Entries   []Entry
	Whiteouts []Whiteout
}

func (p Plan) Close() error {
	if p.Archive == nil {
		return nil
	}
	return errors.Join(p.Archive.Close(), os.Remove(p.Archive.Name()))
}

func (d Decoder) Decode(ctx context.Context, descriptor oci.Descriptor, want oci.Digest, src io.Reader, scratch string) (Plan, error) {
	if err := descriptor.Validate(); err != nil {
		return Plan{}, err
	}
	if !want.Valid() {
		return Plan{}, fmt.Errorf("%w: invalid expected diffID", oci.ErrInvalid)
	}
	raw := fsx.Reader{Context: ctx, Input: src}
	encoded := sha256.New()
	compressed := &io.LimitedReader{R: io.TeeReader(raw, encoded), N: descriptor.Size}
	payload := io.Reader(compressed)
	switch descriptor.MediaType {
	case oci.TarType:
	case oci.GzipType:
		gz, err := gzip.NewReader(compressed)
		if err != nil {
			return Plan{}, fmt.Errorf("gzip header: %w", err)
		}
		defer gz.Close()
		payload = gz
	case oci.ZstdType:
		// The zstd reader consumes every concatenated frame and verifies each
		// frame checksum. A trailing partial frame surfaces as a read error.
		payload = zstd.NewReader(compressed)
	default:
		return Plan{}, fmt.Errorf("%w: layer media type %q", oci.ErrUnsupported, descriptor.MediaType)
	}
	limit := d.MaxExpanded
	if limit <= 0 {
		limit = DefaultExpanded
	}
	archive, err := os.CreateTemp(scratch, "layer-*.tar")
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Archive: archive, DiffID: want, Entries: []Entry{}, Whiteouts: []Whiteout{}}
	done := false
	defer func() {
		if !done {
			_ = plan.Close()
		}
	}()
	diff := sha256.New()
	plan.Expanded, err = io.Copy(io.MultiWriter(archive, diff), io.LimitReader(payload, limit+1))
	if err != nil {
		return Plan{}, fmt.Errorf("decompress %s: %w", descriptor.Digest, err)
	}
	if plan.Expanded > limit {
		return Plan{}, fmt.Errorf("%w: expanded layer exceeds %d bytes", oci.ErrInvalid, limit)
	}
	if compressed.N != 0 || oci.DigestFromHash(encoded.Sum(nil)) != descriptor.Digest {
		return Plan{}, fmt.Errorf("%w: stored descriptor %s has different bytes", oci.ErrInvalid, descriptor.Digest)
	}
	var extra [1]byte
	if count, err := io.ReadFull(raw, extra[:]); count != 0 || err != io.EOF {
		return Plan{}, fmt.Errorf("%w: unexpected bytes after descriptor %s", oci.ErrInvalid, descriptor.Digest)
	}
	if actual := oci.DigestFromHash(diff.Sum(nil)); actual != want {
		return Plan{}, fmt.Errorf("%w: diffID expected %s got %s", oci.ErrInvalid, want, actual)
	}
	if d.AfterDecode != nil {
		if err := d.AfterDecode(ctx, descriptor); err != nil {
			return Plan{}, err
		}
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return Plan{}, err
	}
	if err := parse(ctx, tar.NewReader(archive), archive, &plan); err != nil {
		return Plan{}, err
	}
	if err := validateTail(ctx, archive); err != nil {
		return Plan{}, err
	}
	done = true
	return plan, nil
}

// A concatenated second tar is not a single OCI changeset; zero block padding is.
func validateTail(ctx context.Context, src io.Reader) error {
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
