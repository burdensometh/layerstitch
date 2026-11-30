# LayerStitch v1 storage

LayerStitch implements selected-image import and local materialization based on the [OCI Image Specification v1.1.1](https://github.com/opencontainers/image-spec/tree/v1.1.1) and the read endpoints of the [OCI Distribution Specification](https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md).

## Image identities

A descriptor's SHA-256 digest identifies its original byte encoding. A diffID identifies the entire uncompressed tar stream, including its terminal zero padding. Both are checked when decoding a layer. Gzip frames are fully consumed and their checksums verified. The manifest layers and config `rootfs.diff_ids` are vectors in base-to-top order. They must have equal lengths. Optional history rows never add a layer slot.

For the first layer, ChainID equals its diffID. Each later ChainID is SHA-256 of the prior ChainID, a single space, and that layer's diffID, including their `sha256:` prefixes. An empty image has the internal identity `sha256(layerstitch/empty-chain/v1)`. The policy name is `linux-copy-v1`. Physically separate encodings of one diffID keep independent descriptor byte closures but produce the same logical parent chain.

An export uses standard `oci-layout` version 1.0.0, `index.json`, and descriptor-addressed `blobs/sha256`. Only selected leaf image graphs are exported by default. Leaf manifest/config/layer object bytes remain as imported. The generated index includes explicit tag annotations. Unknown media in a reachable opaque blob is kept intact.

An explicit all-platform import stores a graph record for the complete top-level closure. Each tag's graph retains the original top descriptor and the ordered object list, so a nested index's member order and annotations survive byte-for-byte. Export writes each object once by digest: a shared layer across two platforms occupies one blob, while each platform's manifest closure stays complete. The generated `index.json` lists the original top descriptor per tag with only a tag annotation added, so re-import selects either platform from a fresh store even after the original registry or layout is gone. The selected leaf's raw descriptor closure and any ready roots remain the tag's unpack identity; the graph is additive.

On core dumps, single-platform imports keep only the selected manifest closure. Graph bindings retain the whole top-level object closure and its per-platform snapshots. Prune keeps a graph only while some tag still binds that exact graph root; dropping one of several tags that share a closure keeps it live, and removing the last releases the graph, its leaf image records, and every blob no other graph reaches.

## Filesystem view

Layer paths are normalized to relative POSIX paths. Regular files, directories, symlinks as filesystem entries, and hard links to available regular-file entries are supported. Devices, unsupported extended metadata and forward hard links produce an explicit failure. Directories created implicitly use the store owner and group, v1 mode 0755, and the Unix epoch. An implicit descendant under an existing directory preserves that directory's metadata unless a current-layer header replaces it. Supported PAX `user.*` xattrs are persisted using base64 in the inventory. File mode, UID, GID, timestamps, symlink targets and hard-link groups are recorded. If the node cannot apply supported metadata on the host, unpack fails at that boundary.

A whiteout targets only inherited entries. A regular whiteout removes an inherited name and its descendants. Opaque whiteout removes inherited children from its containing directory. Both are applied before current-layer entries, irrespective of archive ordering. Replacements occur only in a private copy. Existing parents and other branches retain their original bytes and inode relationships.

## Catalog and publication

The node has a single writer flock, `catalog.lock`. All cooperating processes take that lock. Imports verify incoming bytes before atomic storage, then publish the bound tag and complete closure in one catalog generation. Layer unpack commits a prepared token, constructs and syncs a private directory, atomically renames it under `roots/`, then commits ready. Each physical root has an independently allocated directory token. A pending catalog record and root orphan can survive a failed process. Recovery can validate and adopt a complete candidate still associated with the current image, or leave it for `prune`. A later retry uses a new token. `inventory.v1.json` is canonical JSON and addresses `SHA256("layerstitch/root-inventory/v1" + NUL + JSON)`.

`catalog.v1.json` includes `version`, `generation`, `refs`, `images`, `graphs`, `snapshots`, `prepared`, `retired`, `views`, and `pins`. Zero-initialized stores are readable before the first commit. A catalog written before graph support has no `graphs` field and reads as an empty map; its bindings keep the legacy empty `graph` marker. The catalog file changes by temp file, sync, atomically replacing the old file, then parent directory sync. Direct access by other writers is outside the node's state protocol.

### Reference and recovery boundaries

- Image tag roots keep all raw objects from the selected manifest closure and any ready layer prefixes.
- Snapshot pins and unexpired views keep the exact root and its entire parent chain. These consumers do not rely on already-applied raw layer bytes.
- Prune identifies child-first snapshot retirements, commits retired physical tokens, removes only those directory tokens, then clears each retirement record. A retry can finish remaining records. The write lock spans mark and sweep. The grace policy retains young ready roots and their parents plus young unreferenced OCI blobs.
- Reopened processes check the JSON and adoption witnesses. `audit` reports differences rather than mutating data. Publication, layer decode, lease bind and deletion expose optional test hooks and clock replacement through Go APIs.

## Ownership

| Package | Production APIs |
| --- | --- |
| `oci` | `OpenLayout`, `OpenRegistry`, `Resolve`, `ResolveGraph`, `Export`, `ExportGraphs`, `VerifyLayout` |
| `content` | `Store.Import`, `Store.Copy`, `Store.List` |
| `layers` | `Decoder.Decode`, `Plan.Close`, parsed whiteout/entry records |
| `roots` | `Store.Build`, `Store.RecheckPrepared`, `Scan`, `Compare` |
| `catalog` | `Repository.View/Update`, `Tx.Bind/BindGraph/Prepare/Ready/Retire` |
| `views` | `Service.Open/Get/Close` and exact snapshot selection |
| `reclaim` | `Manager.Collect/Audit`, independent OCI and root reachability |
