package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"layerstitch/internal/cli"
	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/oci"
)

func run(t *testing.T, args ...string) (int, node.ImportReceipt) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), args, &stdout, &stderr)
	var receipt node.ImportReceipt
	if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
		t.Fatalf("receipt %q: %v (stderr %q)", stdout.Bytes(), err, stderr.Bytes())
	}
	return code, receipt
}

func strictFixture(t *testing.T) (*fixture.Data, string, string) {
	t.Helper()
	d, err := fixture.Standard()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	layout := filepath.Join(dir, "layout")
	if err := d.Write(layout); err != nil {
		t.Fatal(err)
	}
	return d, layout, filepath.Join(dir, "store")
}

func TestImportAndPullReceiptsExplainSelection(t *testing.T) {
	d, layout, store := strictFixture(t)
	registry := httptest.NewServer(d.Registry())
	defer registry.Close()
	pullArgs := func(extra ...string) []string {
		return append([]string{"-store", store, "pull", "-registry", registry.URL, "-repository", "fixture", "-ref", "stable"}, extra...)
	}

	// Both entries fail an ambiguous strict selection with a candidate summary.
	code, receipt := run(t, "-store", store, "import", "-layout", layout, "-tag", "app", "-platform", "linux/amd64", "-strict")
	if code != 1 || receipt.Selection.Outcome != oci.SelectionAmbiguous || !receipt.Selection.Strict ||
		len(receipt.Selection.Candidates) != 3 || receipt.Selection.Candidates[0].Manifest != d.AMD.Digest {
		t.Fatalf("strict import ambiguity %d %+v", code, receipt.Selection)
	}
	code, receipt = run(t, pullArgs("-tag", "app", "-platform", "linux/amd64", "-strict")...)
	if code != 1 || receipt.Selection.Outcome != oci.SelectionAmbiguous || len(receipt.Selection.Candidates) != 3 {
		t.Fatalf("strict pull ambiguity %d %+v", code, receipt.Selection)
	}

	// Both entries report a selection with no match distinctly.
	code, receipt = run(t, "-store", store, "import", "-layout", layout, "-tag", "app", "-platform", "linux/ppc64le", "-strict")
	if code != 1 || receipt.Selection.Outcome != oci.SelectionNone || len(receipt.Selection.Candidates) != 0 {
		t.Fatalf("strict import no match %d %+v", code, receipt.Selection)
	}
	code, receipt = run(t, pullArgs("-tag", "app", "-platform", "linux/ppc64le", "-strict")...)
	if code != 1 || receipt.Selection.Outcome != oci.SelectionNone {
		t.Fatalf("strict pull no match %d %+v", code, receipt.Selection)
	}

	// A uniquely matching strict selection succeeds on both entries.
	code, receipt = run(t, "-store", store, "import", "-layout", layout, "-tag", "app", "-platform", "linux/arm64/v8", "-strict")
	if code != 0 || receipt.Selection.Outcome != oci.SelectionSelected || receipt.Selection.Selected != d.ARM.Digest ||
		receipt.Binding.Manifest != d.ARM.Digest {
		t.Fatalf("strict import %d %+v", code, receipt.Selection)
	}
	code, receipt = run(t, pullArgs("-tag", "pulled", "-platform", "linux/arm64/v8", "-strict")...)
	if code != 0 || receipt.Selection.Outcome != oci.SelectionSelected || receipt.Selection.Selected != d.ARM.Digest ||
		receipt.Binding.Manifest != d.ARM.Digest {
		t.Fatalf("strict pull %d %+v", code, receipt.Selection)
	}

	// Without -strict the first match in index order is still selected.
	code, receipt = run(t, "-store", store, "import", "-layout", layout, "-tag", "lenient", "-platform", "linux/amd64")
	if code != 0 || receipt.Selection.Outcome != oci.SelectionSelected || receipt.Selection.Strict ||
		receipt.Selection.Selected != d.AMD.Digest || receipt.Binding.Manifest != d.AMD.Digest {
		t.Fatalf("lenient import %d %+v", code, receipt.Selection)
	}
}
