//go:build darwin

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDarwinAPFSFullLifecycle(t *testing.T) {
	td := t.TempDir()
	bin := filepath.Join(td, "mujo")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cli: %v\n%s", err, out)
	}

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("mujo %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}

	store := filepath.Join(td, "store")
	src := filepath.Join(td, "src")
	deps := filepath.Join(td, "deps")
	ws1 := filepath.Join(td, "ws1")
	ws2 := filepath.Join(td, "ws2")
	rest1 := filepath.Join(td, "rest1")
	restMerged := filepath.Join(td, "rest_merged")
	expected := filepath.Join(td, "expected")

	_ = os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "keep.txt"), []byte("keep\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "edit.txt"), []byte("v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "del.txt"), []byte("del\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "sub", "other.txt"), []byte("base\n"), 0o644)

	_ = os.MkdirAll(filepath.Join(deps, "vendor"), 0o755)
	_ = os.WriteFile(filepath.Join(deps, "vendor", "lib.txt"), []byte("dep\n"), 0o644)

	run("init", "--store", store, "--src", src, "--branch", "main")
	run("fork", "--store", store, "--branch", "b1", "--ws", ws1, "--from", "main", "--deps", deps)
	run("fork", "--store", store, "--branch", "b2", "--ws", ws2, "--from", "main")

	if b, err := os.ReadFile(filepath.Join(ws1, "merged", "vendor", "lib.txt")); err != nil || string(b) != "dep\n" {
		t.Fatalf("deps missing in ws1: %q %v", b, err)
	}

	time.Sleep(2 * time.Millisecond)
	run("exec", "--ws", ws1, "--", "sh", "-c", "printf 'v2\n' > edit.txt && rm del.txt && chmod 755 run.sh && ln -s keep.txt link.txt")
	run("exec", "--ws", ws2, "--", "sh", "-c", "printf 'from-b2\n' > sub/other.txt")

	run("commit", "--store", store, "--branch", "b1", "--ws", ws1)
	run("commit", "--store", store, "--branch", "b2", "--ws", ws2)

	// Restore b1 and verify exact tree parity (deps must NOT leak into b1 commit)
	run("restore", "--store", store, "--ref", "b1", "--out", rest1)
	if _, err := os.Lstat(filepath.Join(rest1, "vendor", "lib.txt")); !os.IsNotExist(err) {
		t.Fatalf("deps file leaked into CAS commit")
	}

	_ = os.MkdirAll(filepath.Join(expected, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(expected, "keep.txt"), []byte("keep\n"), 0o644)
	_ = os.WriteFile(filepath.Join(expected, "edit.txt"), []byte("v2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(expected, "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755)
	_ = os.Symlink("keep.txt", filepath.Join(expected, "link.txt"))
	_ = os.WriteFile(filepath.Join(expected, "sub", "other.txt"), []byte("base\n"), 0o644)
	run("verify", "--a", expected, "--b", rest1)

	// Disjoint 3-way merge b1 + b2
	run("merge", "--store", store, "--branch", "b1", "--from", "b2")
	run("restore", "--store", store, "--ref", "b1", "--out", restMerged)
	if b, _ := os.ReadFile(filepath.Join(restMerged, "edit.txt")); string(b) != "v2\n" {
		t.Fatalf("merged edit.txt mismatch: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(restMerged, "sub", "other.txt")); string(b) != "from-b2\n" {
		t.Fatalf("merged sub/other.txt mismatch: %q", b)
	}

	// Discard must handle 0555 directories cleanly
	roDir := filepath.Join(ws1, "merged", "rodir")
	_ = os.MkdirAll(roDir, 0o755)
	_ = os.WriteFile(filepath.Join(roDir, "f.txt"), []byte("x\n"), 0o644)
	_ = os.Chmod(roDir, 0o555)
	run("discard", "--ws", ws1)
	run("discard", "--ws", ws2)
	if _, err := os.Lstat(ws1); !os.IsNotExist(err) {
		t.Fatalf("ws1 not removed by discard")
	}

	// Verify fork accepts a pre-existing empty --ws directory (matching Linux fuse-overlayfs)
	preExistingWS := filepath.Join(td, "preexisting_ws")
	if err := os.MkdirAll(preExistingWS, 0o755); err != nil {
		t.Fatal(err)
	}
	run("fork", "--store", store, "--branch", "b3", "--ws", preExistingWS, "--from", "main")
	if b, err := os.ReadFile(filepath.Join(preExistingWS, "merged", "keep.txt")); err != nil || string(b) != "keep\n" {
		t.Fatalf("pre-existing empty ws fork failed: %q %v", b, err)
	}
	run("discard", "--ws", preExistingWS)

	// Verify hooks/session_start.sh hash_str uses shasum -a 256 fallback
	repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))
	hookText, err := os.ReadFile(filepath.Join(repoRoot, "hooks", "session_start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hookText), "shasum -a 256") {
		t.Fatalf("hooks/session_start.sh missing shasum -a 256 fallback")
	}
}
