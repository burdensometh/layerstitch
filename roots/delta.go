package roots

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"

	"layerstitch/internal/fsx"
	"layerstitch/layers"
	"layerstitch/oci"
)

// DeltaStats describes a generated root-to-root changeset.
type DeltaStats struct {
	Entries   int `json:"entries"`
	Whiteouts int `json:"whiteouts"`
}

// deltaOp is one canonical tar member of a root-to-root changeset.
type deltaOp struct {
	whiteout string // archive path of a whiteout record, when set
	entry    *Item  // child inventory record for a content member
	hardlink bool   // emit entry as a hard link to entry.LinkGroup
}

// planDelta merges two canonical inventories into an ordered changeset that
// transforms the parent tree into the child tree. Removed paths collapse to
// one whiteout at the highest removed ancestor, and removals below a
// directory the child replaces with a non-directory need no record at all.
func planDelta(parent, child Inventory) []deltaOp {
	ops := []deltaOp{}
	removed := map[string]bool{}
	replaced := map[string]bool{}
	covered := func(name string) bool {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if removed[dir] || replaced[dir] {
				return true
			}
		}
		return false
	}
	i, j := 0, 0
	for i < len(parent.Entries) || j < len(child.Entries) {
		switch {
		case j >= len(child.Entries) || i < len(parent.Entries) && before(parent.Entries[i].Path, child.Entries[j].Path):
			gone := parent.Entries[i].Path
			i++
			if covered(gone) {
				continue
			}
			removed[gone] = true
			ops = append(ops, deltaOp{whiteout: path.Join(path.Dir(gone), ".wh."+path.Base(gone))})
		case i >= len(parent.Entries) || before(child.Entries[j].Path, parent.Entries[i].Path):
			ops = append(ops, contentOp(child.Entries[j]))
			j++
		default:
			old, next := parent.Entries[i], child.Entries[j]
			i, j = i+1, j+1
			if old.Kind == layers.Directory && next.Kind != layers.Directory {
				replaced[old.Path] = true
			}
			if len(compare(old, next)) > 0 {
				ops = append(ops, contentOp(next))
			}
		}
	}
	return ops
}

// contentOp maps a child inventory record to its tar member. A hard-link
// member references its group head, which sorts earlier and is either carried
// in this changeset or inherited unchanged from the parent.
func contentOp(item Item) deltaOp {
	member := item.Kind == layers.File && item.LinkGroup != "" && item.LinkGroup != item.Path
	return deltaOp{entry: &item, hardlink: member}
}

// WriteDelta streams a deterministic OCI tar changeset that transforms the
// parent inventory's tree into the child inventory's tree. File bytes come
// from root, the child's root filesystem, and are checked against the
// recorded digests. Both inventories must be canonical; see Scan.
func WriteDelta(ctx context.Context, w io.Writer, root string, parent, child Inventory) (DeltaStats, error) {
	stats := DeltaStats{}
	out := tar.NewWriter(w)
	for _, op := range planDelta(parent, child) {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if op.whiteout != "" {
			stats.Whiteouts++
			err := out.WriteHeader(&tar.Header{
				Name: op.whiteout, Typeflag: tar.TypeReg, Mode: 0644,
				ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatPAX,
			})
			if err != nil {
				return stats, err
			}
			continue
		}
		stats.Entries++
		if err := writeDeltaEntry(ctx, out, root, *op.entry, op.hardlink); err != nil {
			return stats, err
		}
	}
	if err := out.Close(); err != nil {
		return stats, err
	}
	return stats, nil
}

func writeDeltaEntry(ctx context.Context, out *tar.Writer, root string, item Item, hardlink bool) error {
	header := &tar.Header{
		Name:    item.Path,
		Mode:    int64(item.Metadata.Mode),
		Uid:     item.Metadata.UID,
		Gid:     item.Metadata.GID,
		ModTime: time.Unix(0, item.Metadata.MTime).UTC(),
		Format:  tar.FormatPAX,
	}
	xattrs := func() error {
		decoded, err := deltaXattrs(item.Metadata)
		header.Xattrs = decoded
		return err
	}
	switch {
	case hardlink:
		header.Typeflag, header.Linkname = tar.TypeLink, item.LinkGroup
	case item.Kind == layers.File:
		header.Typeflag, header.Size = tar.TypeReg, item.Bytes
		if err := xattrs(); err != nil {
			return err
		}
	case item.Kind == layers.Directory:
		header.Typeflag = tar.TypeDir
		if err := xattrs(); err != nil {
			return err
		}
	case item.Kind == layers.Symlink:
		header.Typeflag, header.Linkname = tar.TypeSymlink, item.Target
	default:
		return fmt.Errorf("%w: inventory kind %q", oci.ErrUnsupported, item.Kind)
	}
	if err := out.WriteHeader(header); err != nil {
		return err
	}
	if item.Kind != layers.File || hardlink {
		return nil
	}
	return copyDeltaFile(ctx, out, root, item)
}

func copyDeltaFile(ctx context.Context, out *tar.Writer, root string, item Item) error {
	name := filepath.Join(root, filepath.FromSlash(item.Path))
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(fsx.Reader{Context: ctx, Input: f}, item.Bytes+1))
	if err != nil {
		return err
	}
	if n != item.Bytes || oci.DigestFromHash(hash.Sum(nil)) != item.Digest {
		return fmt.Errorf("%w: root file %q differs from recorded inventory", oci.ErrInvalid, item.Path)
	}
	return nil
}

func deltaXattrs(meta layers.Metadata) (map[string]string, error) {
	if len(meta.Xattrs) == 0 {
		return nil, nil
	}
	decoded := make(map[string]string, len(meta.Xattrs))
	for key, value := range meta.Xattrs {
		raw, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, fmt.Errorf("%w: inventory xattr %q", oci.ErrInvalid, key)
		}
		decoded[key] = string(raw)
	}
	return decoded, nil
}
