//go:build linux

package overlay

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// DefaultBackend returns the native Linux workspace backend (fuse-overlayfs).
func DefaultBackend() WorkspaceBackend {
	return &FuseOverlay{}
}

// BackendByName resolves a workspace backend by persisted name.
// Empty name defaults to "fuse-overlay" for backward compatibility with existing ws.json files.
func BackendByName(name string) (WorkspaceBackend, error) {
	switch name {
	case "", "fuse-overlay":
		return &FuseOverlay{}, nil
	default:
		return nil, fmt.Errorf("unsupported workspace backend %q on linux", name)
	}
}

// FuseOverlay manages an unprivileged fuse-overlayfs workspace with optional
// SharedDeps lower layers (lowerdir=base:deps).
type FuseOverlay struct {
	LowerDirs []string
	UpperDir  string
	WorkDir   string
	MergedDir string
}

func (*FuseOverlay) Name() string {
	return "fuse-overlay"
}

func (f *FuseOverlay) Mount() error {
	for _, d := range []string{f.UpperDir, f.WorkDir, f.MergedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	lowerOpt := strings.Join(f.LowerDirs, ":")
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", lowerOpt, f.UpperDir, f.WorkDir)
	cmd := exec.Command("fuse-overlayfs", "-o", opts, f.MergedDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("fuse-overlayfs mount failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (f *FuseOverlay) Unmount() error {
	cmd := exec.Command("fusermount3", "-u", f.MergedDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("fusermount3 -u failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (f *FuseOverlay) Create(spec ForkSpec) (WorkspaceMeta, error) {
	lowers := []string{spec.Base}
	if spec.Deps != "" {
		lowers = append(lowers, spec.Deps)
	}
	upper := filepath.Join(spec.WsDir, "upper")
	work := filepath.Join(spec.WsDir, "work")
	merged := filepath.Join(spec.WsDir, "merged")
	ovl := &FuseOverlay{
		LowerDirs: lowers,
		UpperDir:  upper,
		WorkDir:   work,
		MergedDir: merged,
	}
	if err := ovl.Mount(); err != nil {
		return WorkspaceMeta{}, err
	}
	return WorkspaceMeta{
		Backend:   f.Name(),
		WsDir:     spec.WsDir,
		LowerDirs: lowers,
		UpperDir:  upper,
		WorkDir:   work,
		MergedDir: merged,
	}, nil
}

func (*FuseOverlay) Freeze(meta WorkspaceMeta, out string) (*FreezeReport, error) {
	return Freeze(meta.UpperDir, out)
}

func (*FuseOverlay) Discard(meta WorkspaceMeta) error {
	if meta.MergedDir != "" {
		_ = (&FuseOverlay{MergedDir: meta.MergedDir}).Unmount()
	}
	return os.RemoveAll(resolveWsDir(meta))
}
