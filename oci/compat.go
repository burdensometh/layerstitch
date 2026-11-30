package oci

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// ReencodePreparation is a candidate compatibility layer with fresh bytes.
// Only the listed index replaces the original manifest layer descriptor.
type ReencodePreparation struct {
	Index       int
	MediaType   string
	Digest      Digest
	Size        int64
	Annotations map[string]string
}

// CompatibilityManifest returns manifest bytes with the selected layer
// descriptors replaced by their re-encoded counterparts. Only the media type,
// digest, size and annotations of a replaced layer change; the config, every
// other layer, manifest annotations and unknown extension fields are carried
// over unchanged. Fields are emitted in a stable key order, so the same input
// always yields the same bytes. The returned descriptor addresses the new
// manifest object in the compatibility closure.
func CompatibilityManifest(original []byte, manifest Manifest, replacements []ReencodePreparation) ([]byte, Descriptor, error) {
	if len(replacements) == 0 {
		return nil, Descriptor{}, fmt.Errorf("%w: no compatibility descriptors", ErrInvalid)
	}
	if err := validateObject(original); err != nil {
		return nil, Descriptor{}, err
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(original, &document); err != nil {
		return nil, Descriptor{}, fmt.Errorf("%w: manifest fields: %w", ErrInvalid, err)
	}
	var layers []json.RawMessage
	if err := json.Unmarshal(document["layers"], &layers); err != nil {
		return nil, Descriptor{}, fmt.Errorf("%w: manifest layers: %w", ErrInvalid, err)
	}
	if len(layers) != len(manifest.Layers) {
		return nil, Descriptor{}, fmt.Errorf("%w: manifest layer vector changed", ErrInvalid)
	}
	replaced := map[int]bool{}
	for _, item := range replacements {
		if item.Index < 0 || item.Index >= len(layers) || item.MediaType == "" || !item.Digest.Valid() || item.Size < 0 || replaced[item.Index] {
			return nil, Descriptor{}, fmt.Errorf("%w: invalid compatibility descriptor", ErrInvalid)
		}
		replaced[item.Index] = true
		if manifest.Layers[item.Index].MediaType != ZstdType {
			return nil, Descriptor{}, fmt.Errorf("%w: compatibility replacement requires a zstd layer", ErrInvalid)
		}
		replacement, err := rewriteDescriptor(layers[item.Index], item)
		if err != nil {
			return nil, Descriptor{}, err
		}
		layers[item.Index] = replacement
	}
	encoded, err := json.Marshal(layers)
	if err != nil {
		return nil, Descriptor{}, err
	}
	document["layers"] = encoded
	rewritten, err := marshalDocument(document)
	if err != nil {
		return nil, Descriptor{}, err
	}
	decoded, err := DecodeManifest(rewritten)
	if err != nil {
		return nil, Descriptor{}, err
	}
	if decoded.Config.Digest != manifest.Config.Digest || len(decoded.Layers) != len(manifest.Layers) {
		return nil, Descriptor{}, fmt.Errorf("%w: compatibility manifest changed shape", ErrInvalid)
	}
	return rewritten, Describe(ManifestType, rewritten), nil
}

// rewriteDescriptor replaces the media type, digest, size and annotations of
// one descriptor in place. Unknown descriptor extension fields are preserved.
func rewriteDescriptor(original json.RawMessage, item ReencodePreparation) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(original, &fields); err != nil {
		return nil, fmt.Errorf("%w: layer descriptor: %w", ErrInvalid, err)
	}
	mediaType, err := json.Marshal(item.MediaType)
	if err != nil {
		return nil, err
	}
	digest, err := json.Marshal(item.Digest)
	if err != nil {
		return nil, err
	}
	size, err := json.Marshal(item.Size)
	if err != nil {
		return nil, err
	}
	fields["mediaType"], fields["digest"], fields["size"] = mediaType, digest, size
	if len(item.Annotations) > 0 {
		annotations, err := json.Marshal(item.Annotations)
		if err != nil {
			return nil, err
		}
		fields["annotations"] = annotations
	}
	encoded, err := marshalDocument(fields)
	if err != nil {
		return nil, err
	}
	var check Descriptor
	if err := json.Unmarshal(encoded, &check); err != nil {
		return nil, err
	}
	if check.MediaType != item.MediaType || check.Digest != item.Digest || check.Size != item.Size {
		return nil, fmt.Errorf("%w: rewritten descriptor does not round-trip", ErrInvalid)
	}
	return encoded, nil
}

// marshalDocument emits object fields in a stable order so repeated encoding
// of the same document yields identical bytes.
func marshalDocument(fields map[string]json.RawMessage) ([]byte, error) {
	var keys []string
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var buffer bytes.Buffer
	buffer.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			buffer.WriteByte(',')
		}
		name, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		buffer.Write(name)
		buffer.WriteByte(':')
		buffer.Write(fields[key])
	}
	buffer.WriteByte('}')
	return buffer.Bytes(), nil
}
