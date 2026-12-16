package overlay_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"mujo/internal/overlay"
)

func TestBuildLowerDirsEscapeAndIgnorePaths(t *testing.T) {
	lowers := overlay.BuildLowerDirs("/base", "/deps", []string{"/ov1", "/ov2"})
	wantLowers := []string{"/ov2", "/ov1", "/base", "/deps"}
	if !reflect.DeepEqual(lowers, wantLowers) {
		t.Fatalf("BuildLowerDirs mismatch: got %v want %v", lowers, wantLowers)
	}

	if got := overlay.EscapeLowerDirOpt("/tmp/a:b"); got != `/tmp/a\\:b` {
		t.Fatalf("EscapeLowerDirOpt colon mismatch: got %q", got)
	}
	if got := overlay.EscapeLowerDirOpt("/tmp/a,b"); got != `/tmp/a\,b` {
		t.Fatalf("EscapeLowerDirOpt comma mismatch: got %q", got)
	}
	if got := overlay.EscapeLowerDirOpt(`/tmp/a\b`); got != `/tmp/a\\\\b` {
		t.Fatalf("EscapeLowerDirOpt backslash mismatch: got %q", got)
	}
	if got := overlay.EscapeMountOpt(`/tmp/a,b\c`); got != `/tmp/a\,b\\c` {
		t.Fatalf("EscapeMountOpt mismatch: got %q", got)
	}

	td := t.TempDir()
	base := filepath.Join(td, "base")
	ov1 := filepath.Join(td, "ov1")
	ov2 := filepath.Join(td, "ov2")

	_ = os.MkdirAll(filepath.Join(base, ".github", "workflows"), 0o755)
	_ = os.WriteFile(filepath.Join(base, ".github", "workflows", "ci.yml"), []byte("ci\n"), 0o644)

	_ = os.MkdirAll(filepath.Join(ov1, ".github"), 0o755)
	_ = os.MkdirAll(filepath.Join(ov1, "kb"), 0o755)
	_ = os.WriteFile(filepath.Join(ov1, "AGENTS.md"), []byte("a1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ov1, ".github", "copilot-instructions.md"), []byte("instr\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ov1, "kb", "doc.md"), []byte("doc\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ov1, " spaced.md"), []byte("spaced\n"), 0o644)

	_ = os.MkdirAll(filepath.Join(ov2, "kb"), 0o755)
	_ = os.WriteFile(filepath.Join(ov2, "kb", "extra.md"), []byte("extra\n"), 0o644)

	got, err := overlay.CollectOverlayIgnorePaths(base, "", []string{ov1, ov2})
	if err != nil {
		t.Fatalf("CollectOverlayIgnorePaths: %v", err)
	}
	want := []string{
		" spaced.md",
		".github/copilot-instructions.md",
		"AGENTS.md",
		"kb",
		"kb/doc.md",
		"kb/extra.md",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CollectOverlayIgnorePaths mismatch:\n got: %q\nwant: %q", got, want)
	}

	ignoreFile := filepath.Join(td, ".mujo-ignore")
	if err := overlay.WriteIgnoreFile(ignoreFile, got); err != nil {
		t.Fatalf("WriteIgnoreFile: %v", err)
	}
	loaded, err := overlay.LoadIgnoreFile(ignoreFile)
	if err != nil {
		t.Fatalf("LoadIgnoreFile: %v", err)
	}
	for _, p := range want {
		if _, ok := loaded[p]; !ok {
			t.Fatalf("missing ignore path %q in %v", p, loaded)
		}
	}
	if _, bad := loaded[".github"]; bad {
		t.Fatalf("shared base dir .github must NOT be in .mujo-ignore")
	}
	if err := overlay.WriteIgnoreFile(ignoreFile, []string{"bad\nname"}); err == nil {
		t.Fatalf("expected error for newline in ignore path")
	}

	// FreezeWithExcludes must skip excluded files, whiteouts, and opaque markers.
	upper := filepath.Join(td, "upper")
	frozen := filepath.Join(td, "frozen")
	_ = os.MkdirAll(filepath.Join(upper, "kb"), 0o755)
	_ = os.MkdirAll(filepath.Join(upper, "keepdir"), 0o755)
	_ = os.WriteFile(filepath.Join(upper, "keep.txt"), []byte("keep\n"), 0o644)
	_ = os.WriteFile(filepath.Join(upper, "AGENTS.md"), []byte("overlay\n"), 0o644)
	_ = os.WriteFile(filepath.Join(upper, ".wh.AGENTS.md"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(upper, ".wh.deleted.txt"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(upper, "keepdir", ".wh..wh..opq"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(upper, "keepdir", "new.txt"), []byte("new\n"), 0o644)

	rep, err := overlay.FreezeWithExcludes(upper, frozen, map[string]struct{}{
		"AGENTS.md":            {},
		"kb":                   {},
		"keepdir/.wh..wh..opq": {},
	})
	if err != nil {
		t.Fatalf("FreezeWithExcludes: %v", err)
	}
	if rep.Whiteouts != 1 || rep.OpaqueDirs != 0 {
		t.Fatalf("expected 1 whiteout and 0 opaque dirs, got %+v", rep)
	}
	if _, err := os.Lstat(filepath.Join(frozen, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("AGENTS.md leaked into frozen")
	}
	whRaw, _ := os.ReadFile(filepath.Join(frozen, overlay.WhiteoutsFile))
	if strings.Contains(string(whRaw), "AGENTS.md") || !strings.Contains(string(whRaw), "deleted.txt") {
		t.Fatalf("unexpected whiteouts: %s", whRaw)
	}
}
