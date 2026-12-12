package objectcas_test

import (
	"os"
	"path/filepath"
	"testing"

	"overlaycas-go/internal/cas"
	"overlaycas-go/internal/manifest"
	"overlaycas-go/internal/objectcas"
)

func TestObjectCASPushPullOverLocalHTTPServer(t *testing.T) {
	srv, err := objectcas.StartLocalHTTPServer()
	if err != nil {
		t.Fatalf("start local http server: %v", err)
	}
	defer srv.Close()

	td := t.TempDir()
	src := filepath.Join(td, "src")
	_ = os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello objectcas"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "sub/b.bin"), make([]byte, 131072), 0o644)

	pubS3 := objectcas.NewS3Client(srv.Endpoint, "packs-bucket", "ak", "sk", true)
	pubStore := objectcas.NewObjectCASStore(filepath.Join(td, "pub_store"), pubS3)
	if _, err := pubStore.Local.Export(cas.ExportOptions{
		Store: pubStore.Local.Dir, Branch: "main", Base: src, ChunkKB: 64, Compress: "zstd",
	}); err != nil {
		t.Fatalf("export: %v", err)
	}
	if err := pubStore.Push("main"); err != nil {
		t.Fatalf("push: %v", err)
	}

	// Fresh worker on separate directory restores from HTTP S3 server
	subS3 := objectcas.NewS3Client(srv.Endpoint, "packs-bucket", "ak", "sk", true)
	subStore := objectcas.NewObjectCASStore(filepath.Join(td, "sub_store"), subS3)
	restored := filepath.Join(td, "restored")
	if _, err := subStore.PullAndRestore("main", restored); err != nil {
		t.Fatalf("pull and restore: %v", err)
	}

	ok, ha, hb, err := manifest.VerifyTrees(src, restored)
	if err != nil || !ok {
		t.Fatalf("manifest mismatch: ok=%v ha=%s hb=%s err=%v", ok, ha, hb, err)
	}
}

func TestObjectCASPackCacheEliminatesRedundantS3Gets(t *testing.T) {
	srv, err := objectcas.StartLocalHTTPServer()
	if err != nil {
		t.Fatalf("start local http server: %v", err)
	}
	defer srv.Close()

	td := t.TempDir()
	packCache := filepath.Join(td, "nvme_pack_cache")
	src := filepath.Join(td, "src")
	_ = os.MkdirAll(src, 0o755)
	_ = os.WriteFile(filepath.Join(src, "data.bin"), make([]byte, 131072), 0o644)

	pubS3 := objectcas.NewS3Client(srv.Endpoint, "packs-bucket", "ak", "sk", true)
	pubStore := objectcas.NewObjectCASStoreWithCache(filepath.Join(td, "pub_store"), pubS3, packCache)
	if _, err := pubStore.Local.Export(cas.ExportOptions{
		Store: pubStore.Local.Dir, Branch: "main", Base: src, ChunkKB: 64, Compress: "zstd",
	}); err != nil {
		t.Fatalf("export: %v", err)
	}
	if err := pubStore.Push("main"); err != nil {
		t.Fatalf("push: %v", err)
	}
	// Second push should hit knownPacks in memory with 0 additional S3 HEADs
	headsBefore := pubStore.Metrics().S3Heads
	if err := pubStore.Push("main"); err != nil {
		t.Fatalf("second push: %v", err)
	}
	if pubStore.Metrics().S3Heads != headsBefore {
		t.Fatalf("expected 0 extra S3 HEADs on warm knownPacks, got %d -> %d", headsBefore, pubStore.Metrics().S3Heads)
	}

	// Fresh worker on same host using shared NVMe packCache should get 100% pack cache hits
	subS3 := objectcas.NewS3Client(srv.Endpoint, "packs-bucket", "ak", "sk", true)
	subStore := objectcas.NewObjectCASStoreWithCache(filepath.Join(td, "sub_store"), subS3, packCache)
	restored := filepath.Join(td, "restored")
	if _, err := subStore.PullAndRestore("main", restored); err != nil {
		t.Fatalf("pull and restore: %v", err)
	}
	m := subStore.Metrics()
	if m.CacheHits < 1 || m.CacheMisses != 0 {
		t.Fatalf("expected pack cache hit and 0 misses, got %+v", m)
	}
	// Only 3 metadata GETs (ref, index, manifest), 0 pack GETs!
	if m.S3Gets != 3 {
		t.Fatalf("expected exactly 3 metadata S3 GETs (0 pack GETs), got %d", m.S3Gets)
	}
	ok, _, _, err := manifest.VerifyTrees(src, restored)
	if err != nil || !ok {
		t.Fatalf("manifest verify failed: ok=%v err=%v", ok, err)
	}
}

func TestStreamingConcurrentS3PushMultiplePacks(t *testing.T) {
	srv, err := objectcas.StartLocalHTTPServer()
	if err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer srv.Close()

	td := t.TempDir()
	src := filepath.Join(td, "src")
	_ = os.MkdirAll(src, 0o755)
	// Create ~9 MiB of incompressible data so multiple 4 MiB packs are produced
	buf := make([]byte, 9*1024*1024)
	x := uint64(0x123456789abcdef0)
	for i := range buf {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		buf[i] = byte(x)
	}
	_ = os.WriteFile(filepath.Join(src, "big.bin"), buf, 0o644)

	pubS3 := objectcas.NewS3Client(srv.Endpoint, "packs-bucket", "ak", "sk", true)
	pubStore := objectcas.NewObjectCASStore(filepath.Join(td, "pub"), pubS3)
	pubStore.UploadWorkers = 4
	if _, err := pubStore.Local.Export(cas.ExportOptions{
		Store: pubStore.Local.Dir, Branch: "main", Base: src, Compress: "none",
	}); err != nil {
		t.Fatalf("export: %v", err)
	}
	if err := pubStore.Push("main"); err != nil {
		t.Fatalf("concurrent push: %v", err)
	}
	if pubStore.Metrics().S3Puts < 5 {
		t.Fatalf("expected >=3 pack PUTs + 3 metadata PUTs, got %d", pubStore.Metrics().S3Puts)
	}

	subS3 := objectcas.NewS3Client(srv.Endpoint, "packs-bucket", "ak", "sk", true)
	subStore := objectcas.NewObjectCASStore(filepath.Join(td, "sub"), subS3)
	out := filepath.Join(td, "restored")
	if _, err := subStore.PullAndRestore("main", out); err != nil {
		t.Fatalf("pull and restore: %v", err)
	}
	ok, _, _, err := manifest.VerifyTrees(src, out)
	if err != nil || !ok {
		t.Fatalf("manifest mismatch after concurrent push/pull: ok=%v err=%v", ok, err)
	}
}
