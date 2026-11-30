# LayerStitch v1 storage

LayerStitch implements selected-image import and local materialization based on the [OCI Image Specification v1.1.1](https://github.com/opencontainers/image-spec/tree/v1.1.1) and the read endpoints of the [OCI Distribution Specification](https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md).

## Image identities

A descriptor's SHA-256 digest identifies its original byte encoding. A diffID identifies the entire uncompressed tar stream, including its terminal zero padding. Both are checked when decoding a layer. Plain tar, gzip and zstd layers are materialized; gzip and zstd frames are fully consumed and their checksums verified. A manifest may mix encodings, and each layer validates and applies at its own descriptor boundary. The manifest layers and config `rootfs.diff_ids` are vectors in base-to-top order. They must have equal lengths. Optional history rows never add a layer slot.

For the first layer, ChainID equals its diffID. Each later ChainID is SHA-256 of the prior ChainID, a single space, and that layer's diffID, including their `sha256:` prefixes. An empty image has the internal identity `sha256(layerstitch/empty-chain/v1)`. The policy name is `linux-copy-v1`. Physically separate encodings of one diffID keep independent descriptor byte closures but produce the same logical parent chain.

An export uses standard `oci-layout` version 1.0.0, `index.json`, and descriptor-addressed `blobs/sha256`. Only selected leaf image graphs are exported. Leaf manifest/config/layer object bytes remain as imported. The generated index includes explicit tag annotations. Unknown media in a reachable opaque blob is kept intact.

### Gzip-compatible export

The ordinary export keeps every zstd object byte-for-byte. `export -gzip-compatible` instead publishes a derived layout for readers that only accept gzip layers. Each zstd layer is re-decoded exactly as unpack would, its stored bytes and diffID are verified at the descriptor boundary, and the same tar stream is rewritten as one gzip member. Because the unmodified tar stream is preserved, the new gzip descriptor has the same diffID, ChainID and config `rootfs.diff_ids` as the zstd original. Non-zstd layers, the config and all opaque objects are copied unchanged. Only the affected layer descriptors in the exported manifest change to `application/vnd.oci.image.layer.v1.tar+gzip` with their new digests and sizes; the config, other layers, manifest annotations and unknown extension fields carry over unchanged. The new manifest is addressed by its own digest, and every new descriptor is checked against the written bytes before publication.

Compatibility export reads the local image under a catalog view and writes to a temporary staging directory beside the destination. Nothing is added to the store, no tag or catalog generation changes, and the original zstd objects stay addressable. The staged layout is renamed into place only after every object, the rewritten manifest and `index.json` are synced; a failure or cancellation before that point removes the staging directory and leaves no visible layout, tag change or removed object. The ordinary export remains available before, during and after a failed compatibility attempt.


## Filesystem view

Layer paths are normalized to relative POSIX paths. Regular files, directories, symlinks as filesystem entries, and hard links to available regular-file entries are supported. Devices, unsupported extended metadata and forward hard links produce an explicit failure. Directories created implicitly use the store owner and group, v1 mode 0755, and the Unix epoch. An implicit descendant under an existing directory preserves that directory's metadata unless a current-layer header replaces it. Supported PAX `user.*` xattrs are persisted using base64 in the inventory. File mode, UID, GID, timestamps, symlink targets and hard-link groups are recorded. If the node cannot apply supported metadata on the host, unpack fails at that boundary.

A whiteout targets only inherited entries. A regular whiteout removes an inherited name and its descendants. Opaque whiteout removes inherited children from its containing directory. Both are applied before current-layer entries, irrespective of archive ordering. Replacements occur only in a private copy. Existing parents and other branches retain their original bytes and inode relationships.

## Catalog and publication

The node has a single writer flock, `catalog.lock`. All cooperating processes take that lock. Imports verify incoming bytes before atomic storage, then publish the bound tag and complete closure in one catalog generation. Layer unpack commits a prepared token, constructs and syncs a private directory, atomically renames it under `roots/`, then commits ready. Each physical root has an independently allocated directory token. A pending catalog record and root orphan can survive a failed process. Recovery can validate and adopt a complete candidate still associated with the current image, or leave it for `prune`. A later retry uses a new token. `inventory.v1.json` is canonical JSON and addresses `SHA256("layerstitch/root-inventory/v1" + NUL + JSON)`.

`catalog.v1.json` includes `version`, `generation`, `refs`, `images`, `snapshots`, `prepared`, `retired`, `views`, and `pins`. Zero-initialized stores are readable before the first commit. The catalog file changes by temp file, sync, atomically replacing the old file, then parent directory sync. Direct access by other writers is outside the node's state protocol.

### Reference and recovery boundaries

- Image tag roots keep all raw objects from the selected manifest closure and any ready layer prefixes.
- Snapshot pins and unexpired views keep the exact root and its entire parent chain. These consumers do not rely on already-applied raw layer bytes.
- Prune identifies child-first snapshot retirements, commits retired physical tokens, removes only those directory tokens, then clears each retirement record. A retry can finish remaining records. The write lock spans mark and sweep. The grace policy retains young ready roots and their parents plus young unreferenced OCI blobs.
- Reopened processes check the JSON and adoption witnesses. `audit` reports differences rather than mutating data. Publication, layer decode, lease bind and deletion expose optional test hooks and clock replacement through Go APIs.

## Ownership

| Package | Production APIs |
| --- | --- |
| `oci` | `OpenLayout`, `OpenRegistry`, `Resolve`, `Export`, `VerifyLayout`, `CompatibilityManifest` |
| `content` | `Store.Import`, `Store.Copy`, `Store.List` |
| `layers` | `Decoder.Decode`, `Decoder.RecodeGzip`, `Plan.Close`, parsed whiteout/entry records |
| `roots` | `Store.Build`, `Store.RecheckPrepared`, `Scan`, `Compare` |
| `catalog` | `Repository.View/Update`, `Tx.Bind/Prepare/Ready/Retire` |
| `views` | `Service.Open/Get/Close` and exact snapshot selection |
| `reclaim` | `Manager.Collect/Audit`, independent OCI and root reachability |
