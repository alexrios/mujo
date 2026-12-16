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
