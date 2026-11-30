// Package oci reads and writes OCI image descriptors and local sources.
package oci

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	IndexType     = "application/vnd.oci.image.index.v1+json"
	ManifestType  = "application/vnd.oci.image.manifest.v1+json"
	ConfigType    = "application/vnd.oci.image.config.v1+json"
	TarType       = "application/vnd.oci.image.layer.v1.tar"
	GzipType      = "application/vnd.oci.image.layer.v1.tar+gzip"
	ZstdType      = "application/vnd.oci.image.layer.v1.tar+zstd"
	LayoutVersion = "1.0.0"
	RefName       = "org.opencontainers.image.ref.name"
	MaxMetadata   = 8 << 20
	MaxLayers     = 512
)

var (
	ErrInvalid     = errors.New("invalid OCI object")
	ErrNotFound    = errors.New("OCI object not found")
	ErrUnsupported = errors.New("unsupported OCI contract")
	ErrConflict    = errors.New("stale lease operation conflicts with a newer hold")
)

type Digest string

func (d Digest) Hex() string {
	return strings.TrimPrefix(string(d), "sha256:")
}

func (d Digest) Valid() bool {
	if len(d) != 71 || !strings.HasPrefix(string(d), "sha256:") {
		return false
	}
	for _, c := range d.Hex() {
		if !(c >= 'a' && c <= 'f') && !(c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func Sum(data []byte) Digest {
	m := sha256.Sum256(data)
	return Digest("sha256:" + hex.EncodeToString(m[:]))
}

func DigestFromHash(hash []byte) Digest {
	return Digest("sha256:" + hex.EncodeToString(hash))
}

func Chain(diffIDs []Digest) (Digest, error) {
	if len(diffIDs) == 0 {
		return EmptyChain, nil
	}
	var chain Digest
	for _, diff := range diffIDs {
		if !diff.Valid() {
			return "", fmt.Errorf("%w: invalid diffID %q", ErrInvalid, diff)
		}
		chain = Extend(chain, diff)
	}
	return chain, nil
}

// EmptyChain is the reserved internal identity of an image with no layers.
var EmptyChain = Sum([]byte("layerstitch/empty-chain/v1"))

func Extend(parent, diff Digest) Digest {
	if parent == "" || parent == EmptyChain {
		return diff
	}
	return Sum([]byte(string(parent) + " " + string(diff)))
}

type Platform struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Variant      string `json:"variant,omitempty"`
}

func ParsePlatform(text string) (Platform, error) {
	parts := strings.Split(text, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return Platform{}, fmt.Errorf("expected linux/architecture[/variant]")
	}
	p := Platform{OS: parts[0], Architecture: parts[1]}
	if len(parts) == 3 {
		p.Variant = parts[2]
		if !SafeName(p.Variant) {
			return Platform{}, fmt.Errorf("invalid platform variant")
		}
	}
	return p, p.Validate()
}

func (p Platform) Validate() error {
	if p.OS != "linux" || !SafeName(p.Architecture) || p.Variant != "" && !SafeName(p.Variant) {
		return fmt.Errorf("%w: invalid Linux platform %+v", ErrUnsupported, p)
	}
	return nil
}

func (p Platform) Matches(candidate Platform) bool {
	return p.OS == candidate.OS && p.Architecture == candidate.Architecture &&
		(p.Variant == "" || p.Variant == candidate.Variant)
}

func (p Platform) mayMatch(candidate Platform) bool {
	return p.OS == candidate.OS && p.Architecture == candidate.Architecture &&
		(p.Variant == "" || candidate.Variant == "" || p.Variant == candidate.Variant)
}

func SafeName(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for i, ch := range value {
		if ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' {
			continue
		}
		if i > 0 && (ch == '_' || ch == '-' || ch == '.') {
			continue
		}
		return false
	}
	return true
}

type Descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      Digest            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    *Platform         `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

func (d Descriptor) Validate() error {
	if !d.Digest.Valid() || d.Size < 0 || len(d.MediaType) == 0 || len(d.MediaType) > 256 {
		return fmt.Errorf("%w: descriptor (%s, %q, %d)", ErrInvalid, d.Digest, d.MediaType, d.Size)
	}
	return nil
}

func Describe(kind string, data []byte) Descriptor {
	return Descriptor{MediaType: kind, Digest: Sum(data), Size: int64(len(data))}
}

func Match(d Descriptor, bytes []byte) error {
	if err := d.Validate(); err != nil {
		return err
	}
	if int64(len(bytes)) != d.Size || Sum(bytes) != d.Digest {
		return fmt.Errorf("%w: bytes differ from descriptor %s", ErrInvalid, d.Digest)
	}
	return nil
}

type Index struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	Manifests     []Descriptor      `json:"manifests"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

type Manifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	Config        Descriptor        `json:"config"`
	Layers        []Descriptor      `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

type RootFS struct {
	Type    string   `json:"type"`
	DiffIDs []Digest `json:"diff_ids"`
}

type History struct {
	EmptyLayer bool `json:"empty_layer,omitempty"`
}

type ImageConfig struct {
	Platform
	RootFS  RootFS    `json:"rootfs"`
	History []History `json:"history,omitempty"`
}

func ReadMetadata(src io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(src, MaxMetadata+1))
	if err == nil && len(data) > MaxMetadata {
		err = fmt.Errorf("%w: metadata exceeds %d bytes", ErrInvalid, MaxMetadata)
	}
	return data, err
}

func decode(data []byte, value any) error {
	if len(data) > MaxMetadata {
		return fmt.Errorf("%w: metadata is too large", ErrInvalid)
	}
	if err := validateObject(data); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%w: extra data after metadata", ErrInvalid)
	}
	return nil
}

func DecodeIndex(data []byte) (Index, error) {
	var index Index
	if err := decode(data, &index); err != nil {
		return Index{}, err
	}
	if index.SchemaVersion != 2 || index.MediaType != "" && index.MediaType != IndexType || index.Manifests == nil {
		return Index{}, fmt.Errorf("%w: OCI index schema", ErrInvalid)
	}
	for _, desc := range index.Manifests {
		if err := desc.Validate(); err != nil {
			return Index{}, err
		}
	}
	return index, nil
}

func DecodeManifest(data []byte) (Manifest, error) {
	var m Manifest
	if err := decode(data, &m); err != nil {
		return Manifest{}, err
	}
	if m.SchemaVersion != 2 || m.MediaType != "" && m.MediaType != ManifestType || m.Layers == nil || len(m.Layers) > MaxLayers {
		return Manifest{}, fmt.Errorf("%w: image manifest schema or layer count", ErrInvalid)
	}
	if err := m.Config.Validate(); err != nil {
		return Manifest{}, err
	}
	for _, d := range m.Layers {
		if err := d.Validate(); err != nil {
			return Manifest{}, err
		}
	}
	return m, nil
}

func DecodeConfig(data []byte, layers int) (ImageConfig, error) {
	var cfg ImageConfig
	if err := decode(data, &cfg); err != nil {
		return ImageConfig{}, err
	}
	if err := cfg.Platform.Validate(); err != nil {
		return ImageConfig{}, err
	}
	if cfg.RootFS.Type != "layers" || cfg.RootFS.DiffIDs == nil || len(cfg.RootFS.DiffIDs) != layers {
		return ImageConfig{}, fmt.Errorf("%w: layer descriptor and diffID vectors differ", ErrInvalid)
	}
	if _, err := Chain(cfg.RootFS.DiffIDs); err != nil {
		return ImageConfig{}, err
	}
	return cfg, nil
}

type Image struct {
	Manifest Descriptor   `json:"manifest"`
	Config   Descriptor   `json:"config"`
	Layers   []Descriptor `json:"layers"`
	Diffs    []Digest     `json:"diffIDs"`
	Platform Platform     `json:"platform"`
}

func (i Image) Closure() []Descriptor {
	all := make([]Descriptor, 0, len(i.Layers)+2)
	all = append(all, i.Manifest, i.Config)
	return append(all, i.Layers...)
}

func (i Image) Validate() error {
	if i.Manifest.MediaType != ManifestType || i.Config.MediaType != ConfigType || i.Layers == nil || i.Diffs == nil || len(i.Diffs) != len(i.Layers) || len(i.Layers) > MaxLayers {
		return fmt.Errorf("%w: image descriptor aggregate", ErrInvalid)
	}
	if err := i.Platform.Validate(); err != nil {
		return err
	}
	if _, err := Chain(i.Diffs); err != nil {
		return err
	}
	sizes := map[Digest]int64{}
	for _, ref := range i.Closure() {
		if err := ref.Validate(); err != nil {
			return err
		}
		if n, ok := sizes[ref.Digest]; ok && n != ref.Size {
			return fmt.Errorf("%w: conflicting sizes for %s", ErrInvalid, ref.Digest)
		}
		sizes[ref.Digest] = ref.Size
	}
	return nil
}
