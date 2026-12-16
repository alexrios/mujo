package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"mujo/internal/cas"
	"mujo/internal/overlay"
)

func isCaseInsensitiveFS(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "CaseProbeFile")
	if err := os.WriteFile(probe, []byte("x"), 0o644); err != nil {
		t.Fatalf("case probe write: %v", err)
	}
	defer os.Remove(probe)
	_, err := os.Stat(filepath.Join(dir, "caseprobefile"))
	return err == nil
}

func TestCLIOverlayAndExcludeFileNoLeak(t *testing.T) {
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
	ov1 := filepath.Join(td, "ov1")
	ov2 := filepath.Join(td, "ov2")
	if runtime.GOOS == "linux" {
		ov1 = filepath.Join(td, "team:context")
		ov2 = filepath.Join(td, `project,with\backslash`)
	}
	ws := filepath.Join(td, "ws")
	restored := filepath.Join(td, "restored")
	expected := filepath.Join(td, "expected")
	extraExclude := filepath.Join(td, "extra.exclude")

	caseInsensitive := isCaseInsensitiveFS(t, td)
	ghDir := ".github"
	keepName := "keep.txt"
	if caseInsensitive {
		ghDir = ".GitHub"
		// Test case-variant shadowed file: base has "Keep.txt", overlay has "keep.txt".
		keepName = "Keep.txt"
	}
	_ = os.MkdirAll(filepath.Join(src, ghDir, "workflows"), 0o755)
	_ = os.WriteFile(filepath.Join(src, keepName), []byte("original-l1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "edit.txt"), []byte("v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "del.txt"), []byte("bye\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, ghDir, "workflows", "ci.yml"), []byte("name: ci\n"), 0o644)

	// ov1 provides AGENTS.md, kb/guide.md, .github/copilot-instructions.md, and shadows keep.txt.
	_ = os.MkdirAll(filepath.Join(ov1, "kb"), 0o755)
	_ = os.MkdirAll(filepath.Join(ov1, ".github"), 0o755)
	_ = os.WriteFile(filepath.Join(ov1, "AGENTS.md"), []byte("ov1-agents\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ov1, "kb", "guide.md"), []byte("guide\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ov1, ".github", "copilot-instructions.md"), []byte("copilot\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ov1, "keep.txt"), []byte("shadowed-by-overlay\n"), 0o644)

	// ov2 overrides AGENTS.md (last --overlay wins).
	_ = os.MkdirAll(ov2, 0o755)
	_ = os.WriteFile(filepath.Join(ov2, "AGENTS.md"), []byte("ov2-wins\n"), 0o644)

	_ = os.WriteFile(extraExclude, []byte("scratch.tmp\n"), 0o644)

	// Use init --lazy on Darwin (testing M3 + M4 composition); normal init on Linux if non-CoW.
	if runtime.GOOS == "darwin" {
		run("init", "--lazy", "--store", store, "--src", src, "--branch", "main")
	} else {
		run("init", "--store", store, "--src", src, "--branch", "main")
	}

	run("fork", "--store", store, "--from", "main", "--branch", "feat", "--ws", ws, "--overlay", ov1, "--overlay", ov2)
	t.Cleanup(func() { _ = exec.Command(bin, "discard", "--ws", ws).Run() })

	// Verify last overlay wins & overlay files visible.
	if b, err := os.ReadFile(filepath.Join(ws, "merged", "AGENTS.md")); err != nil || string(b) != "ov2-wins\n" {
		t.Fatalf("expected ov2 to win on AGENTS.md, got %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "merged", "kb", "guide.md")); err != nil || string(b) != "guide\n" {
		t.Fatalf("kb/guide.md missing in merged: %q %v", b, err)
	}
	if runtime.GOOS == "darwin" {
		if fi, err := os.Lstat(filepath.Join(ws, "merged", "AGENTS.md")); err != nil || fi.Mode().Perm() != 0o444 {
			t.Fatalf("expected APFS overlay file mode 0444, got %v %v", fi, err)
		}
	}

	// Verify .mujo-ignore exists and does NOT contain shared base dir.
	ig, err := overlay.LoadIgnoreFile(filepath.Join(ws, overlay.IgnoreFileName))
	if err != nil {
		t.Fatalf("load .mujo-ignore: %v", err)
	}
	wantIg := []string{"AGENTS.md", "kb", "kb/guide.md", ghDir + "/copilot-instructions.md", "keep.txt"}
	if caseInsensitive {
		wantIg = append(wantIg, keepName)
	}
	for _, want := range wantIg {
		if _, ok := ig[want]; !ok {
			t.Fatalf("expected %q in .mujo-ignore, got %v", want, ig)
		}
	}
	if _, bad := ig[ghDir]; bad {
		t.Fatalf("shared dir %s must NOT be in .mujo-ignore", ghDir)
	}

	// Perform L1 edits + delete an overlay file + create an --exclude-file entry.
	time.Sleep(2 * time.Millisecond)
	run("exec", "--ws", ws, "--", "sh", "-c", "umask 022 && printf 'v2\n' > edit.txt && printf 'new\n' > added.txt && printf 'skip\n' > scratch.tmp && rm del.txt && rm -f AGENTS.md")

	run("commit", "--ws", ws, "--exclude-file", extraExclude)

	// Verify CAS manifest has zero overlay or --exclude-file entries, del.txt deleted,
	// and inherited keepName (Keep.txt on case-insensitive APFS) survived untouched!
	st := cas.NewLocalCAS(store)
	featCommit, err := st.ResolveRef("feat")
	if err != nil {
		t.Fatalf("resolve feat: %v", err)
	}
	manBytes, err := os.ReadFile(filepath.Join(store, "manifests", featCommit+".json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	man, err := cas.DecodeManifest(manBytes)
	if err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	for _, forbidden := range []string{"AGENTS.md", "kb", "kb/guide.md", ghDir + "/copilot-instructions.md", "scratch.tmp", "del.txt"} {
		if _, leaked := man.Entries[forbidden]; leaked {
			t.Fatalf("excluded/deleted path %q unexpectedly present in CAS manifest", forbidden)
		}
	}
	if _, ok := man.Entries[keepName]; !ok {
		t.Fatalf("inherited L1 entry %q was falsely whiteout-deleted from CAS manifest", keepName)
	}

	run("restore", "--store", store, "--ref", "feat", "--out", restored)

	_ = os.MkdirAll(filepath.Join(expected, ghDir, "workflows"), 0o755)
	_ = os.WriteFile(filepath.Join(expected, keepName), []byte("original-l1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(expected, "edit.txt"), []byte("v2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(expected, "added.txt"), []byte("new\n"), 0o644)
	_ = os.WriteFile(filepath.Join(expected, ghDir, "workflows", "ci.yml"), []byte("name: ci\n"), 0o644)
	run("verify", "--a", expected, "--b", restored)

	// Deleting recorded .mujo-ignore must fail commit rather than silently leaking overlays.
	_ = os.Remove(filepath.Join(ws, overlay.IgnoreFileName))
	if out, err := exec.Command(bin, "commit", "--ws", ws, "--branch", "feat2").CombinedOutput(); err == nil {
		t.Fatalf("expected commit to fail when recorded .mujo-ignore is missing, succeeded:\n%s", out)
	}

	run("discard", "--ws", ws)
	if runtime.GOOS == "darwin" {
		waitMaintenance(t, store)
	}
}

// Exercise the three review cases against the same packed parent.
func TestOverlayIntegrity(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("fuse-overlayfs"); err != nil {
			t.Skip(err)
		}
	}
	root := t.TempDir()
	bin := buildCLI(t, root)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := func(rel string) string { return filepath.Join(root, rel) }
	check := func(rel, want string) {
		t.Helper()
		data, err := os.ReadFile(path(rel))
		must(err)
		if string(data) != want {
			t.Fatalf("%s = %q, want %q", rel, data, want)
		}
	}
	for _, dir := range []string{"src", "ov/keep", "occupied"} {
		must(os.MkdirAll(path(dir), 0755))
	}
	for file, value := range map[string]string{"src/Keep": "base", "ov/keep/info": "external", "src/a": "original", "excludes": "a\n", "occupied/.mujo-ignore": "existing"} {
		must(os.WriteFile(path(file), []byte(value), 0644))
	}
	for _, n := range []string{"b", "c"} {
		must(os.Link(path("src/a"), path("src/"+n)))
	}
	run("init", "--store", "store", "--src", "src")
	must(os.Mkdir(path("empty"), 0755))
	for _, ov := range []string{"empty", "."} {
		cmd := exec.Command(bin, "fork", "--store", "store", "--branch", "fail", "--ws", "empty", "--overlay", ov)
		cmd.Dir = root
		if err := cmd.Run(); err == nil {
			t.Fatal("accepted workspace inside layer")
		}
		entries, err := os.ReadDir(path("empty"))
		must(err)
		if len(entries) != 0 {
			t.Fatalf("unexpected files after failed fork: %v", entries)
		}
	}
	for _, ov := range []string{"missing", "ov"} {
		cmd := exec.Command(bin, "fork", "--store", "store", "--branch", "fail", "--ws", "occupied", "--overlay", ov)
		cmd.Dir = root
		if err := cmd.Run(); err == nil {
			t.Fatal("accepted occupied workspace")
		}
		check("occupied/.mujo-ignore", "existing")
	}
	run("fork", "--store", "store", "--branch", "test", "--ws", "ws", "--overlay", "ov")
	defer func() {
		run("discard", "--ws", "ws")
		if runtime.GOOS == "darwin" {
			waitMaintenance(t, path("store"))
		}
	}()
	check("ws/merged/keep/info", "external")
	if isCaseInsensitiveFS(t, root) {
		ignore, err := overlay.LoadIgnoreFile(path("ws/.mujo-ignore"))
		must(err)
		for _, name := range []string{"keep", "Keep"} {
			if _, ok := ignore[name]; !ok {
				t.Fatalf("missing %q in %v", name, ignore)
			}
		}
	}
	must(os.Remove(path("ws/merged/b")))
	run("commit", "--ws", "ws", "--exclude-file", "excludes", "--queued")
	run("restore", "--store", "store", "--ref", "test", "--out", "out")
	check("out/Keep", "base")
	check("out/c", "original")
	for _, name := range []string{"a", "b"} {
		if _, err := os.Lstat(path("out/" + name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected restore of %s: %v", name, err)
		}
	}
	if !isCaseInsensitiveFS(t, root) {
		if _, err := os.Lstat(path("out/keep")); !os.IsNotExist(err) {
			t.Fatalf("overlay leaked: %v", err)
		}
	}
}
