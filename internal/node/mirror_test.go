package node_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"layerstitch/content"
	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
)

// fragmentedSource reads from a backing layout but can fail or truncate a
// selected digest, and it records which references were resolved.
type fragmentedSource struct {
	layout      oci.Layout
	fail        map[oci.Digest]bool
	truncate    map[oci.Digest]bool
	entries     []string
	opens       []oci.Digest
	failOnEntry bool
}

func (s *fragmentedSource) Entry(ctx context.Context, ref string) (oci.Descriptor, error) {
	s.entries = append(s.entries, ref)
	if s.failOnEntry {
		return oci.Descriptor{}, errors.New("primary entry read interrupted")
	}
	return s.layout.Entry(ctx, ref)
}

func (s *fragmentedSource) Open(ctx context.Context, d oci.Descriptor) (io.ReadCloser, error) {
	s.opens = append(s.opens, d.Digest)
	if s.fail[d.Digest] {
		return nil, errors.New("simulated read interruption")
	}
	reader, err := s.layout.Open(ctx, d)
	if err != nil {
		return nil, err
	}
	if s.truncate[d.Digest] {
		return io.NopCloser(io.LimitReader(reader, d.Size/2)), nil
	}
	return reader, nil
}

func fragments(t *testing.T, path string) *fragmentedSource {
	t.Helper()
	layout, err := oci.OpenLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	return &fragmentedSource{layout: layout, fail: map[oci.Digest]bool{}, truncate: map[oci.Digest]bool{}}
}

func manifestLayers(t *testing.T, data *fixture.Data, manifest oci.Descriptor) []oci.Descriptor {
	t.Helper()
	var m oci.Manifest
	if err := json.Unmarshal(data.Objects[manifest.Digest], &m); err != nil {
		t.Fatal(err)
	}
	return m.Layers
}

// mirrorLayout writes a layout whose single index member is substitute, while
// carrying the original object bytes under their real digests. That makes a
// same-named tag point at a different image.
func mirrorLayout(t *testing.T, data *fixture.Data, destination string, substitute oci.Descriptor) {
	t.Helper()
	mirror := fixture.New()
	for digest, bytes := range data.Objects {
		mirror.Objects[digest] = bytes
	}
	for digest, kind := range data.Types {
		mirror.Types[digest] = kind
	}
	mirror.Top = mirror.Index(substitute)
	if err := mirror.Write(destination); err != nil {
		t.Fatal(err)
	}
}

func TestImportFallsBackByDigestAfterInterruptedRead(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	layer := manifestLayers(t, data, data.AMD)[0]
	primary := fragments(t, path)
	primary.fail[layer.Digest] = true

	secondary := fragments(t, path)
	result, err := n.ImportSources(ctx, []oci.Source{primary, secondary}, "amd64", "app", platform(t, "linux/amd64"))
	if err != nil {
		t.Fatalf("import with mirror: %v", err)
	}
	if result.Binding.Manifest != data.AMD.Digest || result.WrittenObjects != 4 {
		t.Fatalf("receipt %+v", result)
	}
	if result.MirrorObjects != 1 || len(result.MirroredObjects) != 1 ||
		result.MirroredObjects[0].Digest != layer.Digest || result.MirroredObjects[0].Source != 1 {
		t.Fatalf("mirror accounting %+v", result.MirroredObjects)
	}
	if result.MirrorBytes != layer.Size {
		t.Fatalf("mirror bytes %d", result.MirrorBytes)
	}
	if _, err := n.VerifyImage(ctx, "app"); err != nil {
		t.Fatalf("stored closure: %v", err)
	}
}

func TestImportRereadsInterruptedObjectFromMirror(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	layer := manifestLayers(t, data, data.AMD)[0]
	// The primary read fails after emitting half of the object's bytes.
	layout, err := oci.OpenLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	primary := &brokenStreamSource{layout: layout, digest: layer.Digest}
	secondary := fragments(t, path)
	result, err := n.ImportSources(ctx, []oci.Source{primary, secondary}, "amd64", "app", platform(t, "linux/amd64"))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if primary.attempts != 1 {
		t.Fatalf("primary attempts %d", primary.attempts)
	}
	if result.MirrorObjects != 1 || result.MirroredObjects[0].Digest != layer.Digest ||
		result.MirroredObjects[0].Source != 1 {
		t.Fatalf("mirror accounting %+v", result.MirroredObjects)
	}
	if result.WrittenObjects != 4 {
		t.Fatalf("objects written %+v", result)
	}
	// Partial primary bytes were discarded; the stored object verifies.
	if _, err := n.VerifyImage(ctx, "app"); err != nil {
		t.Fatalf("stored closure: %v", err)
	}
}

// brokenStreamSource returns half of one object's bytes, then a read error.
type brokenStreamSource struct {
	layout   oci.Layout
	digest   oci.Digest
	attempts int
}

func (s *brokenStreamSource) Entry(ctx context.Context, ref string) (oci.Descriptor, error) {
	return s.layout.Entry(ctx, ref)
}

func (s *brokenStreamSource) Open(ctx context.Context, d oci.Descriptor) (io.ReadCloser, error) {
	reader, err := s.layout.Open(ctx, d)
	if err != nil {
		return nil, err
	}
	if d.Digest != s.digest {
		return reader, nil
	}
	s.attempts++
	return &breakingReader{inner: reader, remaining: d.Size / 2}, nil
}

type breakingReader struct {
	inner     io.ReadCloser
	remaining int64
}

func (b *breakingReader) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, errors.New("connection reset mid-stream")
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.inner.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *breakingReader) Close() error { return b.inner.Close() }

func TestMirrorTagCannotChangeSelection(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	primary := fragments(t, path)
	// The mirror's "amd64" tag points at the arm64 image.
	mirrorPath := filepath.Join(t.TempDir(), "mirror")
	mirrorLayout(t, data, mirrorPath, data.ARM)
	secondary := fragments(t, mirrorPath)
	primary.fail[manifestLayers(t, data, data.AMD)[0].Digest] = true

	result, err := n.ImportSources(ctx, []oci.Source{primary, secondary}, "amd64", "app", platform(t, "linux/amd64"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Binding.Manifest != data.AMD.Digest || result.Chain == "" {
		t.Fatalf("mirror tag changed selection: %+v", result)
	}
	if result.Platform.Architecture != "amd64" {
		t.Fatalf("platform %+v", result.Platform)
	}
	if len(secondary.entries) != 0 {
		t.Fatalf("mirror was asked to resolve a reference: %v", secondary.entries)
	}
	for _, entry := range primary.entries {
		if entry != "amd64" {
			t.Fatalf("primary entry %q", entry)
		}
	}
}

func TestMirrorCannotSubstituteDifferentBytes(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	layer := manifestLayers(t, data, data.AMD)[0]
	primary := fragments(t, path)
	primary.fail[layer.Digest] = true
	// The mirror has a same-sized but different blob at the descriptor path.
	mirrorPath := filepath.Join(t.TempDir(), "mirror")
	mirrorLayout(t, data, mirrorPath, data.AMD)
	corrupt := append([]byte(nil), data.Objects[layer.Digest]...)
	corrupt[0] ^= 1
	if err := os.WriteFile(filepath.Join(mirrorPath, "blobs", "sha256", layer.Digest.Hex()), corrupt, 0644); err != nil {
		t.Fatal(err)
	}
	secondary := fragments(t, mirrorPath)
	_, err := n.ImportSources(ctx, []oci.Source{primary, secondary}, "amd64", "app", platform(t, "linux/amd64"))
	if err == nil {
		t.Fatal("corrupt mirror blob was accepted")
	}
	status, err := n.Status(ctx)
	if err != nil || len(status.Tags) != 0 {
		t.Fatalf("failed import published a tag: %+v %v", status, err)
	}
	if _, err := n.VerifyImage(ctx, "app"); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("tag present after failure: %v", err)
	}
}

func TestAllSourcesMissingObjectPreservesPriorTag(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	prior := importImage(t, n, path, "amd64", "app", "linux/amd64")
	primary := fragments(t, path)
	secondary := fragments(t, path)
	armLayer := manifestLayers(t, data, data.ARM)[0]
	primary.fail[armLayer.Digest] = true
	secondary.fail[armLayer.Digest] = true
	_, err := n.ImportSources(ctx, []oci.Source{primary, secondary}, "arm64", "app", platform(t, "linux/arm64/v8"))
	if err == nil {
		t.Fatal("import succeeded without the layer")
	}
	if !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("expected not-found classification, got %v", err)
	}
	status, err := n.Status(ctx)
	if err != nil || len(status.Tags) != 1 || status.Tags[0].Binding != prior.Binding {
		t.Fatalf("prior tag changed: %+v %v", status, err)
	}
	// The already-published image remains fully readable.
	if _, err := n.VerifyImage(ctx, "app"); err != nil {
		t.Fatalf("prior closure unreadable: %v", err)
	}
	out := filepath.Join(t.TempDir(), "layout")
	if _, err := n.Export(ctx, out, []string{"app"}); err != nil {
		t.Fatalf("prior export: %v", err)
	}
}

func TestImportLayoutsUsesNextLayoutByDigest(t *testing.T) {
	ctx := context.Background()
	n, data, path := nodeWithFixture(t)
	secondaryPath := filepath.Join(t.TempDir(), "mirror")
	if err := data.Write(secondaryPath); err != nil {
		t.Fatal(err)
	}
	// Remove the layer from the primary layout; the identical secondary keeps it.
	layer := manifestLayers(t, data, data.AMD)[0]
	if err := os.Remove(filepath.Join(path, "blobs", "sha256", layer.Digest.Hex())); err != nil {
		t.Fatal(err)
	}
	result, err := n.ImportLayouts(ctx, []string{path, secondaryPath}, "amd64", "app", platform(t, "linux/amd64"))
	if err != nil {
		t.Fatal(err)
	}
	if result.MirrorObjects != 1 || result.MirroredObjects[0].Source != 1 || result.MirroredObjects[0].Digest != layer.Digest {
		t.Fatalf("receipt %+v", result)
	}
	if _, err := n.VerifyImage(ctx, "app"); err != nil {
		t.Fatal(err)
	}
}

func TestContentImportFromRereadsAndReportsSource(t *testing.T) {
	ctx := context.Background()
	store, err := content.Open(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("mirror payload bytes")
	desc := oci.Describe(oci.TarType, payload)
	attempts := 0
	primary := func() (io.ReadCloser, error) {
		attempts++
		return io.NopCloser(&shortReader{data: payload, limit: len(payload) / 2}), nil
	}
	secondary := func() (io.ReadCloser, error) {
		return io.NopCloser(&shortReader{data: payload, limit: len(payload)}), nil
	}
	created, source, err := store.ImportFrom(ctx, desc, []content.Opener{primary, secondary})
	if err != nil || !created || source != 1 {
		t.Fatalf("import %v %d %v", created, source, err)
	}
	if attempts != 1 {
		t.Fatalf("short candidate attempts %d", attempts)
	}
	// The interrupted candidate's half-written bytes did not survive.
	if err := store.Copy(ctx, desc, io.Discard); err != nil {
		t.Fatalf("stored object: %v", err)
	}
}

type shortReader struct {
	data  []byte
	limit int
	read  int
}

func (s *shortReader) Read(p []byte) (int, error) {
	if s.read >= s.limit {
		return 0, io.EOF
	}
	n := copy(p, s.data[s.read:s.limit])
	s.read += n
	return n, nil
}

// Ensure the JSON receipt field names remain stable.
func TestImportReceiptJSONFieldNames(t *testing.T) {
	raw, err := json.Marshal(node.ImportReceipt{})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mirrorObjects", "mirrorBytes", "mirroredObjects"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("missing receipt field %q in %s", name, raw)
		}
	}
}
