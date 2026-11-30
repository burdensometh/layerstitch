package layers

import (
	"archive/tar"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"layerstitch/internal/fsx"
	"layerstitch/oci"
)

type Kind string

const (
	File      Kind = "file"
	Directory Kind = "directory"
	Symlink   Kind = "symlink"
	Hardlink  Kind = "hardlink"
)

type Entry struct {
	Path     string
	Kind     Kind
	Link     string
	Size     int64
	Offset   int64
	Metadata Metadata
}

type Metadata struct {
	Mode   uint32            `json:"mode"`
	UID    int               `json:"uid"`
	GID    int               `json:"gid"`
	MTime  int64             `json:"mtime_ns"`
	Xattrs map[string]string `json:"xattrs,omitempty"`
}

type Whiteout struct {
	Path   string
	Opaque bool
}

func Path(name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || !utf8.ValidString(name) || len(name) > 4096 || strings.ContainsRune(name, '\\') {
		return "", fmt.Errorf("%w: archive path %q", oci.ErrInvalid, name)
	}
	for strings.HasPrefix(name, "./") {
		name = name[2:]
	}
	name = strings.TrimSuffix(name, "/")
	if name == "" || name == "." {
		return ".", nil
	}
	if strings.HasPrefix(name, "/") || path.Clean(name) != name {
		return "", fmt.Errorf("%w: archive path %q", oci.ErrInvalid, name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." || len(part) > 255 {
			return "", fmt.Errorf("%w: archive path %q", oci.ErrInvalid, name)
		}
		for _, c := range part {
			if unicode.IsControl(c) {
				return "", fmt.Errorf("%w: control character in archive path", oci.ErrInvalid)
			}
		}
	}
	return name, nil
}

func parse(ctx context.Context, reader *tar.Reader, archive *os.File, plan *Plan) error {
	return scanEntries(ctx, reader, func(name string, _ *tar.Header, entry *Entry, file io.Reader) error {
		offset, err := archive.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		entry.Offset = offset
		if file != nil {
			// Drain real data so offsets correspond to the archive file.
			_, err = io.Copy(io.Discard, file)
		}
		return err
	}, plan)
}

// scanEntries walks a tar stream once, validating names and ordering. Whiteouts
// are always collected; for a non-nil entry the callback receives the entry and,
// for regular files, a reader positioned at the file data. Every member is
// skipped cleanly before the next header, so callers see the same order.
func scanEntries(ctx context.Context, reader *tar.Reader, visit func(string, *tar.Header, *Entry, io.Reader) error, plan *Plan) error {
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read layer tar: %w", err)
		}
		if len(seen) >= MaxEntries {
			return fmt.Errorf("%w: too many layer entries", oci.ErrInvalid)
		}
		name, err := headerName(h)
		if err != nil {
			return err
		}
		if seen[name] {
			return fmt.Errorf("%w: repeated archive path %q", oci.ErrInvalid, name)
		}
		seen[name] = true
		whiteout, entry, err := classify(h, name)
		if err != nil {
			return err
		}
		if whiteout != nil {
			plan.Whiteouts = append(plan.Whiteouts, *whiteout)
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return err
			}
			continue
		}
		var file io.Reader
		if entry.Kind == File {
			file = fsx.Reader{Context: ctx, Input: reader}
		}
		if err := visit(name, h, entry, file); err != nil {
			return err
		}
		// A whiteout header has no body, but a visit may leave file data
		// unread; consume it so the next header starts at a boundary.
		if _, err := io.Copy(io.Discard, reader); err != nil {
			return err
		}
		plan.Entries = append(plan.Entries, *entry)
	}
}

// headerName validates and normalizes an archive member name.
func headerName(h *tar.Header) (string, error) {
	name, err := Path(h.Name)
	if err != nil {
		return "", err
	}
	for _, parent := range strings.Split(path.Dir(name), "/") {
		if strings.HasPrefix(parent, ".wh.") {
			return "", fmt.Errorf("%w: archive entry under reserved whiteout path %q", oci.ErrInvalid, name)
		}
	}
	return name, nil
}

// classify separates a whiteout header from a regular entry header.
func classify(h *tar.Header, name string) (*Whiteout, *Entry, error) {
	if strings.HasPrefix(path.Base(name), ".wh.") {
		whiteout, err := whiteoutEntry(name, h)
		if err != nil {
			return nil, nil, err
		}
		return &whiteout, nil, nil
	}
	entry, err := entryFromHeader(name, h, 0)
	if err != nil {
		return nil, nil, err
	}
	return nil, &entry, nil
}

func whiteoutEntry(file string, h *tar.Header) (Whiteout, error) {
	if h.Typeflag != tar.TypeReg || h.Size != 0 {
		return Whiteout{}, fmt.Errorf("%w: whiteout %q must be an empty regular file", oci.ErrInvalid, file)
	}
	tail := path.Base(file)
	if tail == ".wh..wh..opq" {
		return Whiteout{Path: path.Dir(file), Opaque: true}, nil
	}
	name := strings.TrimPrefix(tail, ".wh.")
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".wh.") {
		return Whiteout{}, fmt.Errorf("%w: reserved whiteout name %q", oci.ErrInvalid, file)
	}
	return Whiteout{Path: path.Join(path.Dir(file), name)}, nil
}

func entryFromHeader(name string, h *tar.Header, offset int64) (Entry, error) {
	var kind Kind
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeRegA:
		kind = File
	case tar.TypeDir:
		kind = Directory
	case tar.TypeSymlink:
		kind = Symlink
	case tar.TypeLink:
		kind = Hardlink
	default:
		return Entry{}, fmt.Errorf("%w: tar type %d at %q", oci.ErrUnsupported, h.Typeflag, name)
	}
	if name == "." && kind != Directory || h.Size < 0 || kind != File && h.Size != 0 {
		return Entry{}, fmt.Errorf("%w: tar entry %q size or type", oci.ErrInvalid, name)
	}
	if h.Uid < 0 || h.Gid < 0 || int64(h.Uid) > 1<<31-1 || int64(h.Gid) > 1<<31-1 {
		return Entry{}, fmt.Errorf("%w: identity at %q", oci.ErrUnsupported, name)
	}
	meta := Metadata{Mode: uint32(h.Mode) & 07777, UID: h.Uid, GID: h.Gid, MTime: timestamp(h.ModTime)}
	for key := range h.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return Entry{}, fmt.Errorf("%w: sparse tar at %q", oci.ErrUnsupported, name)
		}
	}
	for key, value := range h.Xattrs {
		if !strings.HasPrefix(key, "user.") || strings.ContainsRune(key, 0) || kind == Symlink || kind == Hardlink {
			return Entry{}, fmt.Errorf("%w: xattr %q at %q", oci.ErrUnsupported, key, name)
		}
		if meta.Xattrs == nil {
			meta.Xattrs = map[string]string{}
		}
		meta.Xattrs[key] = base64.StdEncoding.EncodeToString([]byte(value))
	}
	link := h.Linkname
	if kind == Hardlink {
		var err error
		link, err = Path(link)
		if err != nil || link == "." || link == name {
			return Entry{}, fmt.Errorf("%w: hard link target %q", oci.ErrInvalid, h.Linkname)
		}
	}
	if kind == Symlink && (!utf8.ValidString(link) || strings.ContainsRune(link, 0) || len(link) == 0 || len(link) > 4096) {
		return Entry{}, fmt.Errorf("%w: invalid symbolic link target", oci.ErrInvalid)
	}
	return Entry{Path: name, Kind: kind, Link: link, Size: h.Size, Offset: offset, Metadata: meta}, nil
}

func timestamp(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}
