package catalog_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"layerstitch/catalog"
	"layerstitch/internal/fixture"
	"layerstitch/oci"
)

func TestCatalogReadsLegacyStateWithoutGraphs(t *testing.T) {
	dir := t.TempDir()
	// A catalog written by the single-platform implementation has no graphs
	// field; it must still open and validate.
	legacy := `{"version":1,"generation":1,"refs":{},"images":{},"snapshots":{},"prepared":{},"retired":{},"views":{},"pins":{}}`
	if err := os.WriteFile(filepath.Join(dir, "catalog.v1.json"), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := catalog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = repo.View(context.Background(), func(tx *catalog.Tx) error {
		if len(tx.State.Graphs) != 0 || tx.State.Generation != 1 {
			t.Fatalf("legacy state %+v", tx.State)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func resolvedGraph(t *testing.T) (oci.Graph, *fixture.Data) {
	t.Helper()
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
	graph, _, err := oci.ResolveGraph(context.Background(), layout, "")
	if err != nil {
		t.Fatal(err)
	}
	return graph, data
}

func TestBindGraphBindsLeafAndRetainsClosure(t *testing.T) {
	graph, data := resolvedGraph(t)
	var arm oci.Image
	for _, image := range graph.Images {
		if image.Manifest.Digest == data.ARM.Digest {
			arm = image
		}
	}
	repo, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = repo.Update(context.Background(), func(tx *catalog.Tx) error {
		binding, err := tx.BindGraph("multi", graph, arm)
		if err != nil {
			return err
		}
		if binding.Graph != data.Top.Digest || binding.Manifest != data.ARM.Digest {
			t.Fatalf("binding %+v", binding)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = repo.View(context.Background(), func(tx *catalog.Tx) error {
		stored, ok := tx.State.TagGraph("multi")
		if !ok || stored.Top.Digest != data.Top.Digest || len(stored.Images) != 4 {
			t.Fatalf("stored graph %+v ok=%v", stored, ok)
		}
		if len(stored.Platforms) != 2 {
			t.Fatalf("platforms %+v", stored.Platforms)
		}
		if len(tx.State.Images) != 4 {
			t.Fatalf("stored images %d", len(tx.State.Images))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBindGraphRejectsLeafOutsideGraph(t *testing.T) {
	graph, _ := resolvedGraph(t)
	other := oci.Image{
		Manifest: oci.Descriptor{MediaType: oci.ManifestType, Digest: oci.Sum([]byte("m")), Size: 1},
		Config:   oci.Descriptor{MediaType: oci.ConfigType, Digest: oci.Sum([]byte("c")), Size: 1},
		Layers:   []oci.Descriptor{}, Diffs: []oci.Digest{},
		Platform: oci.Platform{OS: "linux", Architecture: "amd64"},
	}
	repo, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = repo.Update(context.Background(), func(tx *catalog.Tx) error {
		if _, err := tx.BindGraph("x", graph, other); err == nil {
			t.Fatal("leaf outside graph accepted")
		}
		if _, err := tx.BindGraph("y", graph, graph.Images[0]); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
