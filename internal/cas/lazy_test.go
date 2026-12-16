package cas_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"mujo/internal/cas"
	"mujo/internal/overlay"
)

func TestInitLazyPromoteAndCompact(t *testing.T) {
	td := t.TempDir()
	storeDir := filepath.Join(td, "store")
	src := filepath.Join(td, "src")
	_ = os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello lazy\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("nested lazy\n"), 0o644)

	st := cas.NewLocalCAS(storeDir)
	lrep, err := st.InitLazy(src, "main")
	if errors.Is(err, overlay.ErrCoWUnsupported) {
		// On non-CoW Linux filesystems (ext4/tmpfs), InitLazy must fail clearly instructing normal init.
		if err.Error() == "" {
			t.Fatalf("empty error on ErrCoWUnsupported")
		}
		return
	}
	if err != nil {
		t.Fatalf("InitLazy failed: %v", err)
	}
	if !lrep.Lazy || !cas.IsLazyRef(lrep.Commit) {
		t.Fatalf("expected lazy ref, got %+v", lrep)
	}

	// Verify zero CAS packs and zero manifests were created by InitLazy.
	if packs, _ := os.ReadDir(filepath.Join(storeDir, "packs")); len(packs) != 0 {
		t.Fatalf("InitLazy must not write packs, found %d", len(packs))
	}
	if mans, _ := os.ReadDir(filepath.Join(storeDir, "manifests")); len(mans) != 0 {
		t.Fatalf("InitLazy must not write manifests, found %d", len(mans))
	}

	// Mutating src after InitLazy must not affect the CoW lazy snapshot.
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("host mutated\n"), 0o644)
	if b, err := os.ReadFile(filepath.Join(lrep.LazyDir, "a.txt")); err != nil || string(b) != "hello lazy\n" {
		t.Fatalf("lazy snapshot mutated by src write: %q %v", b, err)
	}

	// Compact while main is still unpromoted must keep lazy snapshot.
	cr0, err := st.Compact(0.5)
	if err != nil {
		t.Fatalf("compact unpromoted: %v", err)
	}
	if cr0.LazySnapshotsDeleted != 0 {
		t.Fatalf("unpromoted lazy snapshot must not be deleted, got %+v", cr0)
	}

	// ResolveForkBase registers two workspaces without Restore or CAS packing.
	ws1 := filepath.Join(td, "ws1")
	ws2 := filepath.Join(td, "ws2")
	_ = os.MkdirAll(ws1, 0o755)
	_ = os.MkdirAll(ws2, 0o755)
	_ = os.WriteFile(filepath.Join(ws1, "ws.json"), []byte(`{}`), 0o644)
	_ = os.WriteFile(filepath.Join(ws2, "ws.json"), []byte(`{}`), 0o644)

	p1, dir1, marker1, err := st.ResolveForkBase("main", ws1)
	if err != nil || marker1 == nil || dir1 != lrep.LazyDir || p1 != lrep.Commit {
		t.Fatalf("ResolveForkBase ws1 unexpected: p=%q dir=%q lazy=%v err=%v", p1, dir1, marker1, err)
	}
	p2, dir2, marker2, err := st.ResolveForkBase("main", ws2)
	if err != nil || marker2 == nil || dir2 != lrep.LazyDir || p2 != lrep.Commit {
		t.Fatalf("ResolveForkBase ws2 unexpected: p=%q dir=%q lazy=%v err=%v", p2, dir2, marker2, err)
	}

	// Export upper for branch b1 using lazy parent -> promotes main ONCE to real commit.
	up1 := filepath.Join(td, "up1")
	_ = os.MkdirAll(up1, 0o755)
	_ = os.WriteFile(filepath.Join(up1, "a.txt"), []byte("from b1\n"), 0o644)
	exp1, err := st.Export(cas.ExportOptions{
		Store: storeDir, Branch: "b1", Upper: up1, Parent: p1,
	})
	if err != nil {
		t.Fatalf("export b1 from lazy parent: %v", err)
	}

	// main ref must now be promoted to a real commit hash (not lazy:...).
	mainHead, err := st.ResolveRef("main")
	if err != nil || cas.IsLazyRef(mainHead) {
		t.Fatalf("expected main to be promoted to real commit, got %q (err=%v)", mainHead, err)
	}

	// Export upper for branch b2 using same lazy parent -> reuses promoted mainHead without re-packing!
	up2 := filepath.Join(td, "up2")
	_ = os.MkdirAll(filepath.Join(up2, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(up2, "sub", "b.txt"), []byte("from b2\n"), 0o644)
	exp2, err := st.Export(cas.ExportOptions{
		Store: storeDir, Branch: "b2", Upper: up2, Parent: p2,
	})
	if err != nil {
		t.Fatalf("export b2 from lazy parent: %v", err)
	}

	// b1 and b2 must share LCA == mainHead and 3-way merge cleanly.
	mrep, err := st.Merge("b1", "b2", "fail")
	if err != nil || !mrep.Merged || mrep.LCA != mainHead {
		t.Fatalf("expected clean 3-way merge with LCA=%s, got %+v err=%v", mainHead, mrep, err)
	}
	_ = exp1
	_ = exp2

	// Compact while ws1 & ws2 are still active must keep lazy snapshot dir.
	cr1, err := st.Compact(0.5)
	if err != nil {
		t.Fatalf("compact with active ws: %v", err)
	}
	if cr1.LazySnapshotsDeleted != 0 {
		t.Fatalf("active workspaces must protect lazy snapshot, got %+v", cr1)
	}

	// Unregister workspaces -> Compact reclaims promoted lazy snapshot dir!
	marker1.Close()
	if err := os.Remove(filepath.Join(ws1, "ws.json")); err != nil {
		t.Fatal(err)
	}
	marker2.Close()
	if err := os.Remove(filepath.Join(ws2, "ws.json")); err != nil {
		t.Fatal(err)
	}
	cr2, err := st.Compact(0.5)
	if err != nil {
		t.Fatalf("compact after unregister: %v", err)
	}
	if cr2.LazySnapshotsDeleted != 1 {
		t.Fatalf("expected 1 lazy snapshot deleted, got %+v", cr2)
	}
	if _, err := os.Lstat(lrep.LazyDir); !os.IsNotExist(err) {
		t.Fatalf("expected lazy dir removed by compact, lstat err=%v", err)
	}

	// Test on-demand promotion via Restore, Pin, and Merge on fresh lazy branches.
	src2 := filepath.Join(td, "src2")
	_ = os.MkdirAll(src2, 0o755)
	_ = os.WriteFile(filepath.Join(src2, "r.txt"), []byte("restore-lazy\n"), 0o644)

	lrRestore, err := st.InitLazy(src2, "lazy-restore")
	if err != nil {
		t.Fatalf("InitLazy lazy-restore: %v", err)
	}
	outRestore := filepath.Join(td, "out_restore")
	if _, err := st.Restore("lazy-restore", outRestore, ""); err != nil {
		t.Fatalf("Restore lazy-restore: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(outRestore, "r.txt")); string(b) != "restore-lazy\n" {
		t.Fatalf("restored r.txt mismatch: %q", b)
	}
	if refNow, _ := st.ResolveRef("lazy-restore"); cas.IsLazyRef(refNow) {
		t.Fatalf("expected Restore to promote lazy-restore ref, still %q", refNow)
	}
	_ = lrRestore

	if _, err := st.InitLazy(src2, "lazy-pin"); err != nil {
		t.Fatalf("InitLazy lazy-pin: %v", err)
	}
	pinRec, err := st.Pin("lazy-pin", "pin1")
	if err != nil || cas.IsLazyRef(pinRec.Commit) {
		t.Fatalf("expected Pin to promote lazy-pin, got %+v err=%v", pinRec, err)
	}
	_ = st.Unpin("pin1")

	if _, err := st.InitLazy(src2, "lazy-merge-a"); err != nil {
		t.Fatalf("InitLazy lazy-merge-a: %v", err)
	}
	if _, err := st.InitLazy(src2, "lazy-merge-b"); err != nil {
		t.Fatalf("InitLazy lazy-merge-b: %v", err)
	}
	mrLazy, err := st.Merge("lazy-merge-a", "lazy-merge-b", "fail")
	if err != nil || !mrLazy.Merged {
		t.Fatalf("expected Merge on lazy branches to promote and succeed, got %+v err=%v", mrLazy, err)
	}
	if refA, _ := st.ResolveRef("lazy-merge-a"); cas.IsLazyRef(refA) {
		t.Fatalf("expected lazy-merge-a promoted, still %q", refA)
	}
}

func TestInitLazyNestedBranchCompactProtectionAndConflictAndEncryption(t *testing.T) {
	td := t.TempDir()
	storeDir := filepath.Join(td, "store")
	src := filepath.Join(td, "src")
	_ = os.MkdirAll(src, 0o755)
	origPayload := bytes.Repeat([]byte("ORIGINAL-LAZY-PAYLOAD-0123456789\n"), 4096)
	_ = os.WriteFile(filepath.Join(src, "big.bin"), origPayload, 0o644)
	_ = os.WriteFile(filepath.Join(src, "side.txt"), []byte("side0\n"), 0o644)

	st := cas.NewLocalCAS(storeDir)
	lr, err := st.InitLazy(src, "feature/a")
	if errors.Is(err, overlay.ErrCoWUnsupported) {
		t.Skipf("CoW unsupported: %v", err)
	}
	if err != nil {
		t.Fatalf("InitLazy feature/a: %v", err)
	}

	// 1) Compact while nested branch feature/a is unpromoted must NOT delete lazy dir.
	cr0, err := st.Compact(0.5)
	if err != nil || cr0.LazySnapshotsDeleted != 0 {
		t.Fatalf("compact deleted live nested lazy branch: %+v err=%v", cr0, err)
	}

	// 2) Conflict check MUST reject BEFORE promoting (zero packs/refs mutated).
	upBad := filepath.Join(td, "up_bad")
	_ = os.MkdirAll(upBad, 0o755)
	_ = os.WriteFile(filepath.Join(upBad, "side.txt"), []byte("bad\n"), 0o644)
	if _, err := st.Export(cas.ExportOptions{
		Store: storeDir, Branch: "feature/a", Upper: upBad, Parent: "deadbeef",
	}); err == nil {
		t.Fatalf("expected parent conflict error on feature/a")
	}
	if refStill, _ := st.ResolveRef("feature/a"); !cas.IsLazyRef(refStill) {
		t.Fatalf("conflict export must not promote feature/a, ref is now %q", refStill)
	}
	if packs, _ := os.ReadDir(filepath.Join(storeDir, "packs")); len(packs) != 0 {
		t.Fatalf("conflict export must not write packs, found %d", len(packs))
	}

	// 3) Fork ws1 & ws2 from nested branch feature/a.
	ws1 := filepath.Join(td, "ws1")
	ws2 := filepath.Join(td, "ws2")
	_ = os.MkdirAll(ws1, 0o755)
	_ = os.MkdirAll(ws2, 0o755)
	_ = os.WriteFile(filepath.Join(ws1, "ws.json"), []byte(`{}`), 0o644)
	_ = os.WriteFile(filepath.Join(ws2, "ws.json"), []byte(`{}`), 0o644)

	p1, _, marker1, err := st.ResolveForkBase("feature/a", ws1)
	if err != nil || marker1 == nil {
		t.Fatalf("ResolveForkBase ws1: %v %v", marker1, err)
	}
	p2, _, marker2, err := st.ResolveForkBase("feature/a", ws2)
	if err != nil || marker2 == nil {
		t.Fatalf("ResolveForkBase ws2: %v %v", marker2, err)
	}

	if _, _, _, err := st.ResolveForkBase("feature/a", ws2); err == nil {
		t.Fatal("retry replaced live marker")
	}
	// ws1 replaces big.bin completely and commits to feature/a (moving feature/a: lazy -> C0 -> C1).
	up1 := filepath.Join(td, "up1")
	_ = os.MkdirAll(up1, 0o755)
	_ = os.WriteFile(filepath.Join(up1, "big.bin"), bytes.Repeat([]byte("REPLACED-BY-WS1-9876543210\n"), 4096), 0o644)
	_ = os.WriteFile(filepath.Join(up1, "side.txt"), []byte("ws1-side\n"), 0o644)
	if _, err := st.Export(cas.ExportOptions{
		Store: storeDir, Branch: "feature/a", Upper: up1, Parent: p1, Compress: "none",
	}); err != nil {
		t.Fatalf("ws1 commit to feature/a: %v", err)
	}

	// Nested branch feature/a must now point to a real commit hash, not lazy:<id>.
	if headNow, err := st.ResolveRef("feature/a"); err != nil || cas.IsLazyRef(headNow) {
		t.Fatalf("expected feature/a promoted to real commit, got %q (err=%v)", headNow, err)
	}

	// Compact runs while ws2 is STILL active: must NOT GC C0's pack/chunks!
	crMid, err := st.Compact(0.5)
	if err != nil {
		t.Fatalf("compact mid-flight: %v", err)
	}
	if crMid.LazySnapshotsDeleted != 0 {
		t.Fatalf("compact deleted lazy dir while ws2 active: %+v", crMid)
	}

	// ws2 modifies only side.txt (inheriting big.bin from C0) and commits to feature/b.
	up2 := filepath.Join(td, "up2")
	_ = os.MkdirAll(up2, 0o755)
	_ = os.WriteFile(filepath.Join(up2, "side.txt"), []byte("ws2-side\n"), 0o644)
	if _, err := st.Export(cas.ExportOptions{
		Store: storeDir, Branch: "feature/b", Upper: up2, Parent: p2, Compress: "none",
	}); err != nil {
		t.Fatalf("ws2 commit to feature/b: %v", err)
	}

	// Restoring feature/b must succeed with intact origPayload from C0 (proving compact didn't GC C0)!
	outB := filepath.Join(td, "out_b")
	if _, err := st.Restore("feature/b", outB, ""); err != nil {
		t.Fatalf("restore feature/b failed (C0 chunks GC'd?): %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(outB, "big.bin")); !bytes.Equal(got, origPayload) {
		t.Fatalf("feature/b big.bin mismatch")
	}
	if got, _ := os.ReadFile(filepath.Join(outB, "side.txt")); string(got) != "ws2-side\n" {
		t.Fatalf("feature/b side.txt mismatch: %q", got)
	}

	// Unregister workspaces -> compact deletes lazy/<id> dir, while raw lazy:<id> stays resolvable via .promoted!
	marker1.Close()
	if err := os.Remove(filepath.Join(ws1, "ws.json")); err != nil {
		t.Fatal(err)
	}
	marker2.Close()
	if err := os.Remove(filepath.Join(ws2, "ws.json")); err != nil {
		t.Fatal(err)
	}
	crAfter, err := st.Compact(0.5)
	if err != nil || crAfter.LazySnapshotsDeleted != 1 {
		t.Fatalf("expected 1 lazy dir deleted after unregister, got %+v err=%v", crAfter, err)
	}
	if resolved, err := st.ResolveRef(lr.Commit); err != nil || cas.IsLazyRef(resolved) {
		t.Fatalf("expected raw %s to remain resolvable via .promoted, got %q err=%v", lr.Commit, resolved, err)
	}

	// 4) MUJO_ENCRYPT_KEY must be honored during lazy promotion.
	encStoreDir := filepath.Join(td, "enc_store")
	t.Setenv("MUJO_ENCRYPT_KEY", "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	encSt := cas.NewLocalCAS(encStoreDir)
	if _, err := encSt.InitLazy(src, "enc-main"); err != nil {
		t.Fatalf("InitLazy enc-main: %v", err)
	}
	if _, err := encSt.Pin("enc-main", "p-enc"); err != nil {
		t.Fatalf("Pin enc-main: %v", err)
	}
	encPacks, _ := os.ReadDir(filepath.Join(encStoreDir, "packs"))
	if len(encPacks) == 0 {
		t.Fatalf("expected encrypted pack after promotion")
	}
	packBytes, _ := os.ReadFile(filepath.Join(encStoreDir, "packs", encPacks[0].Name()))
	if !cas.IsEncryptedPack(packBytes) {
		t.Fatalf("expected promoted pack to be encrypted (MJCE\\x01) when MUJO_ENCRYPT_KEY is set")
	}
}

func TestInvalidLazyBranchAndNestedStore(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(root, "store")
	for _, branch := range []string{"../escape", "x/../../escape", "a/../b", ".", "a/.tmp.pending", "lazy:reserved"} {
		if _, err := cas.NewLocalCAS(store).InitLazy(src, branch); err == nil {
			t.Fatalf("invalid branch %q accepted", branch)
		}
	}
	if _, err := os.Stat(store); !os.IsNotExist(err) {
		t.Fatalf("unexpected store: %v", err)
	}
	if _, err := cas.NewLocalCAS(filepath.Join(src, "nested")).InitLazy(src, "main"); err == nil {
		t.Fatal("accepted nested store")
	}
	if entries, err := os.ReadDir(src); err != nil || len(entries) != 0 {
		t.Fatalf("source changed: %v %v", entries, err)
	}
}

func TestLazyForkRegistrationLifetime(t *testing.T) {
	root := t.TempDir()
	st := cas.NewLocalCAS(root)
	id := "0123456789abcdef0123456789abcdef"
	dir := st.LazyDir(id)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(root, "ws")
	_, _, marker, err := st.ResolveForkBase("lazy:"+id, ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.ResolveForkBase("lazy:"+id, ws); err == nil {
		t.Fatal("duplicate registration")
	}
	if r, err := st.Compact(0.5); err != nil || r.LazySnapshotsDeleted != 0 {
		t.Fatalf("in-flight snapshot collected: %+v %v", r, err)
	}
	if err := marker.Close(); err != nil {
		t.Fatal(err)
	}
	if r, err := st.Compact(0.5); err != nil || r.LazySnapshotsDeleted != 1 {
		t.Fatalf("abandoned snapshot not collected: %+v %v", r, err)
	}
}

func TestCompactPreservesLegacyTemporaryBranch(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	st := cas.NewLocalCAS(filepath.Join(root, "store"))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(src, 0755))
	must(os.WriteFile(filepath.Join(src, "file"), []byte("unique"), 0644))
	const legacy = "nested/.tmp.trial"
	rep, err := st.Export(cas.ExportOptions{Branch: "nested/main", Base: src})
	must(err)
	// Simulate a v0.2.4 store whose only reference uses the reserved prefix.
	refs := filepath.Join(st.Dir, "refs")
	must(os.Rename(filepath.Join(refs, "nested/main"), filepath.Join(refs, legacy)))
	must(os.WriteFile(filepath.Join(refs, ".tmp.partial"), []byte("ab"), 0644))
	branches, err := st.Branches()
	must(err)
	if len(branches) != 1 || branches[legacy] != rep.Commit {
		t.Fatalf("branches: %v", branches)
	}
	_, err = st.Compact(0.5)
	must(err)
	out := filepath.Join(root, "out")
	_, err = st.Restore(legacy, out, "")
	must(err)
	data, err := os.ReadFile(filepath.Join(out, "file"))
	must(err)
	if string(data) != "unique" {
		t.Fatalf("restored %q", data)
	}
	for _, name := range []string{legacy, ".tmp.trial", "../escape", "lazy:invalid"} {
		if _, err := st.Export(cas.ExportOptions{Branch: name, Base: src}); err == nil {
			t.Fatalf("export accepted %q", name)
		}
		if _, err := st.Merge(name, legacy, "ours"); err == nil {
			t.Fatalf("merge accepted %q", name)
		}
	}
}
