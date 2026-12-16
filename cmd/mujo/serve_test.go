package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestServeRejectsBadRequestsAndRecovers(t *testing.T) {
	dir := t.TempDir()
	unmanaged := filepath.Join(dir, "unmanaged")
	if err := os.Mkdir(unmanaged, 0755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		"not-json", strings.Repeat("x", 130000),
		`{"op":"discard","ws":"missing"} {}`, `{"op":"exec","ws":"x"}`,
		`{"op":"fork","ws":"x","store":"s","branch":"../escape"}`,
		`{"op":"fork","ws":"x","store":"s","branch":"b","from":"../escape"}`,
		`{"op":"fork","ws":"x","store":"s"}`, `{"op":"discard"}`,
		`{"op":"discard","ws":"x","force":true}`,
		`{"op":"discard","ws":"` + unmanaged + `","id":77}`,
	}
	var out bytes.Buffer
	if err := serve(strings.NewReader(strings.Join(lines, "\n")), &out); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&out)
	for i := range lines {
		var r map[string]any
		if err := dec.Decode(&r); err != nil || r["error"] == nil {
			t.Fatalf("request %d: %v %v", i, r, err)
		}
		if i == len(lines)-1 && r["id"] != float64(77) {
			t.Fatalf("id lost: %v", r)
		}
	}
	if dec.Decode(new(any)) != io.EOF {
		t.Fatal("extra output")
	}
	if _, err := os.Stat(unmanaged); err != nil {
		t.Fatal(err)
	}
}

func TestServeLifecycle(t *testing.T) {
	if _, err := exec.LookPath("fuse-overlayfs"); runtime.GOOS == "linux" && err != nil {
		t.Skip("requires fuse-overlayfs")
	}
	root := t.TempDir()
	src, store, ws := filepath.Join(root, "src"), filepath.Join(root, "store"), filepath.Join(root, "ws")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(src, 0755))
	must(os.WriteFile(filepath.Join(src, "file"), []byte("original"), 0644))
	bin := buildCLI(t, root)
	if b, err := exec.Command(bin, "init", "--src", src, "--store", store).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, b)
	}
	in, send := io.Pipe()
	receive, out := io.Pipe()
	done := make(chan error, 1)
	go func() { err := serve(in, out); out.CloseWithError(err); done <- err }()
	defer send.Close()
	defer receive.Close()
	enc, dec := json.NewEncoder(send), json.NewDecoder(receive)
	rpc := func(req request) map[string]any {
		t.Helper()
		req.ID = json.RawMessage(`"test"`)
		must(enc.Encode(req))
		var r map[string]any
		must(dec.Decode(&r))
		if r["id"] != "test" {
			t.Fatalf("bad reply %v", r)
		}
		return r
	}
	fork := request{Op: "fork", WS: ws, Store: store, Branch: "agent"}
	bad := fork
	bad.From = "unknown-ref"
	if rpc(bad)["error"] == nil {
		t.Fatal("accepted missing ref")
	}
	layer := filepath.Join(root, "context")
	must(os.Mkdir(layer, 0755))
	must(os.WriteFile(filepath.Join(layer, "extra"), []byte("external"), 0644))
	for i := range 3 {
		fork.Overlays = nil
		if i == 1 {
			fork.Overlays = []string{layer}
		}
		r := rpc(fork)
		if r["error"] != nil {
			t.Fatal(r)
		}
		if rpc(fork)["error"] == nil {
			t.Fatal("overwrote active workspace")
		}
		extra, err := os.ReadFile(filepath.Join(ws, "merged", "extra"))
		if i == 1 {
			must(err)
			if string(extra) != "external" {
				t.Fatal("overlay not visible")
			}
		} else if !os.IsNotExist(err) {
			t.Fatalf("unexpected overlay in ordinary workspace: %v", err)
		}
		file := filepath.Join(ws, "merged", "file")
		b, err := os.ReadFile(file)
		must(err)
		if string(b) != "original" {
			t.Fatal("dirty workspace")
		}
		must(os.WriteFile(file, []byte("change"), 0644))
		if runtime.GOOS == "darwin" {
			if r["pool_hit"] != (i > 0) {
				t.Fatalf("pool state: %v", r)
			}
			ready := filepath.Join(store, ".apfs", "ready-"+r["parent"].(string))
			deadline := time.Now().Add(20 * time.Second)
			for {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("worker did not refill")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if r := rpc(request{Op: "discard", WS: ws}); r["error"] != nil {
			t.Fatal(r)
		}
		if _, err := os.Stat(ws); !os.IsNotExist(err) {
			t.Fatalf("discard: %v", err)
		}
	}
	must(send.Close())
	must(<-done)
	if runtime.GOOS == "darwin" {
		matches, err := filepath.Glob(filepath.Join(store, ".apfs", "trash-*"))
		must(err)
		if len(matches) > 0 {
			t.Fatal("shutdown left queued work", matches)
		}
	}
}
