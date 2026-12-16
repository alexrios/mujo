package overlay

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
)

const IgnoreFileName = ".mujo-ignore"

var ignoreTmpSeq atomic.Uint64

// ForkSpec describes inputs for creating a workspace.
type ForkSpec struct {
	Base     string
	Deps     string
	Overlays []string // read-only directories layered above Base (last overlay wins)
	WsDir    string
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
	IgnoreFile  string   `json:"ignore_file,omitempty"`
	CloneTimeNS int64    `json:"clone_time_ns,omitempty"`
}

// WorkspaceBackend abstracts Linux fuse-overlayfs and macOS APFS clonefile workspaces.
type WorkspaceBackend interface {
	Name() string
	Create(spec ForkSpec) (WorkspaceMeta, error)
	Freeze(meta WorkspaceMeta, out string, excludes map[string]struct{}) (*FreezeReport, error)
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

func normalizeRelPath(raw string) string {
	if raw == "" {
		return ""
	}
	p := filepath.ToSlash(raw)
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return ""
	}
	p = path.Clean(p)
	if p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return ""
	}
	return p
}

func normalizeExcludePaths(in map[string]struct{}) map[string]struct{} {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(in))
	for raw := range in {
		if p := normalizeRelPath(raw); p != "" {
			out[p] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func isExcludedPath(rel string, excludes map[string]struct{}) bool {
	if len(excludes) == 0 {
		return false
	}
	if _, ok := excludes[rel]; ok {
		return true
	}
	for cur := rel; ; {
		idx := strings.LastIndexByte(cur, '/')
		if idx < 0 {
			return false
		}
		cur = cur[:idx]
		if _, ok := excludes[cur]; ok {
			return true
		}
	}
}

// LoadIgnoreFile reads newline-delimited POSIX relative paths from ignorePath
// (preserving leading/trailing spaces in filenames, stripping only trailing \r).
func LoadIgnoreFile(ignorePath string) (map[string]struct{}, error) {
	data, err := os.ReadFile(ignorePath)
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{})
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if p := normalizeRelPath(line); p != "" {
			out[p] = struct{}{}
		}
	}
	return out, nil
}

// WriteIgnoreFile writes normalized, deduplicated, sorted POSIX relative paths
// atomically to ignorePath.
func WriteIgnoreFile(ignorePath string, relPaths []string) error {
	seen := make(map[string]struct{}, len(relPaths))
	clean := make([]string, 0, len(relPaths))
	for _, raw := range relPaths {
		if strings.ContainsAny(raw, "\r\n") {
			return fmt.Errorf("overlay path contains newline character: %q", raw)
		}
		if p := normalizeRelPath(raw); p != "" {
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				clean = append(clean, p)
			}
		}
	}
	sort.Strings(clean)

	var buf strings.Builder
	for _, p := range clean {
		buf.WriteString(p)
		buf.WriteByte('\n')
	}

	dir := filepath.Dir(ignorePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".tmp.ignore.%d.%d", os.Getpid(), ignoreTmpSeq.Add(1)))
	if err := os.WriteFile(tmp, []byte(buf.String()), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, ignorePath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// BuildLowerDirs builds the ordered OverlayFS lowerdir list where later overlays
// win over earlier overlays, overlays sit above base, and optional deps sits lowest:
// <ovN>:...:<ov1>:<base>[:<deps>].
func BuildLowerDirs(baseRoot, deps string, overlays []string) []string {
	lowers := make([]string, 0, len(overlays)+2)
	for i := len(overlays) - 1; i >= 0; i-- {
		if overlays[i] != "" {
			lowers = append(lowers, overlays[i])
		}
	}
	if baseRoot != "" {
		lowers = append(lowers, baseRoot)
	}
	if deps != "" {
		lowers = append(lowers, deps)
	}
	return lowers
}

// EscapeMountOpt escapes a path for a single libfuse -o mount option value.
func EscapeMountOpt(p string) string {
	return strings.NewReplacer(`\`, `\\`, `,`, `\,`).Replace(p)
}

// EscapeLowerDirOpt escapes a path for fuse-overlayfs lowerdir=: first escaping
// \ and : for overlayfs splitting, then escaping \ and , for libfuse parsing.
func EscapeLowerDirOpt(p string) string {
	ovlEscaped := strings.NewReplacer(`\`, `\\`, `:`, `\:`).Replace(p)
	return EscapeMountOpt(ovlEscaped)
}

// CollectOverlayIgnorePaths walks all overlay directories and returns the POSIX
// relative paths of every entry materialized from overlays. Directories that
// already exist as real directories in baseRoot (or deps) are omitted so shared
// directories (e.g. .github/) never exclude L1 siblings on commit.
func CollectOverlayIgnorePaths(baseRoot, deps string, overlays []string) ([]string, error) {
	if len(overlays) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{})
	var out []string

	isBaseDir := func(relSlash string) bool {
		relOS := filepath.FromSlash(relSlash)
		if baseRoot != "" {
			if fi, err := os.Lstat(filepath.Join(baseRoot, relOS)); err == nil && fi.IsDir() {
				return true
			}
		}
		if deps != "" {
			if fi, err := os.Lstat(filepath.Join(deps, relOS)); err == nil && fi.IsDir() {
				return true
			}
		}
		return false
	}

	for _, ov := range overlays {
		if ov == "" {
			continue
		}
		info, err := os.Stat(ov)
		if err != nil {
			return nil, fmt.Errorf("stat overlay %s: %w", ov, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("overlay %s is not a directory", ov)
		}
		stack := []string{""}
		for len(stack) > 0 {
			relDir := stack[len(stack)-1]
			stack = stack[:len(stack)-1]

			dirPath := ov
			if relDir != "" {
				dirPath = filepath.Join(ov, relDir)
			}
			entries, err := os.ReadDir(dirPath)
			if err != nil {
				return nil, fmt.Errorf("readdir overlay %s: %w", dirPath, err)
			}
			for _, de := range entries {
				name := de.Name()
				if strings.ContainsAny(name, "\r\n") {
					return nil, fmt.Errorf("overlay entry name contains newline: %q", name)
				}
				relPath := name
				if relDir != "" {
					relPath = filepath.Join(relDir, name)
				}
				relSlash := filepath.ToSlash(relPath)
				full := filepath.Join(dirPath, name)
				fi, err := os.Lstat(full)
				if err != nil {
					return nil, fmt.Errorf("lstat overlay %s: %w", full, err)
				}
				if fi.IsDir() {
					stack = append(stack, relPath)
					if isBaseDir(relSlash) {
						continue
					}
				}
				if _, ok := seen[relSlash]; !ok {
					seen[relSlash] = struct{}{}
					out = append(out, relSlash)
				}
			}
		}
	}
	sort.Strings(out)
	return out, nil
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
