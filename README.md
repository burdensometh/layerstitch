# LayerStitch

LayerStitch is a local Linux node for OCI image content and immutable root filesystem snapshots. It pulls a platform from an explicitly configured loopback Distribution registry or imports it from an OCI Image Layout. It validates stored descriptors, applies the ordered layer changesets, and hands a fixed root directory to a runtime through a time-bounded view lease.

## Run the native demo

Requires Linux, Go 1.24+, a POSIX shell, GNU tar with xattr support, and a filesystem that supports `user.*` xattrs and hard links. Product Go code uses the standard library.

```sh
mkdir -p bin
go build -o bin/layerstitch ./cmd/layerstitch
go build -o bin/layerstitch-fixture ./cmd/layerstitch-fixture
go test ./...
sh scripts/demo.sh demo-output
```

The demo starts a fixture Distribution server on loopback, pulls amd64, then imports an alternative encoding of the same layer. It verifies two cold snapshots, two warm reuses and the actual root bytes, link identities and mode. It moves the tag to arm64 while leasing the old root, runs a dry-run and two prune passes, then exports the new OCI closure and imports it into a different store. It migrates the flat object store to the sharded layout and confirms the exported bytes are unchanged. It also reopens the included v1 store snapshot and migrates that historical store. The demo directory retains receipts, physical roots and OCI layouts.

```sh
go test -race ./...
go vet ./...
go test ./internal/node -run '^$' -bench . -benchmem -benchtime=300ms -count=3
```

Benchmarks cover a 513-descriptor platform lookup, verified gzip expansion and tar replay, write amplification for shared-parent root branches, and a 64-tag shared closure in pruning. The bench harness checks the selected manifest, layer identity, copied bytes or reachability while measuring.

## Commands

Place `-store DIR` and `-config FILE` before a command. [example-config.json](example-config.json) defines the blob and expanded-layer byte limits. Paths inside the JSON configuration resolve relative to the file. Each operation prints a JSON receipt. Usage errors exit 2 and operational failures exit 1. Commands with partial progress include the completed steps in their receipts.

| Entry | Effect |
| --- | --- |
| `import -layout L -ref REF -tag T -platform linux/amd64` | Select a local OCI image. Omit `-ref` to start at the top index. |
| `pull -registry http://127.0.0.1:PORT -repository REPO -ref REF -tag T` | Resolve one tag or digest over the local Distribution read API. |
| `export -tags T,U -out NEW` | Publish a new complete OCI Layout for selected local tags. |
| `migrate -dry-run` and `migrate` | Move legacy flat `blobs/sha256` objects into the sharded `objects/v2` store. Resumable and idempotent; verified replicas only. |
| `verify-layout -layout L` | Verify all objects reachable from an OCI layout index. |
| `verify-image -tag T` | Verify stored manifest, config and layer descriptor bytes. |
| `unpack -tag T` | Verify compressed bytes and diffIDs, apply changesets, and report reused roots. |
| `chain -tag T -deep` | Inspect ordered descriptor/diffID/ChainID bindings and stored roots. |
| `inspect -tag T -deep` | Report a root inventory and check the physical tree. Use `-chain ID` for an explicit ancestor. |
| `diff -from-chain A -to-tag T` | Compare contents, link groups and metadata in two recorded inventories. |
| `view-open -tag T -ttl 30m` | Acquire a lease on a fixed root. The receipt includes the absolute directory path. |
| `view-get -token V` and `view-close -token V` | Inspect the leased root or release its hold. |
| `pin -name N -tag T` and `unpin -name N` | Keep or release an exact snapshot and its ancestors. |
| `untag -tag T` | Remove a local image binding. |
| `prune -dry-run` and `prune -grace 1h` | Preview or apply collection under a consistent catalog generation. |
| `recover -dry-run` and `recover` | Inspect interrupted unpack attempts and adopt fully verified published roots. |
| `status` and `audit -deep` | Show bindings, root and lease counts, and optionally verify stored bytes and physical roots. |

A `view-open` receipt gives a mount source directory. On a host with mount permission, the caller can use a read-only bind mount and must retain the view until consumers finish and unmount. The independent demo uses file reads, `stat`, link inspection and inventory verification on the directory itself. The store directory and its filesystem contents are trusted, and its root paths are owned by the local node. A single writer lock serializes long imports, unpack and collection. This guarantees straightforward publication and cleanup at the cost of concurrent writer throughput.

## Image scope and storage

Platform resolution follows index order and verifies the selected config. OCI schema 2 index/manifest and Linux image config are supported, with bounded nesting. Plain tar and gzip layers are materialized. Unknown index descriptors are skipped during image selection. Unknown layer encodings in a selected manifest can be stored and exported as opaque bytes, with an explicit unpack error. See [OCI rules](FORMAT.md) for limits, tar subset, object storage and recovery.

Object bytes live in a content-addressed store with two coexisting layouts. New imports publish sharded objects under `objects/v2/sha256/<2-hex>/<62-hex>`; historical stores keep their flat `blobs/sha256` objects and serve reads from either layout during the mixed period. `migrate` moves legacy objects into shards without changing any logical digest, resumes after interruption, and never replaces a readable original with an unverified replica. Reclamation accounts by logical digest, so a physical copy is deleted only when its object has lost its last reference. Exported OCI bytes and digests are identical before and after migration.

[The design-to-code map](FORMAT.md#ownership) identifies the seven product modules. [testdata/README.md](testdata/README.md) explains how the checked-in OCI and native persistent v1 samples were generated and how to reopen them.
