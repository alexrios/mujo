package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"

	"mujo/internal/overlay"
)

const userNSEnv = "MUJO_IN_USERNS"

func (m wsMeta) acquire(_ map[string]any, _ wakeFunc) error {
	if m.Backend == "kernel" {
		return (&overlay.KernelOverlay{LowerDirs: m.LowerDirs, UpperDir: m.UpperDir, WorkDir: m.WorkDir, MergedDir: m.MergedDir, Volatile: true}).Mount()
	}
	return (&overlay.FuseOverlay{LowerDirs: m.LowerDirs, UpperDir: m.UpperDir, WorkDir: m.WorkDir, MergedDir: m.MergedDir}).Mount()
}

func (m wsMeta) freeze(out string, excludes map[string]struct{}) (*overlay.FreezeReport, error) {
	return overlay.FreezeWithExcludes(m.UpperDir, out, excludes)
}

func (m wsMeta) unmount() error {
	if m.Backend == "kernel" {
		return (&overlay.KernelOverlay{MergedDir: m.MergedDir}).Unmount()
	}
	return (&overlay.FuseOverlay{MergedDir: m.MergedDir}).Unmount()
}

func discardWorkspace(ws string, _ map[string]any, _ wakeFunc) error {
	meta, err := readWorkspace(ws)
	if err != nil {
		return err
	}
	if err := meta.unmount(); err != nil {
		return err
	}
	return overlay.RemoveAllForce(ws)
}

func maintain(string) error { return fmt.Errorf("APFS requires macOS") }

func probeUserNS() error {
	if err := overlay.MakeMountsPrivate(); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "mujo-probe-*")
	if err != nil {
		return err
	}
	defer overlay.RemoveAllForce(tmp)
	lower := filepath.Join(tmp, "lower")
	if err := os.MkdirAll(lower, 0o700); err != nil {
		return err
	}
	k := &overlay.KernelOverlay{
		LowerDirs: []string{lower},
		UpperDir:  filepath.Join(tmp, "upper"),
		WorkDir:   filepath.Join(tmp, "work"),
		MergedDir: filepath.Join(tmp, "merged"),
		Volatile:  true,
	}
	if err := k.Mount(); err != nil {
		return err
	}
	return k.Unmount()
}

func runServe(cfg serveConfig) error {
	switch cfg.Backend {
	case "", "fuse":
		cfg.Backend = "fuse"
		return serveWithConfig(os.Stdin, os.Stdout, cfg)
	case "kernel", "auto":
	default:
		return fmt.Errorf("unsupported backend %q (expected fuse, kernel, or auto)", cfg.Backend)
	}
	// Trust MUJO_IN_USERNS only when actually running as mapped UID 0, and clear
	// it immediately so child processes launched by exec never inherit it.
	if os.Getenv(userNSEnv) == "1" && os.Geteuid() == 0 {
		_ = os.Unsetenv(userNSEnv)
		if err := overlay.MakeMountsPrivate(); err != nil {
			return err
		}
		cfg.Backend = "kernel"
		return serveWithConfig(os.Stdin, os.Stdout, cfg)
	}
	_ = os.Unsetenv(userNSEnv)

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if cfg.Backend == "auto" {
		probe := exec.Command(exe, "_probe-userns")
		probe.SysProcAttr = overlay.UserNSSysProcAttr()
		if err := probe.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "kernel userns unavailable (%v); falling back to fuse\n", err)
			cfg.Backend = "fuse"
			return serveWithConfig(os.Stdin, os.Stdout, cfg)
		}
	}

	// Re-exec self inside an unprivileged user+mount namespace so mount(2)
	// runs directly in-process without podman, sudo, or fuse-overlayfs daemons.
	// Pin the parent OS thread so Pdeathsig fires only when this wrapper exits.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), userNSEnv+"=1")
	attr := overlay.UserNSSysProcAttr()
	attr.Pdeathsig = syscall.SIGKILL
	cmd.SysProcAttr = attr
	if err := cmd.Start(); err != nil {
		return err
	}
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				_ = cmd.Process.Signal(s)
			case <-done:
				return
			}
		}
	}()
	err = cmd.Wait()
	signal.Stop(sigs)
	close(done)
	return err
}

func (m *wsMeta) acquireLayers(result map[string]any, wake wakeFunc, layers []string) ([]string, error) {
	if len(layers) == 0 {
		return nil, m.acquire(result, wake)
	}
	deps := ""
	if len(m.LowerDirs) > 1 {
		deps = m.LowerDirs[1]
	}
	paths, err := overlay.CollectOverlayIgnorePaths(m.LowerDirs[0], deps, layers)
	if err != nil {
		return nil, err
	}
	m.LowerDirs = overlay.BuildLowerDirs(m.LowerDirs[0], deps, layers)
	return paths, m.acquire(result, wake)
}

func (m wsMeta) rollback() {
	if m.unmount() == nil {
		for _, p := range []string{m.MergedDir, m.WorkDir, m.UpperDir} {
			_ = overlay.RemoveAllForce(p)
		}
	}
}
