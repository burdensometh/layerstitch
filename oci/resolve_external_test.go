package oci_test

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"testing"

	"layerstitch/internal/fixture"
	"layerstitch/oci"
)

// memSource serves fixture objects from memory and counts object opens so the
// tests can assert selection never triggers extra object requests.
type memSource struct {
	data  *fixture.Data
	top   oci.Descriptor
	opens int
}

func (s *memSource) Entry(context.Context, string) (oci.Descriptor, error) {
	return s.top, nil
}

func (s *memSource) Open(_ context.Context, d oci.Descriptor) (io.ReadCloser, error) {
	s.opens++
	value, ok := s.data.Objects[d.Digest]
	if !ok {
		return nil, oci.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(value)), nil
}

// TestUnknownPlatformCandidateCanMatchFirst verifies that an index entry whose
// platform omits the variant remains a mayMatch candidate for a variant-scoped
// request and is chosen when it appears before other candidates.
func TestUnknownPlatformCandidateCanMatchFirst(t *testing.T) {
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	loose := d.ARM
	if loose.Platform == nil {
		t.Fatal("fixture ARM descriptor lacks platform")
	}
	loosePlatform := *loose.Platform
	loosePlatform.Variant = ""
	loose.Platform = &loosePlatform

	nested := d.Index(loose, d.AMD)
	top := d.Index(nested, d.ARM)
	source := &memSource{data: d, top: top}

	image, _, err := oci.Resolve(context.Background(), source, "", oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if image.Manifest.Digest != d.ARM.Digest {
		t.Fatalf("unknown-platform first match broken: got %s want %s", image.Manifest.Digest, d.ARM.Digest)
	}
}

// TestNestedCandidateOrderPreserved ensures depth-first document order: an
// exact match nested in the first index beats an exact top-level sibling.
func TestNestedCandidateOrderPreserved(t *testing.T) {
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	nested := d.Index(d.AMD, d.ARM)
	top := d.Index(nested, d.AMD)
	source := &memSource{data: d, top: top}

	image, _, err := oci.Resolve(context.Background(), source, "", oci.Platform{OS: "linux", Architecture: "amd64"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if image.Manifest.Digest != d.AMD.Digest {
		t.Fatalf("expected AMD manifest, got %s", image.Manifest.Digest)
	}
}

// TestResolveReaderMatchesResolve confirms the low-allocation entry point
// returns the same image and pre-read metadata as the frozen Resolve API.
func TestResolveReaderMatchesResolve(t *testing.T) {
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	platform := oci.Platform{OS: "linux", Architecture: "amd64"}

	first := &memSource{data: d, top: d.Top}
	want, wantMeta, err := oci.Resolve(context.Background(), first, "", platform)
	if err != nil {
		t.Fatal(err)
	}
	second := &memSource{data: d, top: d.Top}
	got, err := oci.ResolveReader(context.Background(), second, "", platform)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Image, want) {
		t.Fatalf("image mismatch\n got %+v\nwant %+v", got.Image, want)
	}
	if string(got.Manifest) != string(wantMeta[want.Manifest.Digest]) {
		t.Fatal("manifest metadata mismatch")
	}
	if string(got.Config) != string(wantMeta[want.Config.Digest]) {
		t.Fatal("config metadata mismatch")
	}
	if data, ok := got.Metadata(got.Image.Manifest.Digest); !ok || !bytes.Equal(data, got.Manifest) {
		t.Fatal("Metadata lookup failed for manifest")
	}
	if _, ok := got.Metadata(oci.Sum([]byte("not-present"))); ok {
		t.Fatal("Metadata lookup should miss unknown digest")
	}
}

// TestSelectionObjectRequestCount ensures the streaming path opens exactly the
// selected manifest, its config, and the entry index — no descriptor reads for
// the hundreds of rejected platform candidates.
func TestSelectionObjectRequestCount(t *testing.T) {
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	candidates := make([]oci.Descriptor, 512, 513)
	for i := range candidates {
		candidates[i] = d.ARM
	}
	candidates = append(candidates, d.AMD)
	source := &memSource{data: d, top: d.Index(candidates...)}

	image, _, err := oci.Resolve(context.Background(), source, "", oci.Platform{OS: "linux", Architecture: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if image.Manifest.Digest != d.AMD.Digest {
		t.Fatalf("wrong manifest selected: %s", image.Manifest.Digest)
	}
	if source.opens != 3 {
		t.Fatalf("expected 3 object opens (index, manifest, config), got %d", source.opens)
	}
}
