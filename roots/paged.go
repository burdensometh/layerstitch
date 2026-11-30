package roots

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"layerstitch/internal/fsx"
	"layerstitch/layers"
	"layerstitch/oci"
)

// Paged root inventory (v2). A root directory publishes its inventory as a
// canonical JSON header plus canonical JSON pages of the same sorted entry
// sequence the v1 monolith records:
//
//	inventory.v2.json                header committed by the catalog
//	inventory.v2.pages/NNNNNN.json   one page of at most PageEntries items
//
// The header lists every page digest, so a reader can enumerate and verify
// pages independently and concatenate them back into the full sequence.
const (
	InventoryVersion2 = 2
	PageEntries       = 1024
	MaxPage           = 8 << 20
	MaxHeader         = 4 << 20
	MaxPages          = (layers.MaxEntries + PageEntries - 1) / PageEntries

	HeaderName = "inventory.v2.json"
	PagesDir   = "inventory.v2.pages"
	LegacyName = "inventory.v1.json"
)

// PageRef commits to one page inside the inventory header.
type PageRef struct {
	Digest  oci.Digest `json:"digest"`
	Entries int        `json:"entries"`
	Bytes   int64      `json:"bytes"`
}

// Header is the catalog-committed manifest of a paged root inventory.
type Header struct {
	Version int       `json:"version"`
	Entries int       `json:"entries"`
	Pages   []PageRef `json:"pages"`
}

// Page is one independently verifiable slice of the inventory sequence.
type Page struct {
	Version int    `json:"version"`
	Index   int    `json:"index"`
	Entries []Item `json:"entries"`
}

// PageDigest addresses one canonical page encoding.
func PageDigest(data []byte) oci.Digest {
	prefixed := sha256.New()
	io.WriteString(prefixed, "layerstitch/root-inventory-page/v2\x00")
	prefixed.Write(data)
	return oci.DigestFromHash(prefixed.Sum(nil))
}

// InventoryDigestV2 addresses the canonical paged header encoding.
func InventoryDigestV2(data []byte) oci.Digest {
	prefixed := sha256.New()
	io.WriteString(prefixed, "layerstitch/root-inventory/v2\x00")
	prefixed.Write(data)
	return oci.DigestFromHash(prefixed.Sum(nil))
}

// PageCount reports how many pages an entry sequence occupies.
func PageCount(entries int) int {
	if entries <= 0 {
		return 0
	}
	return (entries + PageEntries - 1) / PageEntries
}

func pageName(index int) string {
	return fmt.Sprintf("%06d.json", index)
}

// DigestV2 is the paged catalog commitment of a logical inventory.
func (i Inventory) DigestV2() (oci.Digest, error) {
	pages, err := paginate(i.Entries)
	if err != nil {
		return "", err
	}
	header, err := headerOf(pages)
	if err != nil {
		return "", err
	}
	data, err := encodeHeader(header)
	if err != nil {
		return "", err
	}
	return InventoryDigestV2(data), nil
}

func paginate(entries []Item) ([]Page, error) {
	if len(entries) == 0 || len(entries) > layers.MaxEntries {
		return nil, fmt.Errorf("invalid inventory entry count %d", len(entries))
	}
	pages := []Page{}
	for start := 0; start < len(entries); start += PageEntries {
		end := start + PageEntries
		if end > len(entries) {
			end = len(entries)
		}
		pages = append(pages, Page{Version: InventoryVersion2, Index: len(pages), Entries: entries[start:end]})
	}
	return pages, nil
}

func headerOf(pages []Page) (Header, error) {
	header := Header{Version: InventoryVersion2, Pages: []PageRef{}}
	for i, page := range pages {
		if page.Index != i {
			return Header{}, fmt.Errorf("inventory page %d out of sequence", i)
		}
		data, err := encodePage(page)
		if err != nil {
			return Header{}, err
		}
		header.Pages = append(header.Pages, PageRef{Digest: PageDigest(data), Entries: len(page.Entries), Bytes: int64(len(data))})
		header.Entries += len(page.Entries)
	}
	return header, nil
}

func encodePage(page Page) ([]byte, error) {
	if page.Version != InventoryVersion2 || page.Index < 0 || page.Index >= MaxPages ||
		len(page.Entries) == 0 || len(page.Entries) > PageEntries {
		return nil, fmt.Errorf("invalid inventory page")
	}
	if err := validatePageEntries(page.Entries); err != nil {
		return nil, err
	}
	data, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxPage {
		return nil, fmt.Errorf("encoded inventory page limit exceeded")
	}
	return data, nil
}

func decodePage(data []byte, ref PageRef, index int) (Page, error) {
	if int64(len(data)) != ref.Bytes || PageDigest(data) != ref.Digest {
		return Page{}, fmt.Errorf("%w: inventory page %d differs from header", oci.ErrInvalid, index)
	}
	var page Page
	if err := json.Unmarshal(data, &page); err != nil {
		return Page{}, fmt.Errorf("%w: inventory page %d encoding", oci.ErrInvalid, index)
	}
	if page.Index != index || len(page.Entries) != ref.Entries {
		return Page{}, fmt.Errorf("%w: inventory page %d shape", oci.ErrInvalid, index)
	}
	canonical, err := encodePage(page)
	if err != nil || !bytes.Equal(canonical, data) {
		return Page{}, errors.Join(err, fmt.Errorf("%w: inventory page %d encoding", oci.ErrInvalid, index))
	}
	return page, nil
}

func encodeHeader(header Header) ([]byte, error) {
	if header.Version != InventoryVersion2 || header.Entries <= 0 || header.Entries > layers.MaxEntries ||
		len(header.Pages) == 0 || len(header.Pages) > MaxPages {
		return nil, fmt.Errorf("invalid inventory header")
	}
	total, size := 0, int64(0)
	for i, ref := range header.Pages {
		if !ref.Digest.Valid() || ref.Entries <= 0 || ref.Entries > PageEntries || ref.Bytes <= 0 || ref.Bytes > MaxPage {
			return nil, fmt.Errorf("invalid inventory page reference %d", i)
		}
		total += ref.Entries
		size += ref.Bytes
	}
	if total != header.Entries || size > MaxInventory {
		return nil, fmt.Errorf("invalid inventory header totals")
	}
	data, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxHeader {
		return nil, fmt.Errorf("encoded inventory header limit exceeded")
	}
	return data, nil
}

func decodeHeader(data []byte) (Header, error) {
	var header Header
	if err := json.Unmarshal(data, &header); err != nil {
		return Header{}, err
	}
	canonical, err := encodeHeader(header)
	if err != nil || !bytes.Equal(canonical, data) {
		return Header{}, errors.Join(err, fmt.Errorf("%w: inventory header encoding", oci.ErrInvalid))
	}
	return header, nil
}

// assemble reassembles verified pages into the logical inventory and applies
// the full sequence validation, including cross-page parent and link groups.
func assemble(header Header, pages []Page) (Inventory, error) {
	if len(pages) != len(header.Pages) {
		return Inventory{}, fmt.Errorf("%w: inventory page count", oci.ErrInvalid)
	}
	inventory := Inventory{Version: InventoryVersion2, Entries: []Item{}}
	for i, page := range pages {
		if page.Index != i {
			return Inventory{}, fmt.Errorf("%w: inventory page %d sequence", oci.ErrInvalid, i)
		}
		inventory.Entries = append(inventory.Entries, page.Entries...)
	}
	if len(inventory.Entries) != header.Entries {
		return Inventory{}, fmt.Errorf("%w: inventory pages do not match header", oci.ErrInvalid)
	}
	return inventory, inventory.Validate()
}

// writePagedInventory stages a complete paged inventory inside dir. Pages
// become durable before the header; the atomic header publication is the
// commit point, so an interrupted write never exposes a partial inventory.
func writePagedInventory(dir string, inventory Inventory) (oci.Digest, int, error) {
	pages, err := paginate(inventory.Entries)
	if err != nil {
		return "", 0, err
	}
	header, err := headerOf(pages)
	if err != nil {
		return "", 0, err
	}
	data, err := encodeHeader(header)
	if err != nil {
		return "", 0, err
	}
	pagesDir := filepath.Join(dir, PagesDir)
	if err := fsx.EnsureDirectory(pagesDir, 0700); err != nil {
		return "", 0, err
	}
	for i, page := range pages {
		encoded, err := encodePage(page)
		if err != nil {
			return "", 0, err
		}
		if err := fsx.Atomic(filepath.Join(pagesDir, pageName(i)), encoded, 0600); err != nil {
			return "", 0, err
		}
	}
	if err := fsx.Atomic(filepath.Join(dir, HeaderName), data, 0600); err != nil {
		return "", 0, err
	}
	return InventoryDigestV2(data), len(pages), nil
}
