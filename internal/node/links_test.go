package node_test

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"layerstitch/internal/fixture"
	"layerstitch/internal/node"
	"layerstitch/layers"
	"layerstitch/oci"
	"layerstitch/roots"
	"layerstitch/views"
)

func linksOf(t testing.TB, report node.LinkReport) map[string]layers.HardLink {
	t.Helper()
	found := map[string]layers.HardLink{}
	for _, item := range report.Layers {
		for _, link := range item.Links {
			found[link.Path] = link
		}
	}
	return found
}

func inode(t testing.TB, name string) uint64 {
	t.Helper()
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("inode requires Linux stat")
	}
	return stat.Ino
}

func TestLinksExplainsForwardAndInheritedGroupsBeforeBuild(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	report, err := n.Links(ctx, "app")
	if err != nil || report.Chain == "" || len(report.Layers) != 2 {
		t.Fatalf("link report %+v %v", report, err)
	}
	status, err := n.Status(ctx)
	if err != nil || status.Snapshots != 0 {
		t.Fatalf("links built a root: %+v %v", status, err)
	}
	groups := linksOf(t, report)
	cases := []struct {
		path, target string
		inLayer      bool
	}{
		{"app/hard", "app/value", true},
		{"app/forward", "app/created", true},
		{"app/later", "app/created", true},
		{"app/reforward", "app/value", true},
		{"app/inherited", "app/arch", false},
	}
	for _, want := range cases {
		got, ok := groups[want.path]
		if !ok || got.Target != want.target || got.InLayer != want.inLayer {
			t.Fatalf("%s grouping %+v, want %+v", want.path, got, want)
		}
	}
}

func TestForwardLinksShareFinalTargetAndInheritedLinkApplies(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	unpacked, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	view, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	created := inode(t, filepath.Join(view.RootPath, "app", "created"))
	for _, name := range []string{"app/forward", "app/later"} {
		if got := inode(t, filepath.Join(view.RootPath, name)); got != created {
			t.Fatalf("%s inode %d, want %d", name, got, created)
		}
	}
	read(t, filepath.Join(view.RootPath, "app", "created"), "forward-target\n")
	read(t, filepath.Join(view.RootPath, "app", "reforward"), "new\n")
	read(t, filepath.Join(view.RootPath, "app", "inherited"), "amd64\n")

	actual, err := roots.Scan(ctx, view.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	group := map[string]string{}
	for _, item := range actual.Entries {
		if item.LinkGroup != "" {
			group[item.Path] = item.LinkGroup
		}
	}
	for _, name := range []string{"app/forward", "app/later", "app/created"} {
		if group[name] != "app/created" {
			t.Fatalf("%s grouped as %q", name, group[name])
		}
	}
	if group["app/inherited"] != "app/arch" || group["app/arch"] != "app/arch" {
		t.Fatalf("inherited group %q", group)
	}

	parent, err := n.ViewService().Open(ctx, views.Target{Chain: unpacked.Layers[0].Chain}, 0)
	if err != nil {
		t.Fatal(err)
	}
	arch := inode(t, filepath.Join(parent.RootPath, "app", "arch"))
	if arch == inode(t, filepath.Join(view.RootPath, "app", "arch")) {
		t.Fatal("child inherited link reused the parent inode")
	}
	read(t, filepath.Join(parent.RootPath, "app", "switch", "prior"), "obsolete\n")
}

func TestRestartReusesRootsAndWarmCheckMatchesColdBuild(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	cold, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := node.Open(n.Catalog.Directory, node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	warm, err := reopened.Unpack(ctx, "app")
	if err != nil || warm.Built != 0 || warm.Reused != 2 {
		t.Fatalf("warm unpack %+v %v", warm, err)
	}
	for i := range cold.Layers {
		if warm.Layers[i].Token != cold.Layers[i].Token || warm.Layers[i].Inventory != cold.Layers[i].Inventory {
			t.Fatalf("layer %d identity changed across restart", i)
		}
	}
	before, err := reopened.Inspect(ctx, views.Target{Tag: "app"}, true)
	if err != nil || !before.Verified {
		t.Fatalf("warm inspection %+v %v", before, err)
	}
	// A rebuild without the parent reaches the same grouping without reuse.
	fresh, err := node.Open(t.TempDir(), node.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	exported := filepath.Join(t.TempDir(), "export")
	if _, err := n.Export(ctx, exported, []string{"app"}); err != nil {
		t.Fatal(err)
	}
	importImage(t, fresh, exported, "app", "cold", "linux/amd64")
	coldAgain, err := fresh.Unpack(ctx, "cold")
	if err != nil || coldAgain.Built != 2 {
		t.Fatalf("cold rebuild %+v %v", coldAgain, err)
	}
	if coldAgain.Layers[1].Inventory != cold.Layers[1].Inventory {
		t.Fatal("cold rebuild inventory differs from warm reuse")
	}
	if _, err := reopened.Inspect(ctx, views.Target{Tag: "app"}, true); err != nil {
		t.Fatal(err)
	}
}

func TestHardLinkCycleAndDirectoryTargetsAreRejected(t *testing.T) {
	ctx := context.Background()
	for name, entries := range map[string][]fixture.Entry{
		"cycle":     {{Name: "a", Kind: tar.TypeLink, Link: "b"}, {Name: "b", Kind: tar.TypeLink, Link: "a"}},
		"directory": {{Name: "dir", Kind: tar.TypeDir}, {Name: "a", Kind: tar.TypeLink, Link: "dir"}},
	} {
		t.Run(name, func(t *testing.T) {
			payload, err := fixture.Archive(entries)
			if err != nil {
				t.Fatal(err)
			}
			d := fixture.New()
			layer := d.Put(oci.TarType, payload)
			d.Top = d.Index(d.Manifest(platform(t, "linux/amd64"), []oci.Descriptor{layer}, []oci.Digest{oci.Sum(payload)}))
			folder := t.TempDir()
			input := filepath.Join(folder, "layout")
			if err := d.Write(input); err != nil {
				t.Fatal(err)
			}
			n, err := node.Open(filepath.Join(folder, "store"), node.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			importImage(t, n, input, "", "bad", "linux/amd64")
			if _, err := n.Unpack(ctx, "bad"); !errors.Is(err, oci.ErrInvalid) {
				t.Fatalf("invalid link accepted: %v", err)
			}
		})
	}
}
