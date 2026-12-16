package objectcas_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"mujo/internal/cas"
	"mujo/internal/objectcas"
	"mujo/internal/overlay"
)

func TestObjectCASPushPromotesLazyRef(t *testing.T) {
	td := t.TempDir()
	src := filepath.Join(td, "src")
	localDir := filepath.Join(td, "local")
	pullDir := filepath.Join(td, "pull_store")
	outDir := filepath.Join(td, "out")

	_ = os.MkdirAll(src, 0o755)
	_ = os.WriteFile(filepath.Join(src, "hello.txt"), []byte("lazy-s3-push\n"), 0o644)

	localCAS := cas.NewLocalCAS(localDir)
	if _, err := localCAS.InitLazy(src, "main"); errors.Is(err, overlay.ErrCoWUnsupported) {
		t.Skipf("CoW not supported on test FS: %v", err)
	} else if err != nil {
		t.Fatalf("InitLazy: %v", err)
	}

	var mu sync.Mutex
	objs := make(map[string][]byte)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objs[r.URL.Path] = b
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			if _, ok := objs[r.URL.Path]; ok {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodGet:
			if b, ok := objs[r.URL.Path]; ok {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(b)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	s3c := objectcas.NewS3Client(srv.URL, "bucket", "ak", "sk", false)
	ostPush := objectcas.NewObjectCASStore(localDir, s3c)
	if err := ostPush.Push("main"); err != nil {
		t.Fatalf("s3 Push on lazy branch failed: %v", err)
	}

	refNow, err := localCAS.ResolveRef("main")
	if err != nil || cas.IsLazyRef(refNow) {
		t.Fatalf("expected Push to promote main ref, got %q (err=%v)", refNow, err)
	}

	ostPull := objectcas.NewObjectCASStore(pullDir, s3c)
	if _, err := ostPull.PullAndRestore("main", outDir); err != nil {
		t.Fatalf("PullAndRestore: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(outDir, "hello.txt")); err != nil || string(b) != "lazy-s3-push\n" {
		t.Fatalf("pulled content mismatch: %q %v", b, err)
	}
}
