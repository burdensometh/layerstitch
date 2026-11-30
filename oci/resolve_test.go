package oci_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"layerstitch/internal/fixture"
	"layerstitch/oci"
)

func writeLayout(t *testing.T, d *fixture.Data) oci.Layout {
	t.Helper()
	path := filepath.Join(t.TempDir(), "layout")
	if err := d.Write(path); err != nil {
		t.Fatal(err)
	}
	layout, err := oci.OpenLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

func selectPlatform(t *testing.T, layout oci.Layout, target string, strict bool) (oci.Image, oci.Selection, error) {
	t.Helper()
	p, err := oci.ParsePlatform(target)
	if err != nil {
		t.Fatal(err)
	}
	image, _, selection, err := oci.Select(context.Background(), layout, "", p, strict)
	return image, selection, err
}

func candidateDigests(selection oci.Selection) []oci.Digest {
	var ids []oci.Digest
	for _, c := range selection.Candidates {
		ids = append(ids, c.Manifest)
	}
	return ids
}

func TestStrictAmbiguitySummarizesDistinctCandidates(t *testing.T) {
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	layout := writeLayout(t, d)
	_, selection, err := selectPlatform(t, layout, "linux/amd64", true)
	if !errors.Is(err, oci.ErrAmbiguous) {
		t.Fatalf("strict selection: %v", err)
	}
	if errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("ambiguity must be distinguishable from no match: %v", err)
	}
	if selection.Outcome != oci.SelectionAmbiguous || !selection.Strict || selection.Selected != "" {
		t.Fatalf("selection %+v", selection)
	}
	// The AMD manifest is reachable through the nested index and the top
	// index, but a repeated digest counts as one candidate.
	want := []oci.Digest{d.AMD.Digest, d.Alias.Digest, d.Empty.Digest}
	got := candidateDigests(selection)
	if len(got) != len(want) {
		t.Fatalf("candidates %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidate %d is %s, want %s", i, got[i], want[i])
		}
		if selection.Candidates[i].Platform != (oci.Platform{OS: "linux", Architecture: "amd64"}) {
			t.Fatalf("candidate %d platform %+v", i, selection.Candidates[i].Platform)
		}
	}
}

func TestStrictSelectionKeepsSingleMatch(t *testing.T) {
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	layout := writeLayout(t, d)
	image, selection, err := selectPlatform(t, layout, "linux/arm64/v8", true)
	if err != nil {
		t.Fatal(err)
	}
	if image.Manifest.Digest != d.ARM.Digest || selection.Outcome != oci.SelectionSelected ||
		selection.Selected != d.ARM.Digest || len(selection.Candidates) != 1 {
		t.Fatalf("strict single match %+v %+v", image.Manifest, selection)
	}
}

func TestLenientSelectionKeepsIndexOrder(t *testing.T) {
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	layout := writeLayout(t, d)
	image, selection, err := selectPlatform(t, layout, "linux/amd64", false)
	if err != nil {
		t.Fatal(err)
	}
	if image.Manifest.Digest != d.AMD.Digest || selection.Outcome != oci.SelectionSelected ||
		selection.Strict || selection.Selected != d.AMD.Digest || len(selection.Candidates) != 1 {
		t.Fatalf("lenient first match %+v %+v", image.Manifest, selection)
	}
}

func TestExplicitVariantSelectsOnlyExactLeaf(t *testing.T) {
	d := fixture.New()
	plain := d.Manifest(oci.Platform{OS: "linux", Architecture: "arm64"}, []oci.Descriptor{}, []oci.Digest{})
	v8 := d.Manifest(oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}, []oci.Descriptor{}, []oci.Digest{})
	d.Top = d.Index(plain, v8)
	layout := writeLayout(t, d)

	// Without a variant both leaves are candidates, so strict mode reports
	// the ambiguity instead of guessing.
	_, selection, err := selectPlatform(t, layout, "linux/arm64", true)
	if !errors.Is(err, oci.ErrAmbiguous) || selection.Outcome != oci.SelectionAmbiguous {
		t.Fatalf("variant-less strict selection %+v: %v", selection, err)
	}
	if got := candidateDigests(selection); len(got) != 2 || got[0] != plain.Digest || got[1] != v8.Digest {
		t.Fatalf("candidates %v", got)
	}

	// An explicit variant accepts only the leaf whose config variant is
	// identical; the unvarianted leaf is not a candidate.
	image, selection, err := selectPlatform(t, layout, "linux/arm64/v8", true)
	if err != nil {
		t.Fatal(err)
	}
	if image.Manifest.Digest != v8.Digest || selection.Selected != v8.Digest || len(selection.Candidates) != 1 {
		t.Fatalf("exact variant selection %+v %+v", image.Manifest, selection)
	}

	// Lenient mode still takes the first match in index order.
	image, selection, err = selectPlatform(t, layout, "linux/arm64", false)
	if err != nil {
		t.Fatal(err)
	}
	if image.Manifest.Digest != plain.Digest || selection.Selected != plain.Digest {
		t.Fatalf("lenient variant-less selection %+v %+v", image.Manifest, selection)
	}
}

func TestStrictNoMatchIsDistinguishable(t *testing.T) {
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	layout := writeLayout(t, d)
	for _, target := range []string{"linux/ppc64le", "linux/arm64/v9"} {
		_, selection, err := selectPlatform(t, layout, target, true)
		if !errors.Is(err, oci.ErrNotFound) {
			t.Fatalf("%s: %v", target, err)
		}
		if errors.Is(err, oci.ErrAmbiguous) {
			t.Fatalf("%s: no match must be distinguishable from ambiguity: %v", target, err)
		}
		if selection.Outcome != oci.SelectionNone || len(selection.Candidates) != 0 || selection.Selected != "" {
			t.Fatalf("%s: selection %+v", target, selection)
		}
	}
}
