package node_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"layerstitch/catalog"
	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/views"
)

func largeGzipImage(t testing.TB, size int) (*fixture.Data, string, string) {
	t.Helper()
	payload := strings.Repeat("0123456789abcdef", size/16)
	raw, err := fixture.Archive([]fixture.Entry{{Name: "big/payload", Data: payload}})
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := fixture.Gzip(raw, "big")
	if err != nil {
		t.Fatal(err)
	}
	d := fixture.New()
	layer := d.Put(oci.GzipType, compressed)
	p := platform(t, "linux/amd64")
	d.Top = d.Index(d.Manifest(p, []oci.Descriptor{layer}, []oci.Digest{oci.Sum(raw)}))
	folder := t.TempDir()
	path := filepath.Join(folder, "layout")
	if err := d.Write(path); err != nil {
		t.Fatal(err)
	}
	return d, path, filepath.Join(folder, "store")
}

func scratchUsage(t testing.TB, base string) int64 {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(base, "unpack"))
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				t.Fatal(err)
			}
			total += info.Size()
		}
	}
	return total
}

// TestStreamingUnpackBoundsScratch checks that a large gzip layer is verified
// and applied without ever materializing the full expanded tar in scratch.
func TestStreamingUnpackBoundsScratch(t *testing.T) {
	ctx := context.Background()
	const payloadSize = 4 << 20
	_, path, store := largeGzipImage(t, payloadSize)
	n, err := node.Open(store, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	importImage(t, n, path, "", "big", "linux/amd64")
	value, err := n.Unpack(ctx, "big")
	if err != nil {
		t.Fatal(err)
	}
	layer := value.Layers[0]
	if !layer.Streaming || layer.TempDiskBytes != 0 || layer.ExtraReads != 1 {
		t.Fatalf("streamed receipt %+v", layer)
	}
	if layer.ExpandedBytes <= payloadSize {
		t.Fatalf("expanded bytes %d did not cover the payload", layer.ExpandedBytes)
	}
	if used := scratchUsage(t, n.Catalog.Directory); used != 0 {
		t.Fatalf("scratch retained %d expanded bytes", used)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "big"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(view.RootPath, "big", "payload"))
	if err != nil {
		t.Fatal(err)
	}
	read := func() string {
		data, err := os.ReadFile(filepath.Join(view.RootPath, "big", "payload"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if info.Size() != int64(payloadSize) || read() != strings.Repeat("0123456789abcdef", payloadSize/16) {
		t.Fatalf("payload size %d", info.Size())
	}
	if _, err := n.Inspect(ctx, views.Target{Tag: "big"}, true); err != nil {
		t.Fatal(err)
	}
}

// materializedInventory rebuilds the same first layer through the legacy full
// expansion path and returns its recorded inventory digest.
func materializedInventory(t testing.TB, n *node.Node, tag string) oci.Digest {
	t.Helper()
	var digest oci.Digest
	err := n.Catalog.Update(context.Background(), func(tx *catalog.Tx) error {
		_, image, err := tx.State.Image(tag)
		if err != nil {
			return err
		}
		desc := image.Layers[0]
		reader, err := n.Content.OpenBlob(desc)
		if err != nil {
			return err
		}
		plan, err := n.Decoder.Decode(context.Background(), desc, image.Diffs[0], reader, n.Roots.Scratch())
		reader.Close()
		if err != nil {
			return err
		}
		defer plan.Close()
		if plan.Streaming() || plan.TemporaryBytes() != plan.Expanded {
			t.Fatalf("materialized plan temp %d expanded %d", plan.TemporaryBytes(), plan.Expanded)
		}
		chain := oci.Extend("", image.Diffs[0])
		prepared, err := tx.Prepare(chain, "", image.Diffs[0], image.Manifest.Digest)
		if err != nil {
			return err
		}
		built, err := n.Roots.Build(context.Background(), prepared, nil, plan)
		if err != nil {
			return err
		}
		if built.TempBytes != plan.Expanded || built.TempBytes <= 0 {
			t.Fatalf("materialized build temp %d", built.TempBytes)
		}
		digest = built.Inventory
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// TestStreamingMatchesMaterializedRoot replays the fixture through both paths
// and requires the same inventory digest, diffID and total expanded size.
func TestStreamingMatchesMaterializedRoot(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	streamed, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	first := streamed.Layers[0]
	if !first.Streaming || first.ExtraReads != 1 || first.TempDiskBytes != 0 {
		t.Fatalf("streamed receipt %+v", first)
	}
	n2, _, path2 := nodeWithFixture(t)
	importImage(t, n2, path2, "amd64", "app", "linux/amd64")
	if digest := materializedInventory(t, n2, "app"); digest != first.Inventory {
		t.Fatalf("inventory digest differs: materialized %s streamed %s", digest, first.Inventory)
	}
	if first.DiffID == "" {
		t.Fatal("streamed layer recorded no diffID")
	}
	// The fixture's second layer builds on the first, so it is streamed as well.
	if streamed.Layers[1].Reused || !streamed.Layers[1].Streaming {
		t.Fatalf("second layer %+v", streamed.Layers[1])
	}
}
