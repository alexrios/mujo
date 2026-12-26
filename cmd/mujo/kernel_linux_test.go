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

func TestServeKernelLifecycle(t *testing.T) {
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
	if err := os.MkdirAll(src, 0o755); err != nil {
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
			cmd := exec.Command(bin, "serve", "--stdio", "--backend", backend)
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

			ws := filepath.Join(root, "agent-"+backend)
			r := rpc(request{ID: json.RawMessage(`1`), Op: "fork", Store: store, Branch: "b-" + backend, WS: ws, From: "main"})
			if r["error"] != nil {
				t.Fatalf("fork failed: %v", r)
			}
			if r["backend"] != "kernel" {
				t.Fatalf("expected backend=kernel, got %v", r)
			}

			r = rpc(request{ID: json.RawMessage(`2`), Op: "exec", WS: ws, Cmd: []string{"sh", "-c", "cat hello.txt && echo -n ':ok' > new.txt && rm hello.txt"}})
			if r["error"] != nil || r["exit_code"] != float64(0) || r["stdout"] != "from-base" {
				t.Fatalf("exec failed: %v", r)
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

	t.Run("colon-in-deps-path", func(t *testing.T) {
		deps := filepath.Join(root, "deps:with:colons")
		if err := os.MkdirAll(deps, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deps, "dep.txt"), []byte("colon-dep-ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "serve", "--stdio", "--backend", "kernel")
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
				t.Fatal(err)
			}
			if !scanner.Scan() {
				t.Fatalf("EOF waiting for reply to %+v", req)
			}
			var reply map[string]any
			if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			return reply
		}
		ws := filepath.Join(root, "agent-colon")
		if r := rpc(request{ID: json.RawMessage(`1`), Op: "fork", Store: store, Branch: "b-colon", WS: ws, From: "main", Deps: deps}); r["error"] != nil {
			t.Fatalf("fork with colon deps failed: %v", r)
		}
		r := rpc(request{ID: json.RawMessage(`2`), Op: "exec", WS: ws, Cmd: []string{"cat", "dep.txt"}})
		if r["error"] != nil || r["exit_code"] != float64(0) || r["stdout"] != "colon-dep-ok" {
			t.Fatalf("exec reading colon dep failed: %v", r)
		}
		if r := rpc(request{ID: json.RawMessage(`3`), Op: "discard", WS: ws}); r["error"] != nil {
			t.Fatalf("discard failed: %v", r)
		}
	})

	t.Run("standalone-commit-and-restore", func(t *testing.T) {
		cmd := exec.Command(bin, "serve", "--stdio", "--backend", "kernel")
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
				t.Fatal(err)
			}
			if !scanner.Scan() {
				t.Fatalf("EOF waiting for reply to %+v", req)
			}
			var reply map[string]any
			if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			return reply
		}
		ws := filepath.Join(root, "agent-commit")
		if r := rpc(request{ID: json.RawMessage(`1`), Op: "fork", Store: store, Branch: "b-commit", WS: ws, From: "main"}); r["error"] != nil {
			t.Fatalf("fork failed: %v", r)
		}
		// Standalone mujo exec must refuse kernel-namespace workspaces.
		if out, err := exec.Command(bin, "exec", "--ws", ws, "--", "true").CombinedOutput(); err == nil {
			t.Fatalf("expected standalone exec to reject kernel workspace, got ok: %s", out)
		}
		// Add a file and delete hello.txt (kernel userxattr whiteout) + replace an opaque dir.
		r := rpc(request{ID: json.RawMessage(`2`), Op: "exec", WS: ws, Cmd: []string{"sh", "-c", "printf 'committed-from-kernel' > new.txt && rm hello.txt"}})
		if r["error"] != nil || r["exit_code"] != float64(0) {
			t.Fatalf("exec failed: %v", r)
		}
		if out, err := exec.Command(bin, "commit", "--ws", ws).CombinedOutput(); err != nil {
			t.Fatalf("standalone commit on kernel ws failed: %v %s", err, out)
		}
		if r := rpc(request{ID: json.RawMessage(`3`), Op: "discard", WS: ws}); r["error"] != nil {
			t.Fatalf("discard failed: %v", r)
		}
		restored := filepath.Join(root, "restored-kernel")
		if out, err := exec.Command(bin, "restore", "--store", store, "--ref", "b-commit", "--out", restored).CombinedOutput(); err != nil {
			t.Fatalf("restore failed: %v %s", err, out)
		}
		if _, err := os.Stat(filepath.Join(restored, "hello.txt")); !os.IsNotExist(err) {
			t.Fatalf("expected whiteout to remove hello.txt on restore, got err=%v", err)
		}
		got, err := os.ReadFile(filepath.Join(restored, "new.txt"))
		if err != nil || string(got) != "committed-from-kernel" {
			t.Fatalf("unexpected new.txt: %q %v", got, err)
		}
		// Base repo must remain untouched.
		baseBytes, err := os.ReadFile(filepath.Join(src, "hello.txt"))
		if err != nil || string(baseBytes) != "from-base" {
			t.Fatalf("base mutated: %q %v", baseBytes, err)
		}
	})
}
