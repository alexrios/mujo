# Workspace integrity and regression checks

> **Historical snapshot (2026-12-16):** Recorded against v0.2.4 (`e3c313a`) vs `988457a`. Mentions of "object-store promotion" and "queued commit" refer to removed `internal/objectcas` and `--queued` features. Measured numbers remain intact.

Measured 2026-12-16 against v0.2.4 (`e3c313a`). Go 1.27.5, `CGO_ENABLED=0 go build -trimpath` for the CLI. Both hosts used the same [source subsets and selection procedure](apfs-pool.md#source-trees). The archive SHA-256 was `61d05c1c67766c656b344880df986cb4b5d7c6c31155a71d3bf0707670e7fa59`. Compare builds within each host. All timings are in milliseconds.

## Legacy refs

Earlier versions could publish a branch such as `.tmp.trial` and later reclaim its data during compaction. Upgrade before running compact. The new writer reserves the prefix in the final component. Compaction retains complete legacy refs, even if a completed staging file left by a crash consequently pins data. Partial temporary refs are ignored. To continue working from an existing readable ref, choose an unused branch and workspace.

```sh
mujo fork --store ./store --from .tmp.trial --branch recovered --ws ./recovery
mujo commit --ws ./recovery
mujo discard --ws ./recovery
```

On both platforms the candidate compacted a store created with v0.2.4 and recovered its original contents this way. Already reclaimed data requires a backup.

## Regression tests

| Commit | Test | Coverage |
|---|---|---|
| c490743 | TestCompactPreservesLegacyTemporaryBranch | Nested legacy ref, interrupted write, compaction, restore and new name validation |
| f387304 | TestFreezeAPFSCloneAndAttributes | CoW, hard links, modes, snapshot isolation and user attributes on files, directories and symlinks |
| 0830bd7 | TestDependencyRootAndCaseAliases | Direct and symlink dependency roots, nested aliases and base precedence |
| 3aaf358 | TestExternalLayersAcrossVolumes | External dependency and overlay contents, modes, attributes and strict base cloning |
| 988457a | TestRelativeWorkspaceFromAnotherDirectory | Relative fork paths followed by exec, commit, restore, verification and discard from another directory |

Each regression test failed before its fix and passed afterward. Set `MUJO_TEST_EXTERNAL_DIR` to a writable directory on a separate volume to exercise cross-volume copies. The run used HFS+ and a case-insensitive APFS workspace on macOS 27.3, Apple M4. All 54 top-level tests passed. A separate CLI freeze, export and restore preserved a file's contents and its `user.probe` attribute.

Linux x86-64 on blackbox ran kernel 7.0.0-30-generic, ext4 and fuse-overlayfs. All 38 previously passing tests and both new portable tests passed. The same three lazy snapshot tests skipped on both builds because FICLONE was unavailable. These covered the lazy CLI lifecycle, nested lazy refs and object-store promotion. Both platforms passed vet and the race detector.

## macOS standalone freeze

[Raw samples](integrity-freeze-macos.csv). Median wall time including process startup across three pairs with alternating order, fresh destinations and OS caches left intact. The candidate was `f387304`, before subsequent workspace changes. Other disk activity overlapped the run. These small samples describe standalone freeze, with no inference about tail latency or fork throughput.

| Source | Files | v0.2.4 | Candidate | Speedup |
|---|---:|---:|---:|---:|
| Hugo | 2,000 | 1,032.202 | 390.777 | 2.64x |
| Go | 10,000 | 5,012.728 | 1,533.712 | 3.27x |
| TypeScript | 50,000 | 51,206.386 | 4,448.008 | 11.51x |

The baseline reported byte copies for all regular files. The candidate reported clones for every file and zero bytes copied in all nine runs. Counters describe the file operations requested by mujo. The first pair for each tree was checked with `mujo verify` against the input.

## Linux fork and discard

[Raw stdio samples](integrity-stdio-linux.csv). One persistent `serve --stdio` process per build. Each source used the same prepared base for four modes in rotating order. In both Linux CSVs, `oldbin` and `current` identify v0.2.4 and `988457a`. The corresponding two-overlay modes are `old-layers` and `layers`. Exclude warmup iteration 0. Each cell is the 95th sorted sum of fork and discard request times from 100 cycles, 1,200 measured cycles in total.

| Source | v0.2.4 | Candidate | v0.2.4 with overlays | Candidate with overlays |
|---|---:|---:|---:|---:|
| Hugo | 10.208 | 10.500 | 10.786 | 10.610 |
| Go | 10.481 | 10.428 | 10.799 | 10.573 |
| TypeScript | 9.731 | 9.529 | 10.162 | 10.101 |

Each cycle checked visibility, overlay precedence where applicable, absence of a previous marker and removal of the workspace after writing a new marker. Iteration 1 also committed outside the measured sum. All four modes yielded the same commit per tree. Both layered restores passed verification after removing the expected marker.

## Linux CLI lifecycle

[Raw CLI samples](integrity-cli-linux.csv). Median sum of separate CLI calls for fork, queued commit, discard and restore over eight rotating rounds per cell, 96 cycles total. Marker writes, output cleanup and verification are outside the timing. Each run used a new branch. Layered cases excluded a scratch file. Every commit matched the others for its source. Each restore contained the expected marker and passed `mujo verify` after removing it.

| Source | v0.2.4 | Candidate | v0.2.4 with overlays | Candidate with overlays |
|---|---:|---:|---:|---:|
| Hugo | 119.373 | 125.366 | 124.947 | 127.805 |
| Go | 236.498 | 244.446 | 248.701 | 243.755 |
| TypeScript | 808.881 | 795.926 | 793.745 | 809.642 |

The largest increase was 5.0% for Hugo without overlays. Go with overlays decreased by 2.0%. The direction varies by tree and mode. Eight rounds per cell leave uncertainty about small performance changes.
