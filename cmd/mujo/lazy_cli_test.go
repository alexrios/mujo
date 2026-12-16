package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCLIInitLazyLifecycle(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("fuse-overlayfs"); err != nil {
			t.Skip("fuse-overlayfs not available")
		}
	}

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
	ws1 := filepath.Join(td, "ws1")
	ws2 := filepath.Join(td, "ws2")
	restored := filepath.Join(td, "restored")

	_ = os.MkdirAll(src, 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "b.txt"), []byte("b1\n"), 0o644)

	initCmd := exec.Command(bin, "init", "--lazy", "--store", store, "--src", src, "--branch", "main")
	initOut, err := initCmd.CombinedOutput()
	if err != nil {
		if runtime.GOOS == "linux" && strings.Contains(string(initOut), "without --lazy") {
			t.Skipf("CoW not supported on test FS (expected clear error verified): %s", strings.TrimSpace(string(initOut)))
		}
		t.Fatalf("init --lazy failed: %v\n%s", err, initOut)
	}

	// Verify zero packs and zero manifests after init --lazy
	if packs, _ := os.ReadDir(filepath.Join(store, "packs")); len(packs) != 0 {
		t.Fatalf("expected 0 packs after init --lazy, got %d", len(packs))
	}

	// Fork two workspaces from lazy main without restore/bases cache
	run("fork", "--store", store, "--from", "main", "--branch", "f1", "--ws", ws1)
	run("fork", "--store", store, "--from", "main", "--branch", "f2", "--ws", ws2)
	if _, err := os.Lstat(filepath.Join(store, "bases")); !os.IsNotExist(err) {
		t.Fatalf("fork from lazy ref must not create bases/ restore cache")
	}

	time.Sleep(2 * time.Millisecond)
	run("exec", "--ws", ws1, "--", "sh", "-c", "printf 'v2\n' > a.txt")
	run("exec", "--ws", ws2, "--", "sh", "-c", "printf 'b2\n' > b.txt")

	// Commit f1 (promotes lazy main once) and f2 (reuses promoted parent)
	run("commit", "--ws", ws1)
	run("commit", "--ws", ws2)

	// Merge f2 into f1 and verify restored result
	run("merge", "--store", store, "--branch", "f1", "--from", "f2")
	run("restore", "--store", store, "--ref", "f1", "--out", restored)
	if b, _ := os.ReadFile(filepath.Join(restored, "a.txt")); string(b) != "v2\n" {
		t.Fatalf("restored a.txt mismatch: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(restored, "b.txt")); string(b) != "b2\n" {
		t.Fatalf("restored b.txt mismatch: %q", b)
	}

	// Compact while workspaces still active must NOT delete lazy dir
	c1Out := run("compact", "--store", store)
	var c1 map[string]any
	_ = json.Unmarshal([]byte(c1Out), &c1)
	if v, ok := c1["lazy_snapshots_deleted"]; ok && v.(float64) != 0 {
		t.Fatalf("expected 0 lazy snapshots deleted while workspaces active, got %v", c1Out)
	}

	// Discard both workspaces -> compact must clean up the promoted lazy snapshot!
	run("discard", "--ws", ws1)
	run("discard", "--ws", ws2)
	c2Out := run("compact", "--store", store)
	var c2 map[string]any
	_ = json.Unmarshal([]byte(c2Out), &c2)
	if v, ok := c2["lazy_snapshots_deleted"]; !ok || v.(float64) != 1 {
		t.Fatalf("expected 1 lazy snapshot deleted after discard, got %s", c2Out)
	}
}
