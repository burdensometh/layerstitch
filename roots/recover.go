package roots

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"layerstitch/catalog"
	"layerstitch/oci"
)

// RecheckPrepared obtains a complete physical witness from a published candidate.
// The caller must verify its attempt and parents while holding the catalog lock.
func (s Store) RecheckPrepared(ctx context.Context, prepared catalog.PreparedUnpack) (BuildReceipt, error) {
	root, pathname, err := s.Paths(prepared.Token)
	if err != nil {
		return BuildReceipt{}, err
	}
	fd, err := os.Open(pathname)
	if err != nil {
		return BuildReceipt{}, err
	}
	defer fd.Close()
	bytes, err := io.ReadAll(io.LimitReader(fd, MaxInventory+1))
	if err != nil {
		return BuildReceipt{}, err
	}
	if len(bytes) > MaxInventory {
		return BuildReceipt{}, fmt.Errorf("prepared inventory exceeds limit")
	}
	digest := InventoryDigest(bytes)
	if _, err := decodeInventory(bytes, digest); err != nil {
		return BuildReceipt{}, err
	}
	physical, err := Scan(ctx, root)
	if err != nil {
		return BuildReceipt{}, err
	}
	current, err := json.Marshal(physical)
	if err != nil {
		return BuildReceipt{}, err
	}
	if InventoryDigest(current) != digest {
		return BuildReceipt{}, fmt.Errorf("%w: prepared physical inventory changed", oci.ErrInvalid)
	}
	return BuildReceipt{Inventory: digest, Entries: len(physical.Entries)}, nil
}
