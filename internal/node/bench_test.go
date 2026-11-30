package node_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
	"layerstitch/reclaim"
)

type memorySource struct {
	fixture *fixture.Data
	opens   int
}

func (s *memorySource) Entry(context.Context, string) (oci.Descriptor, error) {
	return s.fixture.Top, nil
}

func (s *memorySource) Open(_ context.Context, d oci.Descriptor) (io.ReadCloser, error) {
	s.opens++
	value, exists := s.fixture.Objects[d.Digest]
	if !exists {
		return nil, oci.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(value)), nil
}

func BenchmarkIndexPlatformSelect(b *testing.B) {
	d, err := fixture.Local()
	if err != nil {
		b.Fatal(err)
	}
	candidates := make([]oci.Descriptor, 512, 513)
	for i := range candidates {
		candidates[i] = d.ARM
	}
	candidates = append(candidates, d.AMD)
	d.Top = d.Index(candidates...)
	source := &memorySource{fixture: d}
	p := platform(b, "linux/amd64")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		img, _, err := oci.Resolve(context.Background(), source, "", p)
		if err != nil || img.Manifest.Digest != d.AMD.Digest {
			b.Fatalf("resolved %+v %v", img, err)
		}
	}
	b.ReportMetric(float64(source.opens)/float64(b.N), "objects/op")
}

func BenchmarkLayerDecodeReplay(b *testing.B) {
	ctx := context.Background()
	n, _, _ := nodeWithFixture(b)
	payload := strings.Repeat("packaged-file-bytes\n", 1<<17)
	raw, err := fixture.Archive([]fixture.Entry{{Name: "payload", Data: payload}})
	if err != nil {
		b.Fatal(err)
	}
	compressed, err := fixture.Gzip(raw, "benchmark")
	if err != nil {
		b.Fatal(err)
	}
	d := oci.Describe(oci.GzipType, compressed)
	diff := oci.Sum(raw)
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plan, err := n.Decoder.Decode(ctx, d, diff, bytes.NewReader(compressed), n.Roots.Scratch())
		if err != nil || plan.DiffID != diff || len(plan.Entries) != 1 {
			b.Fatalf("plan %+v %v", plan, err)
		}
		if err := plan.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSharedParentBranches(b *testing.B) {
	ctx := context.Background()
	uid, gid := os.Geteuid(), os.Getegid()
	d := fixture.New()
	base, err := fixture.Archive([]fixture.Entry{{Name: "large", Data: strings.Repeat("x", 256<<10), UID: uid, GID: gid}})
	if err != nil {
		b.Fatal(err)
	}
	baseDesc := d.Put(oci.TarType, base)
	p := platform(b, "linux/amd64")
	folder := b.TempDir()
	n, err := node.Open(filepath.Join(folder, "store"), node.Limits{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	var copied int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		sub, err := fixture.Archive([]fixture.Entry{{Name: "small", Data: fmt.Sprint(i), UID: uid, GID: gid}})
		if err != nil {
			b.Fatal(err)
		}
		subDesc := d.Put(oci.TarType, sub)
		m := d.Manifest(p, []oci.Descriptor{baseDesc, subDesc}, []oci.Digest{oci.Sum(base), oci.Sum(sub)})
		d.Top = d.Index(m)
		tag := fmt.Sprintf("branch-%d", i)
		res, err := n.Import(ctx, &memorySource{fixture: d}, "", tag, p)
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		root, err := n.Unpack(ctx, tag)
		if err != nil || root.Chain != res.Chain {
			b.Fatalf("root %+v %v", root, err)
		}
		copied += root.Layers[1].ParentCopiedBytes
	}
	b.ReportMetric(float64(copied)/float64(b.N), "copied-B/op")
}

func BenchmarkOverlappingReferencePrune(b *testing.B) {
	ctx := context.Background()
	n, _, folder := nodeWithFixture(b)
	for i := 0; i < 64; i++ {
		importImage(b, n, folder, "amd64", fmt.Sprintf("ref-%d", i), "linux/amd64")
	}
	if _, err := n.Unpack(ctx, "ref-0"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	var visits int
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		report, err := n.Collector().Collect(ctx, reclaim.Policy{DryRun: true})
		if err != nil || report.LiveBlobs != 4 || report.LiveRoots != 2 || len(report.Planned) != 0 {
			b.Fatalf("prune %+v %v", report, err)
		}
		visits += report.ReferenceVisits
	}
	b.ReportMetric(float64(visits)/float64(b.N), "visits/op")
}
