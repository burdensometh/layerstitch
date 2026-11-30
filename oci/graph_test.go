package oci_test

import (
	"context"
	"path/filepath"
	"testing"

	"layerstitch/internal/fixture"
	"layerstitch/oci"
)

func TestResolveGraphKeepsOrderAnnotationsAndOpaqueMembers(t *testing.T) {
	data, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "layout")
	if err := data.Write(path); err != nil {
		t.Fatal(err)
	}
	layout, err := oci.OpenLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	graph, metadata, err := oci.ResolveGraph(context.Background(), layout, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Validate(); err != nil {
		t.Fatal(err)
	}
	if graph.Top.Digest != data.Top.Digest {
		t.Fatalf("graph root %s want %s", graph.Top.Digest, data.Top.Digest)
	}
	// Four Linux leaves, two platforms, and the nested index plus the opaque
	// fixture member all remain in the closure.
	if len(graph.Images) != 4 {
		t.Fatalf("images %d want 4", len(graph.Images))
	}
	if got := len(graph.Platforms()); got != 2 {
		t.Fatalf("platforms %d want 2", got)
	}
	seen := map[oci.Digest]bool{}
	for _, desc := range graph.Objects {
		if seen[desc.Digest] {
			t.Fatalf("duplicate graph object %s", desc.Digest)
		}
		seen[desc.Digest] = true
	}
	for _, want := range []oci.Digest{data.Top.Digest, data.AMD.Digest, data.ARM.Digest, data.Alias.Digest, data.Empty.Digest} {
		if !seen[want] {
			t.Fatalf("missing object %s in graph", want)
		}
	}
	// Every manifest/config object has metadata readily available for import.
	for _, image := range graph.Images {
		if _, ok := metadata[image.Manifest.Digest]; !ok {
			t.Fatalf("missing manifest metadata for %s", image.Manifest.Digest)
		}
		if _, ok := metadata[image.Config.Digest]; !ok {
			t.Fatalf("missing config metadata for %s", image.Config.Digest)
		}
	}
}

func TestResolveGraphAcceptsManifestRoot(t *testing.T) {
	data, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "layout")
	if err := data.Write(path); err != nil {
		t.Fatal(err)
	}
	layout, err := oci.OpenLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	// A single manifest can seed a complete graph too; its closure is the leaf.
	graph, _, err := oci.ResolveGraph(context.Background(), layout, string(data.AMD.Digest))
	if err != nil {
		t.Fatal(err)
	}
	if graph.Top.Digest != data.AMD.Digest || len(graph.Images) != 1 || graph.Images[0].Platform.Architecture != "amd64" {
		t.Fatalf("manifest-rooted graph %+v", graph)
	}
	if len(graph.Objects) != 4 {
		t.Fatalf("manifest closure %d want 4", len(graph.Objects))
	}
}
