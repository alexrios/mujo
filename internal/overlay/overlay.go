package overlay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"mujo/internal/reflink"
)

const (
	WhiteoutsFile  = ".mujo_whiteouts.json"
	OpaqueDirsFile = ".mujo_opaque.json"
)

// FreezeReport matches mujo-compat JSON output fields.
type FreezeReport struct {
	FilesCopied    uint64  `json:"files_copied"`
	FilesReflinked uint64  `json:"files_reflinked"`
	Symlinks       uint64  `json:"symlinks"`
	Hardlinks      uint64  `json:"hardlinks"`
	Whiteouts      uint64  `json:"whiteouts"`
	OpaqueDirs     uint64  `json:"opaque_dirs"`
	BytesCopied    uint64  `json:"bytes_copied"`
	ElapsedMS      float64 `json:"elapsed_ms"`
}

func isWhiteoutCharDev(st *syscall.Stat_t) bool {
	if (st.Mode & syscall.S_IFMT) != syscall.S_IFCHR {
		return false
	}
	return unix.Major(uint64(st.Rdev)) == 0 && unix.Minor(uint64(st.Rdev)) == 0
}

func isOpaqueDir(path string) bool {
	buf := make([]byte, 8)
	for _, attr := range []string{"trusted.overlay.opaque", "user.overlay.opaque"} {
		n, err := unix.Lgetxattr(path, attr, buf)
		if err == nil && n > 0 && string(buf[:n]) == "y" {
			return true
		}
	}
	return false
}

func tryReflinkOrCopy(src, dst string, mode os.FileMode) (reflinked bool, bytesCopied uint64, err error) {
	sf, err := os.Open(src)
	if err != nil {
		return false, 0, err
	}
	defer sf.Close()

	df, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
	if err != nil {
		return false, 0, err
	}

	if err := reflink.Clone(sf, df); err == nil {
		_ = df.Close()
		_ = os.Chmod(dst, mode.Perm())
		return true, 0, nil
	}

	n, copyErr := io.Copy(df, sf)
	closeErr := df.Close()
	if copyErr != nil {
		return false, 0, copyErr
	}
	if closeErr != nil {
		return false, 0, closeErr
	}
	_ = os.Chmod(dst, mode.Perm())
	return false, uint64(n), nil
}

type copyTask struct {
	src  string
	dst  string
	mode os.FileMode
}

type dirModeTask struct {
	dst  string
	mode os.FileMode
}

// Freeze creates an immutable snapshot of upperdir at out, trying reflink/clonefile
// first and falling back to parallel copy. Preserves hardlinks, symlinks,
// POSIX modes, whiteouts (0/0 char devs and .wh.*), and opaque-dir markers.
func Freeze(upper, out string) (*FreezeReport, error) {
	return FreezeWithExcludes(upper, out, nil)
}

// FreezeWithExcludes creates an immutable snapshot of upperdir at out while
// skipping any path (or descendant) listed in excludePaths.
func FreezeWithExcludes(upper, out string, excludePaths map[string]struct{}) (*FreezeReport, error) {
	t0 := time.Now()
	excludes := NormalizeExcludePaths(excludePaths)
	if err := RemoveAllForce(out); err != nil {
		return nil, fmt.Errorf("remove existing out: %w", err)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir out: %w", err)
	}

	whiteouts := make(map[string]struct{})
	opaqueDirs := make(map[string]struct{})
	var copyTasks []copyTask
	var hardlinkTasks [][2]string
	var dirModes []dirModeTask
	seenInodes := make(map[[2]uint64]string)
	var symlinks uint64

	stack := []string{""}
	for len(stack) > 0 {
		relDir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		srcDir := upper
		dstDir := out
		if relDir != "" {
			srcDir = filepath.Join(upper, relDir)
			dstDir = filepath.Join(out, relDir)
		}
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			return nil, err
		}
		if di, err := os.Lstat(srcDir); err == nil {
			dirModes = append(dirModes, dirModeTask{
				dst:  dstDir,
				mode: di.Mode().Perm(),
			})
		}
		if relDir != "" {
			relDirSlash := filepath.ToSlash(relDir)
			if !IsExcludedPath(relDirSlash, excludes) && isOpaqueDir(srcDir) {
				opaqueDirs[relDirSlash] = struct{}{}
			}
		}

		entries, err := os.ReadDir(srcDir)
		if err != nil {
			return nil, fmt.Errorf("readdir %s: %w", srcDir, err)
		}
		for _, de := range entries {
			name := de.Name()
			relPath := name
			if relDir != "" {
				relPath = filepath.Join(relDir, name)
			}
			relSlash := filepath.ToSlash(relPath)
			if IsExcludedPath(relSlash, excludes) {
				continue
			}
			if name == ".wh..wh..opq" {
				if relDir != "" {
					opqRel := filepath.ToSlash(relDir)
					if !IsExcludedPath(opqRel, excludes) {
						opaqueDirs[opqRel] = struct{}{}
					}
				}
				continue
			}
			if strings.HasPrefix(name, ".wh.") {
				target := strings.TrimPrefix(name, ".wh.")
				whRel := target
				if relDir != "" {
					whRel = filepath.ToSlash(filepath.Join(relDir, target))
				}
				if !IsExcludedPath(whRel, excludes) {
					whiteouts[whRel] = struct{}{}
				}
				continue
			}

			srcPath := filepath.Join(srcDir, name)
			dstPath := filepath.Join(out, relPath)

			info, err := os.Lstat(srcPath)
			if err != nil {
				return nil, fmt.Errorf("lstat %s: %w", srcPath, err)
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok && isWhiteoutCharDev(st) {
				whiteouts[relSlash] = struct{}{}
				continue
			}

			mode := info.Mode()
			if info.IsDir() {
				stack = append(stack, relPath)
			} else if mode&os.ModeSymlink != 0 {
				target, err := os.Readlink(srcPath)
				if err != nil {
					return nil, err
				}
				if err := os.Symlink(target, dstPath); err != nil {
					return nil, err
				}
				symlinks++
			} else if mode.IsRegular() {
				if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
					key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
					if firstDst, exists := seenInodes[key]; exists {
						hardlinkTasks = append(hardlinkTasks, [2]string{firstDst, dstPath})
						continue
					}
					seenInodes[key] = dstPath
				}
				copyTasks = append(copyTasks, copyTask{src: srcPath, dst: dstPath, mode: mode})
			}
		}
	}

	var filesCopied, filesReflinked, bytesCopied atomic.Uint64
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	ch := make(chan copyTask, len(copyTasks))
	for _, t := range copyTasks {
		ch <- t
	}
	close(ch)

	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range ch {
				ref, n, err := tryReflinkOrCopy(task.src, task.dst, task.mode)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
				if ref {
					filesReflinked.Add(1)
				} else {
					filesCopied.Add(1)
					bytesCopied.Add(n)
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	for _, hl := range hardlinkTasks {
		if err := os.Link(hl[0], hl[1]); err != nil {
			return nil, fmt.Errorf("hardlink %s -> %s: %w", hl[0], hl[1], err)
		}
	}

	if len(whiteouts) > 0 {
		list := make([]string, 0, len(whiteouts))
		for k := range whiteouts {
			list = append(list, k)
		}
		sort.Strings(list)
		data, _ := json.Marshal(list)
		if err := os.WriteFile(filepath.Join(out, WhiteoutsFile), data, 0o644); err != nil {
			return nil, err
		}
	}
	if len(opaqueDirs) > 0 {
		list := make([]string, 0, len(opaqueDirs))
		for k := range opaqueDirs {
			list = append(list, k)
		}
		sort.Strings(list)
		data, _ := json.Marshal(list)
		if err := os.WriteFile(filepath.Join(out, OpaqueDirsFile), data, 0o644); err != nil {
			return nil, err
		}
	}

	// Parents are visited first. Restore their modes last so they stay writable.
	for i := len(dirModes) - 1; i >= 0; i-- {
		dm := dirModes[i]
		if err := os.Chmod(dm.dst, dm.mode); err != nil {
			return nil, err
		}
	}

	return &FreezeReport{
		FilesCopied:    filesCopied.Load(),
		FilesReflinked: filesReflinked.Load(),
		Symlinks:       symlinks,
		Hardlinks:      uint64(len(hardlinkTasks)),
		Whiteouts:      uint64(len(whiteouts)),
		OpaqueDirs:     uint64(len(opaqueDirs)),
		BytesCopied:    bytesCopied.Load(),
		ElapsedMS:      float64(time.Since(t0).Nanoseconds()) / 1e6,
	}, nil
}

// FuseOverlay manages an unprivileged fuse-overlayfs workspace with optional
// SharedDeps lower layers (lowerdir=base:deps).
type FuseOverlay struct {
	LowerDirs []string
	UpperDir  string
	WorkDir   string
	MergedDir string
}

func (f *FuseOverlay) Mount() error {
	for _, d := range []string{f.UpperDir, f.WorkDir, f.MergedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	lowers := make([]string, len(f.LowerDirs))
	var files []*os.File
	for i, p := range f.LowerDirs {
		if !strings.ContainsAny(p, `:\,`) {
			lowers[i] = p
			continue
		}
		// fuse-overlayfs splits lowerdir on colons even after libfuse
		// unescapes options. Pass ambiguous paths as inherited directories.
		dir, err := os.Open(p)
		if err != nil {
			return err
		}
		defer dir.Close()
		lowers[i] = fmt.Sprintf("/proc/self/fd/%d", 3+len(files))
		files = append(files, dir)
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", strings.Join(lowers, ":"), EscapeMountOpt(f.UpperDir), EscapeMountOpt(f.WorkDir))
	cmd := exec.Command("fuse-overlayfs", "-o", opts, f.MergedDir)
	cmd.ExtraFiles = files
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

// PersistentKernelOverlay reuses a single `podman unshare` helper process over
// stdin/stdout line protocol (`MOUNT`, `UMOUNT`, `RM`) to amortize userns startup.
type PersistentKernelOverlay struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Scanner
}

func StartPersistentKernelOverlay() (*PersistentKernelOverlay, error) {
	script := `
while IFS= read -r line; do
  set -- $line
  op="$1"
  case "$op" in
    MOUNT)
      if mount -t overlay overlay -o "lowerdir=$2,upperdir=$3,workdir=$4" "$5" 2>&1; then
        echo "OK"
      else
        echo "ERR mount failed"
      fi
      ;;
    UMOUNT)
      if umount "$2" 2>&1; then
        echo "OK"
      else
        echo "ERR umount failed"
      fi
      ;;
    RM)
      if rm -rf "$2" 2>&1; then
        echo "OK"
      else
        echo "ERR rm failed"
      fi
      ;;
    QUIT)
      echo "OK"
      exit 0
      ;;
    *)
      echo "ERR unknown op $op"
      ;;
  esac
done
`
	cmd := exec.Command("podman", "unshare", "sh", "-c", script)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start podman unshare helper: %w", err)
	}
	return &PersistentKernelOverlay{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewScanner(stdout),
	}, nil
}

func (p *PersistentKernelOverlay) send(line string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := io.WriteString(p.stdin, line+"\n"); err != nil {
		return err
	}
	if !p.stdout.Scan() {
		return fmt.Errorf("helper EOF")
	}
	resp := p.stdout.Text()
	if resp != "OK" {
		return fmt.Errorf("helper error: %s", resp)
	}
	return nil
}

func (p *PersistentKernelOverlay) Mount(lowerDirs []string, upper, work, merged string) error {
	for _, d := range []string{upper, work, merged} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return p.send(fmt.Sprintf("MOUNT %s %s %s %s", strings.Join(lowerDirs, ":"), upper, work, merged))
}

func (p *PersistentKernelOverlay) Unmount(merged string) error {
	return p.send("UMOUNT " + merged)
}

func (p *PersistentKernelOverlay) RemoveAll(path string) error {
	return p.send("RM " + path)
}

func (p *PersistentKernelOverlay) Close() error {
	_ = p.send("QUIT")
	_ = p.stdin.Close()
	return p.cmd.Wait()
}

// BtrfsSubvol provides Btrfs subvolume snapshot helpers with auto-detection.
type BtrfsSubvol struct{}

func IsBtrfsDir(dir string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false
	}
	return st.Type == 0x9123683e // BTRFS_SUPER_MAGIC
}

func (BtrfsSubvol) Snapshot(base, dest string, readOnly bool) error {
	args := []string{"subvolume", "snapshot"}
	if readOnly {
		args = append(args, "-r")
	}
	args = append(args, base, dest)
	out, err := exec.Command("btrfs", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("btrfs snapshot failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (BtrfsSubvol) Delete(path string) error {
	out, err := exec.Command("btrfs", "subvolume", "delete", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("btrfs delete failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
