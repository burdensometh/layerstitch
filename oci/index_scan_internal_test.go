package oci

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func jsonMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

// decodeIndexViaScanner mirrors DecodeIndex using only the streaming scan, so
// tests can assert the two paths produce identical member sets.
func decodeIndexViaScanner(t *testing.T, data []byte, platform Platform) []Descriptor {
	t.Helper()
	var got []Descriptor
	if err := scanIndexMembers(data, platform, func(d Descriptor) error {
		got = append(got, d)
		return nil
	}); err != nil {
		t.Fatalf("scanIndexMembers: %v", err)
	}
	return got
}

func descriptor(kind string, n int) Descriptor {
	return Descriptor{
		MediaType: kind,
		Digest:    Sum([]byte(fmt.Sprintf("desc-%d", n))),
		Size:      int64(n),
	}
}

func indexBytes(manifests ...Descriptor) []byte {
	data, err := jsonMarshal(Index{SchemaVersion: 2, MediaType: IndexType, Manifests: manifests})
	if err != nil {
		panic(err)
	}
	return data
}

func TestScanMembersMatchesDecodeIndex(t *testing.T) {
	members := []Descriptor{
		descriptor(ManifestType, 1),
		descriptor(IndexType, 2),
		descriptor(ManifestType, 3),
	}
	data := indexBytes(members...)

	want, err := DecodeIndex(data)
	if err != nil {
		t.Fatal(err)
	}
	got := decodeIndexViaScanner(t, data, Platform{})
	if !reflect.DeepEqual(got, want.Manifests) {
		t.Fatalf("scanner members differ from DecodeIndex\n got %+v\nwant %+v", got, want.Manifests)
	}
}

func TestScanMembersAppliesPlatformPrefilter(t *testing.T) {
	arm := descriptor(ManifestType, 1)
	armPlatform := Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}
	arm.Platform = &armPlatform
	amd := descriptor(ManifestType, 2)
	amdPlatform := Platform{OS: "linux", Architecture: "amd64"}
	amd.Platform = &amdPlatform

	data := indexBytes(arm, amd)
	got := decodeIndexViaScanner(t, data, Platform{OS: "linux", Architecture: "amd64"})
	if len(got) != 1 || got[0].Digest != amd.Digest {
		t.Fatalf("expected only AMD candidate, got %+v", got)
	}
}

func TestScanMembersPreservesDocumentOrder(t *testing.T) {
	members := []Descriptor{descriptor(ManifestType, 10), descriptor(ManifestType, 20), descriptor(ManifestType, 30)}
	data := indexBytes(members...)
	got := decodeIndexViaScanner(t, data, Platform{})
	if len(got) != 3 {
		t.Fatalf("expected 3 members, got %d", len(got))
	}
	for i, m := range got {
		if m.Digest != members[i].Digest {
			t.Fatalf("order broken at %d: got %s want %s", i, m.Digest, members[i].Digest)
		}
	}
}

func TestScanMembersRejectsInvalidDocumentsLikeDecodeIndex(t *testing.T) {
	id := Sum(nil)
	cases := []string{
		// missing required size
		fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q}]}`, ManifestType, id),
		// duplicate top-level key
		`{"schemaVersion":2,"schemaVersion":2,"manifests":[]}`,
		// trailing data
		`{"schemaVersion":2,"manifests":[]} {}`,
		// wrong schema version
		`{"schemaVersion":1,"manifests":[]}`,
		// wrong media type
		`{"schemaVersion":2,"mediaType":"text/plain","manifests":[]}`,
		// manifests missing
		`{"schemaVersion":2}`,
		// malformed member (not an object)
		`{"schemaVersion":2,"manifests":[123]}`,
		// duplicate descriptor key
		fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"mediaType":%q,"digest":%q,"size":1}]}`, ManifestType, ManifestType, id),
		// invalid JSON token
		`{"schemaVersion":2,"manifests":[}`,
	}
	for _, in := range cases {
		data := []byte(in)
		_, decodeErr := DecodeIndex(data)
		var scanErr error
		if err := scanIndexMembers(data, Platform{}, func(Descriptor) error { return nil }); err != nil {
			scanErr = err
		}
		if (decodeErr == nil) != (scanErr == nil) {
			t.Fatalf("parity mismatch for %q\n DecodeIndex=%v\n scan=%v", in, decodeErr, scanErr)
		}
		if decodeErr != nil && !errors.Is(scanErr, ErrInvalid) {
			t.Fatalf("scan error for %q not wrapped in ErrInvalid: %v", in, scanErr)
		}
	}
}

func TestScanMembersAcceptsValidDocumentsLikeDecodeIndex(t *testing.T) {
	id := Sum(nil)
	cases := []string{
		`{"schemaVersion":2,"manifests":[]}`,
		`{"schemaVersion":2,"mediaType":"","manifests":[]}`,
		// A non-manifest media type is parsed and validated but not yielded.
		fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q,"size":0}]}`, TarType, id),
		// extension keys and loose ordering
		fmt.Sprintf(`{"annotations":{},"manifests":[{"future":true,"mediaType":%q,"digest":%q,"size":1,"platform":{"os":"linux","architecture":"amd64"}}],"schemaVersion":2}`, ManifestType, id),
		// escaped string content
		fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q,"size":1,"annotations":{"k":"a\nb"}}]}`, ManifestType, id),
	}
	for _, in := range cases {
		data := []byte(in)
		decodeIdx, decodeErr := DecodeIndex(data)
		// A concrete Linux platform keeps platform-tagged members live, as in
		// every production Resolve call (platforms are validated upstream).
		request := Platform{OS: "linux", Architecture: "amd64"}
		var scanned []Descriptor
		scanErr := scanIndexMembers(data, request, func(d Descriptor) error {
			scanned = append(scanned, d)
			return nil
		})
		if (decodeErr == nil) != (scanErr == nil) {
			t.Fatalf("parity mismatch for %q\n DecodeIndex=%v\n scan=%v", in, decodeErr, scanErr)
		}
		// The scanner only yields index/manifest members; filter the reference
		// set the same way the resolver's media-type prefilter does.
		var expected []Descriptor
		for _, m := range decodeIdx.Manifests {
			if m.MediaType == IndexType || m.MediaType == ManifestType {
				expected = append(expected, m)
			}
		}
		if decodeErr == nil && len(scanned) != len(expected) {
			t.Fatalf("member count mismatch for %q\n got %+v\nwant %+v", in, scanned, expected)
		}
		if decodeErr == nil {
			for i := range scanned {
				if !reflect.DeepEqual(scanned[i], expected[i]) {
					t.Fatalf("member parity mismatch for %q\n got %+v\nwant %+v", in, scanned, expected)
				}
			}
		}
	}
}

func TestValidateStructureParity(t *testing.T) {
	valid := []string{
		`{"a":1}`,
		`{"a":{"b":[1,2,{"c":"d"}]},"e":null,"f":true}`,
		` {"x": "y"} `,
		`{"k":"a\nb"}`,
	}
	for _, in := range valid {
		if err := validateObject([]byte(in)); err != nil {
			t.Fatalf("valid doc rejected: %q: %v", in, err)
		}
	}
	invalid := []string{
		``,
		`[1,2]`,
		`{"a":1} extra`,
		`{"a":1,"a":2}`,
		`{"a":{"b":1,"b":2}}`,
		`{"a":}`,
		`{"a" 1}`,
		`{"a":[1,2,]}`,
		strings.Repeat(`{"a":`, 100) + `1`, // exceeds nesting limit
	}
	for _, in := range invalid {
		if err := validateObject([]byte(in)); err == nil {
			t.Fatalf("invalid doc accepted: %q", in)
		}
	}
}

// TestPlatformHeadMatchesMayMatchEquivalence locks the streaming prefilter to
// Platform.mayMatch across the full variant/OS/arch combination space.
func TestPlatformHeadMatchesMayMatchEquivalence(t *testing.T) {
	values := []string{"", "linux", "windows", "amd64", "arm64", "v8", "v7"}
	for _, wantOS := range values {
		for _, wantArch := range values {
			for _, wantVariant := range values {
				for _, candOS := range values {
					for _, candArch := range values {
						for _, candVariant := range values {
							want := Platform{OS: wantOS, Architecture: wantArch, Variant: wantVariant}
							candidate := Platform{OS: candOS, Architecture: candArch, Variant: candVariant}
							head := platformHead{
								os:           []byte(candOS),
								architecture: []byte(candArch),
								variant:      []byte(candVariant),
							}
							got := head.matches(want)
							expect := want.mayMatch(candidate)
							if got != expect {
								t.Fatalf("mismatch want=%+v candidate=%+v head=%v mayMatch=%v",
									want, candidate, got, expect)
							}
						}
					}
				}
			}
		}
	}
}

func TestStreamFullDescriptorContract(t *testing.T) {
	id := Sum([]byte("full"))
	platform := Platform{OS: "linux", Architecture: "amd64", Variant: ""}
	desc := Descriptor{
		MediaType:   ManifestType,
		Digest:      id,
		Size:        42,
		Platform:    &platform,
		Annotations: map[string]string{"org.opencontainers.image.ref.name": "tag"},
	}
	// Wrap in an index so the scanner recovers the member span.
	indexData := indexBytes(desc)
	wantPlatform := Platform{OS: "linux", Architecture: "amd64"}
	var got Descriptor
	found := false
	if err := scanIndexMembers(indexData, wantPlatform, func(d Descriptor) error {
		got = d
		found = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("surviving descriptor was not yielded")
	}
	if !reflect.DeepEqual(got, desc) {
		t.Fatalf("full descriptor mismatch\n got %+v\nwant %+v", got, desc)
	}
	// Missing size must fail through the streaming path too.
	missingSize := []byte(fmt.Sprintf(`{"mediaType":%q,"digest":%q}`, ManifestType, id))
	if err := scanIndexMembers(
		[]byte(fmt.Sprintf(`{"schemaVersion":2,"manifests":[%s]}`, missingSize)),
		Platform{}, func(Descriptor) error { return nil },
	); err == nil {
		t.Fatal("missing size accepted by streaming scanner")
	}
}
