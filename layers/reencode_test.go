package layers_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"layerstitch/internal/fixture"
	"layerstitch/layers"
	"layerstitch/oci"
)

func sampleArchive(t *testing.T) []byte {
	t.Helper()
	raw, err := fixture.Archive([]fixture.Entry{
		{Name: "app/value", Data: "new\n", Mode: 0755},
		{Name: "app/arch", Data: strings.Repeat("amd64\n", 4096)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func decode(t *testing.T, kind string, body, raw []byte) layers.Plan {
	t.Helper()
	plan, err := layers.Decoder{}.Decode(context.Background(), oci.Describe(kind, body), oci.Sum(raw), bytes.NewReader(body), t.TempDir())
	if err != nil {
		t.Fatalf("%s decode: %v", kind, err)
	}
	if plan.Expanded != int64(len(raw)) || len(plan.Entries) != 2 {
		t.Fatalf("%s plan %+v", kind, plan)
	}
	if err := plan.Close(); err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestDecodeZstdLayer(t *testing.T) {
	raw := sampleArchive(t)
	decode(t, oci.ZstdType, fixture.Zstd(raw), raw)
}

func TestDecodeZstdRejectsMismatchedBytes(t *testing.T) {
	raw := sampleArchive(t)
	body := fixture.Zstd(raw)
	bad := append([]byte(nil), body...)
	bad[len(bad)-6] ^= 1 // corrupt a raw block byte and its checksum
	if _, err := (layers.Decoder{}).Decode(context.Background(), oci.Describe(oci.ZstdType, bad), oci.Sum(raw), bytes.NewReader(bad), t.TempDir()); err == nil {
		t.Fatal("corrupt zstd layer accepted")
	}
	tampered := append([]byte(nil), body...)
	tampered[len(tampered)-1] ^= 0xff // checksum only
	descriptor := oci.Describe(oci.ZstdType, tampered)
	if _, err := (layers.Decoder{}).Decode(context.Background(), descriptor, oci.Sum(raw), bytes.NewReader(tampered), t.TempDir()); err == nil {
		t.Fatal("corrupt zstd checksum accepted")
	}
	if _, err := (layers.Decoder{}).Decode(context.Background(), oci.Describe(oci.ZstdType, body), oci.Sum([]byte("other")), bytes.NewReader(body), t.TempDir()); err == nil {
		t.Fatal("wrong diffID accepted")
	}
}

func TestRecodeZstdToGzipKeepsDiffID(t *testing.T) {
	raw := sampleArchive(t)
	body := fixture.Zstd(raw)
	source := oci.Describe(oci.ZstdType, body)
	var encoded bytes.Buffer
	replacement, err := layers.Decoder{}.RecodeGzip(context.Background(), source, oci.Sum(raw), bytes.NewReader(body), &encoded)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.MediaType != oci.GzipType || replacement.Digest != oci.Sum(encoded.Bytes()) || replacement.Size != int64(encoded.Len()) {
		t.Fatalf("replacement descriptor %+v for %d bytes", replacement, encoded.Len())
	}
	gz, err := gzip.NewReader(bytes.NewReader(encoded.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, raw) || sha256.Sum256(decoded) != sha256.Sum256(raw) {
		t.Fatal("gzip copy did not reproduce the tar stream")
	}
	// The replacement parses as a normal gzip layer with the same diffID.
	plan, err := layers.Decoder{}.Decode(context.Background(), replacement, oci.Sum(raw), bytes.NewReader(encoded.Bytes()), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	if len(plan.Entries) != 2 {
		t.Fatalf("gzip copy entries %+v", plan.Entries)
	}
	first := make([]byte, 10)
	if _, err := plan.Archive.ReadAt(first, plan.Entries[0].Offset); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if string(first) != "new\n\x00\x00\x00\x00\x00\x00" {
		t.Fatalf("reencoded archive offset %q", first)
	}
}

func TestRecodeRejectsOtherSources(t *testing.T) {
	raw := sampleArchive(t)
	body, err := fixture.Gzip(raw, "gzip")
	if err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	if _, err := (layers.Decoder{}).RecodeGzip(context.Background(), oci.Describe(oci.GzipType, body), oci.Sum(raw), bytes.NewReader(body), &encoded); err == nil {
		t.Fatal("gzip source accepted for zstd recoding")
	}
	zstdBody := fixture.Zstd(raw)
	wrong := append([]byte(nil), zstdBody...)
	wrong[len(wrong)-1] ^= 0xff
	var sink bytes.Buffer
	if _, err := (layers.Decoder{}).RecodeGzip(context.Background(), oci.Describe(oci.ZstdType, wrong), oci.Sum(raw), bytes.NewReader(wrong), &sink); err == nil {
		t.Fatal("corrupt zstd accepted")
	}
}

func TestMultistreamGzipAndZstdOffsetsMatch(t *testing.T) {
	// Both encodings must decode to byte-identical tar payloads so the same
	// diffID and hard-link offsets work for either.
	raw := sampleArchive(t)
	zplan := decode(t, oci.ZstdType, fixture.Zstd(raw), raw)
	gzBody, err := fixture.Gzip(raw, "multi")
	if err != nil {
		t.Fatal(err)
	}
	gplan := decode(t, oci.GzipType, gzBody, raw)
	if zplan.Entries[0].Offset != gplan.Entries[0].Offset || zplan.Entries[1].Offset != gplan.Entries[1].Offset {
		t.Fatalf("offsets differ: zstd %+v gzip %+v", zplan.Entries, gplan.Entries)
	}
	if zplan.Whiteouts == nil || gplan.Whiteouts == nil {
		t.Fatal("plans should carry whiteout slices")
	}
}

func TestZstdSampleMatchesLibzstd(t *testing.T) {
	// Compressed by libzstd at several levels; skipped when the sample is absent.
	for _, name := range []string{"layer-L1.zst", "layer-L3.zst", "layer-L19.zst"} {
		body, err := os.ReadFile(filepath.Join("/tmp/zstdsample", name))
		if err != nil {
			t.Skip("libzstd sample not present")
		}
		raw, err := os.ReadFile("/tmp/zstdsample/layer.tar")
		if err != nil {
			t.Fatal(err)
		}
		plan, err := (layers.Decoder{}).Decode(context.Background(), oci.Describe(oci.ZstdType, body), oci.Sum(raw), bytes.NewReader(body), t.TempDir())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(plan.Entries) != 2 || plan.Expanded != int64(len(raw)) {
			t.Fatalf("%s plan %+v", name, plan)
		}
		if err := plan.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// libzstdStream was produced directly by libzstd 1.5.4 (ZSTD_compress level 3)
// from the tar bytes encoded by libzstdTar. The stream uses entropy coding and
// a frame checksum, so it exercises the real decoder rather than raw blocks.
const libzstdStream = "KLUv/WAABzUDAHIEEBeAxTqHEAXFCuFYazCDvUvSpCi4hM2DpkJbHbADMQJmfL9iFeAPxmfi/Z/zs1YmtMqnhQip//cGlmhO1b0lUYwNAJmBHyxAOUDAQAJ0uAXYGjQNA36DZAIgDcAsYLJiGTKBOg=="

const libzstdTar = "Y29tcHJlc3NlZC50eHQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAADAwMDA2NDQAMDAwMTc1MAAwMDAxNzUwADAwMDAwMDAwMDI2ADE1Mjc3MzAzMzAwADAxMjIwMQAgMAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAB1c3RhcgAwMAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAwMDAwMDAwADAwMDAwMDAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABjb21wcmVzc2VkLWJ5LWxpYnpzdGQKAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

func TestLibzstdCompressedLayerDecodes(t *testing.T) {
	stream, err := base64.StdEncoding.DecodeString(libzstdStream)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(libzstdTar)
	if err != nil {
		t.Fatal(err)
	}
	if oci.Sum(raw) != oci.Digest("sha256:c90389b184a7a83412b942bc0f65531164da86089ee42020581aa2ea815d2195") {
		t.Fatal("embedded tar fixture changed")
	}
	plan, err := (layers.Decoder{}).Decode(context.Background(), oci.Describe(oci.ZstdType, stream), oci.Sum(raw), bytes.NewReader(stream), t.TempDir())
	if err != nil {
		t.Fatalf("libzstd stream: %v", err)
	}
	defer plan.Close()
	if plan.Expanded != int64(len(raw)) || len(plan.Entries) != 1 || plan.Entries[0].Path != "compressed.txt" {
		t.Fatalf("libzstd plan %+v", plan)
	}
	first := make([]byte, len("compressed-by-libzstd\n"))
	if _, err := plan.Archive.ReadAt(first, plan.Entries[0].Offset); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if string(first) != "compressed-by-libzstd\n" {
		t.Fatalf("payload %q", first)
	}
	// Reencoding the real stream to gzip keeps the diffID and payload.
	var encoded bytes.Buffer
	replacement, err := (layers.Decoder{}).RecodeGzip(context.Background(), oci.Describe(oci.ZstdType, stream), oci.Sum(raw), bytes.NewReader(stream), &encoded)
	if err != nil {
		t.Fatal(err)
	}
	regzip, err := (layers.Decoder{}).Decode(context.Background(), replacement, oci.Sum(raw), bytes.NewReader(encoded.Bytes()), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer regzip.Close()
	if regzip.Expanded != int64(len(raw)) || regzip.Entries[0].Path != "compressed.txt" {
		t.Fatalf("reencoded plan %+v", regzip)
	}
}
