package layers_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"testing"

	"layerstitch/layers"
	"layerstitch/oci"
)

func gzipFixture(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	header := &tar.Header{Typeflag: tar.TypeReg, Name: "payload", Size: int64(len(data)), Mode: 0644, Format: tar.FormatPAX}
	if err := tw.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDecodeStreamVerifiesEachPassWithoutScratch(t *testing.T) {
	ctx := context.Background()
	raw := gzipFixture(t, bytes.Repeat([]byte("stream\n"), 1<<12))
	compressed := compress(t, raw)
	desc := oci.Describe(oci.GzipType, compressed)
	want := oci.Sum(raw)
	decoder := layers.Decoder{}
	plan, err := decoder.DecodeStream(ctx, desc, want, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(compressed)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Archive != nil || !plan.Streaming() || plan.TemporaryBytes() != 0 || plan.Expanded != int64(len(raw)) {
		t.Fatalf("streamed plan materialized scratch: %+v", plan)
	}
	if len(plan.Entries) != 1 || plan.Entries[0].Path != "payload" {
		t.Fatalf("entries %+v", plan.Entries)
	}
	if err := plan.Replay(ctx, func(entry layers.Entry, data io.Reader) error {
		got, err := io.ReadAll(data)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, bytes.Repeat([]byte("stream\n"), 1<<12)) {
			t.Fatal("replayed bytes differ")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if plan.ExtraReads() != 1 {
		t.Fatalf("extra reads %d", plan.ExtraReads())
	}
	if err := plan.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeStreamRejectsCorruptBodyAndWrongDiffID(t *testing.T) {
	ctx := context.Background()
	raw := gzipFixture(t, []byte("data"))
	compressed := compress(t, raw)
	desc := oci.Describe(oci.GzipType, compressed)
	source := func(body []byte) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	}
	decoder := layers.Decoder{}
	if _, err := decoder.DecodeStream(ctx, desc, oci.Sum([]byte("different")), source(compressed)); !errors.Is(err, oci.ErrInvalid) {
		t.Fatalf("wrong diffID: %v", err)
	}
	// The stored descriptor digest is checked before entries are replayed.
	mutated := append([]byte(nil), compressed...)
	mutated[len(mutated)/2] ^= 0xff
	if _, err := decoder.DecodeStream(ctx, desc, oci.Sum(raw), source(mutated)); err == nil {
		t.Fatal("corrupt body decoded")
	}
}

func TestReplayDetectsStoredBytesThatChangedAfterVerification(t *testing.T) {
	ctx := context.Background()
	raw := gzipFixture(t, []byte("data"))
	compressed := compress(t, raw)
	desc := oci.Describe(oci.GzipType, compressed)
	body := append([]byte(nil), compressed...)
	decoder := layers.Decoder{}
	plan, err := decoder.DecodeStream(ctx, desc, oci.Sum(raw), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	body[len(body)-1] ^= 0xff
	err = plan.Replay(ctx, func(layers.Entry, io.Reader) error { return nil })
	if err == nil {
		t.Fatal("replay accepted changed bytes")
	}
}

func compress(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
