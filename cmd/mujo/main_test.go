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

func TestCLILifecycle(t *testing.T) {
	if _, err := exec.LookPath("fuse-overlayfs"); runtime.GOOS == "linux" && err != nil {
		t.Skip("fuse-overlayfs not available")
	}

	td := t.TempDir()
	bin := buildCLI(t, td)
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cli %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}

	store := filepath.Join(td, "store")
	src := filepath.Join(td, "src")
	ws := filepath.Join(td, "ws1")
	restored := filepath.Join(td, "restored")
	_ = os.MkdirAll(src, 0o755)
	_ = os.WriteFile(filepath.Join(src, "hello.txt"), []byte("v1\n"), 0o644)

	run("init", "--store", store, "--src", src, "--branch", "main")
	run("fork", "--store", store, "--branch", "agent1", "--ws", ws, "--from", "main")
	run("exec", "--ws", ws, "--", "sh", "-c", "echo v2 > hello.txt && echo added > new.txt")
	run("commit", "--store", store, "--branch", "agent1", "--ws", ws, "--queued")
	run("restore", "--store", store, "--ref", "agent1", "--out", restored)

	brOut := run("branches", "--store", store)
	var branches map[string]string
	if err := json.Unmarshal([]byte(brOut), &branches); err != nil {
		t.Fatalf("parse branches: %v", err)
	}
	if branches["main"] == "" || branches["agent1"] == "" {
		t.Fatalf("expected main and agent1 branches, got %+v", branches)
	}

	run("verify", "--a", filepath.Join(ws, "merged"), "--b", restored)
	run("discard", "--ws", ws)
	if runtime.GOOS == "darwin" {
		waitMaintenance(t, store)
	}
}

func buildCLI(t *testing.T, td string) string {
	t.Helper()
	bin := filepath.Join(td, "mujo")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cli: %v\n%s", err, out)
	}

	return bin
}

// Wait for both logical discard and physical cleanup before removing the store.
func waitMaintenance(t *testing.T, store string) {
	t.Helper()
	root := filepath.Join(store, ".apfs")
	deadline := time.Now().Add(20 * time.Second)
	for {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		busy := false
		for _, entry := range entries {
			name := entry.Name()
			if name == "last-error" {
				msg, _ := os.ReadFile(filepath.Join(root, name))
				t.Fatalf("maintenance: %s", msg)
			}
			if name != "lock" && !strings.HasPrefix(name, "ready-") {
				busy = true
			}
		}
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("maintenance still active: %v", entries)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
