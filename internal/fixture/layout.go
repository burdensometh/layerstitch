// Package fixture produces small, deterministic images for native tests and demos.
package fixture

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"layerstitch/oci"
)

type Entry struct {
	Name   string
	Kind   byte
	Data   string
	Link   string
	Mode   int64
	UID    int
	GID    int
	Xattrs map[string]string
}

type Data struct {
	Top      oci.Descriptor
	Objects  map[oci.Digest][]byte
	Types    map[oci.Digest]string
	AMD      oci.Descriptor
	ARM      oci.Descriptor
	Alias    oci.Descriptor
	Empty    oci.Descriptor
	AMDDiffs []oci.Digest
	ARMDiffs []oci.Digest
}

var Time = time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)

func Archive(entries []Entry) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, spec := range entries {
		kind := spec.Kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		mode := spec.Mode
		if mode == 0 {
			mode = 0644
		}
		header := &tar.Header{
			Typeflag: kind, Name: spec.Name, Linkname: spec.Link, Mode: mode, ModTime: Time, Format: tar.FormatPAX, Xattrs: spec.Xattrs,
			Uid: spec.UID, Gid: spec.GID,
		}
		if kind == tar.TypeReg {
			header.Size = int64(len(spec.Data))
		}
		if err := tw.WriteHeader(header); err != nil {
			return nil, err
		}
		if _, err := tw.Write([]byte(spec.Data)); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func Gzip(data []byte, name string) ([]byte, error) {
	var buf bytes.Buffer
	enc := gzip.NewWriter(&buf)
	enc.Header.Name = name
	enc.Header.ModTime = Time
	if _, err := enc.Write(data); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func New() *Data {
	return &Data{Objects: map[oci.Digest][]byte{}, Types: map[oci.Digest]string{}}
}

func (d *Data) Put(kind string, data []byte) oci.Descriptor {
	desc := oci.Describe(kind, data)
	d.Objects[desc.Digest] = data
	d.Types[desc.Digest] = kind
	return desc
}

func (d *Data) JSON(kind string, value any) oci.Descriptor {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return d.Put(kind, data)
}

func (d *Data) Manifest(platform oci.Platform, layers []oci.Descriptor, diffs []oci.Digest) oci.Descriptor {
	cfg := oci.ImageConfig{Platform: platform, RootFS: oci.RootFS{Type: "layers", DiffIDs: diffs}}
	for i := range layers {
		if i == 1 {
			cfg.History = append(cfg.History, oci.History{EmptyLayer: true})
		}
		cfg.History = append(cfg.History, oci.History{})
	}
	config := d.JSON(oci.ConfigType, cfg)
	desc := d.JSON(oci.ManifestType, oci.Manifest{SchemaVersion: 2, MediaType: oci.ManifestType, Config: config, Layers: layers})
	desc.Platform = &platform
	return desc
}

func (d *Data) Index(children ...oci.Descriptor) oci.Descriptor {
	return d.JSON(oci.IndexType, oci.Index{SchemaVersion: 2, MediaType: oci.IndexType, Manifests: children})
}

func tag(ref oci.Descriptor, name string) oci.Descriptor {
	ref.Annotations = map[string]string{oci.RefName: name}
	return ref
}

// Standard builds the checked-in fixture. Its tar headers use UID/GID 0, which
// matches the historical v1 sample; applying them requires privileged unpack.
func Standard() (*Data, error) {
	return build(0, 0)
}

// Local builds the same descriptor graph with an image owned by the current
// process. Unprivileged tests and demos can materialize it.
func Local() (*Data, error) {
	return build(os.Geteuid(), os.Getegid())
}

func build(uid, gid int) (*Data, error) {
	d := New()
	amd := oci.Platform{OS: "linux", Architecture: "amd64"}
	arm := oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}
	amdBase, err := base("amd64", uid, gid)
	if err != nil {
		return nil, err
	}
	armBase, err := base("arm64", uid, gid)
	if err != nil {
		return nil, err
	}
	later, err := Archive([]Entry{
		{Name: "app/value", Data: "new\n", Mode: 0755, UID: uid, GID: gid},
		{Name: "app/.wh.value"},
		{Name: "app/.wh.remove"},
		{Name: "app/opaque/new", Data: "keep\n", UID: uid, GID: gid},
		{Name: "app/opaque/.wh..wh..opq"},
		{Name: "app/opaque", Kind: tar.TypeDir, Mode: 0751, UID: uid, GID: gid, Xattrs: map[string]string{"user.fixture": "layerstitch"}},
		{Name: "app/link", Kind: tar.TypeSymlink, Link: "value", Mode: 0777, UID: uid, GID: gid},
		{Name: "app/hard", Kind: tar.TypeLink, Link: "app/value", UID: uid, GID: gid},
		{Name: "app/switch", Data: "ordinary\n", UID: uid, GID: gid},
	})
	if err != nil {
		return nil, err
	}
	amdGzip, err := Gzip(amdBase, "amd-base")
	if err != nil {
		return nil, err
	}
	aliasGzip, err := Gzip(amdBase, "amd-alias")
	if err != nil {
		return nil, err
	}
	layerA := d.Put(oci.GzipType, amdGzip)
	layerAlias := d.Put(oci.GzipType, aliasGzip)
	layerArm := d.Put(oci.TarType, armBase)
	overlay := d.Put(oci.TarType, later)
	d.AMDDiffs = []oci.Digest{oci.Sum(amdBase), oci.Sum(later)}
	d.ARMDiffs = []oci.Digest{oci.Sum(armBase), oci.Sum(later)}
	d.AMD = tag(d.Manifest(amd, []oci.Descriptor{layerA, overlay}, d.AMDDiffs), "amd64")
	d.ARM = tag(d.Manifest(arm, []oci.Descriptor{layerArm, overlay}, d.ARMDiffs), "arm64")
	d.Alias = tag(d.Manifest(amd, []oci.Descriptor{layerAlias, overlay}, d.AMDDiffs), "alias")
	d.Empty = tag(d.Manifest(amd, []oci.Descriptor{}, []oci.Digest{}), "empty")
	unknown := d.Put("application/vnd.layerstitch.fixture.alternate", []byte("opaque top-level fixture"))
	nested := tag(d.Index(unknown, d.ARM, d.AMD), "multi")
	d.Top = d.Index(nested, d.AMD, d.ARM, d.Alias, d.Empty)
	return d, nil
}

func base(name string, uid, gid int) ([]byte, error) {
	return Archive([]Entry{
		{Name: "app", Kind: tar.TypeDir, Mode: 0755, UID: uid, GID: gid},
		{Name: "app/arch", Data: name + "\n", UID: uid, GID: gid},
		{Name: "app/value", Data: "old\n", UID: uid, GID: gid},
		{Name: "app/remove/file", Data: "delete\n", UID: uid, GID: gid},
		{Name: "app/opaque/old", Data: "hide\n", UID: uid, GID: gid},
		{Name: "app/switch/prior", Data: "obsolete\n", UID: uid, GID: gid},
	})
}

func (d *Data) Write(destination string) error {
	if err := os.Mkdir(destination, 0755); err != nil {
		return err
	}
	blobs := filepath.Join(destination, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0755); err != nil {
		return err
	}
	for id, data := range d.Objects {
		file := filepath.Join(blobs, id.Hex())
		if err := os.WriteFile(file, data, 0644); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(destination, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`), 0644); err != nil {
		return err
	}
	if data, exists := d.Objects[d.Top.Digest]; exists {
		return os.WriteFile(filepath.Join(destination, "index.json"), data, 0644)
	}
	return fmt.Errorf("fixture index missing")
}
