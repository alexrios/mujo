# internal/manifest

## Overview

`internal/manifest` computes deterministic SHA-256 tree digests and compares two directory trees to verify restore and merge parity.

## Interface

- `[manifest.go:HashTree]` (`HashTree(root string) (string, error)`): returns a hex-encoded SHA-256 digest of a directory tree.
- `[manifest.go:VerifyTrees]` (`VerifyTrees(a, b string) (bool, string, string, error)`): hashes both trees and returns whether their digests match alongside both hex digests.

## Invariants

- All relative paths are normalized with `filepath.ToSlash` and sorted lexicographically before hashing so traversal order is independent of filesystem directory order.
- Each entry is encoded by type: symlinks (`L\t<rel>\t<target>`), directories (`D\t<rel>\t<perm_octal>`), and regular files (`F\t<rel>\t<perm_octal>\t<size>\t<file_sha256>\t<hardlink_anchor>`).
- Hardlink groups are tracked deterministically by `(dev, ino)` in sorted path order; the first visited path is the anchor for subsequent links.

## Side Effects

- Read-only filesystem walk (`filepath.WalkDir`, `os.Lstat`, `os.Readlink`, `os.Open`). Performs no writes, network calls, or lock acquisitions.

## Verification

- Exercised end-to-end via `mujo verify` in `cmd/mujo`: `CGO_ENABLED=0 go test -v -count=1 ./cmd/mujo` (no standalone `internal/manifest/*_test.go` exists).
