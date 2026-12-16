package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPoolClaimAndDeferredDiscard(t *testing.T) {
	dir := t.TempDir()
	bin := buildCLI(t, dir)
	store := filepath.Join(dir, "store")
	root := filepath.Join(store, ".apfs")
	src := filepath.Join(dir, "src")
	ws := filepath.Join(dir, "ws")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cli := func(args ...string) map[string]any {
		t.Helper()
		b, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s (%v)", args, b, err)
		}
		var result map[string]any
		must(json.Unmarshal(b, &result))
		return result
	}
	must(os.Mkdir(src, 0755))
	must(os.WriteFile(filepath.Join(src, "file"), []byte("base"), 0600))
	cli("init", "--store", store, "--src", src)
	fork := func(path string) map[string]any {
		return cli("fork", "--store", store, "--ws", path, "--branch", "child")
	}
	first := fork(ws)
	if first["pool_hit"] != false {
		t.Fatal("unexpected hit")
	}
	ready := filepath.Join(root, "ready-"+first["parent"].(string))
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no ready clone")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Hold maintenance to force overlap between a retired workspace and the next claim.
	lock, err := os.OpenFile(filepath.Join(root, "lock"), os.O_RDWR, 0600)
	must(err)
	defer lock.Close()
	must(unix.Flock(int(lock.Fd()), unix.LOCK_EX))
	file := filepath.Join(ws, "merged", "file")
	must(os.WriteFile(file, []byte("dirty"), 0600))
	if cli("discard", "--ws", ws)["cleanup_pending"] != true {
		t.Fatal("expected deferred cleanup")
	}
	if _, err = os.Stat(ws); !os.IsNotExist(err) {
		t.Fatalf("workspace still visible: %v", err)
	}
	if _, err = os.Stat(filepath.Join(root, "trash-0", "merged", "file")); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other")
	type response struct {
		out []byte
		err error
	}
	ch := make(chan response, 2)
	for _, path := range []string{ws, other} {
		go func() {
			out, err := exec.Command(bin, "fork", "--store", store, "--ws", path, "--branch", "new").CombinedOutput()
			ch <- response{out, err}
		}()
	}
	hits := 0
	for range 2 {
		r := <-ch
		if r.err != nil {
			t.Fatalf("fork: %v %s", r.err, r.out)
		}
		var v struct {
			Hit bool `json:"pool_hit"`
		}
		must(json.Unmarshal(r.out, &v))
		if v.Hit {
			hits++
		}
	}
	if hits != 1 {
		t.Fatalf("got %d hits for one ready clone", hits)
	}
	for _, path := range []string{ws, other} {
		data, err := os.ReadFile(filepath.Join(path, "merged", "file"))
		must(err)
		if string(data) != "base" {
			t.Fatal("reused a dirty clone")
		}
		must(os.WriteFile(filepath.Join(path, "merged", "file"), []byte("changed"), 0600))
	}
	cli("commit", "--ws", ws)
	out := filepath.Join(dir, "out")
	cli("restore", "--store", store, "--ref", "new", "--out", out)
	data, err := os.ReadFile(filepath.Join(out, "file"))
	must(err)
	if string(data) != "changed" {
		t.Fatal("change not exported")
	}
	cli("discard", "--ws", ws)
	cli("discard", "--ws", other)
	// A fourth queued tree fills the bounded queue. The next discard runs inline.
	fork(ws)
	cli("discard", "--ws", ws)
	fork(ws)
	if cli("discard", "--ws", ws)["cleanup_pending"] != false {
		t.Fatal("unbounded queue")
	}
	must(unix.Flock(int(lock.Fd()), unix.LOCK_UN))
	// Simulate restart after a worker was interrupted.
	must(maintain(store))
	waitMaintenance(t, store)
	if _, err = os.Stat(ready); err != nil {
		t.Fatal(err)
	}
}

func TestDiscardRejectsUnmanagedDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := discardWorkspace(dir, map[string]any{}, nil); err == nil {
		t.Fatal("accepted directory without metadata")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceRotatesParentAndRecoversInterruptedWork(t *testing.T) {
	store := t.TempDir()
	root, err := runtimeDir(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"building", "trash-0"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, parent := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
		base := filepath.Join(store, "bases", parent)
		if err := os.MkdirAll(base, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "source"), []byte(parent), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "want-"+parent), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := maintain(store); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 2 {
			t.Fatalf("wanted one ready tree and lock, got %v", entries)
		}
		got, err := os.ReadFile(filepath.Join(root, "ready-"+parent, "merged", "source"))
		if err != nil || string(got) != parent {
			t.Fatalf("wrong pool parent: %s (%v)", got, err)
		}
	}
}

func TestReapReadOnlySubtree(t *testing.T) {
	store := t.TempDir()
	root, err := runtimeDir(store)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "trash-0", "merged", "readonly")
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	if err = os.WriteFile(filepath.Join(dir, "file"), []byte("content"), 0400); err != nil {
		t.Fatal(err)
	}
	external := t.TempDir()
	if err = os.Symlink(external, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	if err = maintain(store); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(root, "trash-0")); !os.IsNotExist(err) {
		t.Fatalf("queue slot not reclaimed: %v", err)
	}
	if _, err = os.Stat(external); err != nil {
		t.Fatal(err)
	}
}

func TestDelayedMaintenanceDoesNotRecreateQueue(t *testing.T) {
	store := t.TempDir()
	if err := maintain(store); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(store, ".apfs")); !os.IsNotExist(err) {
		t.Fatalf("unexpected runtime directory: %v", err)
	}
}
