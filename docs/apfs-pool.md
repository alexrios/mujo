# APFS pool and deferred deletion

> **Historical snapshot (2026-12-16):** Recorded against `3b9394c` vs `2104e33`, before the Linux `kernel` overlay backend was added and before `BtrfsSubvol` helpers were removed. Measured numbers remain intact.

Measured 2026-12-16 on an Apple M4 running macOS 27.3 (APFS) and an x86-64 Linux host running kernel 7.0.0-30-generic (ext4, fuse-overlayfs). Go 1.27.5, CGO disabled. The baseline is `3b9394c`. The pool build is `2104e33`, before the separate permission-error retry for read-only directories. Compare versions within each host. [Individual CLI measurements](apfs-pool-samples.csv) include process startup.

## Source trees

These are subsets of real repositories, without generated filler or .git directories. Each host extracted identical archives. Build the input by sorting regular files by relative path, excluding symlinks and skipping paths that collide after NFD normalization and case folding, including collisions in ancestor names. Take the first N paths. Use mode 0755 for executables and 0644 otherwise.

| Source | Files | Bytes |
|---|---:|---:|
| [Hugo](https://github.com/gohugoio/hugo/tree/5a7f3927d4f7f2367042ceed82455ef8a2a85e9b), git archive | 2,000 | 21,054,139 |
| [Go 1.27.5](https://github.com/golang/go/tree/go1.27.5/src), installed darwin/arm64 toolchain src directory | 10,000 | 102,330,269 |
| [TypeScript](https://github.com/microsoft/TypeScript/tree/816b34561a402533c2fb3d386047be625d538b58), git archive | 50,000 | 178,625,081 |

## macOS

Median milliseconds from three warm cycles after one excluded setup cycle per build and size. The original ran first. Both builds shared the restored base cache. The candidate's setup cycle was a pool miss. Each measured candidate fork reported `pool_hit=true`. Each measured discard reported `cleanup_pending=true`. These are best-case steady-state availability measurements. They do not estimate sustained throughput or tail latency. The machine was also used for other development work.

| Files | Original fork | Pool hit | Original discard | Queued discard | Additional wait for next clone | Total time to deletion |
|---:|---:|---:|---:|---:|---:|---:|
| 2,000 | 719.25 | 39.42 | 3,588.33 | 52.08 | 303.89 | 942.69 |
| 10,000 | 1,282.07 | 40.99 | 4,148.83 | 41.12 | 1,351.66 | 4,456.76 |
| 50,000 | 3,620.76 | 43.96 | 29,983.33 | 645.50 | 2,901.54 | 27,520.41 |

The two rightmost columns measure background work. Refill wait starts after the CLI returns. Deletion time starts at discard invocation. Both include polling at 20 ms intervals. The foreground timings exclude these waits. Physical deletion still visits the whole tree. Keep writers stopped before discard and avoid copying the private `.apfs` directory to other hosts.

The three warm 50,000-file discard calls took 1,074.67, 645.50 and 36.14 ms. The benchmark does not isolate the cause of this variability. None of the six warm medians for the new CLI reached 20 ms.

### Without refill waits

Six consecutive Hugo forks started with one ready tree. Each iteration wrote a marker, discarded the workspace and checked that the original path disappeared. Subsequent forks checked that the marker was absent. The sequence took 2.21 s in the foreground and 4.23 s through final cleanup and refill. Two forks claimed a ready clone. The fifth discard hit the four-tree limit and ran synchronously.

| Iteration | Pool hit | Fork ms | Deferred | Discard ms |
|---:|---|---:|---|---:|
| 1 | yes | 53.92 | yes | 36.59 |
| 2 | no | 337.59 | yes | 49.44 |
| 3 | yes | 33.82 | yes | 33.53 |
| 4 | no | 268.45 | yes | 49.57 |
| 5 | no | 231.51 | no | 804.98 |
| 6 | no | 256.44 | yes | 50.48 |

## Linux

Twenty paired warm observations per size. The original and candidate used the same base cache, alternating order on each iteration. Values are milliseconds. The last column is a percentile bootstrap interval for the median of within-pair differences (10,000 resamples with replacement, seed 42). A positive difference means the candidate took longer.

| Files | Original fork + discard p50 | Candidate fork + discard p50 | Median paired change | Approximate 95% interval |
|---:|---:|---:|---:|---:|
| 2,000 | 18.81 | 19.05 | +0.06 | [-0.34, +0.54] |
| 10,000 | 19.10 | 18.66 | -0.72 | [-1.40, -0.004] |
| 50,000 | 18.89 | 18.18 | -0.87 | [-1.59, -0.55] |

No slowdown was detected in this FUSE workload. Small differences are sensitive to machine load. The comparison does not cover kernel OverlayFS or Btrfs.

## Reproduction

Build both versions with `CGO_ENABLED=0 go build -o "$binary" ./cmd/mujo`. Initialize each store once and use absolute paths. Run the following steps with a monotonic wall clock around fork and discard separately. Use unique branch names and reuse the same workspace path.

```sh
"$binary" init --store "$store" --src "$tree"
"$binary" fork --store "$store" --ws "$ws" --branch "$branch"
# For the APFS candidate, wait for .apfs/ready-<main commit> before discard.
# In the setup and last iterations, count files, write a four-byte file,
# and commit it. Exclude these checks from the timings.
"$binary" discard --ws "$ws"
# Check that the original path is gone. On APFS wait for trash-* to clear.
```

The macOS check also required exactly four exported bytes, then checked that subsequent clean clones did not contain the edit. The Linux run used one unreported warmup per build and tree, then 20 timed cycles per build. The sum of the two durations per observation is used for Linux medians.
