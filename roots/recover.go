package roots

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"layerstitch/catalog"
	"layerstitch/oci"
)

// RecheckPrepared obtains a complete physical witness from a published candidate.
// The caller must verify its attempt and parents while holding the catalog lock.
func (s Store) RecheckPrepared(ctx context.Context, prepared catalog.PreparedUnpack) (BuildReceipt, error) {
	base, err := s.rootPath(prepared.Token)
	if err != nil {
		return BuildReceipt{}, err
	}
	root := filepath.Join(base, "rootfs")
	info, err := os.Lstat(root)
	if err != nil {
		return BuildReceipt{}, err
	}
	if !info.IsDir() {
		return BuildReceipt{}, fmt.Errorf("root filesystem is not a directory")
	}
	// A published candidate directory is complete by construction: the
	// inventory set is staged before the atomic directory rename.
	var inventory Inventory
	var digest oci.Digest
	data, err := readLimited(filepath.Join(base, HeaderName), MaxHeader)
	switch {
	case err == nil:
		header, err := decodeHeader(data)
		if err != nil {
			return BuildReceipt{}, err
		}
		digest = InventoryDigestV2(data)
		inventory, err = s.readPages(base, header)
		if err != nil {
			return BuildReceipt{}, err
		}
	case errors.Is(err, fs.ErrNotExist):
		data, err := readLimited(filepath.Join(base, LegacyName), MaxInventory)
		if err != nil {
			return BuildReceipt{}, err
		}
		digest = InventoryDigest(data)
		inventory, err = decodeInventory(data, digest)
		if err != nil {
			return BuildReceipt{}, err
		}
	default:
		return BuildReceipt{}, err
	}
	physical, err := Scan(ctx, root)
	if err != nil {
		return BuildReceipt{}, err
	}
	if !SameEntries(physical, inventory) {
		return BuildReceipt{}, fmt.Errorf("%w: prepared physical inventory changed", oci.ErrInvalid)
	}
	return BuildReceipt{Inventory: digest, Entries: len(physical.Entries)}, nil
}
