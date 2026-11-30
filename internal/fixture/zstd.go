package fixture

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math/bits"
	"os"

	"layerstitch/oci"
)

// Zstd encodes data as a single non-compressed zstd frame (RFC 8878). Every
// block is a Raw_Block, which is legal for any input and needs no entropy
// tables, so the fixture stays deterministic without a cgo compressor.
func Zstd(data []byte) []byte {
	const rawBlock = 0x00
	const lastBit = 0x01
	const magic = 0xfd2fb528
	const maxBlock = 128 << 10
	var buf bytes.Buffer
	var magicBytes [4]byte
	binary.LittleEndian.PutUint32(magicBytes[:], magic)
	buf.Write(magicBytes[:])
	// Frame_Header_Descriptor: Single_Segment_Flag with a 4-byte content size
	// and a checksum, matching how OCI encoders terminate a layer stream.
	descriptor := byte(1<<5 | 2<<6 | 1<<2)
	buf.WriteByte(descriptor)
	var sizeBytes [4]byte
	binary.LittleEndian.PutUint32(sizeBytes[:], uint32(len(data)))
	buf.Write(sizeBytes[:])
	remaining := data
	for {
		chunk := remaining
		if len(chunk) > maxBlock {
			chunk = chunk[:maxBlock]
		}
		remaining = remaining[len(chunk):]
		header := uint32(len(chunk))<<3 | rawBlock
		if len(remaining) == 0 {
			header |= lastBit
		}
		var blockHeader [3]byte
		blockHeader[0] = byte(header)
		blockHeader[1] = byte(header >> 8)
		blockHeader[2] = byte(header >> 16)
		buf.Write(blockHeader[:])
		buf.Write(chunk)
		if len(remaining) == 0 {
			break
		}
	}
	var checksum [4]byte
	binary.LittleEndian.PutUint32(checksum[:], uint32(xxhash64(data)))
	buf.Write(checksum[:])
	return buf.Bytes()
}

// xxhash64 is the XXH64 checksum RFC 8878 uses for frame content, seed 0.
func xxhash64(data []byte) uint64 {
	const (
		prime1 = 11400714785074694791
		prime2 = 14029467366897019727
		prime3 = 1609587929392839161
		prime4 = 9650029242287828579
		prime5 = 2870177450012600261
	)
	round := func(acc, input uint64) uint64 {
		acc += input * prime2
		acc = bits.RotateLeft64(acc, 31)
		return acc * prime1
	}
	merge := func(acc, value uint64) uint64 {
		acc ^= round(0, value)
		return acc*prime1 + prime4
	}
	total := len(data)
	var acc uint64
	if len(data) >= 32 {
		v1 := uint64(prime1)
		v1 += prime2
		v2 := uint64(prime2)
		v3 := uint64(0)
		v4 := ^uint64(prime1) + 1
		for len(data) >= 32 {
			v1 = round(v1, binary.LittleEndian.Uint64(data))
			v2 = round(v2, binary.LittleEndian.Uint64(data[8:]))
			v3 = round(v3, binary.LittleEndian.Uint64(data[16:]))
			v4 = round(v4, binary.LittleEndian.Uint64(data[24:]))
			data = data[32:]
		}
		acc = bits.RotateLeft64(v1, 1) + bits.RotateLeft64(v2, 7) +
			bits.RotateLeft64(v3, 12) + bits.RotateLeft64(v4, 18)
		acc = merge(acc, v1)
		acc = merge(acc, v2)
		acc = merge(acc, v3)
		acc = merge(acc, v4)
	} else {
		acc = prime5
	}
	acc += uint64(total)
	for len(data) >= 8 {
		acc ^= round(0, binary.LittleEndian.Uint64(data))
		acc = bits.RotateLeft64(acc, 27)*prime1 + prime4
		data = data[8:]
	}
	if len(data) >= 4 {
		acc ^= uint64(binary.LittleEndian.Uint32(data)) * prime1
		acc = bits.RotateLeft64(acc, 23)*prime2 + prime3
		data = data[4:]
	}
	for _, value := range data {
		acc ^= uint64(value) * prime5
		acc = bits.RotateLeft64(acc, 11) * prime1
	}
	acc ^= acc >> 33
	acc *= prime2
	acc ^= acc >> 29
	acc *= prime3
	acc ^= acc >> 32
	return acc
}

// ZstdManifest builds an amd64 leaf whose layers are all zstd objects.
func ZstdManifest(d *Data, entries []Entry) (oci.Descriptor, []oci.Digest, error) {
	raw, err := Archive(entries)
	if err != nil {
		return oci.Descriptor{}, nil, err
	}
	layer := d.Put(oci.ZstdType, Zstd(raw))
	diff := []oci.Digest{oci.Sum(raw)}
	amd := oci.Platform{OS: "linux", Architecture: "amd64"}
	return tag(d.Manifest(amd, []oci.Descriptor{layer}, diff), "zstd"), diff, nil
}

// Mixed builds an amd64 leaf whose layers alternate tar, gzip and zstd so the
// same image exercises every supported encoding in one chain. The returned
// diffs are the uncompressed tar identities in base-to-top order. Entries use
// the current process identity so the fixture applies unprivileged as well.
func Mixed(d *Data) (oci.Descriptor, []oci.Digest, error) {
	uid, gid := os.Geteuid(), os.Getegid()
	base, err := Archive([]Entry{
		{Name: "mix/base", Data: "tar\n", UID: uid, GID: gid},
		{Name: "mix/shared", Data: "base\n", UID: uid, GID: gid},
	})
	if err != nil {
		return oci.Descriptor{}, nil, err
	}
	gzipped, err := Gzip(base, "mix-base")
	if err != nil {
		return oci.Descriptor{}, nil, err
	}
	middle, err := Archive([]Entry{{Name: "mix/shared", Data: "middle\n", UID: uid, GID: gid}})
	if err != nil {
		return oci.Descriptor{}, nil, err
	}
	top, err := Archive([]Entry{{Name: "mix/top", Data: "zstd\n", UID: uid, GID: gid}})
	if err != nil {
		return oci.Descriptor{}, nil, err
	}
	layers := []oci.Descriptor{
		d.Put(oci.GzipType, gzipped),
		d.Put(oci.TarType, middle),
		d.Put(oci.ZstdType, Zstd(top)),
	}
	diffs := []oci.Digest{oci.Sum(base), oci.Sum(middle), oci.Sum(top)}
	amd := oci.Platform{OS: "linux", Architecture: "amd64"}
	return tag(d.Manifest(amd, layers, diffs), "mixed"), diffs, nil
}

// AddZstdLeaf appends the mixed-encoding leaf to an existing fixture top index
// under the "mixed" tag, so generate/serve can expose it alongside the v1
// graph. The entry identity is the current process so the fixture applies
// unprivileged in CI.
func AddZstdLeaf(d *Data) error {
	manifest, _, err := Mixed(d)
	if err != nil {
		return err
	}
	if existing, ok := d.Objects[d.Top.Digest]; ok {
		var index oci.Index
		if err := json.Unmarshal(existing, &index); err == nil && index.Manifests != nil {
			d.Top = d.Index(append(index.Manifests, manifest)...)
			return nil
		}
	}
	d.Top = d.Index(manifest)
	return nil
}
