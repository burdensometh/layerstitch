package oci

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"layerstitch/internal/fsx"
)

type BlobCopy func(context.Context, Descriptor, io.Writer) error

type NamedImage struct {
	Name  string `json:"name"`
	Image Image  `json:"image"`
}

// NamedGraph exports one stored tag together with the complete object graph it
// was imported from. Objects retains the original descriptors, embedded index
// bytes, ordering and annotations, so nested indexes round-trip unchanged.
type NamedGraph struct {
	Name    string
	Top     Descriptor
	Objects []Descriptor
}

type ExportReceipt struct {
	Destination string `json:"destination"`
	Index       Digest `json:"index"`
	Objects     int    `json:"objects"`
	Bytes       int64  `json:"bytes"`
	Platforms   int    `json:"platforms"`
	Indexes     int    `json:"indexes"`
}

func Export(ctx context.Context, destination string, images []NamedImage, copyBlob BlobCopy) (ExportReceipt, error) {
	graphs := make([]NamedGraph, 0, len(images))
	for _, image := range images {
		graphs = append(graphs, NamedGraph{Name: image.Name, Top: image.Image.Manifest, Objects: image.Image.Closure()})
	}
	return export(ctx, destination, graphs, copyBlob)
}

// ExportGraphs publishes a new OCI Layout for tags carrying complete graphs.
// Each tag's top-level descriptor keeps its original bytes and annotations;
// only the tag annotation is added. Shared layers are written once by digest.
func ExportGraphs(ctx context.Context, destination string, graphs []NamedGraph, copyBlob BlobCopy) (ExportReceipt, error) {
	return export(ctx, destination, graphs, copyBlob)
}

func export(ctx context.Context, destination string, graphs []NamedGraph, copyBlob BlobCopy) (ExportReceipt, error) {
	dest, err := fsx.NewDestination(destination)
	if err != nil {
		return ExportReceipt{}, err
	}
	if len(graphs) == 0 {
		return ExportReceipt{}, fmt.Errorf("export requires at least one image")
	}
	graphs = append([]NamedGraph(nil), graphs...)
	sort.Slice(graphs, func(i, j int) bool { return graphs[i].Name < graphs[j].Name })
	stage, err := os.MkdirTemp(filepath.Dir(dest), ".layerstitch-layout-*")
	if err != nil {
		return ExportReceipt{}, err
	}
	defer os.RemoveAll(stage)
	objects := filepath.Join(stage, "blobs", "sha256")
	if err := os.MkdirAll(objects, 0755); err != nil {
		return ExportReceipt{}, err
	}
	index := Index{SchemaVersion: 2, MediaType: IndexType, Manifests: []Descriptor{}}
	receipts := ExportReceipt{Destination: dest}
	seen := map[Digest]int64{}
	platforms := map[Platform]bool{}
	indexes := 0
	lastTag := ""
	for _, graph := range graphs {
		if !SafeName(graph.Name) || graph.Name == lastTag {
			return ExportReceipt{}, fmt.Errorf("invalid or duplicate export label %q", graph.Name)
		}
		lastTag = graph.Name
		if err := graph.Top.Validate(); err != nil {
			return ExportReceipt{}, err
		}
		if len(graph.Objects) == 0 {
			return ExportReceipt{}, fmt.Errorf("%w: graph %q has no objects", ErrInvalid, graph.Name)
		}
		top := graph.Top
		top.Annotations = cloneAnnotations(top.Annotations)
		top.Annotations[RefName] = graph.Name
		index.Manifests = append(index.Manifests, top)
		topSeen := false
		for _, desc := range graph.Objects {
			if desc.Digest == graph.Top.Digest {
				if desc.Size != graph.Top.Size || kindsConflict(desc.MediaType, graph.Top.MediaType) {
					return ExportReceipt{}, fmt.Errorf("%w: graph root %s conflicts with its closure", ErrInvalid, desc.Digest)
				}
				topSeen = true
			}
			if p := desc.Platform; p != nil && p.OS == "linux" {
				platforms[*p] = true
			}
			if desc.MediaType == IndexType {
				indexes++
			}
			size, present := seen[desc.Digest]
			if present {
				// A shared layer appears once per platform but is written once.
				if size != desc.Size {
					return ExportReceipt{}, fmt.Errorf("%w: conflicting export length for %s", ErrInvalid, desc.Digest)
				}
				continue
			}
			path := filepath.Join(objects, desc.Digest.Hex())
			if err := persistBlob(ctx, path, desc, copyBlob); err != nil {
				return ExportReceipt{}, err
			}
			seen[desc.Digest] = desc.Size
			receipts.Objects++
			receipts.Bytes += desc.Size
		}
		if !topSeen {
			return ExportReceipt{}, fmt.Errorf("%w: graph %q does not contain its root %s", ErrInvalid, graph.Name, graph.Top.Digest)
		}
	}
	data, err := json.Marshal(index)
	if err != nil {
		return ExportReceipt{}, err
	}
	receipts.Index = Sum(data)
	receipts.Platforms = len(platforms)
	receipts.Indexes = indexes
	if err := fsx.Atomic(filepath.Join(stage, "index.json"), data, 0644); err != nil {
		return ExportReceipt{}, err
	}
	if err := fsx.Atomic(filepath.Join(stage, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`), 0644); err != nil {
		return ExportReceipt{}, err
	}
	for _, name := range []string{objects, filepath.Dir(objects), stage} {
		if err := fsx.SyncDir(name); err != nil {
			return ExportReceipt{}, err
		}
	}
	if err := fsx.PublishDirectory(ctx, stage, dest); err != nil {
		return ExportReceipt{}, err
	}
	return receipts, nil
}

func cloneAnnotations(annotations map[string]string) map[string]string {
	result := map[string]string{}
	for key, value := range annotations {
		result[key] = value
	}
	return result
}

func persistBlob(ctx context.Context, path string, d Descriptor, copyBlob BlobCopy) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := copyBlob(ctx, d, f); err != nil {
		return fmt.Errorf("export %s: %w", strings.TrimPrefix(string(d.Digest), "sha256:"), err)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return f.Close()
}
