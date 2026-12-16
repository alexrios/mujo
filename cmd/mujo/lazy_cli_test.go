package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"mujo/internal/cas"
)

func TestCLIInitLazyLifecycle(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("fuse-overlayfs"); err != nil {
			t.Skip("fuse-overlayfs not available")
		}
	}

	td := t.TempDir()
	bin := buildCLI(t, td)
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

	// A stdio session may discard a throwaway fork without promotion.
	input, err := json.Marshal(request{Op: "fork", Store: store, WS: ws1, Branch: "temp"})
	if err != nil {
		t.Fatal(err)
	}
	discard, err := json.Marshal(request{Op: "discard", WS: ws1})
	if err != nil {
		t.Fatal(err)
	}
	var replies strings.Builder
	if err := serve(strings.NewReader(string(input)+"\n"+string(discard)+"\n"), &replies); err != nil || strings.Contains(replies.String(), `"error"`) {
		t.Fatalf("stdio fork/discard: %v %s", err, replies.String())
	}
	if entries, err := os.ReadDir(filepath.Join(store, "manifests")); err != nil || len(entries) != 0 {
		t.Fatalf("premature promotion: %v %v", entries, err)
	}

	// Fork two workspaces from lazy main without restore/bases cache
	run("fork", "--store", store, "--from", "main", "--branch", "f1", "--ws", ws1)
	run("fork", "--store", store, "--from", "main", "--branch", "f2", "--ws", ws2)
	if _, err := os.Lstat(filepath.Join(store, "bases")); !os.IsNotExist(err) {
		t.Fatalf("fork from lazy ref must not create bases/ restore cache")
	}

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

	// The final discard makes the snapshot eligible for collection.
	run("discard", "--ws", ws1)
	run("discard", "--ws", ws2)
	if runtime.GOOS == "darwin" {
		waitMaintenance(t, store)
	}
	c2Out := run("compact", "--store", store)
	var c2 map[string]any
	_ = json.Unmarshal([]byte(c2Out), &c2)
	if v, ok := c2["lazy_snapshots_deleted"]; !ok || v.(float64) != 1 {
		t.Fatalf("expected 1 lazy snapshot deleted after discard, got %s", c2Out)
	}
}

// Exercise GC on Linux even when the host cannot create reflinks. The fixture
// starts at the on-disk state immediately after a successful CloneTree.
func TestLazyIntegrity(t *testing.T) {
	root := t.TempDir()
	bin := buildCLI(t, root)
	store := filepath.Join(root, "store")
	src := filepath.Join(root, "src")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(src, 0755))
	must(os.WriteFile(filepath.Join(src, "a"), []byte("hello\n"), 0644))
	run := func(args ...string) string {
		t.Helper()
		b, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, b)
		}
		return string(b)
	}
	expect := func(path string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(path, "a"))
		if err != nil || string(b) != "hello\n" {
			t.Fatalf("lost data in %s: %q %v", path, b, err)
		}
	}
	init := func(branch string) string {
		t.Helper()
		b, err := exec.Command(bin, "init", "--lazy", "--store", store, "--src", src, "--branch", branch).CombinedOutput()
		if err != nil {
			if runtime.GOOS != "linux" || !strings.Contains(string(b), "without --lazy") {
				t.Fatalf("init: %v %s", err, b)
			}
			id := fmt.Sprintf("%032x", len(branch))
			must(os.CopyFS(filepath.Join(store, "lazy", id), os.DirFS(src)))
			ref := filepath.Join(store, "refs", branch)
			must(os.MkdirAll(filepath.Dir(ref), 0755))
			must(os.WriteFile(ref, []byte("lazy:"+id), 0644))
		}
		data, err := os.ReadFile(filepath.Join(store, "refs", branch))
		must(err)
		return string(data)
	}
	for _, branch := range []string{".test", "nested/.test", ".hidden/topic"} {
		init(branch)
		run("compact", "--store", store)
		out := filepath.Join(root, "restore", branch)
		run("restore", "--store", store, "--ref", branch, "--out", out)
		expect(out)
	}
	if _, err := exec.LookPath("fuse-overlayfs"); runtime.GOOS == "linux" && err != nil {
		t.Skip("requires fuse-overlayfs")
	}
	store = filepath.Join(root, "sibling-store")
	raw := init("main")
	w1, w2 := filepath.Join(root, "w1"), filepath.Join(root, "w2")
	fork := []string{"fork", "--store", store, "--branch", "feature", "--ws", w1}
	run(fork...)
	if err := exec.Command(bin, fork...).Run(); err == nil {
		t.Fatal("accepted retry")
	}
	run("fork", "--store", store, "--branch", "main", "--ws", w2)
	must(os.WriteFile(filepath.Join(w2, "merged", "a"), []byte("changed\n"), 0644))
	run("commit", "--ws", w2)
	run("discard", "--ws", w2)
	run("compact", "--store", store)
	expect(filepath.Join(store, "lazy", strings.TrimPrefix(raw, "lazy:")))
	run("commit", "--ws", w1)
	run("discard", "--ws", w1)
	run("restore", "--store", store, "--ref", "feature", "--out", filepath.Join(root, "feature"))
	expect(filepath.Join(root, "feature"))
	// No branch may retain the original bytes for the raw-ID regression.
	must(os.Remove(filepath.Join(store, "refs", "feature")))
	run("compact", "--store", store)
	if _, err := os.Stat(filepath.Join(store, "lazy", strings.TrimPrefix(raw, "lazy:"))); !os.IsNotExist(err) {
		t.Fatal("snapshot not collected")
	}
	out := filepath.Join(root, "raw")
	run("restore", "--store", store, "--ref", raw, "--out", out)
	expect(out)
	for range 2 {
		run("fork", "--store", store, "--from", raw, "--branch", "later", "--ws", w1)
		expect(filepath.Join(w1, "merged"))
		run("discard", "--ws", w1)
	}
	if runtime.GOOS == "darwin" {
		waitMaintenance(t, store)
	}
}

func TestFailedRestoreDoesNotPublishBase(t *testing.T) {
	root := t.TempDir()
	src, store := filepath.Join(root, "src"), filepath.Join(root, "store")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a"), []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	st := cas.NewLocalCAS(store)
	rep, err := st.Export(cas.ExportOptions{Base: src, Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(store, "packs"), filepath.Join(store, "offline")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := forkWorkspace(store, "test", filepath.Join(root, "ws"), "main", "", nil, nil); err == nil {
			t.Fatal("accepted incomplete base")
		}
		if _, err := os.Stat(filepath.Join(store, "bases", rep.Commit)); !os.IsNotExist(err) {
			t.Fatalf("published failed restore: %v", err)
		}
	}
}
