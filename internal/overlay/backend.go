package overlay

import (
	"os"
	"path/filepath"
)

// ForkSpec describes inputs for creating a workspace.
type ForkSpec struct {
	Base  string
	Deps  string
	WsDir string
}

// WorkspaceMeta holds backend-neutral workspace metadata persisted in ws.json.
type WorkspaceMeta struct {
	Backend     string   `json:"backend,omitempty"`
	WsDir       string   `json:"ws_dir,omitempty"`
	BaseDir     string   `json:"base_dir,omitempty"`
	LowerDirs   []string `json:"lower_dirs,omitempty"`
	UpperDir    string   `json:"upper_dir,omitempty"`
	WorkDir     string   `json:"work_dir,omitempty"`
	MergedDir   string   `json:"merged_dir"`
	CloneTimeNS int64    `json:"clone_time_ns,omitempty"`
}

// WorkspaceBackend abstracts Linux fuse-overlayfs and macOS APFS clonefile workspaces.
type WorkspaceBackend interface {
	Name() string
	Create(spec ForkSpec) (WorkspaceMeta, error)
	Freeze(meta WorkspaceMeta, out string) (*FreezeReport, error)
	Discard(meta WorkspaceMeta) error
}

func resolveWsDir(meta WorkspaceMeta) string {
	if meta.WsDir != "" {
		return meta.WsDir
	}
	if meta.MergedDir != "" {
		return filepath.Dir(meta.MergedDir)
	}
	return ""
}

// RemoveAllForce removes root cleanly, falling back to top-down chmod u+rwx on
// directories (without following symlinks) if read-only (e.g. 0555) dirs cause EACCES.
func RemoveAllForce(root string) error {
	if root == "" {
		return nil
	}
	if err := os.RemoveAll(root); err == nil {
		return nil
	}
	makeTreeWritable(root)
	return os.RemoveAll(root)
}

func makeTreeWritable(root string) {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return
	}
	_ = os.Chmod(root, info.Mode().Perm()|0o700)
	stack := []string{root}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, de := range entries {
			p := filepath.Join(dir, de.Name())
			fi, err := os.Lstat(p)
			if err != nil {
				continue
			}
			if fi.IsDir() {
				_ = os.Chmod(p, fi.Mode().Perm()|0o700)
				stack = append(stack, p)
			}
		}
	}
}
