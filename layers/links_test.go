package layers

import (
	"archive/tar"
	"bytes"
	"strings"
	"testing"
)

func entriesFor(t *testing.T, specs []tar.Header) []Entry {
	t.Helper()
	var buf bytes.Buffer
	writer := tar.NewWriter(&buf)
	for _, spec := range specs {
		header := spec
		if err := writer.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg {
			if _, err := writer.Write(make([]byte, header.Size)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	entries := []Entry{}
	reader := tar.NewReader(bytes.NewReader(buf.Bytes()))
	for {
		header, err := reader.Next()
		if err != nil {
			break
		}
		name, err := Path(header.Name)
		if err != nil {
			t.Fatal(err)
		}
		entry, err := entryFromHeader(name, header, 0)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	return entries
}

func TestResolveHardLinksFollowsFinalTarget(t *testing.T) {
	cases := []struct {
		name     string
		specs    []tar.Header
		path     string
		target   string
		inLayer  bool
		fails    bool
		contains string
	}{
		{
			name: "forward",
			specs: []tar.Header{
				{Name: "link", Typeflag: tar.TypeLink, Linkname: "target"},
				{Name: "target", Typeflag: tar.TypeReg, Size: 1},
			},
			path: "link", target: "target", inLayer: true,
		},
		{
			name: "chain",
			specs: []tar.Header{
				{Name: "first", Typeflag: tar.TypeLink, Linkname: "second"},
				{Name: "second", Typeflag: tar.TypeLink, Linkname: "target"},
				{Name: "target", Typeflag: tar.TypeReg, Size: 1},
			},
			path: "first", target: "target", inLayer: true,
		},
		{
			name: "inherited",
			specs: []tar.Header{
				{Name: "link", Typeflag: tar.TypeLink, Linkname: "parent/file"},
			},
			path: "link", target: "parent/file", inLayer: false,
		},
		{
			name: "cycle",
			specs: []tar.Header{
				{Name: "a", Typeflag: tar.TypeLink, Linkname: "b"},
				{Name: "b", Typeflag: tar.TypeLink, Linkname: "a"},
			},
			fails: true, contains: "cycle",
		},
		{
			name: "directory",
			specs: []tar.Header{
				{Name: "dir", Typeflag: tar.TypeDir},
				{Name: "a", Typeflag: tar.TypeLink, Linkname: "dir"},
			},
			fails: true, contains: "directory",
		},
		{
			name: "symlink",
			specs: []tar.Header{
				{Name: "s", Typeflag: tar.TypeSymlink, Linkname: "x"},
				{Name: "a", Typeflag: tar.TypeLink, Linkname: "s"},
			},
			fails: true, contains: "symbolic",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			entries := entriesFor(t, test.specs)
			err := resolveHardLinks(entries)
			if test.fails {
				if err == nil || !strings.Contains(err.Error(), test.contains) {
					t.Fatalf("resolution %v, want %q", err, test.contains)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Path == test.path {
					if entry.Resolved != test.target || entry.InLayer != test.inLayer {
						t.Fatalf("%s resolved %q inLayer=%v, want %q %v", test.path, entry.Resolved, entry.InLayer, test.target, test.inLayer)
					}
					return
				}
			}
			t.Fatalf("%s missing", test.path)
		})
	}
}
