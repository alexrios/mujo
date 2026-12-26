# mujo

*無常 (impermanence): ephemeral workspaces, immutable checkpoints.*

> Decouple fast local copy-on-write agent workspaces from immutable packed checkpoints — zero Content-Addressed Store (CAS) I/O on discarded runs, `4.1 MiB` pure-Go static binary.

## Overview

`mujo` is a pure-Go (`CGO_ENABLED=0`) CLI and library that decouples **ephemeral workspace execution** from **immutable local checkpoints**. It runs parallel coding agents natively on macOS (APFS) and Linux (OverlayFS — `fuse-overlayfs` by default, or unprivileged in-process kernel `overlayfs` inside `mujo serve --stdio --backend kernel`) and exports only retained generations into a content-addressed, packed, deduplicated CAS backed by local disk.

## Context

Parallel coding agents fork a prepared workspace, run compilers and test suites, discard ~90% of attempts, and retain ~10% as checkpoints.

Coupling a FUSE filesystem and database into the execution hot path taxes every `stat`, `open`, and build step, including the ~90% of runs that are immediately discarded. `mujo` separates the two concerns:

- **Execution**: mounts `fuse-overlayfs` or unprivileged kernel `overlayfs` (`userxattr,volatile`) on Linux, or clones files on APFS on macOS, optionally stacking read-only dependency (`--deps`) and context (`--overlay`) layers. Discarding a failed attempt removes the workspace with zero CAS I/O.
- **Persistence**: freezes the Linux `upperdir` or changed APFS paths into an immutable generation (using APFS `clonefile` on macOS or Linux `FICLONE` with a parallel copy fallback and `user.*` xattr preservation), chunks changes with Gear-hash FastCDC + BLAKE3, applies bounded XOR deltas (default depth 4, hard cap 16) + Zstd, and writes 4 MiB packfiles with atomic local branch-head updates.

![mujo Decoupled Architecture](docs/diagrams/mujo-architecture.png)

## Usage

### Install & Agent Skill Setup

The installer detects your OS and CPU and downloads the latest release to `~/.local/bin/mujo`. Both platforms ship prebuilt binaries for `arm64` and `amd64`.

| Platform | Release archives | Local workspace requirements |
|---|---|---|
| macOS (Apple silicon or Intel) | `darwin_arm64`, `darwin_amd64` | [Native APFS clones](#native-macos-workspaces). Keep the store and workspace on the same APFS volume. No FUSE, VM, or privileged mount is required. |
| Linux (ARM64 or x86-64) | `linux_arm64`, `linux_amd64` | Default CLI uses `fuse-overlayfs` and `fusermount3` (`/dev/fuse`). For persistent sessions without FUSE daemons, use `mujo serve --stdio --backend kernel` (requires unprivileged user namespaces; no `sudo` or `podman`). |

```bash
curl -fsSL https://raw.githubusercontent.com/alexrios/mujo/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
command -v mujo
```

To pin both the installer and binary to [v0.2.5](https://github.com/alexrios/mujo/releases/tag/v0.2.5):

```bash
curl -fsSL https://raw.githubusercontent.com/alexrios/mujo/v0.2.5/install.sh | sh -s -- --version=v0.2.5
```

Installer flags and overrides: `--with-skill` installs `~/.agents/skills/mujo/SKILL.md`; `--with-antigravity-plugin` installs the Antigravity plugin and lifecycle hooks; `--dir=<path>` (`MUJO_INSTALL_DIR`) overrides the binary directory. Env overrides: `MUJO_VERSION`, `MUJO_SKILL_DIR`, `MUJO_PLUGIN_DIR`, `GITHUB_TOKEN`. The macOS binaries are ad hoc signed and not notarized.

```bash
curl -fsSL https://raw.githubusercontent.com/alexrios/mujo/main/install.sh | sh -s -- --with-skill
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

Then ask your agent what you want (the skill runs the `mujo` commands behind the scenes):

> Test two or three competing ways to speed up our slowest endpoint in parallel and keep only the fastest one that passes all tests.

### Automatic Isolation Hooks

Use the bundled lifecycle hooks in [hooks/](hooks/README.md) when you want every session or subagent to get an isolated throwaway workspace automatically (zero tokens, zero prompt, guaranteed cleanup on exit):

- `SessionStart` / `SubagentStart` runs `hooks/session_start.sh` to fork a throwaway `mujo` workspace.
- `PreToolUse` runs `hooks/pre_tool_use_guard.sh` to guard against direct edits to the base repository while a workspace is active.
- `Stop` / `SubagentStop` runs `hooks/session_stop.sh` to discard it cleanly (or commit first when `MUJO_AUTO_COMMIT=1`).

### Local Workspace Lifecycle

```bash
# Import a base tree and fork an isolated workspace (optional shared deps layer)
mujo init --store ./store --src ./repo --branch main
mujo fork --store ./store --branch agent1 --ws ./ws1 --from main --deps ./shared-deps

# Execute commands inside the isolated workspace
mujo exec --ws ./ws1 -- sh -c "go test ./..."

# If the attempt passed: commit the frozen generation, merge, restore, and verify
mujo commit  --store ./store --branch agent1 --ws ./ws1 --deltas
mujo merge   --store ./store --branch main --from agent1 --policy fail
mujo restore --store ./store --ref main --out ./restored
mujo verify  --a ./ws1/merged --b ./restored

# Tear down the throwaway workspace (or discard directly without committing on failure)
mujo discard --ws ./ws1
```

For the full CLI flag reference and exit codes, see [cmd/mujo/README.md](cmd/mujo/README.md).

### External Context Layers

Add instructions or reference material to a workspace without committing those paths. The last `--overlay` wins and can temporarily shadow a tracked file; restoring the commit brings back the original file.

```bash
mujo fork --store ./store --branch experiment --ws ./ws2 \
  --overlay ./team-context --overlay ./project-context
mujo exec --ws ./ws2 -- cat AGENTS.md
printf '%s\n' scratch.tmp build/cache > ./exclude.txt
mujo commit --ws ./ws2 --exclude-file ./exclude.txt
mujo discard --ws ./ws2
```

Keep overlay directories stable while the workspace is active and keep `<ws>/.mujo-ignore` intact (if missing, `commit` fails). `--exclude-file` takes one literal, case-sensitive, relative POSIX path per line; absolute paths (leading `/`) are rejected/ignored by `NormalizeRelPath`. Filtering is path-based, not a sandbox. See [internal/overlay/README.md](internal/overlay/README.md) and historical [docs/overlay-layers.md](docs/overlay-layers.md).

### Deferred Initialization (`--lazy`)

For short-lived experiments on one APFS volume or a Linux filesystem with reflinks (Btrfs, XFS with `reflink=1`), use `mujo init --lazy --src ./repo --store ./store`. Keep the store outside the source and keep the source stable during initialization. It returns a `lazy:<id>` reference that CLI and stdio forks read directly; the first `commit`, `merge`, `restore`, or `pin` promotes it into packed `LocalCAS` storage (ordinary plaintext directories until promoted). Promoted IDs remain durable GC roots. See [internal/cas/README.md](internal/cas/README.md) and historical [docs/lazy-init.md](docs/lazy-init.md).

### Pin Leases & Compaction

```bash
# Lease-based Time-to-Live (TTL) reader pins (expired leases are auto-purged by compact)
mujo pin       --store ./store --ref main --id reader1 --ttl 10m
mujo renew-pin --store ./store --id reader1 --ttl 10m
mujo compact   --store ./store --dead-threshold 0.5
mujo unpin     --store ./store --id reader1
```

## Persistent Sessions (`serve --stdio`)

Start `mujo serve --stdio [--backend fuse|kernel|auto]` once from a trusted local client. Send one UTF-8 JSON object per line on stdin and read one JSON object per line on stdout.

```json
{"id":1,"op":"fork","store":"./store","branch":"agent1","ws":"./ws1","from":"main"}
{"id":2,"op":"exec","ws":"./ws1","cmd":["sh","-c","go test ./..."]}
{"id":3,"op":"discard","ws":"./ws1"}
```

- **`--backend fuse`** (default): mounts `fuse-overlayfs` so external host tools can browse `<ws>/merged`.
- **`--backend kernel`** (Linux): re-execs once into an unprivileged user+mount namespace (`CLONE_NEWUSER | CLONE_NEWNS`) and mounts kernel `overlayfs` directly via `mount(2)` with `userxattr,volatile` (zero `sudo`, zero `podman`, zero FUSE daemons, automatic kernel teardown on exit). Run commands via `"op": "exec"` — standalone `mujo exec` explicitly fails on `kernel` workspaces because `<ws>/merged` is only mounted inside the session namespace.
- **`--backend auto`**: probes userns kernel overlay via `_probe-userns` and falls back to `fuse` if unavailable.

See [cmd/mujo/README.md](cmd/mujo/README.md#stdio-protocol) for the full contract and [docs/stdio-performance.md](docs/stdio-performance.md) for historical measurements.

## Native macOS Workspaces

### Requirements & Diff Semantics

Keep the store and workspace on one APFS volume. External `--deps` and `--overlay` files may reside on another volume at the cost of copying their contents. No FUSE, VM, or privileged mount is required. The first fork clones each regular base file with `clonefile(2)`. Stop writers before committing; `commit` scans the tree against a local baseline (not an atomic volume snapshot) and records changed files and deletions. Only portable `user.*` extended attributes are checkpointed.

### Warm Pool

After a fork, a worker prepares one unused clone per store. A subsequent fork of the same parent into a new directory claims it by atomic rename (`pool_hit: true`) and schedules a replacement. Concurrent misses, existing destination directories, and forks with `--deps` use the ordinary clone path.

### Deferred Discard & Privacy

`discard` removes the workspace from its original path before returning. With `cleanup_pending: true`, physical deletion runs asynchronously (up to 4 queued trees per store before falling back to synchronous deletion). Queued trees still occupy disk and remain recoverable by the local account until deleted. Keep `<store>/.apfs/` local and exclude it from backups and transfers. Worker errors are written to `<store>/.apfs/last-error`.

## Dependencies

- **Runtime**: macOS with APFS, or Linux with `fuse-overlayfs` + `fusermount3` (default CLI) or unprivileged user namespaces for `mujo serve --stdio --backend kernel`.
- **Build & Development**: Go 1.27+ and `mise`. Both `mise run build` and `mise run test` are 100% pure Go (`CGO_ENABLED=0`, 5 direct dependencies, 0 indirect). Optional: `gcc` or `zig` is only needed for `mise run test-race`.

## Developers and Maintainers

### Package Layout

`cmd/mujo` dispatches CLI subcommands, `serve --stdio` sessions, and macOS `.apfs/` pool lifecycle across four private `internal/` packages without coupling workspace execution to `LocalCAS`:

![mujo package dependency and host substrate diagram showing skills, hooks, and plugins invoking cmd/mujo, which imports internal/overlay, internal/cas, and internal/manifest while delegating macOS APFS pool management, Linux overlay mounts, FICLONE reflinks, and atomic LocalCAS disk writes.](docs/diagrams/mujo-components.png)

*Package imports and host/store boundaries ([editable Excalidraw](docs/diagrams/mujo-components.excalidraw) · [SVG](docs/diagrams/mujo-components.svg)).*

```text
mujo/
├── cmd/mujo/            # CLI (16 subcommands), serve --stdio, .apfs/ pool & platform adapters
├── internal/
│   ├── cas/             # LocalCAS, FastCDC, MJCM/MJCI codecs, XOR deltas, 3-way merge, lazy, pins, GC
│   ├── overlay/         # FuseOverlay, KernelOverlay, Freeze, CloneTree, ignore/exclude rules
│   ├── reflink/         # Open-fd single-file CoW clone helper (Linux FICLONE; macOS ENOTSUP stub)
│   └── manifest/        # Deterministic SHA-256 tree manifest hashing & verification
├── hooks/               # SessionStart/Stop, SubagentStart/Stop & PreToolUse hooks
├── plugins/antigravity/ # Antigravity plugin manifest (plugin.json + hooks.json)
├── skills/mujo/         # Portable agent skill (SKILL.md)
├── install.sh           # Linux and macOS shell installer
└── mise.toml            # Task runner
```

### Tasks (`mise`)

```bash
mise trust
mise run build      # CGO_ENABLED=0 static binary -> bin/mujo
mise run vet        # go vet ./...
mise run test       # CGO_ENABLED=0 go test -v -count=1 ./...
mise run test-race  # go test -race -count=1 ./... (optional; requires gcc or zig cc)
mise run bench      # CGO_ENABLED=0 go test -run=^$ -bench=. -benchmem -count=3 ./internal/cas
mise run clean      # rm -rf bin/
```

### Core Invariants

1. **Pure Go static builds**: keep `CGO_ENABLED=0` for `mise run build` and `mise run test`.
2. **Strict POSIX fidelity**: preserve bytes, modes, symlinks, hardlink groups, whiteouts, opaque dirs, sparse files (including all-hole files), and `user.*` xattrs by default (`--no-xattrs` is opt-in).
3. **Binary framing compatibility**: preserve `MJCM\x01` (manifests) and `MJCI\x01` (indexes).
4. **Concurrency & crash safety**: keep `mise run test-race` at zero data races, all head/index writes atomic (`fsync` + `rename` under `flock`), and active TTL pins immune to compaction.

### Documentation Index

| Area | Document | Summary |
|---|---|---|
| CLI & Stdio Contract | [./cmd/mujo/README.md](./cmd/mujo/README.md) | 16 subcommands, flags, exit codes, and `serve --stdio` protocol |
| Core Packages | [./internal/README.md](./internal/README.md) | Package index for `cas`, `overlay`, `reflink`, `manifest` |
| Design Index | [./docs/designs/SITEMAP.md](./docs/designs/SITEMAP.md) | Registry of architecture and design documents |
| Architecture | [./docs/designs/mujo-architecture.md](./docs/designs/mujo-architecture.md) | System design, trust boundaries, diagrams, and alternatives |
| Agent Skill | [./skills/mujo/SKILL.md](./skills/mujo/SKILL.md) | Portable agent skill for parallel workspaces and merges |
| Lifecycle Hooks | [./hooks/README.md](./hooks/README.md) | Automatic throwaway workspace fork and cleanup hooks |
| Historical: APFS CLI | [./docs/apfs-benchmarks.md](./docs/apfs-benchmarks.md) | 2026-12-16 macOS APFS vs Linux FUSE CLI measurements |
| Historical: APFS Pool | [./docs/apfs-pool.md](./docs/apfs-pool.md) | 2026-12-16 warm clone pool & async retire measurements |
| Historical: Integrity | [./docs/integrity-apfs.md](./docs/integrity-apfs.md) | 2026-12-16 v0.2.4→v0.2.5 integrity & regression checks |
| Historical: Lazy Init | [./docs/lazy-init.md](./docs/lazy-init.md) | 2026-12-16 deferred CoW init measurements |
| Historical: Overlays | [./docs/overlay-layers.md](./docs/overlay-layers.md) | 2026-12-16 `--overlay` & `--exclude-file` measurements |
| Historical: Stdio | [./docs/stdio-performance.md](./docs/stdio-performance.md) | 2026-12-16 pre-`kernel` persistent stdio measurements |

## License

Copyright (c) 2026 Alex Rios.

`mujo` is licensed under the [PolyForm Noncommercial License 1.0.0](LICENSE). Noncommercial use is permitted under those terms. Commercial use, commercial redistribution, or commercial derivative works require prior written authorization and a separate commercial license from the author.
