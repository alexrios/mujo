package cas

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/zeebo/blake3"
	"golang.org/x/sys/unix"
)

func TestNeonUpperDirReplacedByFileAndSymlink(t *testing.T) {
	td := t.TempDir()
	st := NewLocalCAS(filepath.Join(td, "store"))
	base := filepath.Join(td, "base")
	if err := os.MkdirAll(filepath.Join(base, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "d", "x.txt"), []byte("old-child"), 0o644); err != nil {
		t.Fatal(err)
	}
	repBase, err := st.Export(ExportOptions{Store: st.Dir, Branch: "main", Base: base, ChunkKB: 64, Compress: "zstd"})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate Linux OverlayFS replacing dir `d` with a regular file (whiteout overwritten).
	upperFile := filepath.Join(td, "upper_file")
	if err := os.MkdirAll(upperFile, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upperFile, "d"), []byte("now-a-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	repFile, err := st.Export(ExportOptions{Store: st.Dir, Branch: "to-file", Upper: upperFile, Parent: repBase.Commit, ChunkKB: 64, Compress: "zstd"})
	if err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(td, "out_file")
	if _, err := st.RestoreWithOptions(RestoreOptions{Ref: repFile.Commit, Out: outFile}); err != nil {
		t.Fatalf("restore dir->file failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(outFile, "d"))
	if err != nil || string(got) != "now-a-file" {
		t.Fatalf("unexpected d content: %q %v", got, err)
	}

	// Simulate Linux OverlayFS replacing dir `d` with a symlink to an external dir.
	victim := filepath.Join(td, "victim")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	upperLink := filepath.Join(td, "upper_link")
	if err := os.MkdirAll(upperLink, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(upperLink, "d")); err != nil {
		t.Fatal(err)
	}
	repLink, err := st.Export(ExportOptions{Store: st.Dir, Branch: "to-link", Upper: upperLink, Parent: repBase.Commit, ChunkKB: 64, Compress: "zstd"})
	if err != nil {
		t.Fatal(err)
	}
	outLink := filepath.Join(td, "out_link")
	if _, err := st.RestoreWithOptions(RestoreOptions{Ref: repLink.Commit, Out: outLink}); err != nil {
		t.Fatalf("restore dir->symlink failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(victim, "x.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink escape wrote x.txt into victim dir!")
	}
}

func TestNeonMergeHardlinkReanchor(t *testing.T) {
	st := NewLocalCAS(t.TempDir())
	data := []byte("shared-content-c1")
	dig := blake3.Sum256(data)
	pid := hex.EncodeToString(dig[:16])
	if err := st.ensureDirs(); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(st.Dir, "packs", pid+".pack"), data); err != nil {
		t.Fatal(err)
	}
	if err := st.saveIndex(&StoreIndex{
		Chunks: map[Digest]ChunkLoc{
			dig: {PackID: pid, Offset: 0, CompLen: uint32(len(data)), RawLen: uint32(len(data)), Compress: "none"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	anchor := ManifestEntry{Type: "F", Mode: 0o644, Size: uint64(len(data)), Chunks: []Digest{dig}}
	link := ManifestEntry{Type: "F", Mode: 0o644, Size: uint64(len(data)), HardlinkTo: "a"}

	base := writeTestCommit(t, st, nil, map[string]ManifestEntry{"a": anchor, "b": link})
	// ours deleted `a` (promoting `b` to anchor)
	ours := writeTestCommit(t, st, []string{base}, map[string]ManifestEntry{"b": anchor})
	// theirs added `c -> a`
	theirs := writeTestCommit(t, st, []string{base}, map[string]ManifestEntry{"a": anchor, "b": link, "c": link})

	if err := atomicWrite(filepath.Join(st.Dir, "refs", "ours"), []byte(ours)); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(st.Dir, "refs", "theirs"), []byte(theirs)); err != nil {
		t.Fatal(err)
	}

	rep, err := st.Merge("ours", "theirs", "fail")
	if err != nil || !rep.Merged {
		t.Fatalf("expected clean merge, got %+v err=%v", rep, err)
	}
	out := filepath.Join(t.TempDir(), "out")
	if _, err := st.RestoreWithOptions(RestoreOptions{Ref: rep.Commit, Out: out}); err != nil {
		t.Fatalf("restore after hardlink merge failed: %v", err)
	}
	gotC, err := os.ReadFile(filepath.Join(out, "c"))
	if err != nil || !bytes.Equal(gotC, data) {
		t.Fatalf("unexpected c content: %q err=%v", gotC, err)
	}
}

func TestNeonMergeFileDirPreservesWinningDirEntry(t *testing.T) {
	st := NewLocalCAS(t.TempDir())
	base := writeTestCommit(t, st, nil, map[string]ManifestEntry{
		"a":     {Type: "D", Mode: 0o700, Xattrs: map[string]string{"user.k": "v"}},
		"a/old": {Type: "F", Mode: 0o644},
	})
	ours := writeTestCommit(t, st, []string{base}, map[string]ManifestEntry{
		"a": {Type: "F", Mode: 0o644},
	})
	theirs := writeTestCommit(t, st, []string{base}, map[string]ManifestEntry{
		"a":     {Type: "D", Mode: 0o700, Xattrs: map[string]string{"user.k": "v"}},
		"a/old": {Type: "F", Mode: 0o644},
		"a/new": {Type: "F", Mode: 0o644},
	})
	_ = atomicWrite(filepath.Join(st.Dir, "refs", "ours"), []byte(ours))
	_ = atomicWrite(filepath.Join(st.Dir, "refs", "theirs"), []byte(theirs))

	rep, err := st.Merge("ours", "theirs", "theirs")
	if err != nil || !rep.Merged {
		t.Fatalf("merge failed: %+v err=%v", rep, err)
	}
	m, err := st.loadManifest(rep.Commit)
	if err != nil {
		t.Fatal(err)
	}
	dirEnt, ok := m.Entries["a"]
	if !ok || dirEnt.Type != "D" || dirEnt.Mode != 0o700 || dirEnt.Xattrs["user.k"] != "v" {
		t.Fatalf("lost winning dir metadata: %+v", dirEnt)
	}
}

func TestNeonPathTraversalRejected(t *testing.T) {
	td := t.TempDir()
	st := NewLocalCAS(filepath.Join(td, "store"))
	if err := st.ensureDirs(); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(td, "secret.txt")
	if err := os.WriteFile(secret, []byte("top-secret-value"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveRef("../secret.txt"); err == nil || strings.Contains(err.Error(), "top-secret-value") {
		t.Fatalf("ResolveRef traversal leaked secret or succeeded: %v", err)
	}
	if _, err := st.loadManifest("../secret"); err == nil {
		t.Fatalf("loadManifest accepted traversal path")
	}

	// Crafted manifest with escaping path must fail RestoreWithOptions.
	evil := writeTestCommit(t, st, nil, map[string]ManifestEntry{
		"../../pwned": {Type: "F", Mode: 0o644},
	})
	out := filepath.Join(td, "out")
	if _, err := st.RestoreWithOptions(RestoreOptions{Ref: evil, Out: out}); err == nil {
		t.Fatalf("RestoreWithOptions allowed escaping manifest path")
	}

	// Crafted manifest with symlink ancestor + descendant must fail RestoreWithOptions.
	symEvil := writeTestCommit(t, st, nil, map[string]ManifestEntry{
		"d":     {Type: "L", Target: td},
		"d/bad": {Type: "F", Mode: 0o644},
	})
	if _, err := st.RestoreWithOptions(RestoreOptions{Ref: symEvil, Out: out}); err == nil {
		t.Fatalf("RestoreWithOptions allowed symlink ancestor + descendant")
	}
}

func TestNeonAllHoleSparseFilePreservesSize(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("sparse SEEK_DATA test targets Linux")
	}
	td := t.TempDir()
	src := filepath.Join(td, "src")
	st := NewLocalCAS(filepath.Join(td, "store"))
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	const wantSize = 1024 * 1024
	f, err := os.Create(filepath.Join(src, "hole.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(wantSize); err != nil {
		t.Fatal(err)
	}
	f.Close()

	rep, err := st.Export(ExportOptions{Store: st.Dir, Branch: "main", Base: src, ChunkKB: 64, Compress: "zstd"})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(td, "out")
	if _, err := st.RestoreWithOptions(RestoreOptions{Ref: rep.Commit, Out: out}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(out, "hole.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != wantSize {
		t.Fatalf("all-hole sparse file size=%d, want=%d", info.Size(), wantSize)
	}
}

func TestNeonManifestDecoderOverflowAndBounds(t *testing.T) {
	enc, _ := zstd.NewWriter(nil)
	defer enc.Close()

	wrap := func(magic, raw []byte) []byte {
		out := append([]byte(nil), magic...)
		return enc.EncodeAll(raw, out)
	}

	// Overflow uvarint length in binReader.str() (0xffffffffffffffff).
	var overflow [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(overflow[:], ^uint64(0))
	if _, err := DecodeManifest(wrap(mjcmMagic, overflow[:n])); err == nil {
		t.Fatalf("expected error on overflowing manifest string length")
	}
	if _, err := DecodeIndex(wrap(mjciMagic, overflow[:n])); err == nil {
		t.Fatalf("expected error on overflowing index count")
	}

	// Invalid entry type byte in MJCM.
	var badType bytes.Buffer
	putStr(&badType, "")      // parent
	putVarint(&badType, 0)    // parents count
	putVarint(&badType, 1)    // entries count
	putStr(&badType, "a.txt") // path
	badType.WriteByte(99)     // invalid type
	if _, err := DecodeManifest(wrap(mjcmMagic, badType.Bytes())); err == nil {
		t.Fatalf("expected error on invalid mjcm entry type")
	}

	// Invalid compression byte in MJCI.
	var badComp bytes.Buffer
	putVarint(&badComp, 1) // chunk count
	putDigest32(&badComp, ZeroDigest)
	putStr(&badComp, "deadbeef")
	putVarint(&badComp, 0)
	putVarint(&badComp, 0)
	putVarint(&badComp, 0)
	badComp.WriteByte(9) // invalid compression byte
	if _, err := DecodeIndex(wrap(mjciMagic, badComp.Bytes())); err == nil {
		t.Fatalf("expected error on invalid mjci compression byte")
	}
}

func TestNeonReadOnlyFileXattrsAndOverwriteMode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux xattr/umask test")
	}
	td := t.TempDir()
	src := filepath.Join(td, "src")
	st := NewLocalCAS(filepath.Join(td, "store"))
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	fp := filepath.Join(src, "ro.txt")
	if err := os.WriteFile(fp, []byte("read-only-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(fp, "user.neon", []byte("preserved"), 0); err != nil {
		t.Skipf("user xattrs unsupported on %s: %v", src, err)
	}
	if err := os.Chmod(fp, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(fp, 0o644) })

	f2 := filepath.Join(src, "mode.sh")
	if err := os.WriteFile(f2, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := st.Export(ExportOptions{Store: st.Dir, Branch: "main", Base: src, ChunkKB: 64, Compress: "zstd"})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(td, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-populate stale 0755 mode on mode.sh before restore.
	if err := os.WriteFile(filepath.Join(out, "mode.sh"), []byte("stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RestoreWithOptions(RestoreOptions{Ref: rep.Commit, Out: out}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	xn, err := unix.Lgetxattr(filepath.Join(out, "ro.txt"), "user.neon", buf)
	if err != nil || string(buf[:xn]) != "preserved" {
		t.Fatalf("read-only file xattr lost: %q err=%v", buf[:max(0, xn)], err)
	}
	infoRO, _ := os.Stat(filepath.Join(out, "ro.txt"))
	if infoRO.Mode().Perm() != 0o444 {
		t.Fatalf("ro.txt mode=%04o want=0444", infoRO.Mode().Perm())
	}
	infoMode, _ := os.Stat(filepath.Join(out, "mode.sh"))
	if infoMode.Mode().Perm() != 0o644 {
		t.Fatalf("overwritten mode.sh kept stale mode=%04o want=0644", infoMode.Mode().Perm())
	}
}

func TestNeonMaxDeltaChainRejected(t *testing.T) {
	st := NewLocalCAS(t.TempDir())
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Export(ExportOptions{Store: st.Dir, Branch: "main", Base: src, MaxDeltaChain: MaxAllowedDeltaChain + 1}); err == nil {
		t.Fatalf("expected error for MaxDeltaChain > %d", MaxAllowedDeltaChain)
	}
}
