package main

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"mujo/internal/overlay"
)

func TestValidateTmpfsSize(t *testing.T) {
	for _, valid := range []string{"1M", "64m", "8G", "4g", "512K", "256k", "50%", "1048576"} {
		if err := overlay.ValidateTmpfsSize(valid); err != nil {
			t.Errorf("ValidateTmpfsSize(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "8GB", "8G,mode=0777", "G", "-1M", "8 G", "abc"} {
		if err := overlay.ValidateTmpfsSize(invalid); err == nil {
			t.Errorf("ValidateTmpfsSize(%q) expected error, got nil", invalid)
		}
	}
}

func TestServeKernelTmpfsLifecycle(t *testing.T) {
	root := t.TempDir()
	bin := buildCLI(t, root)

	// Skip gracefully on kernels/CI environments that forbid unprivileged userns.
	probe := exec.Command(bin, "_probe-userns")
	probe.SysProcAttr = overlay.UserNSSysProcAttr()
	if err := probe.Run(); err != nil {
		t.Skipf("unprivileged userns kernel overlay unavailable: %v", err)
	}

	src := filepath.Join(root, "src")
	store := filepath.Join(root, "store")
	wsRoot := filepath.Join(root, "tmpfs-ws")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "hello.txt"), []byte("from-base"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, "init", "--src", src, "--store", store).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}

	for _, backend := range []string{"kernel", "auto"} {
		t.Run(backend, func(t *testing.T) {
			cmd := exec.Command(bin, "serve", "--stdio", "--backend", backend, "--tmpfs", "64M", "--ws-root", wsRoot)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = stdin.Close()
				if err := cmd.Wait(); err != nil {
					t.Errorf("serve exited with error: %v", err)
				}
			}()

			enc := json.NewEncoder(stdin)
			scanner := bufio.NewScanner(stdout)
			rpc := func(req request) map[string]any {
				t.Helper()
				if err := enc.Encode(req); err != nil {
					t.Fatalf("encode %+v: %v", req, err)
				}
				if !scanner.Scan() {
					t.Fatalf("EOF waiting for reply to %+v", req)
				}
				var reply map[string]any
				if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil {
					t.Fatalf("decode reply %q: %v", scanner.Text(), err)
				}
				return reply
			}

			ws := filepath.Join(wsRoot, "agent-"+backend)
			r := rpc(request{ID: json.RawMessage(`1`), Op: "fork", Store: store, Branch: "b-" + backend, WS: ws, From: "main"})
			if r["error"] != nil {
				t.Fatalf("fork failed: %v", r)
			}
			if r["backend"] != "kernel" {
				t.Fatalf("expected backend=kernel, got %v", r)
			}

			r = rpc(request{ID: json.RawMessage(`2`), Op: "exec", WS: ws, Cmd: []string{"sh", "-c", "cat hello.txt && echo -n ':ok' > new.txt && rm hello.txt && df -T . | tail -n1"}})
			if r["error"] != nil || r["exit_code"] != float64(0) {
				t.Fatalf("exec failed: %v", r)
			}
			outStr, _ := r["stdout"].(string)
			if len(outStr) < len("from-base") || outStr[:len("from-base")] != "from-base" {
				t.Fatalf("unexpected stdout: %q", outStr)
			}

			// Verify non-zero exit does not break the session.
			r = rpc(request{ID: json.RawMessage(`3`), Op: "exec", WS: ws, Cmd: []string{"sh", "-c", "test ! -e hello.txt && cat new.txt && exit 7"}})
			if r["error"] != nil || r["exit_code"] != float64(7) || r["stdout"] != ":ok" {
				t.Fatalf("expected exit_code=7 stdout=':ok', got %v", r)
			}

			r = rpc(request{ID: json.RawMessage(`4`), Op: "discard", WS: ws})
			if r["error"] != nil {
				t.Fatalf("discard failed: %v", r)
			}

			// Base file must remain untouched on disk.
			b, err := os.ReadFile(filepath.Join(src, "hello.txt"))
			if err != nil || string(b) != "from-base" {
				t.Fatalf("base mutated: %q %v", b, err)
			}
		})
	}
}
