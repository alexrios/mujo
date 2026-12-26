package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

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
	return os.RemoveAll(ws)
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
	defer os.RemoveAll(tmp)
	lower := filepath.Join(tmp, "lower")
	troot := filepath.Join(tmp, "tmpfs")
	if err := os.MkdirAll(lower, 0o700); err != nil {
		return err
	}
	if err := overlay.MountTmpfs(troot, "1M"); err != nil {
		return err
	}
	defer func() { _ = overlay.UnmountTmpfs(troot) }()
	k := &overlay.KernelOverlay{
		LowerDirs: []string{lower},
		UpperDir:  filepath.Join(troot, "upper"),
		WorkDir:   filepath.Join(troot, "work"),
		MergedDir: filepath.Join(troot, "merged"),
	}
	if err := k.Mount(); err != nil {
		return err
	}
	return k.Unmount()
}

func runServe(cfg serveConfig) error {
	switch cfg.Backend {
	case "", "fuse":
		if cfg.Tmpfs != "" {
			return fmt.Errorf("--tmpfs requires --backend kernel or auto")
		}
		cfg.Backend = "fuse"
		return serveWithConfig(os.Stdin, os.Stdout, cfg)
	case "kernel", "auto":
	default:
		return fmt.Errorf("unsupported backend %q (expected fuse, kernel, or auto)", cfg.Backend)
	}
	if cfg.Tmpfs != "" {
		if err := overlay.ValidateTmpfsSize(cfg.Tmpfs); err != nil {
			return err
		}
		if cfg.WSRoot == "" {
			return fmt.Errorf("--ws-root is required when --tmpfs is set")
		}
		absRoot, err := filepath.Abs(cfg.WSRoot)
		if err != nil {
			return err
		}
		cfg.WSRoot = absRoot
	}
	if os.Getenv(userNSEnv) == "1" {
		if err := overlay.MakeMountsPrivate(); err != nil {
			return err
		}
		if cfg.Tmpfs != "" {
			if err := overlay.MountTmpfs(cfg.WSRoot, cfg.Tmpfs); err != nil {
				return err
			}
			defer func() { _ = overlay.UnmountTmpfs(cfg.WSRoot) }()
		}
		cfg.Backend = "kernel"
		return serveWithConfig(os.Stdin, os.Stdout, cfg)
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if cfg.Backend == "auto" {
		probe := exec.Command(exe, "_probe-userns")
		probe.SysProcAttr = overlay.UserNSSysProcAttr()
		if err := probe.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "kernel userns unavailable (%v); falling back to fuse\n", err)
			if cfg.Tmpfs != "" {
				return fmt.Errorf("--tmpfs unavailable with fuse fallback: %w", err)
			}
			cfg.Backend = "fuse"
			return serveWithConfig(os.Stdin, os.Stdout, cfg)
		}
	}

	// Re-exec self inside an unprivileged user+mount namespace so mount(2)
	// runs directly in-process without podman, sudo, or fuse-overlayfs daemons.
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), userNSEnv+"=1")
	cmd.SysProcAttr = overlay.UserNSSysProcAttr()
	return cmd.Run()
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
			_ = os.Remove(p)
		}
	}
}
