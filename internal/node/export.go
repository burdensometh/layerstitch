package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"layerstitch/internal/fsx"
	"layerstitch/oci"
)

// compatExport collects the staged blobs, rewritten manifests and index for a
// gzip-compatible layout before anything becomes visible.
type compatExport struct {
	stage     string
	objects   string
	seen      map[oci.Digest]int64
	reencoded map[oci.Digest]oci.Descriptor
	index     oci.Index
	bytes     int64
	reencode  int
	hook      func(context.Context, oci.Descriptor) error
}

func (n *Node) exportCompatible(ctx context.Context, destination string, images []oci.NamedImage) (oci.ExportReceipt, int, error) {
	if len(images) == 0 {
		return oci.ExportReceipt{}, 0, fmt.Errorf("export requires at least one image")
	}
	images = append([]oci.NamedImage(nil), images...)
	sort.Slice(images, func(i, j int) bool { return images[i].Name < images[j].Name })
	stage, err := os.MkdirTemp(filepath.Dir(destination), ".layerstitch-layout-*")
	if err != nil {
		return oci.ExportReceipt{}, 0, err
	}
	defer os.RemoveAll(stage)
	objects := filepath.Join(stage, "blobs", "sha256")
	if err := os.MkdirAll(objects, 0755); err != nil {
		return oci.ExportReceipt{}, 0, err
	}
	work := compatExport{
		stage: stage, objects: objects, seen: map[oci.Digest]int64{},
		reencoded: map[oci.Digest]oci.Descriptor{},
		index:     oci.Index{SchemaVersion: 2, MediaType: oci.IndexType, Manifests: []oci.Descriptor{}},
		hook:      n.BeforeCompatManifest,
	}
	lastTag := ""
	for _, image := range images {
		if !oci.SafeName(image.Name) || image.Name == lastTag {
			return oci.ExportReceipt{}, 0, fmt.Errorf("invalid or duplicate export label %q", image.Name)
		}
		lastTag = image.Name
		if err := image.Image.Validate(); err != nil {
			return oci.ExportReceipt{}, 0, err
		}
		manifest, err := n.compatibilityManifest(ctx, &work, image.Image)
		if err != nil {
			return oci.ExportReceipt{}, 0, fmt.Errorf("image %q: %w", image.Name, err)
		}
		desc := oci.Descriptor{MediaType: oci.ManifestType, Digest: oci.Sum(manifest), Size: int64(len(manifest)), Platform: image.Image.Manifest.Platform}
		if err := persistExisting(ctx, &work, desc, manifest); err != nil {
			return oci.ExportReceipt{}, 0, err
		}
		if work.hook != nil {
			if err := work.hook(ctx, desc); err != nil {
				return oci.ExportReceipt{}, 0, err
			}
		}
		desc.Annotations = cloneMap(image.Image.Manifest.Annotations)
		desc.Annotations[oci.RefName] = image.Name
		work.index.Manifests = append(work.index.Manifests, desc)
	}
	data, err := json.Marshal(work.index)
	if err != nil {
		return oci.ExportReceipt{}, 0, err
	}
	receipt := oci.ExportReceipt{Destination: destination, Index: oci.Sum(data), Objects: len(work.seen), Bytes: work.bytes}
	if err := fsx.Atomic(filepath.Join(stage, "index.json"), data, 0644); err != nil {
		return oci.ExportReceipt{}, 0, err
	}
	if err := fsx.Atomic(filepath.Join(stage, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`), 0644); err != nil {
		return oci.ExportReceipt{}, 0, err
	}
	for _, name := range []string{objects, filepath.Dir(objects), stage} {
		if err := fsx.SyncDir(name); err != nil {
			return oci.ExportReceipt{}, 0, err
		}
	}
	if err := fsx.PublishDirectory(ctx, stage, destination); err != nil {
		return oci.ExportReceipt{}, 0, err
	}
	return receipt, work.reencode, nil
}

// compatibilityManifest writes every object referenced by one image, then
// returns the manifest bytes that bind the copied and re-encoded layers.
func (n *Node) compatibilityManifest(ctx context.Context, work *compatExport, image oci.Image) ([]byte, error) {
	original, err := n.readBlob(ctx, image.Manifest)
	if err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	manifest, err := oci.DecodeManifest(original)
	if err != nil {
		return nil, err
	}
	if err := n.copyBlob(ctx, work, image.Config); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	replacements := make([]oci.ReencodePreparation, 0, len(image.Layers))
	for i, desc := range image.Layers {
		if desc.MediaType != oci.ZstdType {
			if err := n.copyBlob(ctx, work, desc); err != nil {
				return nil, fmt.Errorf("layer %d: %w", i, err)
			}
			continue
		}
		replacement, err := n.reencodeLayer(ctx, work, desc, image.Diffs[i])
		if err != nil {
			return nil, fmt.Errorf("layer %d: %w", i, err)
		}
		replacements = append(replacements, oci.ReencodePreparation{
			Index: i, MediaType: replacement.MediaType, Digest: replacement.Digest, Size: replacement.Size,
		})
	}
	if len(replacements) == 0 {
		// Nothing to translate. The untouched manifest already describes only
		// readable encodings.
		return original, nil
	}
	rewritten, _, err := oci.CompatibilityManifest(original, manifest, replacements)
	return rewritten, err
}

// reencodeLayer streams one stored zstd layer into a gzip HTTP-safe object and
// returns its descriptor. The gzip object is staged immediately. A source layer
// shared by several images is re-encoded once.
func (n *Node) reencodeLayer(ctx context.Context, work *compatExport, desc oci.Descriptor, diff oci.Digest) (oci.Descriptor, error) {
	if prior, known := work.reencoded[desc.Digest]; known {
		return prior, nil
	}
	source, err := n.Content.OpenBlob(desc)
	if err != nil {
		return oci.Descriptor{}, err
	}
	defer source.Close()
	if err := ctx.Err(); err != nil {
		return oci.Descriptor{}, err
	}
	temporary, err := os.CreateTemp(work.objects, ".layerstitch-recode-*")
	if err != nil {
		return oci.Descriptor{}, err
	}
	defer os.Remove(temporary.Name())
	defer temporary.Close()
	encoded, err := n.Decoder.RecodeGzip(ctx, desc, diff, source, temporary)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if err := temporary.Sync(); err != nil {
		return oci.Descriptor{}, err
	}
	if err := temporary.Close(); err != nil {
		return oci.Descriptor{}, err
	}
	if existing, present := work.seen[encoded.Digest]; present {
		if existing != encoded.Size {
			return oci.Descriptor{}, fmt.Errorf("%w: conflicting export length for %s", oci.ErrInvalid, encoded.Digest)
		}
		work.reencoded[desc.Digest] = encoded
		work.reencode++
		return encoded, nil
	}
	target := filepath.Join(work.objects, encoded.Digest.Hex())
	if err := os.Rename(temporary.Name(), target); err != nil {
		return oci.Descriptor{}, err
	}
	if err := fsx.SyncDir(work.objects); err != nil {
		return oci.Descriptor{}, err
	}
	work.seen[encoded.Digest] = encoded.Size
	work.bytes += encoded.Size
	work.reencoded[desc.Digest] = encoded
	work.reencode++
	return encoded, nil
}

// copyBlob stages one unchanged descriptor by streaming its verified bytes.
func (n *Node) copyBlob(ctx context.Context, work *compatExport, desc oci.Descriptor) error {
	if size, present := work.seen[desc.Digest]; present {
		if size != desc.Size {
			return fmt.Errorf("%w: conflicting export length for %s", oci.ErrInvalid, desc.Digest)
		}
		return nil
	}
	target := filepath.Join(work.objects, desc.Digest.Hex())
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	if err := n.Content.Copy(ctx, desc, file); err != nil {
		file.Close()
		os.Remove(target)
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := fsx.SyncDir(work.objects); err != nil {
		return err
	}
	work.seen[desc.Digest] = desc.Size
	work.bytes += desc.Size
	return nil
}

// readBlob loads a bounded descriptor's bytes and matches them exactly.
func (n *Node) readBlob(ctx context.Context, desc oci.Descriptor) ([]byte, error) {
	if desc.Size > oci.MaxMetadata {
		return nil, fmt.Errorf("%w: object %s exceeds metadata budget", oci.ErrInvalid, desc.Digest)
	}
	reader, err := n.Content.OpenBlob(desc)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, readErr := io.ReadAll(io.LimitReader(fsx.Reader{Context: ctx, Input: reader}, desc.Size+1))
	if readErr != nil {
		return nil, readErr
	}
	if err := oci.Match(desc, data); err != nil {
		return nil, err
	}
	return data, nil
}

func persistExisting(ctx context.Context, work *compatExport, desc oci.Descriptor, data []byte) error {
	if existing, present := work.seen[desc.Digest]; present {
		if existing != desc.Size {
			return fmt.Errorf("%w: conflicting export length for %s", oci.ErrInvalid, desc.Digest)
		}
		return nil
	}
	if err := persistBytes(ctx, filepath.Join(work.objects, desc.Digest.Hex()), desc, data); err != nil {
		return err
	}
	work.seen[desc.Digest] = desc.Size
	work.bytes += desc.Size
	return nil
}

func persistBytes(ctx context.Context, path string, desc oci.Descriptor, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if int64(len(data)) != desc.Size || oci.Sum(data) != desc.Digest {
		return fmt.Errorf("%w: bytes differ from descriptor %s", oci.ErrInvalid, desc.Digest)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	if _, err := bytes.NewReader(data).WriteTo(file); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func cloneMap(source map[string]string) map[string]string {
	result := map[string]string{}
	for key, value := range source {
		result[key] = value
	}
	return result
}
