package oci_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"layerstitch/internal/fixture"
	"layerstitch/oci"
)

func TestRequiredDescriptorSizeAndUniqueObjectFields(t *testing.T) {
	id := oci.Sum(nil)
	for _, value := range []string{
		fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q}]}`, oci.TarType, id),
		`{"schemaVersion":2,"schemaVersion":2,"manifests":[]}`,
		`{"schemaVersion":2,"manifests":[]} {}`,
	} {
		if _, err := oci.DecodeIndex([]byte(value)); err == nil {
			t.Fatalf("invalid index accepted: %s", value)
		}
	}
	explicit := fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q,"size":0}]}`, oci.TarType, id)
	if _, err := oci.DecodeIndex([]byte(explicit)); err != nil {
		t.Fatalf("explicit zero descriptor: %v", err)
	}
}

func TestIndexSkipsUnannotatedForeignPlatform(t *testing.T) {
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	foreign := d.Manifest(oci.Platform{OS: "windows", Architecture: "amd64"}, []oci.Descriptor{}, []oci.Digest{})
	foreign.Platform = nil
	d.Top = d.Index(foreign, d.AMD)
	path := filepath.Join(t.TempDir(), "layout")
	if err := d.Write(path); err != nil {
		t.Fatal(err)
	}
	layout, err := oci.OpenLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	image, _, err := oci.Resolve(context.Background(), layout, "", oci.Platform{OS: "linux", Architecture: "amd64"})
	if err != nil || image.Manifest.Digest != d.AMD.Digest {
		t.Fatalf("selected %+v: %v", image, err)
	}
}
