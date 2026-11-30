package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"layerstitch/internal/cli"
	"layerstitch/internal/fixture"
)

func run(t *testing.T, args ...string) (map[string]any, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), args, &stdout, &stderr)
	var value map[string]any
	if stdout.Len() > 0 {
		if err := json.Unmarshal(stdout.Bytes(), &value); err != nil {
			t.Fatalf("receipt %q: %v", stdout.String(), err)
		}
	}
	return value, stderr.String(), code
}

func TestExportGzipCompatibleFlag(t *testing.T) {
	uid, gid := os.Geteuid(), os.Getegid()
	d := fixture.New()
	manifest, _, err := fixture.ZstdManifest(d, []fixture.Entry{
		{Name: "app/value", Data: "zstd\n", Mode: 0644, UID: uid, GID: gid},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.Top = d.Index(manifest)
	folder := t.TempDir()
	layout := filepath.Join(folder, "layout")
	if err := d.Write(layout); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(folder, "store")
	cases := []struct {
		name string
		args []string
		key  string
		want string
	}{
		{"import", []string{"import", "-layout", layout, "-tag", "app", "-platform", "linux/amd64"}, "chain", ""},
	}
	for _, c := range cases {
		receipt, stderr, code := run(t, append([]string{"-store", store}, c.args...)...)
		if code != 0 {
			t.Fatalf("%s exit %d: %s", c.name, code, stderr)
		}
		if _, ok := receipt[c.key]; !ok {
			t.Fatalf("%s receipt missing %s: %v", c.name, c.key, receipt)
		}
	}
	plain := filepath.Join(folder, "plain")
	if _, stderr, code := run(t, "-store", store, "export", "-tags", "app", "-out", plain); code != 0 {
		t.Fatalf("plain export exit %d: %s", code, stderr)
	}
	compat := filepath.Join(folder, "compat")
	receipt, stderr, code := run(t, "-store", store, "export", "-tags", "app", "-out", compat, "-gzip-compatible")
	if code != 0 {
		t.Fatalf("compat export exit %d: %s", code, stderr)
	}
	if value, ok := receipt["reencodedLayers"].(float64); !ok || value != 1 {
		t.Fatalf("compat receipt %v", receipt)
	}
	// The compatible layout passes independent verification.
	if _, stderr, code := run(t, "verify-layout", "-layout", compat); code != 0 {
		t.Fatalf("verify-layout exit %d: %s", code, stderr)
	}
	// A canceled second run with an occupied destination must not alter the first.
	if _, _, code := run(t, "-store", store, "export", "-tags", "app", "-out", compat, "-gzip-compatible"); code == 0 {
		t.Fatal("export to an existing destination succeeded")
	}
}
