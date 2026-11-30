package oci_test

import (
	"encoding/json"
	"testing"

	"layerstitch/oci"
)

func TestCompatibilityManifestRewritesOnlyLayerFields(t *testing.T) {
	original := []byte(`{"schemaVersion":2,"mediaType":"` + oci.ManifestType + `",` +
		`"config":{"mediaType":"` + oci.ConfigType + `","digest":"` + string(oci.Sum([]byte("config"))) + `","size":17},` +
		`"layers":[` +
		`{"mediaType":"` + oci.ZstdType + `","digest":"` + string(oci.Sum([]byte("a"))) + `","size":9,"annotations":{"x":"keep"}},` +
		`{"mediaType":"` + oci.GzipType + `","digest":"` + string(oci.Sum([]byte("b"))) + `","size":4}` +
		`],` +
		`"annotations":{"org.opencontainers.image.created":"fixed"},` +
		`"unknownExtension":{"nested":[1,2,3]}}`)
	manifest, err := oci.DecodeManifest(original)
	if err != nil {
		t.Fatal(err)
	}
	replacement := oci.ReencodePreparation{Index: 0, MediaType: oci.GzipType, Digest: oci.Sum([]byte("gzip")), Size: 32}
	rewritten, desc, err := oci.CompatibilityManifest(original, manifest, []oci.ReencodePreparation{replacement})
	if err != nil {
		t.Fatal(err)
	}
	if desc.MediaType != oci.ManifestType || desc.Digest != oci.Sum(rewritten) || desc.Size != int64(len(rewritten)) {
		t.Fatalf("manifest descriptor %+v", desc)
	}
	var document struct {
		Config           oci.Descriptor    `json:"config"`
		Layers           []oci.Descriptor  `json:"layers"`
		Annotations      map[string]string `json:"annotations"`
		UnknownExtension json.RawMessage   `json:"unknownExtension"`
	}
	if err := json.Unmarshal(rewritten, &document); err != nil {
		t.Fatal(err)
	}
	if document.Config.Digest != manifest.Config.Digest || document.Annotations["org.opencontainers.image.created"] != "fixed" {
		t.Fatal("unrelated manifest parts changed")
	}
	if string(document.UnknownExtension) != `{"nested":[1,2,3]}` {
		t.Fatalf("extension field %s", document.UnknownExtension)
	}
	if len(document.Layers) != 2 || document.Layers[0].MediaType != oci.GzipType || document.Layers[0].Digest != replacement.Digest || document.Layers[0].Size != replacement.Size {
		t.Fatalf("replaced layer %+v", document.Layers)
	}
	if document.Layers[0].Annotations["x"] != "keep" {
		t.Fatal("layer annotations not preserved")
	}
	if document.Layers[1].Digest != manifest.Layers[1].Digest || document.Layers[1].Size != manifest.Layers[1].Size || document.Layers[1].MediaType != manifest.Layers[1].MediaType {
		t.Fatalf("untouched layer changed %+v", document.Layers[1])
	}
	if _, err := oci.DecodeManifest(rewritten); err != nil {
		t.Fatalf("rewritten manifest does not parse: %v", err)
	}
}

func TestCompatibilityManifestRejectsNonZstdAndDuplicate(t *testing.T) {
	original := []byte(`{"schemaVersion":2,"config":{"mediaType":"` + oci.ConfigType + `","digest":"` + string(oci.Sum(nil)) + `","size":0},` +
		`"layers":[{"mediaType":"` + oci.GzipType + `","digest":"` + string(oci.Sum([]byte("b"))) + `","size":4}]}`)
	manifest, err := oci.DecodeManifest(original)
	if err != nil {
		t.Fatal(err)
	}
	replacement := oci.ReencodePreparation{Index: 0, MediaType: oci.GzipType, Digest: oci.Sum([]byte("g")), Size: 1}
	if _, _, err := oci.CompatibilityManifest(original, manifest, []oci.ReencodePreparation{replacement}); err == nil {
		t.Fatal("non-zstd source accepted")
	}
	out := []byte(`{"schemaVersion":2,"config":{"mediaType":"` + oci.ConfigType + `","digest":"` + string(oci.Sum(nil)) + `","size":0},` +
		`"layers":[{"mediaType":"` + oci.ZstdType + `","digest":"` + string(oci.Sum([]byte("b"))) + `","size":4}]}`)
	m, err := oci.DecodeManifest(out)
	if err != nil {
		t.Fatal(err)
	}
	dup := []oci.ReencodePreparation{replacement, replacement}
	if _, _, err := oci.CompatibilityManifest(out, m, dup); err == nil {
		t.Fatal("duplicate index accepted")
	}
	if _, _, err := oci.CompatibilityManifest(out, m, nil); err == nil {
		t.Fatal("empty replacement list accepted")
	}
}
