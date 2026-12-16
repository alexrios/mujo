# internal/cas

## Overview
`internal/cas` implements the local content-addressed storage engine for `mujo`. It exports directory trees and frozen OverlayFS upper directories into deduplicated 4 MiB packfiles (`packs/*.pack`), stores compact Zstd-compressed binary manifests (`MJCM\x01`) and chunk indexes (`MJCI\x01`), restores trees in parallel with directory-sharded workers, merges divergent branches via 3-way LCA resolution, manages TTL-based reader pins, and runs online mark-and-sweep pack compaction.

## Interface
- **Store & Core Operations (`cas.go`)**:
  - `[cas.go:PackTargetBytes]` (`4 * 1024 * 1024` bytes), `[cas.go:LocalCAS]`, `[cas.go:NewLocalCAS]`.
  - `[cas.go:LocalCAS.Export]` (`[cas.go:ExportOptions]`, `[cas.go:ExportReport]`): walks `--upper` (or `--base`), processes regular files with concurrency bounded by GOMAXPROCS and RLIMIT_NOFILE, writes new chunks into 4 MiB packs, updates `index.json`, writes `manifests/<commit>.json`, and atomically updates `refs/<branch>`.
  - `[cas.go:LocalCAS.Restore]` and `[cas.go:LocalCAS.RestoreWithOptions]` (`[cas.go:RestoreOptions]`, `[cas.go:RestoreReport]`): restores directories, symlinks, regular files (sharded by parent directory to avoid `ext4` `i_rwsem` contention), sparse extents, `user.*` xattrs, and hardlinks.
  - `[cas.go:LocalCAS.ResolveRef]`, `[cas.go:LocalCAS.Branches]`.
  - `[cas.go:LocalCAS.Pin]`, `[cas.go:LocalCAS.PinWithTTL]`, `[cas.go:LocalCAS.RenewPin]`, `[cas.go:LocalCAS.Unpin]` (`[cas.go:PinRecord]`): TTL lease pins (default `10m`) protecting live packfiles during compaction.
  - `[cas.go:LocalCAS.Compact]` and `[cas.go:LocalCAS.CompactWithOptions]` (`[cas.go:CompactReport]`): purges expired pins, repacks packfiles whose dead-byte ratio exceeds `deadThreshold`, updates `index.json`, and deletes unpinned obsolete packs.
  - `[cas.go:QueuedExporter]`, `[cas.go:NewQueuedExporter]`, `[cas.go:QueuedExporter.Enqueue]`, `[cas.go:QueuedExporter.Close]` (`[cas.go:QueuedResult]`): bounded background export queue (default `maxQueue = 4`).
- **Types (`cas.go`, `digest.go`)**:
  - `[digest.go:Digest]` (`[32]byte` BLAKE3 digest), `[digest.go:ZeroDigest]`, `[digest.go:Digest.IsZero]`, `[digest.go:Digest.Hex]`, `[digest.go:ParseDigest]`, JSON/text marshalers.
  - `[cas.go:ChunkLoc]`, `[cas.go:StoreIndex]`, `[cas.go:DataExtent]`, `[cas.go:ManifestEntry]`, `[cas.go:CommitManifest]`.
- **Chunking & Delta Encoding (`fastcdc.go`, `delta.go`)**:
  - `[fastcdc.go:FastCDCThreshold]` (`128 KiB`), `[fastcdc.go:FastCDCMinSize]` (`16 KiB`), `[fastcdc.go:FastCDCNormSize]` (`64 KiB`), `[fastcdc.go:FastCDCMaxSize]` (`256 KiB`), `[fastcdc.go:FastCDCCutPoint]`, `[fastcdc.go:StreamFastCDC]`.
  - `[delta.go:EncodeXORDelta]`, `[delta.go:ApplyXORDelta]`: `[uint32_le target_len][xor(target[:common], base[:common])][target[common:]]`.
- **Binary Codecs (`manifest_bin.go`)**:
  - `[manifest_bin.go:EncodeManifestMJCM]`, `[manifest_bin.go:DecodeManifest]`: `MJCM\x01` + Zstd framing with transparent fallback to legacy JSON manifests.
  - `[manifest_bin.go:EncodeIndexMJCI]`, `[manifest_bin.go:DecodeIndex]`: `MJCI\x01` + Zstd framing with transparent fallback to legacy JSON indexes.
- **Encryption (`crypto.go`)**:
  - `[crypto.go:ParseEncryptKeyHex]` (reads `keyHex` or `MUJO_ENCRYPT_KEY` env var, 64 hex chars / 32 bytes), `[crypto.go:IsEncryptedPack]`, `[crypto.go:EncryptPackInto]`, `[crypto.go:EncryptPack]`, `[crypto.go:DecryptPackInPlace]`, `[crypto.go:DecryptPack]`: `MJCE\x01` + 12-byte random GCM nonce + AES-256-GCM ciphertext and 16-byte tag.
- **3-Way Branch Merge (`merge.go`)**:
  - `[merge.go:MergeConflict]`, `[merge.go:MergeReport]`, `[merge.go:LocalCAS.FindLCA]`, `[merge.go:LocalCAS.Merge]` (`policy`: `"fail"` default, `"ours"`, or `"theirs"`).
- **Linux POSIX Extensions (`posix_linux.go`)**:
  - `[posix_linux.go:RawExtent]`, `[posix_linux.go:DetectSparseExtents]` (`SEEK_DATA`/`SEEK_HOLE`), `[posix_linux.go:ReadUserXattrs]`, `[posix_linux.go:WriteUserXattrs]` (`user.*` xattrs, excluding `user.overlay.*` and `trusted.overlay.*`).

## Invariants
- **Store locking**: `[cas.go:LocalCAS.Export]`, `[cas.go:LocalCAS.CompactWithOptions]`, `[cas.go:LocalCAS.PinWithTTL]`, `[cas.go:LocalCAS.RenewPin]`, `[cas.go:LocalCAS.Unpin]`, and `[merge.go:LocalCAS.Merge]` acquire an exclusive `unix.Flock` on `<store>/store.lock` before reading or mutating refs, pins, or `index.json`.
- **Atomic metadata persistence**: `[cas.go:atomicWrite]` writes to a sibling temporary file, calls `f.Sync()`, closes it, and calls `os.Rename`. Branch heads (`refs/<branch>`), `index.json`, `manifests/<commit>.json`, `packs/<id>.pack`, and `pins/<id>.json` are never overwritten in place.
- **Optimistic branch-head CAS**: if `ExportOptions.Parent` is non-empty and differs from the current head of `opts.Branch`, `[cas.go:LocalCAS.Export]` returns a conflict error without writing metadata.
- **Chunk integrity & bounded delta chains**: every restored chunk is verified against its 32-byte BLAKE3 digest in `[cas.go:LocalCAS.readChunkRawInto]`. Delta encoding is accepted only when `baseLoc.DeltaDepth < opts.MaxDeltaChain` (default `4`) and the encoded delta is strictly smaller than 85% of the standalone encoded chunk (`len(deltaSlice)*100 < len(chosenSlice)*85`). Reconstruction aborts if a chain exceeds 16 hops.
- **Compaction safety**: `[cas.go:LocalCAS.CompactWithOptions]` collects all chunks reachable from every branch ref and every unexpired pin (including transitive `DeltaBase` chains), skips any pack listed in an active pin (`PacksPinnedSkipped`), writes the repacked pack and updated `index.json` before unlinking obsolete packfiles, and purges pins where `!pin.ExpiresAt.IsZero() && !pin.ExpiresAt.After(now)`.
- **OverlayFS marker handling**: `[cas.go:walkTreeEntries]` interprets `overlay.WhiteoutsFile`, `overlay.OpaqueDirsFile`, `.wh..wh..opq`, `.wh.<name>`, and `0/0` character devices as deletions/opaque clears against `parentEntries`, and strips `user.overlay.*` xattrs.
- Export and restore limit open parent directories and pack readers using the process descriptor limit. Uncached paths are opened directly.
- **File cache safety**: `[cas.go:LocalCAS.RestoreWithOptions]` uses `FileCache` (`os.Link`/`unix.Linkat` when `ReadonlyBase` is true, otherwise APFS `clonefile` or Linux `FICLONE` with a byte-copy fallback) only for dense regular files with no sparse extents and (unless `NoXattrs` is set) no xattrs.

## Side Effects
- Creates and mutates `<store>/{packs,manifests,refs,pins}/`, `<store>/index.json`, and `<store>/store.lock` on local disk.
- Reads `MUJO_ENCRYPT_KEY` environment variable via `[crypto.go:ParseEncryptKeyHex]` and `/proc/self/status` once at package init via `[cas.go:readProcessUmask]`.
- Uses `unix.Openat`, `unix.Ftruncate`, `unix.Pwrite`, `unix.Fchmod`, `unix.Linkat`, `unix.IoctlFileClone`, `unix.Seek`, `unix.Llistxattr`/`Lgetxattr`/`Lsetxattr` on the target restore and file-cache directories.
- Updates lock-free global atomic counters in `internal/metrics` (`ExportsTotal`, `ExportBytesRead`, `ExportBytesWritten`, `ExportDurationNS`, `RestoresTotal`, `RestoreBytesTotal`, `RestoreDurationNS`, `CacheHitsTotal`, `CacheMissesTotal`, `CompactsTotal`, `ExpiredPinsPurged`, `CompactDurationNS`, `EncryptedPacks`).

## Verification
- Run: `CGO_ENABLED=0 go test -v -count=1 ./internal/cas`
- Benchmarks: `mise run bench` (`CGO_ENABLED=0 go test -run=^$ -bench=. -benchmem -count=3 ./internal/cas`)
- Race detector: `mise run test-race`
