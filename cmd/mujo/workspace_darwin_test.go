package main

import (
	"os"
	"path/filepath"
	"testing"

	"mujo/internal/cas"
)

func TestAPFSIncrementalCheckpoint(t *testing.T) {
	root := t.TempDir()
	base, deps := filepath.Join(root, "base"), filepath.Join(root, "deps")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name, value string) {
		t.Helper()
		path := filepath.Join(dir, name)
		must(os.MkdirAll(filepath.Dir(path), 0750))
		must(os.WriteFile(path, []byte(value), 0644))
	}
	check := func(dir, name, value string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		must(err)
		if string(b) != value {
			t.Fatalf("%s = %q, want %q", name, b, value)
		}
	}
	write(base, "nested/file", "old")
	write(base, "replace/child", "delete")
	write(base, "removed/sub/file", "delete")
	write(base, "keep", "unchanged")
	write(base, "anchor", "original")
	must(os.Link(filepath.Join(base, "anchor"), filepath.Join(base, "other")))
	must(os.Symlink("anchor", filepath.Join(base, "link")))
	write(deps, "nested/file", "shadowed")
	write(deps, "nested/dep", "dep")
	write(deps, "lib/untouched", "skip")
	write(deps, "lib/change", "before")
	store := cas.NewLocalCAS(filepath.Join(root, "store"))
	parent, err := store.Export(cas.ExportOptions{Base: base, Branch: "main"})
	must(err)
	merged := filepath.Join(root, "merged")
	m := wsMeta{MergedDir: merged, WorkDir: filepath.Join(root, "work"), LowerDirs: []string{base, deps}}
	must(m.fork())
	check(merged, "nested/file", "old")
	check(merged, "nested/dep", "dep")
	before, err := os.Stat(filepath.Join(merged, "nested/file"))
	must(err)
	write(merged, "nested/file", "new")
	must(os.Chtimes(filepath.Join(merged, "nested/file"), before.ModTime(), before.ModTime()))
	write(merged, "anchor", "modified")
	check(merged, "other", "modified")
	check(base, "other", "original")
	write(merged, "lib/change", "after")
	check(deps, "lib/change", "before")
	must(os.RemoveAll(filepath.Join(merged, "removed")))
	must(os.RemoveAll(filepath.Join(merged, "replace")))
	write(merged, "replace", "single")
	upper := filepath.Join(root, "frozen")
	_, err = m.freeze(upper, nil)
	must(err)
	write(merged, "nested/file", "later")
	for _, name := range []string{"keep", "nested/dep", "lib/untouched"} {
		if _, err = os.Lstat(filepath.Join(upper, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected frozen path %s: %v", name, err)
		}
	}
	child, err := store.Export(cas.ExportOptions{Upper: upper, Parent: parent.Commit, Branch: "child"})
	must(err)
	out := filepath.Join(root, "out")
	_, err = store.Restore(child.Commit, out, "")
	must(err)
	check(out, "nested/file", "new")
	check(out, "replace", "single")
	check(out, "keep", "unchanged")
	check(out, "link", "modified")
	check(out, "lib/change", "after")
	a, err := os.Stat(filepath.Join(out, "anchor"))
	must(err)
	b, err := os.Stat(filepath.Join(out, "other"))
	must(err)
	if !os.SameFile(a, b) {
		t.Fatal("hardlink lost")
	}
	dir, err := os.Stat(filepath.Join(out, "nested"))
	must(err)
	if dir.Mode().Perm() != 0750 {
		t.Fatalf("ancestor permissions: %v", dir.Mode())
	}
	for _, name := range []string{"removed", "nested/dep", "lib/untouched"} {
		if _, err = os.Stat(filepath.Join(out, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected restored path %s: %v", name, err)
		}
	}
}

func TestAPFSFailedForkCleansUp(t *testing.T) {
	root := t.TempDir()
	m := wsMeta{MergedDir: filepath.Join(root, "merged"), WorkDir: filepath.Join(root, "work"), LowerDirs: []string{root}}
	if err := m.fork(); err == nil {
		t.Fatal("recursive layer accepted")
	}
	for _, path := range []string{m.MergedDir, m.WorkDir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("leftover %s", path)
		}
	}
}

func TestDependencyRootAndCaseAliases(t *testing.T) {
	root := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := func(rel string) string { return filepath.Join(root, rel) }
	must(os.MkdirAll(path("base/Docs/Sub"), 0755))
	must(os.MkdirAll(path("deps/docs/sub"), 0755))
	must(os.WriteFile(path("base/Docs/Sub/Keep"), []byte("base"), 0644))
	must(os.WriteFile(path("deps/docs/sub/keep"), []byte("shadow"), 0644))
	must(os.WriteFile(path("deps/docs/sub/asset"), []byte("dependency"), 0644))
	must(os.Symlink("deps", path("alias")))
	insensitive := isCaseInsensitiveFS(t, root)
	for _, layer := range []string{"deps", "alias"} {
		t.Run(layer, func(t *testing.T) {
			m := wsMeta{MergedDir: path(layer + "-merged"), WorkDir: path(layer + "-work"), LowerDirs: []string{path("base"), path(layer)}}
			if err := m.fork(); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{"Docs/Sub/Keep": "base", "docs/sub/asset": "dependency"} {
				b, err := os.ReadFile(filepath.Join(m.MergedDir, name))
				if err != nil || string(b) != want {
					t.Fatalf("%s: %q %v", name, b, err)
				}
			}
			out := path(layer + "-frozen")
			if _, err := m.freeze(out, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(out, "docs/sub/asset")); !os.IsNotExist(err) {
				t.Fatalf("dependency leaked: %v", err)
			}
			if insensitive {
				names, err := os.ReadDir(m.MergedDir)
				if err != nil || len(names) != 1 || names[0].Name() != "Docs" {
					t.Fatalf("lost original spelling: %v %v", names, err)
				}
			} else if b, err := os.ReadFile(filepath.Join(m.MergedDir, "docs/sub/keep")); err != nil || string(b) != "shadow" {
				t.Fatalf("case-sensitive entry: %q %v", b, err)
			}
		})
	}
}
