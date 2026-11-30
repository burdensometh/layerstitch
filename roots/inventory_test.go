package roots_test

import (
	"testing"

	"layerstitch/layers"
	"layerstitch/oci"
	"layerstitch/roots"
)

func TestLogicalBytesCountsLinkGroupOnce(t *testing.T) {
	digest := oci.Sum([]byte("shared"))
	inventory := roots.Inventory{Version: roots.InventoryVersion, Entries: []roots.Item{
		{Path: ".", Kind: layers.Directory},
		{Path: "dir", Kind: layers.Directory},
		{Path: "dir/a", Kind: layers.File, Bytes: 10, Digest: digest, LinkGroup: "dir/a"},
		{Path: "dir/b", Kind: layers.File, Bytes: 10, Digest: digest, LinkGroup: "dir/a"},
		{Path: "dir/c", Kind: layers.File, Bytes: 7, Digest: oci.Sum([]byte("other"))},
		{Path: "dir/d", Kind: layers.Symlink, Target: "dir/c"},
	}}
	if total := inventory.LogicalBytes(); total != 17 {
		t.Fatalf("logical bytes %d, want 17", total)
	}
}
