package layers

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"hash"
	"io"
	"time"

	"layerstitch/internal/fsx"
	"layerstitch/internal/zstd"
	"layerstitch/oci"
)

// RecodeGzip rewrites one verified zstd layer as a single gzip member. The
// stored descriptor bytes are checked while they are read, the decompressed
// stream must hash to want, and the source descriptor must end exactly where
// its size says. The returned descriptor describes the gzip bytes written to
// dst, so the caller can address them by content. The uncompressed tar stream
// is unchanged, which keeps its diffID and every derived ChainID stable.
func (d Decoder) RecodeGzip(ctx context.Context, descriptor oci.Descriptor, want oci.Digest, src io.Reader, dst io.Writer) (oci.Descriptor, error) {
	if err := descriptor.Validate(); err != nil {
		return oci.Descriptor{}, err
	}
	if descriptor.MediaType != oci.ZstdType {
		return oci.Descriptor{}, fmt.Errorf("%w: cannot recode layer media type %q to gzip", oci.ErrUnsupported, descriptor.MediaType)
	}
	if !want.Valid() {
		return oci.Descriptor{}, fmt.Errorf("%w: invalid expected diffID", oci.ErrInvalid)
	}
	limit := d.MaxExpanded
	if limit <= 0 {
		limit = DefaultExpanded
	}
	raw := fsx.Reader{Context: ctx, Input: src}
	encoded := sha256.New()
	compressed := &io.LimitedReader{R: io.TeeReader(raw, encoded), N: descriptor.Size}
	diff := sha256.New()
	output := &digestWriter{Target: dst, Sum: sha256.New()}
	gz := gzip.NewWriter(output)
	gz.Header.ModTime = time.Time{}
	expanded, copyErr := io.Copy(io.MultiWriter(gz, diff), io.LimitReader(zstd.NewReader(compressed), limit+1))
	if copyErr != nil {
		return oci.Descriptor{}, fmt.Errorf("decompress %s: %w", descriptor.Digest, copyErr)
	}
	if expanded > limit {
		return oci.Descriptor{}, fmt.Errorf("%w: expanded layer exceeds %d bytes", oci.ErrInvalid, limit)
	}
	if compressed.N != 0 || oci.DigestFromHash(encoded.Sum(nil)) != descriptor.Digest {
		return oci.Descriptor{}, fmt.Errorf("%w: stored descriptor %s has different bytes", oci.ErrInvalid, descriptor.Digest)
	}
	var extra [1]byte
	if count, err := io.ReadFull(raw, extra[:]); count != 0 || err != io.EOF {
		return oci.Descriptor{}, fmt.Errorf("%w: unexpected bytes after descriptor %s", oci.ErrInvalid, descriptor.Digest)
	}
	if actual := oci.DigestFromHash(diff.Sum(nil)); actual != want {
		return oci.Descriptor{}, fmt.Errorf("%w: diffID expected %s got %s", oci.ErrInvalid, want, actual)
	}
	if err := gz.Close(); err != nil {
		return oci.Descriptor{}, fmt.Errorf("encode gzip %s: %w", descriptor.Digest, err)
	}
	return oci.Descriptor{MediaType: oci.GzipType, Digest: oci.DigestFromHash(output.Sum.Sum(nil)), Size: output.Written}, nil
}

// digestWriter counts and hashes the bytes accepted by the wrapped writer.
type digestWriter struct {
	Target  io.Writer
	Sum     hash.Hash
	Written int64
}

func (w *digestWriter) Write(p []byte) (int, error) {
	n, err := w.Target.Write(p)
	if n > 0 {
		w.Sum.Write(p[:n])
		w.Written += int64(n)
	}
	return n, err
}
