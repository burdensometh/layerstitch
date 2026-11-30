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

`catalog.v1.json` includes `version`, `generation`, `refs`, `images`, `snapshots`, `prepared`, `retired`, `views`, and `pins`. Zero-initialized stores are readable before the first commit. The catalog file changes by temp file, sync, atomically replacing the old file, then parent directory sync. Direct access by other writers is outside the node's state protocol.

### Reference and recovery boundaries

- Image tag roots keep all raw objects from the selected manifest closure and any ready layer prefixes.
- Snapshot pins and unexpired views keep the exact root and its entire parent chain. These consumers do not rely on already-applied raw layer bytes.
- Prune identifies child-first snapshot retirements, commits retired physical tokens, removes only those directory tokens, then clears each retirement record. A retry can finish remaining records. The write lock spans mark and sweep. The grace policy retains young ready roots and their parents plus young unreferenced OCI blobs.
- Reopened processes check the JSON and adoption witnesses. `audit` reports differences rather than mutating data. Publication, layer decode, lease bind and deletion expose optional test hooks and clock replacement through Go APIs.

### View lease renewal and v1 migration

A view lease is keyed by its token and binds one physical root generation. Original v1 lease records contain only `token`, `chain`, `snapshotToken`, `snapshotGeneration`, `createdNS` and `expiresNS`; they load unchanged and report a zero term until first renewed. A renewal keeps the same token, chain, snapshot token and creation time, then writes `term` (starting at one), `renewedNS`, a new `expiresNS` and the caller's idempotency `renewalKey`.

Renewal never revives a dead hold: a token whose `expiresNS` has passed returns `ErrNotFound` and its record is not mutated. Until a legacy v1 token is renewed it stays protected by its original expiry. Each renewal request carries the term it observed. A request whose term differs from the stored term fails with `ErrConflict`, except that replaying the same idempotency key returns the recorded hold without extending it again, so a retried renewal cannot double-extend the deadline.

`view-close` is optionally fenced to a term. A close carrying a superseded term is rejected with `ErrConflict` and leaves the renewed protection in place; omitting the fence preserves the original unconditional close behavior. Because reclaim marks a live view's exact root and walks the whole parent chain, a renewed lease keeps the original directories readable after a tag moves and the old OCI objects are swept, even once the original v1 expiry has passed.

## Ownership

| Package | Production APIs |
| --- | --- |
| `oci` | `OpenLayout`, `OpenRegistry`, `Resolve`, `Export`, `VerifyLayout` |
| `content` | `Store.Import`, `Store.Copy`, `Store.List` |
| `layers` | `Decoder.Decode`, `Plan.Close`, parsed whiteout/entry records |
| `roots` | `Store.Build`, `Store.RecheckPrepared`, `Scan`, `Compare` |
| `catalog` | `Repository.View/Update`, `Tx.Bind/Prepare/Ready/Retire` |
| `views` | `Service.Open/Renew/Get/Close` and exact snapshot selection |
| `reclaim` | `Manager.Collect/Audit`, independent OCI and root reachability |
