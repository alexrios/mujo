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
// read-only overlays above base and shared deps below (lowerdir=ovN:...:ov1:base[:deps]).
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
	if len(f.LowerDirs) == 0 {
		return fmt.Errorf("fuse-overlayfs requires at least one lowerdir")
	}
	for _, d := range []string{f.UpperDir, f.WorkDir, f.MergedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	escapedLowers := make([]string, len(f.LowerDirs))
	for i, d := range f.LowerDirs {
		escapedLowers[i] = EscapeLowerDirOpt(d)
	}
	lowerOpt := strings.Join(escapedLowers, ":")
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s",
		lowerOpt,
		EscapeLowerDirOpt(f.UpperDir),
		EscapeLowerDirOpt(f.WorkDir),
	)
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
	overlayAbs := make([]string, 0, len(spec.Overlays))
	for _, ov := range spec.Overlays {
		if ov == "" {
			continue
		}
		abs, err := filepath.Abs(ov)
		if err != nil {
			return WorkspaceMeta{}, err
		}
		overlayAbs = append(overlayAbs, abs)
	}

	var ignorePaths []string
	if len(overlayAbs) > 0 {
		var err error
		ignorePaths, err = CollectOverlayIgnorePaths(spec.Base, spec.Deps, overlayAbs)
		if err != nil {
			return WorkspaceMeta{}, err
		}
	}

	lowers := BuildLowerDirs(spec.Base, spec.Deps, overlayAbs)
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

	var ignoreFile string
	if len(overlayAbs) > 0 {
		ignoreFile = filepath.Join(spec.WsDir, IgnoreFileName)
		if err := WriteIgnoreFile(ignoreFile, ignorePaths); err != nil {
			_ = ovl.Unmount()
			return WorkspaceMeta{}, err
		}
	}

	return WorkspaceMeta{
		Backend:    f.Name(),
		WsDir:      spec.WsDir,
		LowerDirs:  lowers,
		UpperDir:   upper,
		WorkDir:    work,
		MergedDir:  merged,
		IgnoreFile: ignoreFile,
	}, nil
}

func (*FuseOverlay) Freeze(meta WorkspaceMeta, out string, excludes map[string]struct{}) (*FreezeReport, error) {
	return FreezeWithExcludes(meta.UpperDir, out, excludes)
}

func (*FuseOverlay) Discard(meta WorkspaceMeta) error {
	if meta.MergedDir != "" {
		_ = (&FuseOverlay{MergedDir: meta.MergedDir}).Unmount()
	}
	return os.RemoveAll(resolveWsDir(meta))
}
