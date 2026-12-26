# Deferred initialization

`mujo init --lazy --store ./store --src ./repo` creates a local copy-on-write snapshot and publishes a `lazy:<id>` branch head. The source and store must support cloning between them. Keep the store outside the source tree. Use ordinary `init` on ext4, tmpfs or other filesystems that reject cloning. No automatic full copy occurs on that error.

## Lifecycle and integrity

- CLI and stdio forks use the lazy directory directly. On APFS they bypass the pool of prebuilt packed bases. The recursive clone preserves hardlink groups by reconnecting names within the snapshot.
- Each fork exclusively registers its workspace under the store lock. It holds a file lock until publishing `ws.json`. A failed retry cannot replace another fork's registration. Compaction prunes abandoned registrations, including those left by a crashed process.
- Commit, merge, restore, and pin promote the snapshot on demand under the store lock. Promotion creates a packed base and updates referring branches. The local snapshot is an ordinary unencrypted directory.
- Compaction walks nested refs including dot-prefixed branches such as `.test`. New branch names reserve the `.tmp.` prefix in the last path component. Compaction retains complete legacy refs with this prefix, including any indistinguishable completed staging files. See [legacy ref recovery](integrity-apfs.md#legacy-refs). Compaction can reclaim unreferenced snapshots once the last workspace is gone.
- Promoted IDs are durable GC roots. Their original chunks and delta dependencies remain reachable after branch movement and snapshot cleanup. This can increase retained storage with repeated promotions. Packed forks publish their restored base by rename only after a successful restore.

## Measurements

> **Historical snapshot (2026-12-16):** Recorded against v0.2.2 (`d89c072`) vs `2793d5d`. Mentions of "queued commit" below refer to the removed `--queued` flag. For the canonical current contract, see [internal/cas/README.md](../internal/cas/README.md).

Go 1.27.5, CGO disabled, `go build -trimpath`. Both hosts used the same [Hugo, Go and TypeScript source subsets](apfs-pool.md#source-trees), with 2,000, 10,000 and 50,000 regular files. The transfer archive had SHA-256 `6a0df087257465cbd681955f88153cb9c81af4ccefc5f13912050e4dffb1039e`. Samples include process startup except for stdio. Order alternated within each pair, stores were fresh for each initialization and the OS page cache was left intact. These are small local comparisons. Host load and background APFS maintenance varied.

### Initialization in isolation

The [macOS samples](lazy-init-macos.csv) compare ordinary and lazy initialization on Apple M4, macOS 27.3, APFS. The [Linux samples](lazy-init-linux.csv) compare ordinary initialization on v0.2.2 (`d89c072`) and the candidate (`2793d5d`) on Ubuntu x86-64, kernel 7.0.0-30-generic, ext4. Medians in milliseconds across four pairs per tree. Each lazy run produced zero packs.

| Tree | Files | macOS normal (ms) | macOS lazy (ms) | Speedup | Linux previous / candidate (ms) |
|---|---:|---:|---:|---:|---:|
| Hugo | 2,000 | 859.4 | 158.6 | 5.4x | 143.7 / 144.4 |
| Go | 10,000 | 3,559.9 | 425.2 | 8.4x | 377.1 / 347.5 |
| TypeScript | 50,000 | 18,514.9 | 1,159.2 | 16.0x | 647.0 / 654.6 |

### Time to first workspace and first commit

The [APFS lifecycle run](lazy-macos.csv) used the implementation with hardlink repair, before the final changes to nested-store validation and stale marker cleanup. Each trial ran init, fork, a one-file addition, queued commit, restore and discard. We checked the restored marker and source isolation, and verified the complete Hugo tree for the first pair. We waited for queued maintenance between trials. Each cumulative time is the median of the per-trial sums. Times exclude the marker write, verification and waits. TypeScript has only one full pair, with two additional init-only pairs in the CSV.

| Tree | Pairs | Init + fork, normal / lazy (ms) | First commit, normal / lazy (ms) | Through first commit, normal / lazy (ms) |
|---|---:|---:|---:|---:|
| Hugo | 3 | 2,161 / 543 | 214 / 1,304 | 2,401 / 1,867 |
| Go | 3 | 9,710 / 1,799 | 600 / 6,090 | 10,349 / 7,778 |
| TypeScript | 1 | 61,503 / 6,949 | 2,678 / 33,986 | 64,182 / 40,934 |

A throwaway fork avoids packing entirely. The first retained commit pays for packing the original snapshot as well as the changes.

### Linux regression checks

The [cold lifecycle comparison](lazy-linux.csv) used standalone commands with fuse-overlayfs and compared the previous release with the candidate's ordinary path. All 30 restored trees matched their workspaces with `mujo verify`. The cycle is the sum of init, first fork, queued commit, restore and discard in each trial, excluding verification. The separate [warm stdio run](lazy-stdio-linux.csv) used both versions on the same prepared store, wrote a marker in each workspace and checked isolation and removal. Iteration zero was warmup. The p95 is the 95th sorted sum of fork and discard from 100 measured pairs per tree.

| Tree | Median cycle, previous / candidate (5 pairs, ms) | Warm fork + discard p95, previous / candidate (ms) |
|---|---:|---:|
| Hugo | 372.5 / 342.9 | 10.208 / 10.343 |
| Go | 1,071.2 / 903.0 | 10.385 / 10.192 |
| TypeScript | 3,641.4 / 3,454.8 | 10.107 / 10.101 |

The TypeScript restore median rose from 730.6 to 863.6 ms in the five cold trials. A [follow-up using one fixed store](lazy-restore-linux.csv) measured 638 ms and 633 ms across 20 alternating pairs, with each version faster ten times. Each restore produced 50,001 files including the marker. The first pair also passed full tree verification.

The Linux host had no reflink-capable mount. It exercised the explicit failure on ext4 and tmpfs. The Linux integrity test also seeds a local snapshot fixture to exercise the subsequent promotion, workspace and GC paths. Native lazy initialization on Btrfs or XFS still needs validation.
