# LayerStitch v1 storage

LayerStitch implements selected-image import and local materialization based on the [OCI Image Specification v1.1.1](https://github.com/opencontainers/image-spec/tree/v1.1.1) and the read endpoints of the [OCI Distribution Specification](https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md).

## Image identities

A descriptor's SHA-256 digest identifies its original byte encoding. A diffID identifies the entire uncompressed tar stream, including its terminal zero padding. Both are checked when decoding a layer. Gzip frames are fully consumed and their checksums verified. The manifest layers and config `rootfs.diff_ids` are vectors in base-to-top order. They must have equal lengths. Optional history rows never add a layer slot.

For the first layer, ChainID equals its diffID. Each later ChainID is SHA-256 of the prior ChainID, a single space, and that layer's diffID, including their `sha256:` prefixes. An empty image has the internal identity `sha256(layerstitch/empty-chain/v1)`. Physically separate encodings of one diffID keep independent descriptor byte closures but produce the same logical parent chain.

The logical ChainID is independent of the materialization policy. Two policies can describe one image at the same time, each with its own physical root:

- `linux-copy-v1` preserves every timestamp carried by the layer tar stream.
- `linux-copy-v2` normalizes every recorded and physical mtime to the Unix epoch.

Both apply identical contents, modes, ownership, xattrs and hard-link groups; only `mtime_ns` differs. A catalog selects a root by the pair `(policy, ChainID)`. The historical v1 policy keeps the bare ChainID as its key, so pre-existing catalogs, pins and leases stay valid; a second policy keys entries as `POLICY|CHAINID`. A policy-less `unpack`, `inspect` or `view-open` selects the newest ready variant but never rewrites an existing v1 root.

An export uses standard `oci-layout` version 1.0.0, `index.json`, and descriptor-addressed `blobs/sha256`. Only selected leaf image graphs are exported. Leaf manifest/config/layer object bytes remain as imported. The generated index includes explicit tag annotations. Unknown media in a reachable opaque blob is kept intact.

## Filesystem view

Layer paths are normalized to relative POSIX paths. Regular files, directories, symlinks as filesystem entries, and hard links to available regular-file entries are supported. Devices, unsupported extended metadata and forward hard links produce an explicit failure. Directories created implicitly use the store owner and group, mode 0755, and the Unix epoch. An implicit descendant under an existing directory preserves that directory's metadata unless a current-layer header replaces it. Supported PAX `user.*` xattrs are persisted using base64 in the inventory. File mode, UID, GID, timestamps, symlink targets and hard-link groups are recorded. Under `linux-copy-v2` every entry, including implicit directories, records mtime 0 and the physical tree is set to the epoch. If the node cannot apply supported metadata on the host, unpack fails at that boundary.

A whiteout targets only inherited entries. A regular whiteout removes an inherited name and its descendants. Opaque whiteout removes inherited children from its containing directory. Both are applied before current-layer entries, irrespective of archive ordering. Replacements occur only in a private copy. Existing parents and other branches retain their original bytes and inode relationships.

## Catalog and publication

The node has a single writer flock, `catalog.lock`. All cooperating processes take that lock. Imports verify incoming bytes before atomic storage, then publish the bound tag and complete closure in one catalog generation. Layer unpack commits a prepared token, constructs and syncs a private directory, atomically renames it under `roots/`, then commits ready. Each physical root has an independently allocated directory token. A pending catalog record and root orphan can survive a failed process. Recovery can validate and adopt a complete candidate still associated with the current image, or leave it for `prune`. A later retry uses a new token. `inventory.v1.json` is canonical JSON and addresses `SHA256("layerstitch/root-inventory/v1" + NUL + JSON)`.

`convert -tag T -policy P` materializes an image again under a second policy while the original v1 root, its directory token and any active leases remain untouched. Each new layer reuses an already published root for the same policy before building a new one, so re-running a conversion after an interruption resumes it: the already-published prefix is reused, at most one leftover prepared attempt remains for `recover` or `prune`, and each policy ends with exactly one ready root per chain. Conversion never changes the logical ChainID.

`catalog.v1.json` includes `version`, `generation`, `refs`, `images`, `snapshots`, `prepared`, `retired`, `views`, and `pins`. Zero-initialized stores are readable before the first commit. The catalog file changes by temp file, sync, atomically replacing the old file, then parent directory sync. Direct access by other writers is outside the node's state protocol.

### Reference and recovery boundaries

- Image tag roots keep all raw objects from the selected manifest closure and any ready layer prefixes.
- Snapshot pins and unexpired views keep the exact policy variant, its root and its entire parent chain. A pin or view names its policy, so converting the same image does not repoint it. These consumers do not rely on already-applied raw layer bytes.
- Prune identifies child-first snapshot retirements, commits retired physical tokens, removes only those directory tokens, then clears each retirement record. A retry can finish remaining records. The write lock spans mark and sweep. The grace policy retains young ready roots and their parents plus young unreferenced OCI blobs.
- Reopened processes check the JSON and adoption witnesses. `audit` reports differences rather than mutating data. Publication, layer decode, lease bind and deletion expose optional test hooks and clock replacement through Go APIs.

## Ownership

| Package | Production APIs |
| --- | --- |
| `oci` | `OpenLayout`, `OpenRegistry`, `Resolve`, `Export`, `VerifyLayout` |
| `content` | `Store.Import`, `Store.Copy`, `Store.List` |
| `layers` | `Decoder.Decode`, `Plan.Close`, parsed whiteout/entry records |
| `roots` | `Store.Build`, `Store.RecheckPrepared`, `Scan`, `Compare` |
| `catalog` | `Repository.View/Update`, `Tx.Bind/Prepare/Ready/Retire`, `RootKey`, policy-tagged pins |
| `views` | `Service.Open/Get/Close` and exact policy-variant selection |
| `reclaim` | `Manager.Collect/Audit`, independent OCI and root reachability |
