package cas_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"mujo/internal/cas"
)

func makeBenchFixture(b *testing.B, files int) string {
	b.Helper()
	src := filepath.Join(b.TempDir(), "src")
	payload := bytes.Repeat([]byte("package main\nfunc main() { println(42) }\n"), 128)
	for i := range files {
		dir := filepath.Join(src, fmt.Sprintf("pkg_%02d", i%10))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file_%03d.go", i)), payload, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	return src
}

func BenchmarkExport(b *testing.B) {
	src := makeBenchFixture(b, 100)
	for b.Loop() {
		st := cas.NewLocalCAS(b.TempDir())
		if _, err := st.Export(cas.ExportOptions{
			Store:    st.Dir,
			Branch:   "main",
			Base:     src,
			ChunkKB:  64,
			Compress: "zstd",
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRestore(b *testing.B) {
	src := makeBenchFixture(b, 100)
	st := cas.NewLocalCAS(b.TempDir())
	rep, err := st.Export(cas.ExportOptions{
		Store:    st.Dir,
		Branch:   "main",
		Base:     src,
		ChunkKB:  64,
		Compress: "zstd",
	})
	if err != nil {
		b.Fatal(err)
	}
	root := b.TempDir()
	i := 0
	for b.Loop() {
		out := filepath.Join(root, fmt.Sprintf("out_%d", i))
		i++
		if _, err := st.RestoreWithOptions(cas.RestoreOptions{Ref: rep.Commit, Out: out}); err != nil {
			b.Fatal(err)
		}
	}
}
