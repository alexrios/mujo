# Persistent stdio performance

> **Historical snapshot (2026-12-16):** Recorded on `29ec98d` vs `1615050` before the Linux unprivileged `--backend kernel` backend was added and before `BtrfsSubvol` helpers were removed. Measured numbers remain intact.

The comparison uses Go 1.27.5, CGO disabled, the merged pre-service baseline `29ec98d` and the service implementation `1615050`. The original pool and current main were merged before the comparison to keep CAS behavior constant. The three trees are the [Hugo, Go and TypeScript subsets](apfs-pool.md#source-trees). The two machines extracted the same tar archives.

## Apple M4, macOS 27.3, APFS

One service process per size, with two persistent maintenance goroutines. Each row summarizes 100 consecutive measured cycles after one setup cycle. Times in ms include JSON encoding, pipe round trip and reply parsing. The p95 is observation 95 in sorted order. Each operation must be below 20 ms at p95. [All macOS samples](stdio-macos.csv) include setup as iteration zero.

| Files | Fork p50 | Fork p95 | Discard p50 | Discard p95 | Fork ≥20 ms | Discard ≥20 ms |
|---:|---:|---:|---:|---:|---:|---:|
| 2,000 | 1.356 | 6.732 | 2.497 | 5.135 | 0 | 0 |
| 10,000 | 1.426 | 6.220 | 2.803 | 5.426 | 1 | 0 |
| 50,000 | 1.679 | 7.172 | 2.940 | 6.704 | 1 | 1 |

### Work outside the response time

The session started with an empty pool. Every measured fork claimed an unused clone. Each iteration wrote a new marker and checked that the previous marker was absent. The client waited for a new ready directory before discard, and for physical deletion before proceeding. Each discard reported deferred cleanup and immediately released the original path. There was no lock held by the harness, no simulated deletion and no recycling of dirty trees.

The waits below include 10 ms polling. Cycle time includes both waits and any verification. These are warm, paced measurements. All six p95 values met the target. Of 600 requests, 597 completed in under 20 ms. The slowest fork took 111.17 ms (Go), and the slowest discard took 32.59 ms (TypeScript). Pool misses, a full retirement queue and many outstanding notifications can block foreground requests. The protocol does not guarantee 20 ms under saturation. Shell hooks and one-shot CLI startup are outside these measurements.

| Files | First fork | Refill wait p50 | Cleanup wait p50 | Cycle p50 | Cycle p95 |
|---:|---:|---:|---:|---:|---:|
| 2,000 | 1019.228 | 212.375 | 512.728 | 732.415 | 2,586.713 |
| 10,000 | 5184.855 | 1,212.374 | 2,993.748 | 4,248.368 | 17,351.220 |
| 50,000 | 20258.671 | 4,258.704 | 19,063.097 | 23,417.321 | 67,478.901 |

### Ten cycles without pacing

In a [separate burst of ten Hugo cycles](stdio-burst.csv), the client sent the next request immediately after each response and marker check. It started with a ready clone. Three forks found one available and seven cloned synchronously (232–414 ms). Three discards hit the four-tree limit and deleted inline (857–1,015 ms). The first fork included process startup (51.9 ms). The two subsequent hits took 0.86 and 1.50 ms. Closing stdin drained the queue. This burst is excluded from the warm percentiles above.

## Linux FUSE regression check

Ubuntu 26.04.1 LTS, Linux 7.0.0-30-generic x86-64, ext4 and fuse-overlayfs. Three modes rotated order each iteration, including reversals. Each mode used the same initialized store and base cache. Each cell is in ms, using 100 paired iterations after a warmup. The combined value sums fork and discard within each observation before taking the percentile. [All 900 Linux samples](stdio-linux.csv).

| Files | Mode | Fork p95 | Discard p95 | Combined p50 | Combined p95 |
|---:|---|---:|---:|---:|---:|
| 2,000 | before | 10.709 | 8.740 | 15.149 | 19.022 |
| 2,000 | after | 10.553 | 9.233 | 14.625 | 18.855 |
| 2,000 | serve | 6.036 | 4.157 | 7.593 | 10.144 |
| 10,000 | before | 11.019 | 9.040 | 18.614 | 19.852 |
| 10,000 | after | 11.229 | 9.028 | 18.322 | 19.844 |
| 10,000 | serve | 6.555 | 4.376 | 9.802 | 10.882 |
| 50,000 | before | 10.660 | 9.046 | 18.270 | 19.716 |
| 50,000 | after | 10.568 | 8.989 | 18.030 | 19.185 |
| 50,000 | serve | 5.826 | 4.328 | 9.234 | 10.035 |

The standalone combined p95 did not increase at any size. Individual phase p95 values moved in both directions. The largest observed increase was 0.493 ms on the 2,000-file standalone discard. This experiment covers the FUSE CLI and service, without kernel OverlayFS or Btrfs.

## Reproduction

1. Recreate the three input archives linked above. Build standalone binaries with `CGO_ENABLED=0 go build -o "$binary" ./cmd/mujo` in each checkout. On macOS the candidate used `-trimpath`. Use absolute paths and initialize a fresh store per size via `mujo init --src "$tree" --store "$store"`.
2. Open a [JSON Lines session](../cmd/mujo/README.md#stdio-protocol) and keep stdin/stdout open. Use a new branch per iteration, default parent main, the same workspace path, and no external dependencies. Use a monotonic clock around each request, starting before JSON serialization and stopping after decoding the reply. For CLI measurements, include process startup and exit.
3. On macOS check the baseline file, write a marker, wait for `<store>/.apfs/ready-<parent>`, request discard and wait until all `trash-*` entries disappear. On Linux write the marker and wait for synchronous discard. Require that the workspace vanishes in both cases. Exclude iteration zero from all warm percentiles.
4. On iterations zero and 100, count regular files and run a standalone commit before discard. Require that the count includes exactly one additional file and CAS bytes read equal the marker length. These checks are outside request timings. Close stdin after the final response and require a clean process exit.
