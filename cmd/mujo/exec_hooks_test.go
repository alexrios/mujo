package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExecPropagatesStdinAndExitCode(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("fuse-overlayfs"); err != nil {
			t.Skip("fuse-overlayfs not available")
		}
	}

	td := t.TempDir()
	bin := buildCLI(t, td)

	store := filepath.Join(td, "store")
	src := filepath.Join(td, "src")
	ws := filepath.Join(td, "ws")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if out, err := exec.Command(bin, "init", "--store", store, "--src", src, "--branch", "main").CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if out, err := exec.Command(bin, "fork", "--store", store, "--branch", "b1", "--ws", ws, "--from", "main").CombinedOutput(); err != nil {
		t.Fatalf("fork: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command(bin, "discard", "--ws", ws).CombinedOutput(); err != nil {
			t.Errorf("discard: %v %s", err, out)
		} else if runtime.GOOS == "darwin" {
			waitMaintenance(t, store)
		}
	})

	// 1) Stdin propagation + real non-zero exit code 7.
	cmd := exec.Command(bin, "exec", "--ws", ws, "--", "sh", "-c", "cat && exit 7")
	cmd.Stdin = strings.NewReader("payload-from-stdin\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		t.Fatalf("expected exit code 7, got nil")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("expected exit code 7, got err=%v stderr=%q", err, stderr.String())
	}
	if stdout.String() != "payload-from-stdin\n" {
		t.Fatalf("stdin not propagated: got %q", stdout.String())
	}

	// 2) Signal termination propagates 128 + signal (SIGTERM = 15 -> 143).
	sigCmd := exec.Command(bin, "exec", "--ws", ws, "--", "sh", "-c", "kill -TERM $$")
	err = sigCmd.Run()
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 143 {
		t.Fatalf("expected exit code 143 on SIGTERM, got err=%v", err)
	}

	// 3) Empty command after "--" exits cleanly with usage code 2 (no panic).
	emptyCmd := exec.Command(bin, "exec", "--ws", ws, "--")
	err = emptyCmd.Run()
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("expected usage exit code 2 on empty command after --, got err=%v", err)
	}
}

func TestHooksMujoActiveGuard(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	hooksDir := filepath.Join(repoRoot, "hooks")

	td := t.TempDir()
	stub := filepath.Join(td, "mujo")
	log := filepath.Join(td, "calls")
	if err := os.WriteFile(stub, []byte(`#!/bin/sh
echo "$@" >> "$MUJO_LOG"
`), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUJO_BIN", stub)
	t.Setenv("MUJO_LOG", log)
	hookRoot := filepath.Join(td, "hook-root")
	baseRepo := filepath.Join(td, "repo")
	wsDefault := filepath.Join(hookRoot, "ws", "default")
	if err := os.MkdirAll(filepath.Join(wsDefault, "merged"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(baseRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	payload := `{"conversationId":"default","workspacePaths":["` + baseRepo + `"],"Path":"` + filepath.Join(baseRepo, "a.txt") + `"}`

	// With MUJO_ACTIVE=1, all 3 hooks short-circuit safely.
	cases := []struct {
		script string
		want   string
	}{
		{"session_start.sh", "{}"},
		{"pre_tool_use_guard.sh", `{"decision":"allow"}`},
		{"session_stop.sh", "{}"},
	}
	for _, tc := range cases {
		cmd := exec.Command("sh", filepath.Join(hooksDir, tc.script))
		cmd.Env = append(os.Environ(), "MUJO_ACTIVE=1", "MUJO_HOOK_ROOT="+hookRoot)
		cmd.Stdin = strings.NewReader(payload)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s with MUJO_ACTIVE=1 failed: %v\n%s", tc.script, err, out)
		}
		if strings.TrimSpace(string(out)) != tc.want {
			t.Fatalf("%s with MUJO_ACTIVE=1 output=%q want=%q", tc.script, strings.TrimSpace(string(out)), tc.want)
		}
	}
	if calls, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("unexpected mujo calls with MUJO_ACTIVE=1: %s (%v)", calls, err)
	}
	if _, err := os.Stat(filepath.Join(wsDefault, "merged")); err != nil {
		t.Fatalf("session_stop.sh modified ws/default despite MUJO_ACTIVE=1: %v", err)
	}

	// Without MUJO_ACTIVE=1, direct base-repo writes are still denied.
	cmd := exec.Command("sh", filepath.Join(hooksDir, "pre_tool_use_guard.sh"))
	var cleanEnv []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "MUJO_ACTIVE=") {
			cleanEnv = append(cleanEnv, e)
		}
	}
	cmd.Env = append(cleanEnv, "MUJO_HOOK_ROOT="+hookRoot)
	cmd.Stdin = strings.NewReader(payload)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pre_tool_use_guard.sh without MUJO_ACTIVE failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), `"decision":"deny"`) {
		t.Fatalf("expected deny decision without MUJO_ACTIVE=1, got %q", out)
	}
}
