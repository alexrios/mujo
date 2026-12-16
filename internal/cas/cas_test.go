package cas_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"mujo/internal/cas"
	"mujo/internal/metrics"
	"mujo/internal/overlay"
)

func TestTreeFidelityHardlinksWhiteoutsOpaque(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	base := filepath.Join(td, "base")
	upper := filepath.Join(td, "upper")
	frozen := filepath.Join(td, "frozen")
	restored := filepath.Join(td, "restored")

	_ = os.MkdirAll(filepath.Join(base, "dir_a"), 0o755)
	_ = os.MkdirAll(filepath.Join(base, "dir_opq"), 0o755)
	_ = os.WriteFile(filepath.Join(base, "dir_a/keep.txt"), []byte("hello base"), 0o644)
	_ = os.WriteFile(filepath.Join(base, "dir_a/del_me.txt"), []byte("delete me"), 0o644)
	_ = os.WriteFile(filepath.Join(base, "dir_opq/old1.txt"), []byte("old1"), 0o644)
	_ = os.WriteFile(filepath.Join(base, "dir_opq/old2.txt"), []byte("old2"), 0o644)

	r0, err := store.Export(cas.ExportOptions{
		Store: store.Dir, Branch: "main", Base: base, ChunkKB: 64, Compress: "zstd",
	})
	if err != nil {
		t.Fatalf("base export: %v", err)
	}

	_ = os.MkdirAll(filepath.Join(upper, "dir_a"), 0o755)
	_ = os.MkdirAll(filepath.Join(upper, "dir_opq"), 0o755)
	_ = os.WriteFile(filepath.Join(upper, "dir_a/.wh.del_me.txt"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(upper, "dir_opq/.wh..wh..opq"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(upper, "dir_opq/new.txt"), []byte("fresh"), 0o644)
	_ = os.WriteFile(filepath.Join(upper, "hl_a.txt"), []byte("shared inode"), 0o755)
	_ = os.Link(filepath.Join(upper, "hl_a.txt"), filepath.Join(upper, "hl_b.txt"))
	_ = os.Symlink("dir_a/keep.txt", filepath.Join(upper, "link.txt"))

	fr, err := overlay.Freeze(upper, frozen)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if fr.Whiteouts != 1 || fr.OpaqueDirs != 1 || fr.Hardlinks != 1 || fr.Symlinks != 1 {
		t.Fatalf("unexpected freeze counts: %+v", fr)
	}

	r1, err := store.Export(cas.ExportOptions{
		Store: store.Dir, Branch: "main", Base: base, Upper: frozen, Parent: r0.Commit, ChunkKB: 64, Compress: "zstd",
	})
	if err != nil {
		t.Fatalf("upper export: %v", err)
	}

	if _, err := store.Restore(r1.Commit, restored, ""); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(restored, "dir_a/keep.txt")); string(b) != "hello base" {
		t.Fatalf("keep.txt mismatch: %q", b)
	}
	if _, err := os.Stat(filepath.Join(restored, "dir_a/del_me.txt")); !os.IsNotExist(err) {
		t.Fatalf("del_me.txt should be deleted")
	}
	if _, err := os.Stat(filepath.Join(restored, "dir_opq/old1.txt")); !os.IsNotExist(err) {
		t.Fatalf("dir_opq/old1.txt should be cleared by opaque dir")
	}
	if b, _ := os.ReadFile(filepath.Join(restored, "dir_opq/new.txt")); string(b) != "fresh" {
		t.Fatalf("new.txt mismatch: %q", b)
	}
	if target, _ := os.Readlink(filepath.Join(restored, "link.txt")); target != "dir_a/keep.txt" {
		t.Fatalf("symlink mismatch: %q", target)
	}
	ia, _ := os.Lstat(filepath.Join(restored, "hl_a.txt"))
	ib, _ := os.Lstat(filepath.Join(restored, "hl_b.txt"))
	if ia.Sys().(*syscall.Stat_t).Ino != ib.Sys().(*syscall.Stat_t).Ino {
		t.Fatalf("hardlink inode mismatch")
	}
	if ia.Mode().Perm() != 0o755 {
		t.Fatalf("mode mismatch: %o", ia.Mode().Perm())
	}
}

func TestBoundedDeltaChainDepth4AndReconstruction(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	work := filepath.Join(td, "work")
	_ = os.MkdirAll(work, 0o755)

	data := make([]byte, 65536)
	for i := range data {
		data[i] = byte((i*31 + 17) % 251)
	}
	parent := ""
	var commits []string
	var snapshots [][]byte

	for v := 0; v < 6; v++ {
		for i := v * 512; i < (v+1)*512; i++ {
			data[i] ^= byte(0xA5 ^ v)
		}
		_ = os.WriteFile(filepath.Join(work, "big.bin"), data, 0o644)
		rep, err := store.Export(cas.ExportOptions{
			Store: store.Dir, Branch: "main", Base: work, Parent: parent,
			ChunkKB: 64, Compress: "zstd", Deltas: true, MaxDeltaChain: 4,
		})
		if err != nil {
			t.Fatalf("gen %d export: %v", v, err)
		}
		if v >= 1 && v <= 4 && rep.DeltaChunks != 1 {
			t.Fatalf("gen %d expected 1 delta chunk, got %d", v, rep.DeltaChunks)
		}
		if v == 5 && rep.DeltaChunks != 0 {
			t.Fatalf("gen 5 must reset chain at max_delta_chain=4, got %d", rep.DeltaChunks)
		}
		parent = rep.Commit
		commits = append(commits, rep.Commit)
		snapshots = append(snapshots, append([]byte(nil), data...))
	}

	// Verify all 6 commits restore with exact byte parity
	for v, c := range commits {
		out := filepath.Join(td, "out_"+c[:8])
		if _, err := store.Restore(c, out, ""); err != nil {
			t.Fatalf("restore gen %d: %v", v, err)
		}
		got, _ := os.ReadFile(filepath.Join(out, "big.bin"))
		if !bytes.Equal(got, snapshots[v]) {
			t.Fatalf("gen %d byte mismatch", v)
		}
	}
}

func TestCorruptionDetectionAndOnlineCompactionWithPin(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	w1 := filepath.Join(td, "w1")
	w2 := filepath.Join(td, "w2")
	_ = os.MkdirAll(w1, 0o755)
	_ = os.MkdirAll(w2, 0o755)

	p1 := make([]byte, 131072)
	p2 := make([]byte, 131072)
	for i := range p1 {
		p1[i] = byte((i * 13) % 251)
		p2[i] = byte((i*7 + 99) % 241)
	}
	_ = os.WriteFile(filepath.Join(w1, "f.bin"), p1, 0o644)
	c1, err := store.Export(cas.ExportOptions{
		Store: store.Dir, Branch: "b1", Base: w1, ChunkKB: 64, Compress: "none",
	})
	if err != nil {
		t.Fatalf("c1 export: %v", err)
	}

	if _, err := store.Pin(c1.Commit, "reader1"); err != nil {
		t.Fatalf("pin: %v", err)
	}

	_ = os.WriteFile(filepath.Join(w2, "f.bin"), p2, 0o644)
	if _, err := store.Export(cas.ExportOptions{
		Store: store.Dir, Branch: "b1", Base: w2, Parent: c1.Commit, ChunkKB: 64, Compress: "none",
	}); err != nil {
		t.Fatalf("c2 export: %v", err)
	}

	crPinned, err := store.Compact(0.5)
	if err != nil {
		t.Fatalf("compact pinned: %v", err)
	}
	if crPinned.PacksDeleted != 0 {
		t.Fatalf("pinned pack must not be deleted, deleted=%d", crPinned.PacksDeleted)
	}
	outC1 := filepath.Join(td, "out_c1")
	if _, err := store.Restore(c1.Commit, outC1, ""); err != nil {
		t.Fatalf("restore pinned c1: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(outC1, "f.bin")); !bytes.Equal(got, p1) {
		t.Fatalf("pinned c1 bytes mismatch")
	}

	if err := store.Unpin("reader1"); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	crUnpinned, err := store.Compact(0.5)
	if err != nil {
		t.Fatalf("compact unpinned: %v", err)
	}
	if crUnpinned.PacksDeleted < 1 || crUnpinned.BytesReclaimed < 131072 {
		t.Fatalf("expected reclamation after unpin, got %+v", crUnpinned)
	}

	// Corrupt remaining packfile and verify corruption detection
	packs, _ := os.ReadDir(filepath.Join(store.Dir, "packs"))
	for _, de := range packs {
		pp := filepath.Join(store.Dir, "packs", de.Name())
		b, _ := os.ReadFile(pp)
		b[0] ^= 0xFF
		_ = os.WriteFile(pp, b, 0o644)
	}
	if _, err := store.Restore("b1", filepath.Join(td, "out_bad"), ""); err == nil {
		t.Fatalf("expected corruption error on tampered pack")
	}
}

func TestFileCacheReadonlyBaseHardlink(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	cacheDir := filepath.Join(td, "fcache")
	src := filepath.Join(td, "src")
	_ = os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello cache"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "sub/b.txt"), []byte("second file"), 0o644)

	r0, err := store.Export(cas.ExportOptions{
		Store: store.Dir, Branch: "main", Base: src, ChunkKB: 64, Compress: "zstd", FileCache: cacheDir,
	})
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	out1 := filepath.Join(td, "out1")
	rep1, err := store.RestoreWithOptions(cas.RestoreOptions{
		Ref: r0.Commit, Out: out1, FileCache: cacheDir, ReadonlyBase: true,
	})
	if err != nil {
		t.Fatalf("restore1: %v", err)
	}
	if rep1.FileCacheHits != 2 || rep1.FileCacheMisses != 0 {
		t.Fatalf("expected 2 cache hits, got hits=%d misses=%d", rep1.FileCacheHits, rep1.FileCacheMisses)
	}

	out2 := filepath.Join(td, "out2")
	rep2, err := store.RestoreWithOptions(cas.RestoreOptions{
		Ref: r0.Commit, Out: out2, FileCache: cacheDir, ReadonlyBase: true,
	})
	if err != nil {
		t.Fatalf("restore2: %v", err)
	}
	if rep2.FileCacheHits != 2 {
		t.Fatalf("expected 2 cache hits on second restore, got %d", rep2.FileCacheHits)
	}
	// ReadonlyBase hardlinks share the exact immutable cache inode
	i1, _ := os.Lstat(filepath.Join(out1, "a.txt"))
	i2, _ := os.Lstat(filepath.Join(out2, "a.txt"))
	if i1.Sys().(*syscall.Stat_t).Ino != i2.Sys().(*syscall.Stat_t).Ino {
		t.Fatalf("expected readonly-base hardlink to share inode")
	}
}

func TestThreeWayAutoMergeAndConflictPolicies(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	base := filepath.Join(td, "base")
	_ = os.MkdirAll(base, 0o755)
	_ = os.WriteFile(filepath.Join(base, "shared.txt"), []byte("base\n"), 0o644)
	_ = os.WriteFile(filepath.Join(base, "a.txt"), []byte("a0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(base, "b.txt"), []byte("b0\n"), 0o644)

	rBase, err := store.Export(cas.ExportOptions{Store: store.Dir, Branch: "main", Base: base})
	if err != nil {
		t.Fatalf("base export: %v", err)
	}

	// Branch A modifies a.txt only
	upA := filepath.Join(td, "upA")
	_ = os.MkdirAll(upA, 0o755)
	_ = os.WriteFile(filepath.Join(upA, "a.txt"), []byte("a_from_A\n"), 0o644)
	if _, err := store.Export(cas.ExportOptions{Store: store.Dir, Branch: "branchA", Upper: upA, Parent: rBase.Commit}); err != nil {
		t.Fatalf("branchA export: %v", err)
	}

	// Branch B modifies b.txt only (disjoint from A)
	upB := filepath.Join(td, "upB")
	_ = os.MkdirAll(upB, 0o755)
	_ = os.WriteFile(filepath.Join(upB, "b.txt"), []byte("b_from_B\n"), 0o644)
	if _, err := store.Export(cas.ExportOptions{Store: store.Dir, Branch: "branchB", Upper: upB, Parent: rBase.Commit}); err != nil {
		t.Fatalf("branchB export: %v", err)
	}

	// Disjoint 3-way auto-merge succeeds cleanly
	mrep, err := store.Merge("branchA", "branchB", "fail")
	if err != nil || !mrep.Merged || len(mrep.Conflicts) != 0 {
		t.Fatalf("expected clean auto-merge, got rep=%+v err=%v", mrep, err)
	}
	out := filepath.Join(td, "merged_out")
	if _, err := store.Restore("branchA", out, ""); err != nil {
		t.Fatalf("restore merged: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "a.txt")); string(b) != "a_from_A\n" {
		t.Fatalf("a.txt mismatch: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "b.txt")); string(b) != "b_from_B\n" {
		t.Fatalf("b.txt mismatch: %q", b)
	}

	// Now create a true conflict on shared.txt between branchC and branchD
	upC := filepath.Join(td, "upC")
	upD := filepath.Join(td, "upD")
	_ = os.MkdirAll(upC, 0o755)
	_ = os.MkdirAll(upD, 0o755)
	_ = os.WriteFile(filepath.Join(upC, "shared.txt"), []byte("from_C\n"), 0o644)
	_ = os.WriteFile(filepath.Join(upD, "shared.txt"), []byte("from_D\n"), 0o644)
	_, _ = store.Export(cas.ExportOptions{Store: store.Dir, Branch: "branchC", Upper: upC, Parent: rBase.Commit})
	_, _ = store.Export(cas.ExportOptions{Store: store.Dir, Branch: "branchD", Upper: upD, Parent: rBase.Commit})

	failRep, err := store.Merge("branchC", "branchD", "fail")
	if err != nil || failRep.Merged || len(failRep.Conflicts) != 1 || failRep.Conflicts[0].Path != "shared.txt" {
		t.Fatalf("expected fail conflict on shared.txt, got rep=%+v err=%v", failRep, err)
	}
	theirsRep, err := store.Merge("branchC", "branchD", "theirs")
	if err != nil || !theirsRep.Merged {
		t.Fatalf("expected theirs merge to succeed, got rep=%+v err=%v", theirsRep, err)
	}
	outT := filepath.Join(td, "theirs_out")
	_, _ = store.Restore("branchC", outT, "")
	if b, _ := os.ReadFile(filepath.Join(outT, "shared.txt")); string(b) != "from_D\n" {
		t.Fatalf("expected theirs content, got %q", b)
	}

	// Regression: full-tree --base --parent must respect deletions (not resurrect from parent)
	delDir := filepath.Join(td, "del_base")
	_ = os.MkdirAll(delDir, 0o755)
	_ = os.WriteFile(filepath.Join(delDir, "shared.txt"), []byte("base\n"), 0o644)
	_ = os.WriteFile(filepath.Join(delDir, "a.txt"), []byte("a0\n"), 0o644)
	// b.txt intentionally omitted (deleted in full-tree --base)
	rDel, err := store.Export(cas.ExportOptions{Store: store.Dir, Branch: "branchDel", Base: delDir, Parent: rBase.Commit})
	if err != nil {
		t.Fatalf("export del_base: %v", err)
	}
	outDel := filepath.Join(td, "out_del")
	if _, err := store.Restore(rDel.Commit, outDel, ""); err != nil {
		t.Fatalf("restore del_base: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDel, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted file b.txt was resurrected from parent in --base mode")
	}
}

func TestSparseFileAndUserXattrs(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	src := filepath.Join(td, "src")
	_ = os.MkdirAll(src, 0o755)

	size := int64(1 << 20)
	if runtime.GOOS == "darwin" {
		// APFS can allocate the whole file for small truncations.
		size = 64 << 20
	}
	sparsePath := filepath.Join(src, "sparse.bin")
	f, err := os.Create(sparsePath)
	if err != nil {
		t.Fatalf("create sparse: %v", err)
	}
	_ = f.Truncate(size)
	_, _ = f.WriteAt(bytes.Repeat([]byte("A"), 4096), 0)
	_, _ = f.WriteAt(bytes.Repeat([]byte("B"), 4096), size-4096)
	_ = f.Close()

	// Attach a user.* xattr (ignore if tmpfs/fs doesn't support user xattrs)
	xattrSupported := cas.WriteUserXattrs(sparsePath, map[string]string{"user.test_key": "aGVsbG8="}) == nil &&
		len(cas.ReadUserXattrs(sparsePath)) > 0

	rep, err := store.Export(cas.ExportOptions{Store: store.Dir, Branch: "main", Base: src})
	if err != nil {
		t.Fatalf("export sparse: %v", err)
	}
	if rep.SparseFiles != 1 {
		t.Fatalf("expected 1 sparse file detected, got %d", rep.SparseFiles)
	}

	out := filepath.Join(td, "restored")
	rrep, err := store.Restore(rep.Commit, out, "")
	if err != nil {
		t.Fatalf("restore sparse: %v", err)
	}
	if rrep.SparseFiles != 1 {
		t.Fatalf("expected 1 sparse file restored, got %d", rrep.SparseFiles)
	}

	restPath := filepath.Join(out, "sparse.bin")
	info, err := os.Lstat(restPath)
	if err != nil {
		t.Fatalf("stat restored sparse: %v", err)
	}
	if info.Size() != size {
		t.Fatalf("logical size mismatch: %d", info.Size())
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Blocks*512 >= 128*1024 {
		t.Fatalf("expected restored sparse file to stay sparse (<128 KiB allocated), got %d bytes", st.Blocks*512)
	}
	origBytes, _ := os.ReadFile(sparsePath)
	restBytes, _ := os.ReadFile(restPath)
	if !bytes.Equal(origBytes, restBytes) {
		t.Fatalf("sparse file byte content mismatch")
	}
	if xattrSupported {
		gotX := cas.ReadUserXattrs(restPath)
		if gotX["user.test_key"] != "aGVsbG8=" {
			t.Fatalf("xattr mismatch: %+v", gotX)
		}
	}
}

func TestFastCDCFrontInsertDedupOver95Pct(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	d1 := filepath.Join(td, "d1")
	d2 := filepath.Join(td, "d2")
	_ = os.MkdirAll(d1, 0o755)
	_ = os.MkdirAll(d2, 0o755)

	// 4 MiB deterministic pseudo-random file
	orig := make([]byte, 4*1024*1024)
	x := uint64(0x9e3779b97f4a7c15)
	for i := range orig {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		orig[i] = byte(x)
	}
	_ = os.WriteFile(filepath.Join(d1, "blob.bin"), orig, 0o644)

	r1, err := store.Export(cas.ExportOptions{
		Store: store.Dir, Branch: "main", Base: d1, Chunker: "fastcdc", Compress: "zstd",
	})
	if err != nil {
		t.Fatalf("export v1: %v", err)
	}

	// Insert 128 bytes at offset 0
	prefix := bytes.Repeat([]byte("P"), 128)
	shifted := append(prefix, orig...)
	_ = os.WriteFile(filepath.Join(d2, "blob.bin"), shifted, 0o644)

	r2, err := store.Export(cas.ExportOptions{
		Store: store.Dir, Branch: "main", Base: d2, Parent: r1.Commit, Chunker: "fastcdc", Compress: "zstd",
	})
	if err != nil {
		t.Fatalf("export v2: %v", err)
	}
	reuseRatio := float64(r2.ChunksReused) / float64(r2.ChunksTotal)
	if reuseRatio < 0.95 {
		t.Fatalf("expected >95%% FastCDC chunk reuse after 128B front insert, got %.2f%% (%d/%d)", reuseRatio*100, r2.ChunksReused, r2.ChunksTotal)
	}

	out := filepath.Join(td, "restored")
	if _, err := store.Restore(r2.Commit, out, ""); err != nil {
		t.Fatalf("restore v2: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(out, "blob.bin"))
	if !bytes.Equal(got, shifted) {
		t.Fatalf("FastCDC restored bytes mismatch")
	}
}

func TestMJCMBinaryManifestAndNoXattrsAndKeepMode(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	cacheDir := filepath.Join(td, "fcache")
	src := filepath.Join(td, "src")
	_ = os.MkdirAll(src, 0o755)
	p := filepath.Join(src, "run.sh")
	_ = os.WriteFile(p, []byte("#!/bin/sh\necho hi\n"), 0o755)
	_ = cas.WriteUserXattrs(p, map[string]string{"user.skip_me": "eWVz"})

	rep, err := store.Export(cas.ExportOptions{
		Store: store.Dir, Branch: "main", Base: src,
		FileCache: cacheDir, FileCacheKeepMode: true, NoXattrs: true,
	})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	// Verify on-disk manifest starts with MJCM\x01 magic
	manRaw, err := os.ReadFile(filepath.Join(store.Dir, "manifests", rep.Commit+".json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if !bytes.HasPrefix(manRaw, []byte{'M', 'J', 'C', 'M', 1}) {
		t.Fatalf("expected MJCM\\x01 binary manifest header, got %q", manRaw[:min(8, len(manRaw))])
	}
	// Verify legacy JSON decode still works
	leg, err := cas.DecodeManifest([]byte(`{"parent":"p0","entries":{"a.txt":{"t":"F","mode":420,"size":3}}}`))
	if err != nil || leg.Parent != "p0" || leg.Entries["a.txt"].Size != 3 {
		t.Fatalf("legacy JSON manifest decode failed: %+v %v", leg, err)
	}

	out := filepath.Join(td, "out")
	rrep, err := store.RestoreWithOptions(cas.RestoreOptions{
		Ref: rep.Commit, Out: out, FileCache: cacheDir, FileCacheKeepMode: true, ReadonlyBase: true, NoXattrs: true,
	})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if rrep.FileCacheHits != 1 {
		t.Fatalf("expected 1 file cache hit, got %d", rrep.FileCacheHits)
	}
	st, _ := os.Lstat(filepath.Join(out, "run.sh"))
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("expected --file-cache-keep-mode to preserve 0755, got %o", st.Mode().Perm())
	}
	if gotX := cas.ReadUserXattrs(filepath.Join(out, "run.sh")); len(gotX) != 0 {
		t.Fatalf("expected --no-xattrs to skip user.* xattrs, got %+v", gotX)
	}
}

func TestPinTTLExpiryAndRenewPin(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	w1 := filepath.Join(td, "w1")
	w2 := filepath.Join(td, "w2")
	_ = os.MkdirAll(w1, 0o755)
	_ = os.MkdirAll(w2, 0o755)

	p1 := bytes.Repeat([]byte("1"), 131072)
	p2 := bytes.Repeat([]byte("2"), 131072)
	_ = os.WriteFile(filepath.Join(w1, "f.bin"), p1, 0o644)
	c1, err := store.Export(cas.ExportOptions{Store: store.Dir, Branch: "b1", Base: w1, Compress: "none"})
	if err != nil {
		t.Fatalf("export c1: %v", err)
	}

	// Pin c1 with short TTL, renew it, verify it survives compact while active
	if _, err := store.PinWithTTL(c1.Commit, "lease1", 120*time.Millisecond); err != nil {
		t.Fatalf("pin ttl: %v", err)
	}
	if _, err := store.RenewPin("lease1", 200*time.Millisecond); err != nil {
		t.Fatalf("renew pin: %v", err)
	}

	// Overwrite branch b1 so c1's pack is 100% dead except for lease1
	_ = os.WriteFile(filepath.Join(w2, "f.bin"), p2, 0o644)
	if _, err := store.Export(cas.ExportOptions{Store: store.Dir, Branch: "b1", Base: w2, Parent: c1.Commit, Compress: "none"}); err != nil {
		t.Fatalf("export c2: %v", err)
	}

	cr1, err := store.Compact(0.5)
	if err != nil || cr1.PacksDeleted != 0 || cr1.ExpiredPinsPurged != 0 {
		t.Fatalf("expected active renewed lease to protect pack, got %+v err=%v", cr1, err)
	}

	// Wait for lease to expire -> Compact must auto-purge expired pin and reclaim pack!
	time.Sleep(250 * time.Millisecond)
	cr2, err := store.Compact(0.5)
	if err != nil || cr2.ExpiredPinsPurged != 1 || cr2.PacksDeleted < 1 {
		t.Fatalf("expected expired pin purge + pack deletion, got %+v err=%v", cr2, err)
	}
}

func TestAES256GCMPackEncryptionWrongKeyAndTamper(t *testing.T) {
	td := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	src := filepath.Join(td, "src")
	_ = os.MkdirAll(src, 0o755)
	payload := bytes.Repeat([]byte("secret-agent-source-code-0123456789\n"), 2000)
	_ = os.WriteFile(filepath.Join(src, "secret.txt"), payload, 0o644)

	keyHex := "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	wrongHex := "ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100"
	key, err := cas.ParseEncryptKeyHex(keyHex)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}
	wrongKey, _ := cas.ParseEncryptKeyHex(wrongHex)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	if err := metrics.SetMeterProvider(mp); err != nil {
		t.Fatalf("SetMeterProvider: %v", err)
	}

	rep, err := store.Export(cas.ExportOptions{
		Store: store.Dir, Branch: "main", Base: src, Compress: "zstd", EncryptKey: key,
	})
	if err != nil {
		t.Fatalf("encrypted export: %v", err)
	}

	// Verify pack on disk starts with MJCE\x01 magic and does NOT contain plaintext
	packs, _ := os.ReadDir(filepath.Join(store.Dir, "packs"))
	if len(packs) == 0 {
		t.Fatalf("expected encrypted packfile")
	}
	packPath := filepath.Join(store.Dir, "packs", packs[0].Name())
	packBytes, _ := os.ReadFile(packPath)
	if !cas.IsEncryptedPack(packBytes) {
		t.Fatalf("expected MJCE\\x01 encrypted pack header")
	}
	if bytes.Contains(packBytes, []byte("secret-agent-source-code")) {
		t.Fatalf("plaintext leaked in encrypted packfile")
	}

	// Correct key restores with exact byte parity
	outOK := filepath.Join(td, "out_ok")
	if _, err := store.RestoreWithOptions(cas.RestoreOptions{Ref: rep.Commit, Out: outOK, EncryptKey: key}); err != nil {
		t.Fatalf("restore with correct key: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(outOK, "secret.txt")); !bytes.Equal(got, payload) {
		t.Fatalf("decrypted content mismatch")
	}

	// Wrong key must fail
	if _, err := store.RestoreWithOptions(cas.RestoreOptions{Ref: rep.Commit, Out: filepath.Join(td, "out_wrong"), EncryptKey: wrongKey}); err == nil {
		t.Fatalf("expected error restoring with wrong AES-256 key")
	}

	// Missing key must fail
	if _, err := store.RestoreWithOptions(cas.RestoreOptions{Ref: rep.Commit, Out: filepath.Join(td, "out_nokey")}); err == nil {
		t.Fatalf("expected error restoring encrypted pack without key")
	}

	// 1-bit tamper in ciphertext must fail GCM authentication
	packBytes[len(packBytes)-1] ^= 0x01
	_ = os.WriteFile(packPath, packBytes, 0o644)
	if _, err := store.RestoreWithOptions(cas.RestoreOptions{Ref: rep.Commit, Out: filepath.Join(td, "out_tamper"), EncryptKey: key}); err == nil {
		t.Fatalf("expected GCM auth failure on tampered encrypted pack")
	}

	// Verify OpenTelemetry ManualReader collected expected instruments
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect OTel metrics: %v", err)
	}
	seen := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			seen[m.Name] = true
		}
	}
	for _, want := range []string{"mujo.exports", "mujo.packs.encrypted", "mujo.restores"} {
		if !seen[want] {
			t.Fatalf("OTel metrics output missing %s (got %v)", want, seen)
		}
	}
}

func TestRestoreReadOnlyAndPrivateDirectories(t *testing.T) {
	td := t.TempDir()
	var makeWritable func(string)
	makeWritable = func(dir string) {
		_ = os.Chmod(dir, 0o755)
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, de := range ents {
			if de.IsDir() {
				makeWritable(filepath.Join(dir, de.Name()))
			}
		}
	}
	t.Cleanup(func() {
		makeWritable(td)
	})

	probe := filepath.Join(td, "xattr_probe")
	if err := os.WriteFile(probe, []byte("p"), 0o644); err != nil {
		t.Fatalf("write probe: %v", err)
	}
	xattrSupported := cas.WriteUserXattrs(probe, map[string]string{"user.probe": "cA=="}) == nil &&
		len(cas.ReadUserXattrs(probe)) > 0

	store := cas.NewLocalCAS(filepath.Join(td, "store"))
	var r1Commit string
	t.Run("read-only tree with symlinks hardlinks and xattrs", func(t *testing.T) {
		src := filepath.Join(td, "src")

		roDir := filepath.Join(src, "rodir")
		roChild := filepath.Join(roDir, "rochild")
		subDir := filepath.Join(roDir, "sub")
		deepDir := filepath.Join(subDir, "deep")
		privDir := filepath.Join(src, "priv")
		privRODir := filepath.Join(src, "priv_ro")

		for _, d := range []string{roChild, deepDir, privDir, privRODir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}

		topFile := filepath.Join(roDir, "top.txt")
		childFile := filepath.Join(roChild, "child.txt")
		deepFile := filepath.Join(deepDir, "deep.txt")
		deepROFile := filepath.Join(deepDir, "readonly.txt")
		secretFile := filepath.Join(privDir, "secret.txt")
		lockedFile := filepath.Join(privRODir, "locked.txt")

		if err := os.WriteFile(topFile, []byte("top-payload\n"), 0o644); err != nil {
			t.Fatalf("write top.txt: %v", err)
		}
		if err := os.WriteFile(childFile, []byte("child-payload\n"), 0o644); err != nil {
			t.Fatalf("write child.txt: %v", err)
		}
		if err := os.WriteFile(deepFile, []byte("deep-payload\n"), 0o644); err != nil {
			t.Fatalf("write deep.txt: %v", err)
		}
		if err := os.WriteFile(deepROFile, []byte("ro-file-payload\n"), 0o444); err != nil {
			t.Fatalf("write readonly.txt: %v", err)
		}
		if err := os.WriteFile(secretFile, []byte("secret-payload\n"), 0o600); err != nil {
			t.Fatalf("write secret.txt: %v", err)
		}
		if err := os.WriteFile(lockedFile, []byte("locked-payload\n"), 0o400); err != nil {
			t.Fatalf("write locked.txt: %v", err)
		}
		if err := os.Symlink("top.txt", filepath.Join(roDir, "link_top")); err != nil {
			t.Fatalf("symlink link_top: %v", err)
		}
		if err := os.Symlink("deep.txt", filepath.Join(deepDir, "link_deep")); err != nil {
			t.Fatalf("symlink link_deep: %v", err)
		}
		if err := os.Link(topFile, filepath.Join(deepDir, "hard_from_top.txt")); err != nil {
			t.Fatalf("hardlink hard_from_top: %v", err)
		}
		if err := os.Link(deepFile, filepath.Join(deepDir, "hard_local.txt")); err != nil {
			t.Fatalf("hardlink hard_local: %v", err)
		}

		if xattrSupported {
			for path, kv := range map[string]map[string]string{
				topFile:  {"user.topfile": "dG9w"},
				deepFile: {"user.deepfile": "ZGVlcA=="},
				roDir:    {"user.rodir": "cm9kaXI="},
				subDir:   {"user.rosub": "cm9zdWI="},
				deepDir:  {"user.rodeep": "cm9kZWVw"},
			} {
				if err := cas.WriteUserXattrs(path, kv); err != nil {
					t.Fatalf("set xattr on %s: %v", path, err)
				}
			}
		}

		for _, pair := range []struct {
			path string
			mode os.FileMode
		}{
			{deepDir, 0o555},
			{roChild, 0o555},
			{roDir, 0o555},
			{privRODir, 0o500},
			{privDir, 0o700},
		} {
			if err := os.Chmod(pair.path, pair.mode); err != nil {
				t.Fatalf("chmod %s: %v", pair.path, err)
			}
		}

		r1, err := store.Export(cas.ExportOptions{
			Store: store.Dir, Branch: "main", Base: src, ChunkKB: 64, Compress: "zstd",
		})
		if err != nil {
			t.Fatalf("export: %v", err)
		}
		r1Commit = r1.Commit

		out := filepath.Join(td, "out")
		if _, err := store.RestoreWithOptions(cas.RestoreOptions{Ref: r1.Commit, Out: out}); err != nil {
			t.Fatalf("restore: %v", err)
		}

		for rel, want := range map[string]string{
			"rodir/top.txt":               "top-payload\n",
			"rodir/rochild/child.txt":     "child-payload\n",
			"rodir/sub/deep/deep.txt":     "deep-payload\n",
			"rodir/sub/deep/readonly.txt": "ro-file-payload\n",
			"priv/secret.txt":             "secret-payload\n",
			"priv_ro/locked.txt":          "locked-payload\n",
		} {
			got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatalf("read restored %s: %v", rel, err)
			}
			if string(got) != want {
				t.Fatalf("%s content mismatch: got %q want %q", rel, got, want)
			}
		}

		if target, err := os.Readlink(filepath.Join(out, "rodir/link_top")); err != nil || target != "top.txt" {
			t.Fatalf("link_top mismatch: target=%q err=%v", target, err)
		}
		if target, err := os.Readlink(filepath.Join(out, "rodir/sub/deep/link_deep")); err != nil || target != "deep.txt" {
			t.Fatalf("link_deep mismatch: target=%q err=%v", target, err)
		}

		topInfo, err := os.Lstat(filepath.Join(out, "rodir/top.txt"))
		if err != nil {
			t.Fatalf("lstat restored top.txt: %v", err)
		}
		hardTopInfo, err := os.Lstat(filepath.Join(out, "rodir/sub/deep/hard_from_top.txt"))
		if err != nil {
			t.Fatalf("lstat restored hard_from_top.txt: %v", err)
		}
		if topInfo.Sys().(*syscall.Stat_t).Ino != hardTopInfo.Sys().(*syscall.Stat_t).Ino {
			t.Fatalf("cross-dir hardlink inode mismatch")
		}

		deepInfo, err := os.Lstat(filepath.Join(out, "rodir/sub/deep/deep.txt"))
		if err != nil {
			t.Fatalf("lstat restored deep.txt: %v", err)
		}
		hardLocalInfo, err := os.Lstat(filepath.Join(out, "rodir/sub/deep/hard_local.txt"))
		if err != nil {
			t.Fatalf("lstat restored hard_local.txt: %v", err)
		}
		if deepInfo.Sys().(*syscall.Stat_t).Ino != hardLocalInfo.Sys().(*syscall.Stat_t).Ino {
			t.Fatalf("local hardlink inode mismatch")
		}

		if xattrSupported {
			for rel, wantKey := range map[string][2]string{
				"rodir":                   {"user.rodir", "cm9kaXI="},
				"rodir/sub":               {"user.rosub", "cm9zdWI="},
				"rodir/sub/deep":          {"user.rodeep", "cm9kZWVw"},
				"rodir/top.txt":           {"user.topfile", "dG9w"},
				"rodir/sub/deep/deep.txt": {"user.deepfile", "ZGVlcA=="},
			} {
				gotX := cas.ReadUserXattrs(filepath.Join(out, filepath.FromSlash(rel)))
				if gotX[wantKey[0]] != wantKey[1] {
					t.Fatalf("xattr mismatch on %s: got %+v want %s=%s", rel, gotX, wantKey[0], wantKey[1])
				}
			}
		}

		for rel, wantMode := range map[string]os.FileMode{
			"rodir":          0o555,
			"rodir/rochild":  0o555,
			"rodir/sub":      0o755,
			"rodir/sub/deep": 0o555,
			"priv":           0o700,
			"priv_ro":        0o500,
		} {
			info, err := os.Lstat(filepath.Join(out, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatalf("lstat %s: %v", rel, err)
			}
			if info.Mode().Perm() != wantMode {
				t.Fatalf("mode mismatch on %s: got %04o want %04o", rel, info.Mode().Perm(), wantMode)
			}
		}
	})

	t.Run("mid-restore abort preserves private permissions", func(t *testing.T) {
		beforePacks := map[string]bool{}
		packEnts, err := os.ReadDir(filepath.Join(store.Dir, "packs"))
		if err != nil {
			t.Fatalf("readdir packs: %v", err)
		}
		for _, de := range packEnts {
			beforePacks[de.Name()] = true
		}

		srcFail := filepath.Join(td, "src_fail")
		for _, d := range []struct {
			path string
			mode os.FileMode
		}{
			{filepath.Join(srcFail, "priv"), 0o700},
			{filepath.Join(srcFail, "priv_ro"), 0o755},
			{filepath.Join(srcFail, "z_fail"), 0o755},
		} {
			if err := os.MkdirAll(d.path, d.mode); err != nil {
				t.Fatalf("mkdir %s: %v", d.path, err)
			}
		}
		for _, f := range []struct {
			path string
			data []byte
			mode os.FileMode
		}{
			{filepath.Join(srcFail, "priv/secret.txt"), []byte("secret-payload\n"), 0o600},
			{filepath.Join(srcFail, "priv_ro/locked.txt"), []byte("locked-payload\n"), 0o400},
			{filepath.Join(srcFail, "z_fail/bad.bin"), bytes.Repeat([]byte("Z"), 4096), 0o644},
		} {
			if err := os.WriteFile(f.path, f.data, f.mode); err != nil {
				t.Fatalf("write %s: %v", f.path, err)
			}
		}
		if err := os.Chmod(filepath.Join(srcFail, "priv_ro"), 0o500); err != nil {
			t.Fatalf("chmod srcFail priv_ro: %v", err)
		}

		r2, err := store.Export(cas.ExportOptions{
			Store: store.Dir, Branch: "failmid", Base: srcFail, Parent: r1Commit, ChunkKB: 64, Compress: "none",
		})
		if err != nil {
			t.Fatalf("export r2: %v", err)
		}
		packEntsAfter, err := os.ReadDir(filepath.Join(store.Dir, "packs"))
		if err != nil {
			t.Fatalf("readdir packs after: %v", err)
		}
		removed := 0
		for _, de := range packEntsAfter {
			if !beforePacks[de.Name()] {
				if err := os.Remove(filepath.Join(store.Dir, "packs", de.Name())); err != nil {
					t.Fatalf("remove pack %s: %v", de.Name(), err)
				}
				removed++
			}
		}
		if removed == 0 {
			t.Fatalf("expected second export to write a new pack")
		}

		outAbort := filepath.Join(td, "out_abort")
		if _, err := store.RestoreWithOptions(cas.RestoreOptions{Ref: r2.Commit, Out: outAbort}); err == nil {
			t.Fatalf("expected mid-restore failure when pack is missing")
		}
		for _, rel := range []string{"priv", "priv_ro"} {
			info, err := os.Lstat(filepath.Join(outAbort, rel))
			if err != nil {
				t.Fatalf("lstat aborted %s: %v", rel, err)
			}
			if info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("aborted %s widened permissions to group/other: %04o", rel, info.Mode().Perm())
			}
		}
	})

	t.Run("deepest-first ordering and special mode bits", func(t *testing.T) {
		specialCommit := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		specialMan := &cas.CommitManifest{
			Entries: map[string]cas.ManifestEntry{
				"noexec_parent": {
					Type:   "D",
					Mode:   0o600,
					Xattrs: map[string]string{"user.np": "bnA="},
				},
				"noexec_parent/sticky_ro": {
					Type:   "D",
					Mode:   0o1555,
					Xattrs: map[string]string{"user.sr": "c3I="},
				},
				"noexec_parent/sticky_ro/empty.txt": {
					Type: "F",
					Mode: 0o644,
					Size: 0,
				},
			},
		}
		manBytes, err := cas.EncodeManifestMJCM(specialMan)
		if err != nil {
			t.Fatalf("encode special manifest: %v", err)
		}
		if err := os.WriteFile(filepath.Join(store.Dir, "manifests", specialCommit+".json"), manBytes, 0o644); err != nil {
			t.Fatalf("write special manifest: %v", err)
		}

		outSpecial := filepath.Join(td, "out_special")
		if _, err := store.RestoreWithOptions(cas.RestoreOptions{Ref: specialCommit, Out: outSpecial}); err != nil {
			t.Fatalf("restore special manifest: %v", err)
		}
		npPath := filepath.Join(outSpecial, "noexec_parent")
		npInfo, err := os.Lstat(npPath)
		if err != nil {
			t.Fatalf("lstat noexec_parent: %v", err)
		}
		if npInfo.Mode().Perm() != 0o600 {
			t.Fatalf("noexec_parent mode mismatch: got %04o want 0600", npInfo.Mode().Perm())
		}
		if xattrSupported {
			if gotX := cas.ReadUserXattrs(npPath); gotX["user.np"] != "bnA=" {
				t.Fatalf("noexec_parent xattr mismatch: %+v", gotX)
			}
		}
		// Restore +x on parent so the test can inspect nested sticky_ro
		if err := os.Chmod(npPath, 0o700); err != nil {
			t.Fatalf("chmod noexec_parent for inspection: %v", err)
		}
		srPath := filepath.Join(npPath, "sticky_ro")
		srInfo, err := os.Lstat(srPath)
		if err != nil {
			t.Fatalf("lstat sticky_ro: %v", err)
		}
		if srInfo.Mode().Perm() != 0o555 || srInfo.Mode()&os.ModeSticky == 0 {
			t.Fatalf("sticky_ro mode mismatch: got %v (perm %04o), want sticky 0555", srInfo.Mode(), srInfo.Mode().Perm())
		}
		if xattrSupported {
			if gotX := cas.ReadUserXattrs(srPath); gotX["user.sr"] != "c3I=" {
				t.Fatalf("sticky_ro xattr mismatch: %+v", gotX)
			}
		}
		if empInfo, err := os.Lstat(filepath.Join(srPath, "empty.txt")); err != nil || empInfo.Size() != 0 {
			t.Fatalf("empty.txt mismatch: info=%v err=%v", empInfo, err)
		}
	})
}

func TestExportReanchorsSurvivingHardlinks(t *testing.T) {
	root := t.TempDir()
	store := cas.NewLocalCAS(filepath.Join(root, "store"))
	base, upper, out := filepath.Join(root, "base"), filepath.Join(root, "upper"), filepath.Join(root, "out")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(base, 0755))
	must(os.Mkdir(upper, 0755))
	a := filepath.Join(base, "a")
	must(os.WriteFile(a, []byte("original"), 0644))
	for _, name := range []string{"b", "c", "d", "e"} {
		must(os.Link(a, filepath.Join(base, name)))
	}
	parent, err := store.Export(cas.ExportOptions{Branch: "main", Base: base, ChunkKB: 64, Compress: "zstd"})
	must(err)
	must(os.WriteFile(filepath.Join(upper, ".wh.b"), nil, 0644))
	must(os.WriteFile(filepath.Join(upper, "c"), []byte("replacement"), 0644))
	rep, err := store.Export(cas.ExportOptions{Branch: "test", Upper: upper, Parent: parent.Commit, ExcludePaths: map[string]struct{}{"a": {}}, ChunkKB: 64, Compress: "zstd"})
	must(err)
	_, err = store.Restore(rep.Commit, out, "")
	must(err)
	for _, name := range []string{"a", "b"} {
		if _, err := os.Stat(filepath.Join(out, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s: %v", name, err)
		}
	}
	for name, want := range map[string]string{"c": "replacement", "d": "original", "e": "original"} {
		data, err := os.ReadFile(filepath.Join(out, name))
		must(err)
		if string(data) != want {
			t.Fatalf("%s = %q, expected %q", name, data, want)
		}
	}
	d, err := os.Stat(filepath.Join(out, "d"))
	must(err)
	e, err := os.Stat(filepath.Join(out, "e"))
	must(err)
	if !os.SameFile(d, e) {
		t.Fatal("surviving links were split")
	}
}
