# Workspace layers

The CLI accepts repeated `--overlay` arguments. The equivalent request for `mujo serve --stdio` is a single JSON line.

```json
{"op":"fork","store":"./store","branch":"experiment","ws":"./ws","overlays":["./team-context","./project-context"]}
```

The last layer takes precedence, followed by earlier layers, the base and optional dependencies. Keep the workspace outside the layers. Linux uses fuse-overlayfs lower directories, so changes to the external trees during a fork are unsafe. APFS projects layers after acquiring the workspace, keeping the shared pool clean. This also works with a lazy parent.

## What gets committed

| Operation | Effect after restoring the commit |
|---|---|
| Shadow a base file with a context file or directory | The original base file is restored, including its spelling on case-insensitive APFS. |
| Modify or delete a projected path | The projected change is ignored. A directory provided only by an overlay excludes its descendants. |
| Edit a sibling in a directory shared with the base | The edit is retained. |
| List a base file in `commit --exclude-file` | The file is omitted even when it was unchanged. Surviving hardlinks retain their data. |
| Remove the recorded `<ws>/.mujo-ignore` | Commit fails before freezing the workspace. |

The generated list uses one literal path per line. A failed fork cannot replace a pre-existing list. Keep workspace metadata and the list intact. Filtering applies to names, so copying overlay content to other names can include it in the commit. Use trusted layers only.

## Measurements

> **Historical snapshot (2026-12-16):** Recorded against v0.2.3 (`ba88967`) vs `9339144`. Mentions of "queued commit" below refer to the removed `--queued` flag. For the canonical current contract, see [internal/overlay/README.md](../internal/overlay/README.md).

Both hosts used the same [source subsets and selection rules](apfs-pool.md#source-trees) from Hugo, Go and TypeScript. The transferred archive had SHA-256 `57a90a1ed54d8d5b0e1b56ab4901223165477333305d1775e974d533f1ba176b`. The base commit IDs matched across hosts. Both versions used Go 1.27.5 with `CGO_ENABLED=0 go build -trimpath`.

Each size used a prepared store from v0.2.3 (`ba88967`). The three modes rotated order each round. `oldbin` is v0.2.3, `current` is the candidate without layers and `layers` uses the same candidate with two directories. The first layer contains 20 small documents and a root file, and the second replaces the root file. Each fork checked visibility and precedence, wrote a marker and checked that discard removed the workspace path.

The stdio measurements include request and response time. Round one also ran a separate CLI queued commit for each mode. Zero in the commit column means that phase was skipped. The layered commit explicitly excluded a scratch file. After restoring it, the harness checked the marker, removed it and ran `mujo verify` against the complete input. Commit and verification time are outside the fork and discard measurements.

### Linux

Ubuntu x86-64, kernel 7.0.0-30-generic, ext4, fuse-overlayfs 1.13-dev on blackbox. [Stdio samples](overlay-stdio-linux.csv) use the code in `9339144`. Each group includes one excluded warmup at iteration zero and 100 measured cycles. Each p95 is the 95th sorted per-cycle sum of fork and discard, in milliseconds.

| Tree | Files | v0.2.3 | Current | Two layers |
|---|---:|---:|---:|---:|
| Hugo | 2,000 | 10.494 | 10.480 | 10.790 |
| Go | 10,000 | 10.404 | 10.164 | 10.868 |
| TypeScript | 50,000 | 9.712 | 9.913 | 10.249 |

A [separate CLI comparison](overlay-cli-linux.csv) used a new branch each time and a warm base cache. Each cycle sums fork, queued commit, discard and restore, excluding edits and verification. The first six rounds showed higher cycle medians for Hugo and Go, so we extended each group to 24 rounds. All 216 restores passed full tree verification after checking and removing the marker. Every commit for a given tree had the same ID across modes.

| Tree | Median commit (ms), v0.2.3 / current / two layers | Median cycle (ms), same order |
|---|---:|---:|
| Hugo | 15.26 / 18.55 / 18.30 | 121.15 / 124.38 / 122.58 |
| Go | 43.57 / 42.47 / 46.38 | 235.53 / 239.30 / 252.47 |
| TypeScript | 156.38 / 160.26 / 162.85 | 806.32 / 797.43 / 808.61 |

Without layers, the median paired cycle differences (candidate minus v0.2.3) were −0.46, −0.97 and −6.15 ms respectively. The higher Hugo commit median prompted [100 additional alternating pairs](overlay-commit-linux.csv) with a fresh workspace and branch per commit, checking the digest without restoring. The difference did not repeat. Median commit time was 20.67 ms on v0.2.3 and 20.21 ms on the candidate, with p95 of 25.18 and 25.12 ms. These measurements show no consistent slowdown in the ordinary path.

The Linux suite passed all 34 tests that passed on v0.2.3 plus four new ones. Both builds skipped three tests requiring native reflinks. The ordinary Linux path and layer filtering ran on real FUSE mounts. The combined lazy and layer workflow ran on APFS. Both hosts passed vet and the race detector.

### macOS

Apple M4, macOS 27.3, case-insensitive APFS. [Stdio samples](overlay-stdio-macos.csv) used the candidate before the final workspace nesting check and Linux mount and freeze changes. Each measured fork required a pool hit. The harness waited for pool refill and queued deletion before the next cycle. These waits are excluded. The medians describe foreground latency with a prepared workspace. The three modes produced identical commit IDs per tree on each host. Three rounds under varying host load are insufficient to estimate tail latency or sustained throughput.

| Tree | Median fork (ms), v0.2.3 / current / two layers | Median discard (ms), same order |
|---|---:|---:|
| Hugo | 5.354 / 14.926 / 18.321 | 5.327 / 3.156 / 5.364 |
| Go | 2.637 / 1.726 / 17.498 | 4.052 / 5.966 / 4.324 |
| TypeScript | 1.614 / 2.033 / 8.528 | 2.431 / 2.453 / 2.958 |
