# mujo

*無常 (impermanence): ephemeral workspaces, immutable checkpoints.*

> Turn multi-second workspace setup into 21 ms throwaway forks and 5× faster agent loops, without paying database overhead on failed runs.

### Overview

`mujo` is a pure-Go (`CGO_ENABLED=0`) CLI and library that decouples **ephemeral workspace execution** from **immutable portable checkpoints**. It runs parallel coding agents natively on macOS (APFS) and Linux (OverlayFS) and exports only retained generations into a content-addressed, packed, deduplicated, optionally encrypted CAS backed by local disk or S3 + PostgreSQL.

### Context

Parallel coding agents fork a prepared workspace, run compilers and test suites, discard ~90% of attempts, and publish ~10% as portable checkpoints for another worker or host.

Coupling a FUSE filesystem and database into the execution hot path taxes every `stat`, `open`, and build step, including the ~90% of runs that are immediately discarded. `mujo` separates the two concerns:

- **Execution**: the CLI mounts `fuse-overlayfs` on Linux or clones files on APFS, optionally adding a dependency tree (`--deps`). Discarding a failed attempt removes the workspace with zero CAS or database I/O.
- **Persistence**: freezes the Linux `upperdir` or changed APFS paths into an immutable generation (using APFS clones on macOS or `FICLONE` with a parallel copy fallback on Linux), chunks changes with Gear-hash FastCDC + BLAKE3, applies bounded XOR deltas (max depth 4) + Zstd + optional AES-256-GCM, and writes 4 MiB packfiles with atomic branch-head CAS updates.

![mujo Decoupled Architecture](docs/diagrams/mujo-architecture.png)

### Usage

#### Install & Agent Skill Setup

The installer detects your OS and CPU and downloads the latest release to `~/.local/bin/mujo`. Both platforms ship prebuilt binaries for `arm64` and `amd64`.

| Platform | Release archives | Local workspace requirements |
|---|---|---|
| macOS (Apple silicon or Intel) | `darwin_arm64`, `darwin_amd64` | [Native APFS clones](#native-macos-workspaces). Keep the store and workspace on the same APFS volume. No FUSE, VM or privileged mount is required. |
| Linux (ARM64 or x86-64) | `linux_arm64`, `linux_amd64` | The default CLI uses `fuse-overlayfs` and `fusermount3` with access to `/dev/fuse`. |

```bash
curl -fsSL https://raw.githubusercontent.com/alexrios/mujo/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
command -v mujo
```

To pin both the installer and the binary to [v0.2.5](https://github.com/alexrios/mujo/releases/tag/v0.2.5), use this command instead. The installer checks the archive against `checksums.txt` when `sha256sum` or `shasum` is available. The macOS binaries are ad hoc signed and have not been notarized.

```bash
curl -fsSL https://raw.githubusercontent.com/alexrios/mujo/v0.2.5/install.sh | sh -s -- --version=v0.2.5
```

To install the latest CLI with the portable agent skill for Codex, Claude Code, Antigravity and other `SKILL.md` harnesses, use `--with-skill`. The skill goes in `~/.agents/skills/mujo/SKILL.md`.

```bash
curl -fsSL https://raw.githubusercontent.com/alexrios/mujo/main/install.sh | sh -s -- --with-skill
```

For the full Antigravity plugin with the skill and automatic `SessionStart`, `PreToolUse` and `Stop` isolation hooks, use `--with-antigravity-plugin`.

```bash
curl -fsSL https://raw.githubusercontent.com/alexrios/mujo/main/install.sh | sh -s -- --with-antigravity-plugin
```

Or via Homebrew on Linux:

```bash
brew install --cask alexrios/tap/mujo
```

Or build from source:

```bash
mise run build
mkdir -p ~/.agents/skills
ln -s "$(pwd)/skills/mujo" ~/.agents/skills/mujo
```

Then just ask your agent what you want (the skill handles the `mujo` commands behind the scenes):

Local parallel experiments:

> Test two or three competing ways to speed up our slowest endpoint in parallel and keep only the fastest one that passes all tests.

Cross-machine execution (when `S3_URL` and `PG_DSN` are configured alongside a remote runner such as SSH, Tailscale, or cloud workers):

> Run the fast refactor on `local`, then dispatch the heavy benchmark and integration suite to our `build-server` (or parallel `remote-cloud` workers) and bring back only the verified result without making WIP commits to git.

#### Automatic Isolation Hooks

Use the bundled lifecycle hooks in [hooks/](hooks/README.md) when you want every session or subagent to get an isolated throwaway workspace automatically (zero tokens, zero prompt, guaranteed cleanup on exit):

- `SessionStart` / `SubagentStart` runs `hooks/session_start.sh` to fork a throwaway `mujo` workspace.
- `Stop` / `SubagentStop` runs `hooks/session_stop.sh` to discard it cleanly (or commit first when `MUJO_AUTO_COMMIT=1`).

Keep the skill enabled for deliberate branching, 3-way merges, and cross-host handoffs.

#### Local Workspace Lifecycle

```bash
# Import a base tree and fork an isolated workspace (optional shared deps layer)
mujo init --store ./store --src ./repo --branch main
mujo fork --store ./store --branch agent1 --ws ./ws1 --from main --deps ./shared-deps

# Execute commands inside the isolated workspace
mujo exec --ws ./ws1 -- sh -c "go test ./..."

# If the attempt passed: commit the frozen generation, merge, restore, and verify
mujo commit  --store ./store --branch agent1 --ws ./ws1 --queued --deltas
mujo merge   --store ./store --branch main --from agent1 --policy fail
mujo restore --store ./store --ref main --out ./restored
mujo verify  --a ./ws1/merged --b ./restored

# Tear down the throwaway workspace (or discard directly without committing on failure)
mujo discard --ws ./ws1
```

#### External context layers

Add instructions or reference material to a workspace without committing those paths. The last overlay wins. A layer can temporarily shadow a tracked file. Restoring the commit brings back the original file.

```bash
mujo fork --store ./store --branch experiment --ws ./ws2 \
  --overlay ./team-context --overlay ./project-context
mujo exec --ws ./ws2 -- cat AGENTS.md
printf '%s\n' scratch.tmp build/cache > ./exclude.txt
mujo commit --ws ./ws2 --exclude-file ./exclude.txt
mujo discard --ws ./ws2
```

Keep the layer directories stable while the workspace is active. Linux mounts them as lower directories. macOS clones regular files when possible and copies them when cloning is unavailable, including across volumes. Projected regular files have mode `0444`. Keep `<ws>/.mujo-ignore` intact. If this generated file is missing, commit fails. Shared directories allow changes to unrelated siblings.

Use `--exclude-file` on `commit` or `export` to omit paths even if they were in the parent. Supply one literal, case-sensitive, relative path per line. Directories include all descendants. Filtering is path-based. Copies made under other names can still be committed. See [examples, benchmarks and limits](docs/overlay-layers.md).

#### Deferred initialization

For short-lived experiments on one APFS volume or a Linux filesystem with reflinks, use `mujo init --lazy --src ./repo --store ./store`. Keep the store outside the source and keep the source stable during initialization. If the filesystem cannot clone the tree, run the same command without `--lazy`.

The command returns a `lazy:<id>` reference. CLI and stdio forks read the local snapshot directly. The first commit, merge, restore, pin or S3 push that needs the snapshot packs it into the CAS. The local snapshot contains ordinary files even if pack encryption is configured.

`compact` can remove the snapshot directory after promotion once all workspaces using it are gone. The raw ID still resolves to the original packed data. This retains those chunks even after branches advance. See [lifecycle, measurements and limitations](docs/lazy-init.md).

#### Shared Distributed Sync (S3 + PostgreSQL)

Use shared mode when agents run across ephemeral cloud workers or separate hosts:

- **Cross-host handoff**: publish a checkpoint, discard the original machine, and restore the exact tree on a fresh worker without creating WIP git commits.
- **Incremental pack sync**: upload only new 4 MiB packfiles instead of a monolithic database, using local `--pack-cache` and `--file-cache` on warm hosts to skip redundant downloads and disk writes.
- **Fleet safety**: coordinate concurrent publishers via PostgreSQL atomic branch-head CAS (`UpdateBranchHeadCAS`) and protect active remote readers from compaction with TTL `reader_pins`.

```bash
export PG_DSN="postgres://user:pass@127.0.0.1:5432/mujo"
export S3_URL="http://127.0.0.1:9000"

mujo s3-push --store ./store --branch main --endpoint "$S3_URL" \
  --bucket mujo-packs --pack-cache ./pcache --upload-workers 4 --pg-dsn "$PG_DSN"

mujo s3-pull --store ./store --branch main --endpoint "$S3_URL" \
  --bucket mujo-packs --pack-cache ./pcache --out ./restored \
  --file-cache ./fcache --readonly-base --pg-dsn "$PG_DSN"
```

#### Operations: Pin Leases, Compaction, Encryption & Telemetry

```bash
# Lease-based reader pins (expired leases are auto-purged by compact)
mujo pin       --store ./store --ref main --id reader1 --ttl 10m --pg-dsn "$PG_DSN"
mujo renew-pin --store ./store --id reader1 --ttl 10m --pg-dsn "$PG_DSN"
mujo compact   --store ./store --dead-threshold 0.5 --pg-dsn "$PG_DSN"
mujo unpin     --store ./store --id reader1 --pg-dsn "$PG_DSN"

# Optional AES-256-GCM pack encryption + OpenTelemetry OTLP/HTTP metrics (to otelcol)
export MUJO_ENCRYPT_KEY="<64-hex-chars>"
export OTEL_EXPORTER_OTLP_ENDPOINT="http://127.0.0.1:4318"
mujo export  --store ./store --branch main --base ./repo
mujo restore --store ./store --ref main --out ./restored
```

When `OTEL_EXPORTER_OTLP_ENDPOINT` is unset, `mujo` uses the OpenTelemetry no-op meter provider with zero runtime overhead.

### Persistent sessions

Start `mujo serve --stdio` once from a trusted local client. Send a JSON object per line and read one response per line. Reuse the process across workspace operations. Starting a new client or shell for each request adds process startup time. The standalone CLI and shell hooks still work independently.

```json
{"id":1,"op":"fork","store":"./store","branch":"agent1","ws":"./ws1","from":"main"}
{"id":2,"op":"discard","ws":"./ws1"}
```

After the fork response, use the returned `merged` path, finish writes and optionally commit with the regular CLI before sending discard. [Protocol and worker lifecycle](cmd/mujo/README.md#stdio-protocol) · [Benchmark results](docs/stdio-performance.md).

### Native macOS workspaces

Use the same CLI commands on macOS. Keep the store and workspace on one APFS volume. External `--deps` and `--overlay` files can reside on another volume at the cost of copying their contents. The dependency root may be a symlink. On case-insensitive volumes shared directories use the base spelling. No FUSE, VM or privileged mount is required. The first fork clones each regular base file using `clonefile(2)`. The base takes precedence over dependencies. Unchanged dependencies stay out of checkpoints. Changes to their private workspace files are included. Deleting a dependency does not remove it from the external dependency source.

See the [integrity checks and cross-platform measurements](docs/integrity-apfs.md).

Finish writes before committing. A commit scans the tree and compares inode, ctime, mtime, mode, size and link count with a local baseline. It clones changed files and records deletions for the existing CAS exporter. The scan is not an atomic volume snapshot. Transfer the store between hosts, keeping workspace metadata local. Only portable `user.*` extended attributes are checkpointed. Names reserved for overlay markers are unsupported. Use a case-sensitive volume for trees with case collisions.

After a fork, a worker prepares one unused clone per store. A subsequent fork of the same parent into a new directory claims it by atomic rename (`pool_hit: true`) and schedules a replacement. Concurrent misses, existing destination directories and forks with `--deps` use the ordinary clone path. This keeps external dependencies fresh. A used workspace never returns to the pool.

On macOS, `discard` removes the workspace from its original path before returning. With `cleanup_pending: true`, physical deletion runs asynchronously. Finish writers first. A store accepts up to four queued trees, then falls back to synchronous deletion. Queued trees still occupy disk and are recoverable by the local account until deleted. If a worker stops, the next fork or discard can resume cleanup. Worker errors are recorded in `<store>/.apfs/last-error`.

Keep `<store>/.apfs/` local and exclude it from backups and transfers. It contains disposable clones, metadata and possibly discarded workspace contents. Avoid placing active workspaces or source trees inside that private directory. The Linux CLI keeps its synchronous unmount and discard behavior.

See [pool and discard measurements](docs/apfs-pool.md) and the [original APFS measurements](docs/apfs-benchmarks.md).

### Dependencies

- **Runtime**:
  - macOS with APFS, or Linux with `fuse-overlayfs` + `fusermount3` (default CLI), unprivileged kernel `overlayfs` inside `mujo serve --stdio --backend kernel` (pure Go `CLONE_NEWUSER | CLONE_NEWNS`, no `podman` or `sudo`), or a Btrfs mount (`btrfs-progs`).
  - Optional (shared mode): PostgreSQL 16+ and any S3-compatible object store (AWS S3, R2, MinIO).
  - Optional (observability): an OpenTelemetry Collector (`otelcol`) reachable via `OTEL_EXPORTER_OTLP_ENDPOINT`.
- **Build & Development**:
  - Go 1.27+ and `mise`. Both `mise run build` and `mise run test` are 100% pure Go (`CGO_ENABLED=0`) and require no C compiler.
  - Optional: `sqlc` v1.31.1 (invoked automatically via `mise run sqlc` when editing SQL queries).
  - Optional: `gcc` or `zig` is only needed if running `mise run test-race` (`go test -race`), because Go's race detector requires CGO.

### Developers and Maintainers

#### Package Layout

![mujo Package and Component Architecture](docs/diagrams/mujo-components.png)

```text
mujo/
├── cmd/mujo/            # CLI entrypoint & end-to-end lifecycle tests
├── internal/
│   ├── cas/             # LocalCAS, FastCDC, MJCM/MJCI binary codecs, XOR deltas, AES-256-GCM, 3-way merge
│   ├── objectcas/       # S3 SigV4 client, NVMe pack cache, concurrent push, LocalHTTPServer
│   ├── pgstore/         # PostgreSQL pgx/v5 + sqlc schema, queries, generated code, PGMetaStore
│   ├── overlay/         # APFS clones, Freeze, FuseOverlay, KernelOverlay, BtrfsSubvol
│   ├── reflink/         # Cross-platform single-file CoW clone helpers (APFS / FICLONE)
│   ├── manifest/        # Deterministic SHA-256 tree manifest hashing & verification
│   └── metrics/         # OpenTelemetry SDK instruments (mujo.*) & OTLP/HTTP export to otelcol
├── hooks/               # SessionStart/Stop & SubagentStart/Stop auto-isolation hooks
├── plugins/antigravity/ # Antigravity plugin manifest (plugin.json + hooks.json)
├── skills/mujo/         # Portable agent skill (SKILL.md)
├── install.sh           # Linux and macOS shell installer
└── mise.toml            # Task runner
```

#### Tasks (`mise`)

```bash
mise trust
mise run build      # CGO_ENABLED=0 static binary -> bin/mujo
mise run vet        # go vet ./...
mise run test       # CGO_ENABLED=0 go test -v -count=1 ./...
mise run test-race  # go test -race -count=1 ./... (optional; requires gcc or zig cc)
mise run bench      # CGO_ENABLED=0 go test -run=^$ -bench=. -benchmem ./internal/cas
mise run sqlc       # regenerate internal/pgstore/{db,models,queries.sql}.go
mise run clean      # rm -rf bin/
```

#### Updating PostgreSQL Queries

Edit `internal/pgstore/schema.sql` or `internal/pgstore/queries.sql` and run `mise run sqlc`. Never hand-edit the generated `db.go`, `models.go`, or `queries.sql.go` files.

#### Core Invariants

1. **Pure Go static builds**: keep `CGO_ENABLED=0` for `mise run build` and `mise run test`.
2. **Strict POSIX fidelity**: preserve bytes, modes, symlinks, hardlink groups, whiteouts, opaque dirs, sparse files (`SEEK_DATA`/`SEEK_HOLE`), and `user.*` xattrs by default (`--no-xattrs` is opt-in).
3. **Binary framing compatibility**: preserve `MJCM\x01` (manifests), `MJCI\x01` (indexes), and `MJCE\x01` (AES-256-GCM packs), plus transparent fallback for legacy JSON manifests.
4. **Concurrency & crash safety**: keep `mise run test-race` at zero data races, all head/index writes atomic (`fsync` + `rename` under `flock` or PG CAS), and active TTL pins immune to compaction.

#### Documentation Index

| Area | Document | Summary |
|---|---|---|
| CLI Entrypoints | [./cmd/README.md](./cmd/README.md) | Executable entrypoints (`cmd/mujo`) |
| Core Packages | [./internal/README.md](./internal/README.md) | Package contracts for `cas`, `objectcas`, `pgstore`, `overlay`, `manifest`, `metrics` |
| Design Index | [./docs/designs/SITEMAP.md](./docs/designs/SITEMAP.md) | Registry of architecture and design documents |
| Architecture | [./docs/designs/mujo-architecture.md](./docs/designs/mujo-architecture.md) | System design, diagrams, alternatives considered, and invariants |
| Agent Skill | [./skills/mujo/SKILL.md](./skills/mujo/SKILL.md) | Portable agent skill for parallel workspaces, 3-way merge, and checkpoints |
| Lifecycle Hooks | [./hooks/README.md](./hooks/README.md) | Automatic throwaway workspace fork and cleanup hooks |

### License

Copyright (c) 2026 Alex Rios.

`mujo` is licensed under the [PolyForm Noncommercial License 1.0.0](LICENSE). Noncommercial use is permitted under those terms. Commercial use, commercial redistribution, or commercial derivative works require prior written authorization and a separate commercial license from the author.
