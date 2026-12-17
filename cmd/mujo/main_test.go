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
	"time"
)

func TestCLIHelpAndUsage(t *testing.T) {
	bin := buildCLI(t, t.TempDir())
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"help", []string{"--help"}, 0},
		{"short help", []string{"-h"}, 0},
		{"no arguments", nil, 2},
		{"unknown command", []string{"unknown"}, 2},
		{"missing workspace", []string{"commit"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bin, tc.args...)
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); cmd.ProcessState == nil {
				t.Fatal(err)
			}
			if got := cmd.ProcessState.ExitCode(); got != tc.code {
				t.Fatalf("exit code = %d, want %d", got, tc.code)
			}
			output := stderr.String()
			if tc.code == 0 {
				output = stdout.String()
				if stderr.Len() != 0 {
					t.Errorf("unexpected stderr: %s", stderr.String())
				}
			}
			if !strings.Contains(output, "Core CAS subcommands:") {
				t.Errorf("missing usage text in %q", output)
			}
		})
	}
}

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

func TestCLIProtectsUnmanagedWorkspace(t *testing.T) {
	root := t.TempDir()
	bin := buildCLI(t, root)
	src, store, ws := filepath.Join(root, "src"), filepath.Join(root, "store"), filepath.Join(root, "ws")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(src, 0755))
	must(os.WriteFile(filepath.Join(src, "file"), []byte("base"), 0644))
	if out, err := exec.Command(bin, "init", "--store", store, "--src", src).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	must(os.MkdirAll(filepath.Join(ws, "frozen"), 0755))
	original := filepath.Join(ws, "frozen", "original")
	must(os.WriteFile(original, []byte("keep"), 0644))
	reject := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(bin, args...).CombinedOutput(); err == nil {
			t.Fatalf("accepted %v: %s", args, out)
		}
		data, err := os.ReadFile(original)
		if err != nil || string(data) != "keep" {
			t.Fatalf("%v changed original: %q %v", args, data, err)
		}
	}
	reject("fork", "--store", store, "--branch", "agent", "--ws", ws)
	reject("discard", "--ws", ws)
	must(os.WriteFile(filepath.Join(ws, "ws.json"), []byte("{}"), 0644))
	reject("commit", "--ws", ws)
	reject("discard", "--ws", ws)
	empty, link := filepath.Join(root, "empty"), filepath.Join(root, "link")
	must(os.Mkdir(empty, 0755))
	must(checkForkPath(empty))
	must(os.Symlink(empty, link))
	reject("fork", "--store", store, "--branch", "agent", "--ws", link+"/")
}

func TestRestoreModesUnderRestrictiveUmask(t *testing.T) {
	root := t.TempDir()
	bin := buildCLI(t, root)
	src, store := filepath.Join(root, "src"), filepath.Join(root, "store")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(src, 0755))
	modes := map[string]os.FileMode{"file": 0644, "tool": 0755, "private": 0600, "shared": 0664}
	for name, mode := range modes {
		path := filepath.Join(src, name)
		must(os.WriteFile(path, []byte(name), 0600))
		must(os.Chmod(path, mode))
	}
	if out, err := exec.Command(bin, "init", "--src", src, "--store", store).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	for _, pass := range []string{"cold", "warm"} {
		dst := filepath.Join(root, pass)
		cmd := exec.Command("sh", "-c", `umask 077 && exec "$@"`, "sh", bin, "restore", "--store", store, "--ref", "main", "--out", dst, "--file-cache", filepath.Join(root, "cache"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s restore: %v %s", pass, err, out)
		}
		var report struct {
			Hits int `json:"file_cache_hits"`
		}
		must(json.Unmarshal(out, &report))
		if pass == "warm" && report.Hits != len(modes) {
			t.Fatalf("expected %d cache hits, got %d", len(modes), report.Hits)
		}
		for name, mode := range modes {
			info, err := os.Stat(filepath.Join(dst, name))
			must(err)
			if got := info.Mode().Perm(); got != mode {
				t.Errorf("%s %s: got %04o, want %04o", pass, name, got, mode)
			}
		}
	}
}

func TestLowDescriptorLimit(t *testing.T) {
	root := t.TempDir()
	bin := buildCLI(t, root)
	src, store := filepath.Join(root, "src"), filepath.Join(root, "store")
	for i := range 150 {
		dir := filepath.Join(src, fmt.Sprint(i))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte(fmt.Sprint(i)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) {
		t.Helper()
		// Lower both limits in the child so Go cannot raise the soft limit.
		cmd := exec.Command("sh", append([]string{"-c", `ulimit -n 96 && exec "$@"`, "sh", bin}, args...)...)
		cmd.Env = append(os.Environ(), "GOMAXPROCS=32")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", args[0], err, out)
		}
	}
	run("init", "--src", src, "--store", store)
	for _, pass := range []string{"cold", "warm"} {
		dst := filepath.Join(root, pass)
		run("restore", "--store", store, "--ref", "main", "--out", dst, "--file-cache", filepath.Join(root, "cache"))
		for i := range 150 {
			data, err := os.ReadFile(filepath.Join(dst, fmt.Sprint(i), "file"))
			if err != nil || string(data) != fmt.Sprint(i) {
				t.Fatalf("%s file %d: %q %v", pass, i, data, err)
			}
		}
	}
}

func TestRelativeWorkspaceFromAnotherDirectory(t *testing.T) {
	if _, err := exec.LookPath("fuse-overlayfs"); runtime.GOOS == "linux" && err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	bin := buildCLI(t, root)
	for _, name := range []string{"src", "other", "deps", "layer"} {
		if err := os.Mkdir(filepath.Join(root, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"src/file", "layer/context", "deps/library"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(file), 0644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = filepath.Join(root, dir)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, b)
		}
		return string(b)
	}
	run(".", "init", "--src", "src", "--store", "store")
	run(".", "fork", "--ws", "ws", "--branch", "experiment", "--store", "store", "--deps", "deps", "--overlay", "layer")
	defer func() {
		if _, err := os.Stat(filepath.Join(root, "ws")); err == nil {
			run(".", "discard", "--ws", "ws")
		}
		if runtime.GOOS == "darwin" {
			waitMaintenance(t, filepath.Join(root, "store"))
		}
	}()
	if got := run("other", "exec", "--ws", "../ws", "--", "cat", "file", "library", "context"); got != "src/filedeps/librarylayer/context" {
		t.Fatalf("unexpected workspace contents %q", got)
	}
	meta, err := readWorkspace(filepath.Join(root, "ws"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range append(meta.LowerDirs, meta.Store, meta.IgnoreFile, meta.MergedDir, meta.UpperDir, meta.WorkDir) {
		if !filepath.IsAbs(p) {
			t.Fatalf("relative workspace metadata: %q", p)
		}
	}
	run("other", "commit", "--ws", "../ws")
	run("other", "restore", "--store", "../store", "--ref", "experiment", "--out", "out")
	run("other", "verify", "--a", "../src", "--b", "out")
	run("other", "discard", "--ws", "../ws")
}
