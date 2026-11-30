package roots

import (
	"context"
	"fmt"
	"maps"

	"layerstitch/layers"
	"layerstitch/oci"
)

func (i Inventory) Digest() (oci.Digest, error) {
	bytes, err := encodeInventory(i)
	if err != nil {
		return "", err
	}
	return InventoryDigest(bytes), nil
}

type Difference struct {
	Path   string   `json:"path"`
	Change string   `json:"change"`
	Fields []string `json:"fields,omitempty"`
	Before *Item    `json:"before,omitempty"`
	After  *Item    `json:"after,omitempty"`
}

type Delta struct {
	Before   oci.Digest   `json:"before"`
	After    oci.Digest   `json:"after"`
	Added    int          `json:"added"`
	Removed  int          `json:"removed"`
	Modified int          `json:"modified"`
	Entries  []Difference `json:"entries"`
}

// Compare merges two recorded inventories into an entry-level delta. The
// before/after identities are the catalog commitments of the compared roots,
// so the delta stays bound to the exact encodings the node published.
func Compare(ctx context.Context, left, right Inventory, leftID, rightID oci.Digest) (Delta, error) {
	result := Delta{Before: leftID, After: rightID, Entries: []Difference{}}
	for i, j := 0, 0; i < len(left.Entries) || j < len(right.Entries); {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		switch {
		case j >= len(right.Entries) || i < len(left.Entries) && before(left.Entries[i].Path, right.Entries[j].Path):
			record := left.Entries[i]
			result.Entries = append(result.Entries, Difference{Path: record.Path, Change: "removed", Before: &record})
			result.Removed++
			i++
		case i >= len(left.Entries) || before(right.Entries[j].Path, left.Entries[i].Path):
			record := right.Entries[j]
			result.Entries = append(result.Entries, Difference{Path: record.Path, Change: "added", After: &record})
			result.Added++
			j++
		default:
			old, next := left.Entries[i], right.Entries[j]
			fields := compare(old, next)
			if len(fields) > 0 {
				result.Entries = append(result.Entries, Difference{
					Path: old.Path, Change: "modified", Fields: fields, Before: &old, After: &next,
				})
				result.Modified++
			}
			i++
			j++
		}
	}
	return result, nil
}

func before(left, right string) bool {
	if left == "." {
		return right != "."
	}
	return right != "." && left < right
}

func compare(a, b Item) []string {
	fields := []string{}
	if a.Kind != b.Kind {
		fields = append(fields, "type")
	}
	if a.Digest != b.Digest || a.Bytes != b.Bytes {
		fields = append(fields, "content")
	}
	if a.Target != b.Target {
		fields = append(fields, "target")
	}
	if a.LinkGroup != b.LinkGroup {
		fields = append(fields, "linkGroup")
	}
	return append(fields, metadataFields(a.Metadata, b.Metadata)...)
}

func metadataFields(a, b layers.Metadata) []string {
	fields := []string{}
	if a.Mode != b.Mode {
		fields = append(fields, "mode")
	}
	if a.UID != b.UID || a.GID != b.GID {
		fields = append(fields, "ownership")
	}
	if a.MTime != b.MTime {
		fields = append(fields, "mtime")
	}
	if !maps.Equal(a.Xattrs, b.Xattrs) {
		fields = append(fields, "xattrs")
	}
	return fields
}

func (d Delta) ValidateIdentity(left, right oci.Digest) error {
	if d.Before != left || d.After != right {
		return fmt.Errorf("delta inventories no longer match compared roots")
	}
	return nil
}
