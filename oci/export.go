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

type ExportReceipt struct {
	Destination string `json:"destination"`
	Index       Digest `json:"index"`
	Objects     int    `json:"objects"`
	Bytes       int64  `json:"bytes"`
}

func Export(ctx context.Context, destination string, images []NamedImage, copyBlob BlobCopy) (ExportReceipt, error) {
	dest, err := fsx.NewDestination(destination)
	if err != nil {
		return ExportReceipt{}, err
	}
	if len(images) == 0 {
		return ExportReceipt{}, fmt.Errorf("export requires at least one image")
	}
	images = append([]NamedImage(nil), images...)
	sort.Slice(images, func(i, j int) bool { return images[i].Name < images[j].Name })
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
	lastTag := ""
	for _, image := range images {
		if !SafeName(image.Name) || image.Name == lastTag {
			return ExportReceipt{}, fmt.Errorf("invalid or duplicate export label %q", image.Name)
		}
		lastTag = image.Name
		if err := image.Image.Validate(); err != nil {
			return ExportReceipt{}, err
		}
		d := image.Image.Manifest
		d.Annotations = cloneAnnotations(d.Annotations)
		d.Annotations[RefName] = image.Name
		index.Manifests = append(index.Manifests, d)
		for _, desc := range image.Image.Closure() {
			size, present := seen[desc.Digest]
			if present {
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
	}
	data, err := json.Marshal(index)
	if err != nil {
		return ExportReceipt{}, err
	}
	receipts.Index = Sum(data)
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
