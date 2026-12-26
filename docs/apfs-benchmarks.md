# Native workspace measurements

> **Historical snapshot (2026-12-16):** Recorded against pre-refactor revisions (`541b46c` vs candidate). The reproduction command below mentions `--queued`, which was later removed (`QueuedExporter`); use `commit --ws "$ws" --deltas` on `HEAD`.

Measured on 2026-12-16 with Go 1.27.5 and CGO disabled. macOS 27.3 ran on Apple M4 with APFS. The Linux x86-64 host ran kernel 7.0.0-30-generic on ext4 with fuse-overlayfs. Compare Linux revisions on the same machine. The hosts have different hardware and background loads.

## End-to-end CLI latency

All values are milliseconds. Phase columns show independent medians. Each cycle sums the four wall-clock timings including process startup. Timings exclude init, restore and verification. Cold fork is a single observation with an empty base cache. The remaining columns use 30 warm cycles per row.

| Host / build | Tree | Cold fork | Fork | Exec | Commit | Discard | Cycle p50 | Cycle p95 |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| macOS APFS | Cobra | 102.42 | 28.40 | 57.37 | 44.95 | 47.90 | 184.55 | 270.64 |
| macOS APFS | go-git | 283.28 | 120.04 | 80.82 | 60.15 | 206.70 | 486.41 | 556.76 |
| Linux 541b46c | Cobra | 17.14 | 9.99 | 5.67 | 8.95 | 8.62 | 33.40 | 36.76 |
| Linux candidate | Cobra | 10.57 | 9.92 | 5.90 | 9.04 | 8.55 | 33.50 | 35.70 |
| Linux 541b46c | go-git | 47.67 | 10.60 | 6.05 | 12.93 | 8.72 | 38.18 | 40.74 |
| Linux candidate | go-git | 53.75 | 10.70 | 6.10 | 12.98 | 8.85 | 38.59 | 40.40 |

The Linux runs alternated execution order each cycle. Median paired cycle differences (candidate minus baseline) were -0.07 ms for Cobra and +0.32 ms for go-git. Approximate 95% bootstrap intervals were [-0.75, +0.71] and [-0.74, +1.01] ms respectively, using 10,000 resamples of the 30 pairs. Neither run distinguishes a small change from noise. This covers the FUSE CLI path only.

The table uses a macOS repeat without concurrent local builds. An earlier run overlapping other work had cycle p50/p95 of 237.35/277.52 ms for Cobra and 1141.60/3136.82 ms for go-git. The latter spent a median 772.87 ms in discard. Background load was uncontrolled. See the [individual warm observations](apfs-samples.csv).

In an eight-pair experiment, eight concurrent clone workers reduced go-git warm fork p50 from 179.64 to 119.79 ms. Cobra changed from 47.62 to 49.07 ms. The implementation limits parallelism to eight and handles hardlinks sequentially. Commit walks all paths and freezes only changed entries. FSEvents would require a durable event cursor and a fallback scan for missing events. It would not speed up fork or discard, so this version uses a metadata scan.

## Reproduction

Use the same two Git archives on both hosts, without .git or generated files.

- [Cobra](https://github.com/spf13/cobra/tree/27be41434d8149d6d08273b751ec070ad9bf6479), 68 tracked paths.
- [go-git](https://github.com/go-git/go-git/tree/0d10cb03029662c9a56fa0d83eb43bf1de9b74d5), 813 tracked paths.

Build each CLI with `CGO_ENABLED=0 go build -o "$binary" ./cmd/mujo`. Extract each `git archive` into a clean source directory. Use absolute paths on the same filesystem. Initialize a separate empty store for each binary and tree. Run the following loop with elapsed wall time measured around each command, interleaving versions by iteration on Linux. Exclude iteration zero from warm statistics. The p95 is the 29th sorted sample.

```sh
set -eu
"$binary" init --src "$src" --store "$store"
for i in $(seq 0 30); do
  "$binary" fork --store "$store" --ws "$ws" --branch "run$i"
  "$binary" exec --ws "$ws" -- sh -c 'echo edit >> README.md && echo added > added.txt'
  "$binary" commit --ws "$ws" --queued --deltas
  if [ "$i" = 0 ] || [ "$i" = 30 ]; then
    "$binary" restore --store "$store" --ref "run$i" --out "$out$i"
    "$binary" verify --a "$ws/merged" --b "$out$i"
  fi
  "$binary" discard --ws "$ws"
done
```

The benchmark also checked the two edited files against expected bytes at iterations 0 and 30. A separate Cobra transfer created a macOS checkpoint with a deletion and symlink, restored it on Linux, modified the link target there, then restored the new checkpoint on macOS. Both the deletion and the updated symlink target survived.
