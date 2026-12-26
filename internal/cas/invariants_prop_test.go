package cas

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeebo/blake3"
)

func TestPropXORDeltaRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x4d554a4f, 0x12345678))
	sizes := []int{0, 1, 2, 3, 4, 7, 16, 63, 64, 65, 1024, 4096}
	for i := range 200 {
		bLen := sizes[rng.IntN(len(sizes))]
		tLen := sizes[rng.IntN(len(sizes))]
		base := make([]byte, bLen)
		target := make([]byte, tLen)
		for j := range base {
			base[j] = byte(rng.IntN(256))
		}
		// Mix random edits with shared prefix/suffix bytes.
		copy(target, base[:min(bLen, tLen)])
		for j := range target {
			if rng.IntN(3) == 0 {
				target[j] = byte(rng.IntN(256))
			}
		}
		d := EncodeXORDelta(base, target)
		got, err := ApplyXORDelta(base, d)
		if err != nil {
			t.Fatalf("case %d (base=%d target=%d): ApplyXORDelta: %v", i, bLen, tLen, err)
		}
		if !bytes.Equal(got, target) {
			t.Fatalf("case %d: round-trip mismatch (base=%d target=%d)", i, bLen, tLen)
		}
	}
}

func TestPropValidateBranchAndPinID(t *testing.T) {
	badBranches := []string{"", ".", "..", "../escape", "a/../b", "/abs", "a/.tmp.x", ".tmp.pending", "lazy:abc", "a\x00b"}
	for _, b := range badBranches {
		if err := ValidateBranch(b); err == nil {
			t.Errorf("ValidateBranch(%q) expected error", b)
		}
	}
	goodBranches := []string{"main", "agent-01", "feature/sub", "v0.2.6"}
	for _, b := range goodBranches {
		if err := ValidateBranch(b); err != nil {
			t.Errorf("ValidateBranch(%q) unexpected error: %v", b, err)
		}
	}

	badPins := []string{"", ".", "..", "../refs/main", `..\refs\main`, "a/b", "a\\b", "bad\x00id", "bad\nid"}
	st := NewLocalCAS(t.TempDir())
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := st.Export(ExportOptions{Store: st.Dir, Branch: "main", Base: src, ChunkKB: 64, Compress: "zstd"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range badPins {
		if _, err := st.PinWithTTL("main", id, 0); err == nil {
			t.Errorf("PinWithTTL(%q) expected error", id)
		}
		if _, err := st.RenewPin(id, 0); err == nil {
			t.Errorf("RenewPin(%q) expected error", id)
		}
		if err := st.Unpin(id); err == nil {
			t.Errorf("Unpin(%q) expected error", id)
		}
	}
	// Ensure refs/main was never touched or deleted.
	resolved, err := st.ResolveRef("main")
	if err != nil || resolved != rep.Commit {
		t.Fatalf("main ref corrupted: got %q err=%v", resolved, err)
	}
}

func TestPropCompactRetainsRepackedPackWithOrphanDuplicate(t *testing.T) {
	st := NewLocalCAS(t.TempDir())
	if err := st.ensureDirs(); err != nil {
		t.Fatal(err)
	}
	// Construct pack A containing live chunk X and dead chunk Y (50%+ dead).
	chunkX := bytes.Repeat([]byte("live-chunk-x-"), 100)
	chunkY := bytes.Repeat([]byte("dead-chunk-y-"), 200)
	digX := blake3.Sum256(chunkX)
	digY := blake3.Sum256(chunkY)

	packABuf := append(append([]byte(nil), chunkX...), chunkY...)
	sumA := blake3.Sum256(packABuf)
	pidA := hex.EncodeToString(sumA[:16])

	// Orphan pack B contains ONLY chunkX, so its packID equals what repacking A produces.
	sumB := blake3.Sum256(chunkX)
	pidB := hex.EncodeToString(sumB[:16])

	if err := atomicWrite(filepath.Join(st.Dir, "packs", pidA+".pack"), packABuf); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(st.Dir, "packs", pidB+".pack"), chunkX); err != nil {
		t.Fatal(err)
	}

	idx := &StoreIndex{
		Chunks: map[Digest]ChunkLoc{
			digX: {PackID: pidA, Offset: 0, CompLen: uint32(len(chunkX)), RawLen: uint32(len(chunkX)), Compress: "none"},
			digY: {PackID: pidA, Offset: uint64(len(chunkX)), CompLen: uint32(len(chunkY)), RawLen: uint32(len(chunkY)), Compress: "none"},
		},
	}
	if err := st.saveIndex(idx); err != nil {
		t.Fatal(err)
	}

	man := &CommitManifest{
		Entries: map[string]ManifestEntry{
			"live.txt": {Type: "F", Mode: 0o100644, Size: uint64(len(chunkX)), Chunks: []Digest{digX}},
		},
	}
	manBytes, err := EncodeManifestMJCM(man)
	if err != nil {
		t.Fatal(err)
	}
	manSum := blake3.Sum256(manBytes)
	commit := hex.EncodeToString(manSum[:])
	if err := atomicWrite(filepath.Join(st.Dir, "manifests", commit+".json"), manBytes); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(st.Dir, "refs", "main"), []byte(commit)); err != nil {
		t.Fatal(err)
	}

	if _, err := st.Compact(0.5); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	out := filepath.Join(t.TempDir(), "restored")
	if _, err := st.RestoreWithOptions(RestoreOptions{Ref: "main", Out: out}); err != nil {
		t.Fatalf("Restore after compact lost live chunk: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(out, "live.txt"))
	if err != nil || !bytes.Equal(got, chunkX) {
		t.Fatalf("restored content mismatch: err=%v len=%d", err, len(got))
	}
}

func writeTestCommit(t *testing.T, st *LocalCAS, parents []string, entries map[string]ManifestEntry) string {
	t.Helper()
	if err := st.ensureDirs(); err != nil {
		t.Fatal(err)
	}
	man := &CommitManifest{
		Parents: parents,
		Entries: entries,
	}
	if len(parents) > 0 {
		man.Parent = parents[0]
	}
	b, err := EncodeManifestMJCM(man)
	if err != nil {
		t.Fatal(err)
	}
	sum := blake3.Sum256(b)
	h := hex.EncodeToString(sum[:])
	if err := atomicWrite(filepath.Join(st.Dir, "manifests", h+".json"), b); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestPropFindLCAAsymmetricDAG(t *testing.T) {
	st := NewLocalCAS(t.TempDir())
	// DAG: C -> D -> A, and B = merge(C, M) where M -> D.
	// Distance from B to C is 1, while distance from B to D is 2,
	// yet D is strictly newer than C and IS the true LCA.
	c := writeTestCommit(t, st, nil, map[string]ManifestEntry{"c": {Type: "F", Mode: 0o100644}})
	d := writeTestCommit(t, st, []string{c}, map[string]ManifestEntry{"c": {Type: "F", Mode: 0o100644}, "d": {Type: "F", Mode: 0o100644}})
	m := writeTestCommit(t, st, []string{d}, map[string]ManifestEntry{"c": {Type: "F", Mode: 0o100644}, "d": {Type: "F", Mode: 0o100644}, "m": {Type: "F", Mode: 0o100644}})
	a := writeTestCommit(t, st, []string{d}, map[string]ManifestEntry{"c": {Type: "F", Mode: 0o100644}, "d": {Type: "F", Mode: 0o100644}, "a": {Type: "F", Mode: 0o100644}})
	b := writeTestCommit(t, st, []string{c, m}, map[string]ManifestEntry{"c": {Type: "F", Mode: 0o100644}, "d": {Type: "F", Mode: 0o100644}, "m": {Type: "F", Mode: 0o100644}, "b": {Type: "F", Mode: 0o100644}})

	lcaAB, err := st.FindLCA(a, b)
	if err != nil {
		t.Fatal(err)
	}
	lcaBA, err := st.FindLCA(b, a)
	if err != nil {
		t.Fatal(err)
	}
	if lcaAB != d || lcaBA != d {
		t.Fatalf("expected true LCA D=%s, got FindLCA(a,b)=%s FindLCA(b,a)=%s (C=%s)", d, lcaAB, lcaBA, c)
	}
}

func TestPropMergeFileDirConflictAndCommutativity(t *testing.T) {
	st := NewLocalCAS(t.TempDir())
	base := writeTestCommit(t, st, nil, map[string]ManifestEntry{})
	oursFile := writeTestCommit(t, st, []string{base}, map[string]ManifestEntry{
		"foo": {Type: "F", Mode: 0o100644, Size: 1},
	})
	theirsDir := writeTestCommit(t, st, []string{base}, map[string]ManifestEntry{
		"foo":     {Type: "D", Mode: 0o040755},
		"foo/bar": {Type: "F", Mode: 0o100644, Size: 2},
	})
	if err := atomicWrite(filepath.Join(st.Dir, "refs", "ours"), []byte(oursFile)); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(st.Dir, "refs", "theirs"), []byte(theirsDir)); err != nil {
		t.Fatal(err)
	}

	// fail policy must reject impossible POSIX tree.
	rep, err := st.Merge("ours", "theirs", "fail")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Merged || len(rep.Conflicts) == 0 {
		t.Fatalf("expected file/dir conflict under policy=fail, got %+v", rep)
	}

	// ours policy keeps file foo and drops foo/bar.
	repOurs, err := st.Merge("ours", "theirs", "ours")
	if err != nil || !repOurs.Merged {
		t.Fatalf("ours merge failed: %+v err=%v", repOurs, err)
	}
	mOurs, err := st.loadManifest(repOurs.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasDesc := mOurs.Entries["foo/bar"]; hasDesc || mOurs.Entries["foo"].Type != "F" {
		t.Fatalf("invalid POSIX tree for policy=ours: %+v", mOurs.Entries)
	}

	// Reset ours and verify theirs policy keeps foo/bar and dir foo.
	if err := atomicWrite(filepath.Join(st.Dir, "refs", "ours2"), []byte(oursFile)); err != nil {
		t.Fatal(err)
	}
	repTheirs, err := st.Merge("ours2", "theirs", "theirs")
	if err != nil || !repTheirs.Merged {
		t.Fatalf("theirs merge failed: %+v err=%v", repTheirs, err)
	}
	mTheirs, err := st.loadManifest(repTheirs.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasDesc := mTheirs.Entries["foo/bar"]; !hasDesc || mTheirs.Entries["foo"].Type != "D" {
		t.Fatalf("invalid POSIX tree for policy=theirs: %+v", mTheirs.Entries)
	}

	// Disjoint edits commute and nil vs empty slice/map are equal.
	e1 := ManifestEntry{Type: "F", Mode: 0o100644, Size: 3, Chunks: nil, Extents: nil, Xattrs: nil}
	e2 := ManifestEntry{Type: "F", Mode: 0o100644, Size: 3, Chunks: []Digest{}, Extents: []DataExtent{}, Xattrs: map[string]string{}}
	if !entriesEqual(e1, e2, true, true) {
		t.Fatalf("expected nil and empty Chunks/Extents/Xattrs to be equal")
	}

	disA := writeTestCommit(t, st, []string{base}, map[string]ManifestEntry{"alpha.txt": e1})
	disB := writeTestCommit(t, st, []string{base}, map[string]ManifestEntry{"beta.txt": e2})
	_ = atomicWrite(filepath.Join(st.Dir, "refs", "dA"), []byte(disA))
	_ = atomicWrite(filepath.Join(st.Dir, "refs", "dB"), []byte(disB))
	rAB, err := st.Merge("dA", "dB", "fail")
	if err != nil || !rAB.Merged {
		t.Fatalf("dA<-dB failed: %+v %v", rAB, err)
	}
	_ = atomicWrite(filepath.Join(st.Dir, "refs", "dA2"), []byte(disA))
	rBA, err := st.Merge("dB", "dA2", "fail")
	if err != nil || !rBA.Merged {
		t.Fatalf("dB<-dA failed: %+v %v", rBA, err)
	}
	mAB, _ := st.loadManifest(rAB.Commit)
	mBA, _ := st.loadManifest(rBA.Commit)
	if len(mAB.Entries) != 2 || len(mBA.Entries) != 2 {
		t.Fatalf("commutativity violated: %+v vs %+v", mAB.Entries, mBA.Entries)
	}
}

func TestPropRestoreReadOnlyDirModes(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x1337, 0xbeef))
	for trial := range 10 {
		td := t.TempDir()
		src := filepath.Join(td, "src")
		st := NewLocalCAS(filepath.Join(td, "store"))
		var roDirs []string
		wantModes := make(map[string]os.FileMode)
		for d := range 5 {
			dir := filepath.Join(src, fmt.Sprintf("d%d", d))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for f := range 3 {
				p := filepath.Join(dir, fmt.Sprintf("f%d", f))
				if err := os.WriteFile(p, []byte(fmt.Sprintf("t%d-d%d-f%d", trial, d, f)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			mode := os.FileMode(0o755)
			if rng.IntN(2) == 0 {
				mode = 0o555
				roDirs = append(roDirs, dir)
			}
			wantModes[fmt.Sprintf("d%d", d)] = mode
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			for _, d := range roDirs {
				_ = os.Chmod(d, 0o755)
			}
		})
		rep, err := st.Export(ExportOptions{Store: st.Dir, Branch: "main", Base: src, ChunkKB: 64, Compress: "zstd"})
		if err != nil {
			t.Fatalf("trial %d export: %v", trial, err)
		}
		out := filepath.Join(td, "out")
		t.Cleanup(func() {
			for name := range wantModes {
				_ = os.Chmod(filepath.Join(out, name), 0o755)
			}
		})
		if _, err := st.RestoreWithOptions(RestoreOptions{Ref: rep.Commit, Out: out}); err != nil {
			t.Fatalf("trial %d restore: %v", trial, err)
		}
		for name, want := range wantModes {
			info, err := os.Stat(filepath.Join(out, name))
			if err != nil {
				t.Fatalf("trial %d stat %s: %v", trial, name, err)
			}
			if got := info.Mode().Perm(); got != want {
				t.Fatalf("trial %d dir %s mode=%04o want=%04o", trial, name, got, want)
			}
		}
	}
}
