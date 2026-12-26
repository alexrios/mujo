# internal/cas

## Overview

`internal/cas` implements the local Content-Addressed Store (CAS) engine for `mujo`. It exports directory trees and frozen OverlayFS upper directories into deduplicated 4 MiB packfiles (`packs/*.pack`), stores compact Zstd-compressed binary manifests (`MJCM\x01` in `manifests/<commit>.json`) and chunk indexes (`MJCI\x01` in `index.json`), restores trees in parallel with directory-sharded workers, merges divergent branches via 3-way Lowest Common Ancestor (LCA) resolution, manages deferred copy-on-write (CoW) snapshots (`lazy:<id>`), maintains Time-to-Live (TTL) reader pins, and runs online mark-and-sweep pack compaction.

> **Naming note:** Despite the `.json` suffix, both `<store>/index.json` and `<store>/manifests/<commit>.json` store **binary Zstd-compressed** `MJCI\x01` / `MJCM\x01` payloads (not JSON).

## Interface

- **Store & Core Operations (`cas.go`)**:
  - `[cas.go:PackTargetBytes]` (`4 * 1024 * 1024` bytes), `[cas.go:MaxAllowedDeltaChain]` (`16`), `[cas.go:LocalCAS]`, `[cas.go:NewLocalCAS]`.
  - `[cas.go:LocalCAS.Export]` (`[cas.go:ExportOptions]`, `[cas.go:ExportReport]`): walks `Upper` (or `Base`), supports `ExcludePaths`, drops inherited descendants when an upper non-directory replaces a lower directory, processes regular files with concurrency bounded by `GOMAXPROCS` and `RLIMIT_NOFILE`, writes new chunks into 4 MiB packs, updates `index.json`, writes `manifests/<commit>.json`, and atomically updates `refs/<branch>`.
  - `[cas.go:LocalCAS.Restore]` and `[cas.go:LocalCAS.RestoreWithOptions]` (`[cas.go:RestoreOptions]`, `[cas.go:RestoreReport]`): validates entry/hardlink paths and rejects non-directory ancestors before touching disk, restores directories, symlinks, regular files (sharded by parent directory), sparse extents and all-hole files, `user.*` xattrs (applied before final read-only `Fchmod`), and hardlinks.
  - `[cas.go:LocalCAS.ResolveRef]`, `[cas.go:LocalCAS.Branches]`.
  - `[cas.go:ValidatePinID]`, `[cas.go:LocalCAS.Pin]`, `[cas.go:LocalCAS.PinWithTTL]`, `[cas.go:LocalCAS.RenewPin]`, `[cas.go:LocalCAS.Unpin]` (`[cas.go:PinRecord]`): TTL lease pins (default `10m`) protecting live packfiles during compaction.
  - `[cas.go:LocalCAS.Compact]` (`[cas.go:CompactReport]`): purges expired pins, repacks packfiles whose dead-byte ratio exceeds `deadThreshold` in bounded `PackTargetBytes` (`4 MiB`) flushes, updates `index.json`, deletes unpinned obsolete packs (never deleting newly written `writtenPIDs`), and cleans abandoned lazy snapshots (`LazySnapshotsDeleted`).
- **Deferred Initialization (`lazy.go`)**:
  - `[lazy.go:LazyRefPrefix]` (`"lazy:"`), `[lazy.go:LazyInitReport]`, `[lazy.go:IsLazyRef]`, `[lazy.go:ParseLazyID]`, `[lazy.go:ValidateBranch]`.
  - `[lazy.go:LocalCAS.InitLazy]`, `[lazy.go:LocalCAS.LazyDir]`, `[lazy.go:LocalCAS.ResolveForkBase]`, `[lazy.go:LocalCAS.PromoteLazy]`.
  - Promoted lazy IDs act as durable GC roots (`collectPromotedChunks`) so their original chunks remain reachable after branch advancement and snapshot cleanup.
- **Types (`cas.go`, `digest.go`)**:
  - `[digest.go:Digest]` (`[32]byte` BLAKE3 digest), `[digest.go:ZeroDigest]`, `[digest.go:Digest.IsZero]`, `[digest.go:Digest.Hex]`, `[digest.go:ParseDigest]`, JSON/text marshalers.
  - `[cas.go:ChunkLoc]`, `[cas.go:StoreIndex]`, `[cas.go:DataExtent]`, `[cas.go:ManifestEntry]`, `[cas.go:CommitManifest]`.
- **Chunking & Delta Encoding (`fastcdc.go`, `delta.go`)**:
  - `[fastcdc.go:FastCDCThreshold]` (`128 KiB`), `[fastcdc.go:FastCDCMinSize]` (`16 KiB`), `[fastcdc.go:FastCDCNormSize]` (`64 KiB`), `[fastcdc.go:FastCDCMaxSize]` (`256 KiB`), `[fastcdc.go:FastCDCCutPoint]`, `[fastcdc.go:StreamFastCDC]`.
  - `[delta.go:EncodeXORDelta]`, `[delta.go:ApplyXORDelta]`: `[uint32_le target_len][xor(target[:common], base[:common])][target[common:]]` (asserts `uint64(len(target)) <= math.MaxUint32`).
- **Binary Codecs (`manifest_bin.go`)**:
  - `[manifest_bin.go:EncodeManifestMJCM]`, `[manifest_bin.go:DecodeManifest]`: `MJCM\x01` + Zstd framing (overflow-checked, bounds-checked allocations, strict entry type validation).
  - `[manifest_bin.go:EncodeIndexMJCI]`, `[manifest_bin.go:DecodeIndex]`: `MJCI\x01` + Zstd framing (overflow-checked, bounds-checked allocations, strict compression tag validation).
- **3-Way Branch Merge (`merge.go`)**:
  - `[merge.go:MergeConflict]`, `[merge.go:MergeReport]`, `[merge.go:LocalCAS.FindLCA]` (filters to maximal common ancestors with deterministic tie-breaking), `[merge.go:LocalCAS.Merge]` (`policy`: `"fail"` default, `"ours"`, or `"theirs"`).
  - Auto-promotes lazy refs on both sides, detects POSIX `file/dir` ancestor collisions (preserving the winning side's `"D"` entry), normalizes `nil` vs empty slices/maps in `entriesEqual`, and re-anchors dangling or cross-side-rebound `HardlinkTo` entries.
- **Unix POSIX Extensions (`posix_unix.go`, `cache_*.go`, `names_*.go`)**:
  - `[posix_unix.go:RawExtent]`, `[posix_unix.go:DetectSparseExtents]` (`SEEK_DATA`/`SEEK_HOLE`), `[posix_unix.go:ReadUserXattrs]`, `[posix_unix.go:WriteUserXattrs]` (`user.*` xattrs, excluding `user.overlay.*` and `trusted.overlay.*`).
  - `cache_darwin.go` / `cache_linux.go` (file-cache cloning), `names_darwin.go` / `names_linux.go` (case-insensitive collision checks on macOS).

## Invariants

- **Store locking**: `Export`, `InitLazy`, `Compact`, `PinWithTTL`, `RenewPin`, `Unpin`, `PromoteLazy`, and `Merge` acquire an exclusive `unix.Flock` on `<store>/store.lock` before reading or mutating refs, pins, lazy state, or `index.json`.
- **Atomic metadata persistence**: `[cas.go:atomicWrite]` writes to a sibling temporary file, calls `f.Sync()`, closes it, and calls `os.Rename`.
- **Path & name validation**:
  - `ValidateBranch` rejects non-local, non-clean, `"."`, `"lazy:"` prefix, `".tmp."` basename prefix, and control chars (`< 0x20` or `0x7f`).
  - `ValidatePinID` rejects `""`, `"."`, `".."`, `/`, `\`, and control chars (`< 0x20` or `0x7f`).
  - `loadManifest` requires a valid non-zero `ParseDigest(commit)`. `ResolveRef` checks `refs/<ref>` only for local clean paths and `manifests/<ref>.json` only for non-zero digests.
  - `RestoreWithOptions` checks `overlay.NormalizeRelPath(k) == k` for every entry and `HardlinkTo` target, and rejects non-directory ancestors of descendants.
- **Chunk integrity & bounded delta chains**: every restored chunk is verified against its 32-byte BLAKE3 digest. Delta encoding is accepted only when `baseLoc.DeltaDepth < opts.MaxDeltaChain` (default `4`, hard cap `MaxAllowedDeltaChain = 16`) and the delta is strictly smaller than 85% of the standalone encoded chunk. Reconstruction aborts if a chain exceeds 16 hops.
- **Compaction safety**: collects all chunks reachable from every branch ref (including complete legacy `.tmp.` refs), every promoted lazy ID, and every unexpired pin (including transitive `DeltaBase` chains); skips pinned packs (`PacksPinnedSkipped`); flushes repacked packs in `PackTargetBytes` chunks; writes `index.json` before unlinking obsolete packs; never deletes any pack in `writtenPIDs`.
- **OverlayFS marker handling**: `walkTreeEntries` interprets `overlay.WhiteoutsFile`, `overlay.OpaqueDirsFile`, `.wh..wh..opq`, `.wh.<name>`, and `0/0` character devices as deletions/opaque clears against `parentEntries`, and strips `user.overlay.*` xattrs. Replacing a directory with a non-directory in `Upper` drops inherited descendants before `repairInheritedLinks`.
- **File cache safety**: `RestoreWithOptions` uses `FileCache` (`os.Link`/`unix.Linkat` when `ReadonlyBase` is true, verifying cached mode matches when `FileCacheKeepMode` is set; otherwise APFS `clonefile` or Linux `FICLONE` with byte-copy fallback) only for dense regular files with no sparse extents and (unless `NoXattrs` is set) no xattrs. Unlinks pre-existing target files before `O_CREAT|O_EXCL` so restored modes are never stale.

## Side Effects

- Creates and mutates `<store>/{packs,manifests,refs,pins,lazy}/`, `<store>/index.json`, and `<store>/store.lock` on local disk.
- On Linux, reads `/proc/self/status` once at package init via `[cas.go:readProcessUmask]` (falls back safely to explicit `Fchmod` when unavailable, such as on macOS).
- Uses `unix.Openat`, `unix.Ftruncate`, `unix.Pwrite`, `unix.Fchmod`, `unix.Linkat`, `unix.Unlinkat`, `unix.IoctlFileClone`, `unix.Seek`, and `unix.Llistxattr`/`Lgetxattr`/`Lsetxattr`.

## Verification

- Unit, property, and regression tests: `CGO_ENABLED=0 go test -v -count=1 ./internal/cas` (includes `invariants_prop_test.go` and `neon_review_test.go`).
- Microbenchmarks: `mise run bench` (`cas_bench_test.go`: synthetic 100-file ~4.8 KiB compressible `Export` and `Restore` baseline, below the 128 KiB FastCDC threshold).
- Race detector: `mise run test-race`.
