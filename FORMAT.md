# LayerStitch v1 storage

LayerStitch implements selected-image import and local materialization based on the [OCI Image Specification v1.1.1](https://github.com/opencontainers/image-spec/tree/v1.1.1) and the read endpoints of the [OCI Distribution Specification](https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md).

## Image identities

A descriptor's SHA-256 digest identifies its original byte encoding. A diffID identifies the entire uncompressed tar stream, including its terminal zero padding. Both are checked when decoding a layer. Gzip frames are fully consumed and their checksums verified. The manifest layers and config `rootfs.diff_ids` are vectors in base-to-top order. They must have equal lengths. Optional history rows never add a layer slot.

For the first layer, ChainID equals its diffID. Each later ChainID is SHA-256 of the prior ChainID, a single space, and that layer's diffID, including their `sha256:` prefixes. An empty image has the internal identity `sha256(layerstitch/empty-chain/v1)`. The policy name is `linux-copy-v1`. Physically separate encodings of one diffID keep independent descriptor byte closures but produce the same logical parent chain.

An export uses standard `oci-layout` version 1.0.0, `index.json`, and descriptor-addressed `blobs/sha256`. Only selected leaf image graphs are exported. Leaf manifest/config/layer object bytes remain as imported. The generated index includes explicit tag annotations. Unknown media in a reachable opaque blob is kept intact.

## Filesystem view

Layer paths are normalized to relative POSIX paths. Regular files, directories, symlinks as filesystem entries, and hard links to available regular-file entries are supported. Devices, unsupported extended metadata and forward hard links produce an explicit failure. Directories created implicitly use the store owner and group, v1 mode 0755, and the Unix epoch. An implicit descendant under an existing directory preserves that directory's metadata unless a current-layer header replaces it. Supported PAX `user.*` xattrs are persisted using base64 in the inventory. File mode, UID, GID, timestamps, symlink targets and hard-link groups are recorded. If the node cannot apply supported metadata on the host, unpack fails at that boundary.

A whiteout targets only inherited entries. A regular whiteout removes an inherited name and its descendants. Opaque whiteout removes inherited children from its containing directory. Both are applied before current-layer entries, irrespective of archive ordering. Replacements occur only in a private copy. Existing parents and other branches retain their original bytes and inode relationships.

## Catalog and publication

The node has a single writer flock, `catalog.lock`. All cooperating processes take that lock. Imports verify incoming bytes before atomic storage, then publish the bound tag and complete closure in one catalog generation. Layer unpack commits a prepared token, constructs and syncs a private directory, atomically renames it under `roots/`, then commits ready. Each physical root has an independently allocated directory token. A pending catalog record and root orphan can survive a failed process. Recovery can validate and adopt a complete candidate still associated with the current image, or leave it for `prune`. A later retry uses a new token. `inventory.v1.json` is canonical JSON and addresses `SHA256("layerstitch/root-inventory/v1" + NUL + JSON)`.

## Paged root inventory (v2)

New roots publish their inventory as a paged v2 set inside the same root directory. `inventory.v2.json` is the canonical JSON header and `inventory.v2.pages/NNNNNN.json` holds canonical JSON pages of at most 1024 entries each, in the same sorted order as the v1 monolith. A page addresses `SHA256("layerstitch/root-inventory-page/v2" + NUL + JSON)`. The header lists every page digest, entry count and byte length, and itself addresses `SHA256("layerstitch/root-inventory/v2" + NUL + JSON)`. The catalog `inventoryDigest` commits to the v2 header for new roots and to the v1 monolith for historical roots; the distinct digest domains make the committed encoding unambiguous, and page files only become authoritative through a committed header.

Pages are slices of one logical sequence. Concatenating every page in index order reproduces the exact entry vector, which deep inspection and audit compare entry by entry against a fresh scan of the physical root. Hard-link groups keep their global first-witness identity, so a group whose members land on different pages stays recognizable: page-local checks never require a group to resolve inside one page, while the reassembled sequence applies the full v1 validation. Given a root token, a reader can enumerate the header's page commitments and verify each page independently without loading the whole inventory.

Historical v1 inventories keep their original bytes and digest verification; stores captured before the paged format remain readable, adoptable through recovery, and collectable. `migrate` republishes a ready root as v2 in place: it verifies the historical inventory against the catalog, writes all pages, commits the header atomically, swaps the catalog digest in one generation without changing the directory token, snapshot generation or view lease bindings, and only then removes `inventory.v1.json`. An interrupted migration therefore leaves either the complete historical or the complete paged inventory authoritative — a header the catalog does not commit to is ignored on read, and uncommitted page files are inert. After a restart, `migrate` retries finish the remaining roots under the same tokens, and views leased before migration stay bound and readable throughout.

`catalog.v1.json` includes `version`, `generation`, `refs`, `images`, `snapshots`, `prepared`, `retired`, `views`, and `pins`. Zero-initialized stores are readable before the first commit. The catalog file changes by temp file, sync, atomically replacing the old file, then parent directory sync. Direct access by other writers is outside the node's state protocol.

### Reference and recovery boundaries

- Image tag roots keep all raw objects from the selected manifest closure and any ready layer prefixes.
- Snapshot pins and unexpired views keep the exact root and its entire parent chain. These consumers do not rely on already-applied raw layer bytes.
- Prune identifies child-first snapshot retirements, commits retired physical tokens, removes only those directory tokens, then clears each retirement record. A retry can finish remaining records. The write lock spans mark and sweep. The grace policy retains young ready roots and their parents plus young unreferenced OCI blobs.
- Reopened processes check the JSON and adoption witnesses. `audit` reports differences rather than mutating data. Publication, layer decode, lease bind and deletion expose optional test hooks and clock replacement through Go APIs.

## Ownership

| Package | Production APIs |
| --- | --- |
| `oci` | `OpenLayout`, `OpenRegistry`, `Resolve`, `Export`, `VerifyLayout` |
| `content` | `Store.Import`, `Store.Copy`, `Store.List` |
| `layers` | `Decoder.Decode`, `Plan.Close`, parsed whiteout/entry records |
| `roots` | `Store.Build`, `Store.RecheckPrepared`, `Store.OpenRoot/Header/Page/PublishPaged`, `Scan`, `Compare` |
| `catalog` | `Repository.View/Update`, `Tx.Bind/Prepare/Ready/Retire/MigrateRoot` |
| `views` | `Service.Open/Get/Close/Pages/Page` and exact snapshot selection |
| `reclaim` | `Manager.Collect/Audit`, independent OCI and root reachability |
