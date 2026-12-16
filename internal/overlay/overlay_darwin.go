//go:build darwin

package overlay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// DefaultBackend returns the native macOS workspace backend (APFS clonefile).
func DefaultBackend() WorkspaceBackend {
	return &APFSClone{}
}

// BackendByName resolves a workspace backend by persisted name.
func BackendByName(name string) (WorkspaceBackend, error) {
	switch name {
	case "apfs-clone":
		return &APFSClone{}, nil
	case "":
		return nil, fmt.Errorf("unsupported workspace backend %q on darwin", "fuse-overlay")
	default:
		return nil, fmt.Errorf("unsupported workspace backend %q on darwin", name)
	}
}

// APFSClone implements WorkspaceBackend on macOS APFS using zero-copy clonefile(2)
// and parallel metadata diff Freeze.
type APFSClone struct{}

func (*APFSClone) Name() string {
	return "apfs-clone"
}

func fsTypeName(raw []byte) string {
	if idx := bytes.IndexByte(raw, 0); idx >= 0 {
		return string(raw[:idx])
	}
	return string(raw)
}

func existingAncestor(p string) (string, error) {
	cur := p
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %s", p)
		}
		cur = parent
	}
}

func verifyAPFSAndSameDevice(srcDir, wsDir string) error {
	wsCheck, err := existingAncestor(wsDir)
	if err != nil {
		return err
	}
	var srcFS, wsFS unix.Statfs_t
	if err := unix.Statfs(srcDir, &srcFS); err != nil {
		return fmt.Errorf("statfs %s: %w", srcDir, err)
	}
	if err := unix.Statfs(wsCheck, &wsFS); err != nil {
		return fmt.Errorf("statfs %s: %w", wsCheck, err)
	}
	srcType := fsTypeName(srcFS.Fstypename[:])
	wsType := fsTypeName(wsFS.Fstypename[:])
	if srcType != "apfs" {
		return fmt.Errorf("source %s is on %q filesystem; APFS is required for apfs-clone", srcDir, srcType)
	}
	if wsType != "apfs" {
		return fmt.Errorf("workspace %s is on %q filesystem; APFS is required for apfs-clone", wsDir, wsType)
	}
	var srcSt, wsSt unix.Stat_t
	if err := unix.Stat(srcDir, &srcSt); err != nil {
		return fmt.Errorf("stat %s: %w", srcDir, err)
	}
	if err := unix.Stat(wsCheck, &wsSt); err != nil {
		return fmt.Errorf("stat %s: %w", wsCheck, err)
	}
	if srcSt.Dev != wsSt.Dev {
		return fmt.Errorf("workspace %s (dev=%d) and base %s (dev=%d) are on different volumes (%w): place --ws on the same APFS volume", wsDir, wsSt.Dev, srcDir, srcSt.Dev, unix.EXDEV)
	}
	return nil
}

func statMtimeNS(st *syscall.Stat_t) int64 {
	return st.Mtimespec.Sec*1e9 + st.Mtimespec.Nsec
}

func statCtimeNS(st *syscall.Stat_t) int64 {
	return st.Ctimespec.Sec*1e9 + st.Ctimespec.Nsec
}

func readDarwinUserXattrs(path string) map[string]string {
	sz, err := unix.Llistxattr(path, nil)
	if err != nil || sz <= 0 {
		return nil
	}
	buf := make([]byte, sz)
	n, err := unix.Llistxattr(path, buf)
	if err != nil || n <= 0 {
		return nil
	}
	var out map[string]string
	for _, rawName := range bytes.Split(buf[:n], []byte{0}) {
		if len(rawName) == 0 {
			continue
		}
		name := string(rawName)
		if !strings.HasPrefix(name, "user.") || strings.HasPrefix(name, "user.overlay.") {
			continue
		}
		vsz, err := unix.Lgetxattr(path, name, nil)
		if err != nil || vsz < 0 {
			continue
		}
		vbuf := make([]byte, vsz)
		if vsz > 0 {
			vn, err := unix.Lgetxattr(path, name, vbuf)
			if err != nil {
				continue
			}
			vbuf = vbuf[:vn]
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[name] = base64.StdEncoding.EncodeToString(vbuf)
	}
	return out
}

func writeDarwinUserXattrs(path string, xattrs map[string]string) error {
	for name, b64 := range xattrs {
		if !strings.HasPrefix(name, "user.") || strings.HasPrefix(name, "user.overlay.") {
			continue
		}
		val, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return err
		}
		if err := unix.Lsetxattr(path, name, val, 0); err != nil {
			if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
				continue
			}
			return err
		}
	}
	return nil
}

// resolveActualEntryName returns the exact on-disk directory entry spelling in
// parentDir matching name (exact match first, then case-insensitive match for APFS).
func resolveActualEntryName(parentDir, name string) (string, bool) {
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return "", false
	}
	var foldMatch string
	for _, de := range entries {
		en := de.Name()
		if en == name {
			return en, true
		}
		if foldMatch == "" && strings.EqualFold(en, name) {
			foldMatch = en
		}
	}
	if foldMatch != "" {
		return foldMatch, true
	}
	return "", false
}

// mergeOverlayInto applies an external read-only overlay into dstRoot (ws/merged)
// using clonefile (0444 for regular files) and records every materialized entry's
// actual on-disk POSIX relative path in ignoreSet (omitting directories that already
// exist as real directories in baseRoot, preserving exact case on APFS).
func mergeOverlayInto(srcRoot, dstRoot, baseRoot string, ignoreSet map[string]struct{}) error {
	type restoreDirMode struct {
		path string
		mode os.FileMode
	}
	var tempWritable []restoreDirMode
	writableSet := make(map[string]struct{})
	ensureWritableDir := func(dir string) error {
		if _, ok := writableSet[dir]; ok {
			return nil
		}
		fi, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if fi.Mode().Perm()&0o200 == 0 {
			if err := os.Chmod(dir, fi.Mode().Perm()|0o700); err != nil {
				return err
			}
			tempWritable = append(tempWritable, restoreDirMode{path: dir, mode: fi.Mode().Perm()})
			writableSet[dir] = struct{}{}
		}
		return nil
	}
	defer func() {
		for i := len(tempWritable) - 1; i >= 0; i-- {
			_ = os.Chmod(tempWritable[i].path, tempWritable[i].mode)
		}
	}()

	type dirPair struct {
		srcRel string
		dstRel string
	}

	var newDirs []restoreDirMode
	stack := []dirPair{{srcRel: "", dstRel: ""}}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		srcDir := srcRoot
		dstDir := dstRoot
		if cur.srcRel != "" {
			srcDir = filepath.Join(srcRoot, cur.srcRel)
		}
		if cur.dstRel != "" {
			dstDir = filepath.Join(dstRoot, cur.dstRel)
		}
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			return fmt.Errorf("readdir overlay %s: %w", srcDir, err)
		}
		for _, de := range entries {
			name := de.Name()
			if strings.ContainsAny(name, "\r\n") {
				return fmt.Errorf("overlay entry name contains newline: %q", name)
			}
			childSrcRel := name
			if cur.srcRel != "" {
				childSrcRel = filepath.Join(cur.srcRel, name)
			}
			srcPath := filepath.Join(srcDir, name)
			dstPath := filepath.Join(dstDir, name)

			sinfo, err := os.Lstat(srcPath)
			if err != nil {
				return fmt.Errorf("lstat overlay %s: %w", srcPath, err)
			}
			dinfo, derr := os.Lstat(dstPath)
			dstExists := derr == nil

			actualName := name
			if dstExists {
				if onDisk, ok := resolveActualEntryName(dstDir, name); ok {
					actualName = onDisk
				}
			}
			childDstRel := actualName
			if cur.dstRel != "" {
				childDstRel = filepath.Join(cur.dstRel, actualName)
			}

			if sinfo.IsDir() {
				baseIsDir := false
				if baseRoot != "" {
					baseParent := baseRoot
					if cur.dstRel != "" {
						baseParent = filepath.Join(baseRoot, cur.dstRel)
					}
					if bfi, berr := os.Lstat(filepath.Join(baseParent, actualName)); berr == nil && bfi.IsDir() {
						baseIsDir = true
					}
				}
				if dstExists {
					if dinfo.IsDir() {
						if !baseIsDir {
							ignoreSet[filepath.ToSlash(childDstRel)] = struct{}{}
						}
						stack = append(stack, dirPair{srcRel: childSrcRel, dstRel: childDstRel})
						continue
					}
					if err := ensureWritableDir(dstDir); err != nil {
						return err
					}
					if err := os.Remove(filepath.Join(dstDir, actualName)); err != nil {
						return err
					}
					actualName = name
					childDstRel = name
					if cur.dstRel != "" {
						childDstRel = filepath.Join(cur.dstRel, name)
					}
				}
				if err := ensureWritableDir(dstDir); err != nil {
					return err
				}
				newDirPath := filepath.Join(dstDir, actualName)
				if err := os.Mkdir(newDirPath, sinfo.Mode().Perm()|0o700); err != nil {
					return err
				}
				newDirs = append(newDirs, restoreDirMode{path: newDirPath, mode: sinfo.Mode().Perm()})
				if !baseIsDir {
					ignoreSet[filepath.ToSlash(childDstRel)] = struct{}{}
				}
				stack = append(stack, dirPair{srcRel: childSrcRel, dstRel: childDstRel})
				continue
			}

			if !(sinfo.Mode()&os.ModeSymlink != 0 || sinfo.Mode().IsRegular()) {
				continue
			}

			if err := ensureWritableDir(dstDir); err != nil {
				return err
			}
			if dstExists && dinfo.IsDir() {
				ignoreSet[filepath.ToSlash(childDstRel)] = struct{}{}
				if err := RemoveAllForce(filepath.Join(dstDir, actualName)); err != nil {
					return err
				}
				actualName = name
			} else if dstExists && actualName != name {
				// Record the replaced case-variant base name too so Freeze does not emit a false whiteout.
				ignoreSet[filepath.ToSlash(childDstRel)] = struct{}{}
				if err := os.Remove(filepath.Join(dstDir, actualName)); err != nil {
					return err
				}
				actualName = name
			}

			finalDst := filepath.Join(dstDir, actualName)
			finalRel := actualName
			if cur.dstRel != "" {
				finalRel = filepath.Join(cur.dstRel, actualName)
			}

			if sinfo.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(srcPath)
				if err != nil {
					return err
				}
				if _, lerr := os.Lstat(finalDst); lerr == nil {
					if err := os.Remove(finalDst); err != nil {
						return err
					}
				}
				if err := os.Symlink(target, finalDst); err != nil {
					return err
				}
				ignoreSet[filepath.ToSlash(finalRel)] = struct{}{}
				continue
			}
			if sinfo.Mode().IsRegular() {
				if _, _, err := tryReflinkOrCopy(srcPath, finalDst, 0o444); err != nil {
					return err
				}
				if onDisk, ok := resolveActualEntryName(dstDir, actualName); ok {
					if cur.dstRel != "" {
						finalRel = filepath.Join(cur.dstRel, onDisk)
					} else {
						finalRel = onDisk
					}
				}
				ignoreSet[filepath.ToSlash(finalRel)] = struct{}{}
			}
		}
	}
	for i := len(newDirs) - 1; i >= 0; i-- {
		_ = os.Chmod(newDirs[i].path, newDirs[i].mode)
	}
	return nil
}

// mergeDepsInto merges shared deps into dstRoot without overwriting existing entries.
func mergeDepsInto(depsRoot, dstRoot string) error {
	type restoreDirMode struct {
		path string
		mode os.FileMode
	}
	var tempWritable []restoreDirMode
	writableSet := make(map[string]struct{})
	ensureWritableDir := func(dir string) error {
		if _, ok := writableSet[dir]; ok {
			return nil
		}
		fi, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if fi.Mode().Perm()&0o200 == 0 {
			if err := os.Chmod(dir, fi.Mode().Perm()|0o700); err != nil {
				return err
			}
			tempWritable = append(tempWritable, restoreDirMode{path: dir, mode: fi.Mode().Perm()})
			writableSet[dir] = struct{}{}
		}
		return nil
	}
	defer func() {
		for i := len(tempWritable) - 1; i >= 0; i-- {
			_ = os.Chmod(tempWritable[i].path, tempWritable[i].mode)
		}
	}()

	var newDirs []restoreDirMode
	stack := []string{""}
	for len(stack) > 0 {
		relDir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		srcDir := depsRoot
		dstDir := dstRoot
		if relDir != "" {
			srcDir = filepath.Join(depsRoot, relDir)
			dstDir = filepath.Join(dstRoot, relDir)
		}
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			return fmt.Errorf("readdir deps %s: %w", srcDir, err)
		}
		for _, de := range entries {
			name := de.Name()
			relPath := name
			if relDir != "" {
				relPath = filepath.Join(relDir, name)
			}
			srcPath := filepath.Join(srcDir, name)
			dstPath := filepath.Join(dstDir, name)

			sinfo, err := os.Lstat(srcPath)
			if err != nil {
				return err
			}
			dinfo, derr := os.Lstat(dstPath)
			dstExists := derr == nil

			if sinfo.IsDir() {
				if dstExists {
					if dinfo.IsDir() {
						stack = append(stack, relPath)
					}
					continue
				}
				if err := ensureWritableDir(dstDir); err != nil {
					return err
				}
				if err := os.Mkdir(dstPath, sinfo.Mode().Perm()|0o700); err != nil {
					return err
				}
				newDirs = append(newDirs, restoreDirMode{path: dstPath, mode: sinfo.Mode().Perm()})
				stack = append(stack, relPath)
				continue
			}
			if dstExists {
				continue
			}
			if err := ensureWritableDir(dstDir); err != nil {
				return err
			}
			if sinfo.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(srcPath)
				if err != nil {
					return err
				}
				if err := os.Symlink(target, dstPath); err != nil {
					return err
				}
			} else if sinfo.Mode().IsRegular() {
				if _, _, err := tryReflinkOrCopy(srcPath, dstPath, sinfo.Mode()); err != nil {
					return err
				}
			}
		}
	}
	for i := len(newDirs) - 1; i >= 0; i-- {
		_ = os.Chmod(newDirs[i].path, newDirs[i].mode)
	}
	return nil
}

func (a *APFSClone) Create(spec ForkSpec) (WorkspaceMeta, error) {
	if spec.Base == "" {
		return WorkspaceMeta{}, fmt.Errorf("apfs-clone requires base directory")
	}
	if spec.WsDir == "" {
		return WorkspaceMeta{}, fmt.Errorf("apfs-clone requires workspace directory")
	}
	baseAbs, err := filepath.Abs(spec.Base)
	if err != nil {
		return WorkspaceMeta{}, err
	}
	wsAbs, err := filepath.Abs(spec.WsDir)
	if err != nil {
		return WorkspaceMeta{}, err
	}
	if err := verifyAPFSAndSameDevice(baseAbs, wsAbs); err != nil {
		return WorkspaceMeta{}, err
	}
	if err := os.MkdirAll(filepath.Dir(wsAbs), 0o755); err != nil {
		return WorkspaceMeta{}, err
	}
	createdWsDir := true
	if err := os.Mkdir(wsAbs, 0o755); err != nil {
		if !os.IsExist(err) {
			return WorkspaceMeta{}, err
		}
		fi, serr := os.Stat(wsAbs)
		if serr != nil {
			return WorkspaceMeta{}, serr
		}
		if !fi.IsDir() {
			return WorkspaceMeta{}, fmt.Errorf("workspace path %s exists and is not a directory", wsAbs)
		}
		for _, sub := range []string{"base", "merged", "ws.json"} {
			if _, lerr := os.Lstat(filepath.Join(wsAbs, sub)); lerr == nil {
				return WorkspaceMeta{}, fmt.Errorf("workspace already exists at %s", wsAbs)
			}
		}
		createdWsDir = false
	}

	wsBase := filepath.Join(wsAbs, "base")
	wsMerged := filepath.Join(wsAbs, "merged")
	ignoreFilePath := filepath.Join(wsAbs, IgnoreFileName)
	cleanupOnErr := func() {
		if createdWsDir {
			_ = RemoveAllForce(wsAbs)
		} else {
			_ = RemoveAllForce(wsBase)
			_ = RemoveAllForce(wsMerged)
			_ = os.Remove(ignoreFilePath)
		}
	}

	overlayAbs := make([]string, 0, len(spec.Overlays))
	for _, ov := range spec.Overlays {
		if ov == "" {
			continue
		}
		abs, err := filepath.Abs(ov)
		if err != nil {
			cleanupOnErr()
			return WorkspaceMeta{}, err
		}
		fi, err := os.Stat(abs)
		if err != nil {
			cleanupOnErr()
			return WorkspaceMeta{}, fmt.Errorf("stat overlay %s: %w", abs, err)
		}
		if !fi.IsDir() {
			cleanupOnErr()
			return WorkspaceMeta{}, fmt.Errorf("overlay %s is not a directory", abs)
		}
		overlayAbs = append(overlayAbs, abs)
	}

	if err := unix.Clonefile(baseAbs, wsBase, unix.CLONE_NOOWNERCOPY); err != nil {
		cleanupOnErr()
		return WorkspaceMeta{}, fmt.Errorf("apfs clonefile base %s -> %s: %w", baseAbs, wsBase, err)
	}
	if spec.Deps != "" {
		if err := mergeDepsInto(spec.Deps, wsBase); err != nil {
			cleanupOnErr()
			return WorkspaceMeta{}, fmt.Errorf("apply deps %s: %w", spec.Deps, err)
		}
	}
	if err := unix.Clonefile(wsBase, wsMerged, unix.CLONE_NOOWNERCOPY); err != nil {
		cleanupOnErr()
		return WorkspaceMeta{}, fmt.Errorf("apfs clonefile merged %s -> %s: %w", wsBase, wsMerged, err)
	}

	// Capture an APFS kernel ctime watermark strictly after wsMerged was cloned.
	var cloneTimeNS int64
	probe := filepath.Join(wsAbs, ".ctime-probe")
	if err := os.WriteFile(probe, nil, 0o600); err == nil {
		if fi, serr := os.Lstat(probe); serr == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				cloneTimeNS = statCtimeNS(st)
			}
		}
		_ = os.Remove(probe)
	}

	var ignoreFile string
	if len(overlayAbs) > 0 {
		ignoreSet := make(map[string]struct{})
		for _, ov := range overlayAbs {
			if err := mergeOverlayInto(ov, wsMerged, wsBase, ignoreSet); err != nil {
				cleanupOnErr()
				return WorkspaceMeta{}, fmt.Errorf("apply overlay %s: %w", ov, err)
			}
		}
		ignorePaths := make([]string, 0, len(ignoreSet))
		for p := range ignoreSet {
			ignorePaths = append(ignorePaths, p)
		}
		if err := WriteIgnoreFile(ignoreFilePath, ignorePaths); err != nil {
			cleanupOnErr()
			return WorkspaceMeta{}, err
		}
		ignoreFile = ignoreFilePath
	}

	return WorkspaceMeta{
		Backend:     a.Name(),
		WsDir:       wsAbs,
		BaseDir:     wsBase,
		MergedDir:   wsMerged,
		IgnoreFile:  ignoreFile,
		CloneTimeNS: cloneTimeNS,
	}, nil
}

func (*APFSClone) Freeze(meta WorkspaceMeta, out string, excludePaths map[string]struct{}) (*FreezeReport, error) {
	t0 := time.Now()
	if meta.BaseDir == "" || meta.MergedDir == "" {
		return nil, fmt.Errorf("apfs-clone freeze requires base_dir and merged_dir in workspace metadata")
	}
	excludes := normalizeExcludePaths(excludePaths)
	if err := RemoveAllForce(out); err != nil {
		return nil, fmt.Errorf("remove existing out: %w", err)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir out: %w", err)
	}

	type diffTask struct {
		relDir     string
		mergedOnly bool
	}
	type regDiff struct {
		rel   string
		src   string
		mode  os.FileMode
		dev   uint64
		ino   uint64
		nlink uint64
	}
	type symlinkDiff struct {
		rel    string
		target string
		xattrs map[string]string
	}
	type dirDiff struct {
		rel    string
		mode   os.FileMode
		xattrs map[string]string
	}

	var (
		mu          sync.Mutex
		cond        = sync.NewCond(&mu)
		queue       = []diffTask{{relDir: "", mergedOnly: false}}
		pending     = 1
		firstErr    error
		whiteouts   = make(map[string]struct{})
		regDiffs    []regDiff
		symDiffs    []symlinkDiff
		dirDiffs    []dirDiff
		cloneTimeNS = meta.CloneTimeNS
	)

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}

	setErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		cond.Broadcast()
		mu.Unlock()
	}

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(queue) == 0 && pending > 0 && firstErr == nil {
					cond.Wait()
				}
				if firstErr != nil || (len(queue) == 0 && pending == 0) {
					mu.Unlock()
					return
				}
				task := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				mu.Unlock()

				var (
					localQueue []diffTask
					localWh    []string
					localRegs  []regDiff
					localSyms  []symlinkDiff
					localDirs  []dirDiff
				)

				mergedDirPath := meta.MergedDir
				baseDirPath := meta.BaseDir
				if task.relDir != "" {
					mergedDirPath = filepath.Join(meta.MergedDir, task.relDir)
					baseDirPath = filepath.Join(meta.BaseDir, task.relDir)
				}

				mergedEntries, err := os.ReadDir(mergedDirPath)
				if err != nil {
					setErr(fmt.Errorf("readdir merged %s: %w", mergedDirPath, err))
					return
				}
				mergedMap := make(map[string]os.DirEntry, len(mergedEntries))
				for _, de := range mergedEntries {
					mergedMap[de.Name()] = de
				}

				var baseMap map[string]os.DirEntry
				if !task.mergedOnly {
					baseEntries, err := os.ReadDir(baseDirPath)
					if err != nil {
						setErr(fmt.Errorf("readdir base %s: %w", baseDirPath, err))
						return
					}
					baseMap = make(map[string]os.DirEntry, len(baseEntries))
					for _, de := range baseEntries {
						baseMap[de.Name()] = de
					}
				}

				emitMerged := func(relOS, relSlash, mPath string, mInfo os.FileInfo) error {
					mode := mInfo.Mode()
					if mInfo.IsDir() {
						localDirs = append(localDirs, dirDiff{
							rel:    relSlash,
							mode:   mode.Perm(),
							xattrs: readDarwinUserXattrs(mPath),
						})
						localQueue = append(localQueue, diffTask{relDir: relOS, mergedOnly: true})
						return nil
					}
					if mode&os.ModeSymlink != 0 {
						target, err := os.Readlink(mPath)
						if err != nil {
							return err
						}
						localSyms = append(localSyms, symlinkDiff{
							rel:    relSlash,
							target: target,
							xattrs: readDarwinUserXattrs(mPath),
						})
						return nil
					}
					if mode.IsRegular() {
						var dev, ino, nlink uint64
						if st, ok := mInfo.Sys().(*syscall.Stat_t); ok {
							dev = uint64(st.Dev)
							ino = uint64(st.Ino)
							nlink = uint64(st.Nlink)
						}
						localRegs = append(localRegs, regDiff{
							rel:   relSlash,
							src:   mPath,
							mode:  mode,
							dev:   dev,
							ino:   ino,
							nlink: nlink,
						})
					}
					return nil
				}

				for name := range baseMap {
					if _, exists := mergedMap[name]; exists {
						continue
					}
					relOS := name
					if task.relDir != "" {
						relOS = filepath.Join(task.relDir, name)
					}
					relSlash := filepath.ToSlash(relOS)
					if isExcludedPath(relSlash, excludes) {
						continue
					}
					localWh = append(localWh, relSlash)
				}

				for name := range mergedMap {
					relOS := name
					if task.relDir != "" {
						relOS = filepath.Join(task.relDir, name)
					}
					relSlash := filepath.ToSlash(relOS)
					if isExcludedPath(relSlash, excludes) {
						continue
					}
					mPath := filepath.Join(mergedDirPath, name)
					mInfo, err := os.Lstat(mPath)
					if err != nil {
						setErr(fmt.Errorf("lstat merged %s: %w", mPath, err))
						return
					}
					if _, inBase := baseMap[name]; !inBase {
						if err := emitMerged(relOS, relSlash, mPath, mInfo); err != nil {
							setErr(err)
							return
						}
						continue
					}

					bPath := filepath.Join(baseDirPath, name)
					bInfo, err := os.Lstat(bPath)
					if err != nil {
						setErr(fmt.Errorf("lstat base %s: %w", bPath, err))
						return
					}
					sb, okB := bInfo.Sys().(*syscall.Stat_t)
					sm, okM := mInfo.Sys().(*syscall.Stat_t)
					if !okB || !okM {
						setErr(fmt.Errorf("missing Stat_t for %s", relSlash))
						return
					}

					if (sb.Mode & syscall.S_IFMT) != (sm.Mode & syscall.S_IFMT) {
						localWh = append(localWh, relSlash)
						if err := emitMerged(relOS, relSlash, mPath, mInfo); err != nil {
							setErr(err)
							return
						}
						continue
					}

					if mInfo.IsDir() {
						localQueue = append(localQueue, diffTask{relDir: relOS, mergedOnly: false})
						modeChanged := (sb.Mode & 0o7777) != (sm.Mode & 0o7777)
						xattrChanged := false
						var mXattrs map[string]string
						if !modeChanged && (cloneTimeNS == 0 || statCtimeNS(sm) > cloneTimeNS) {
							mXattrs = readDarwinUserXattrs(mPath)
							bXattrs := readDarwinUserXattrs(bPath)
							xattrChanged = !maps.Equal(bXattrs, mXattrs)
						} else if modeChanged {
							mXattrs = readDarwinUserXattrs(mPath)
						}
						if modeChanged || xattrChanged {
							localDirs = append(localDirs, dirDiff{
								rel:    relSlash,
								mode:   mInfo.Mode().Perm(),
								xattrs: mXattrs,
							})
						}
						continue
					}

					if mInfo.Mode()&os.ModeSymlink != 0 {
						bt, err := os.Readlink(bPath)
						if err != nil {
							setErr(err)
							return
						}
						mt, err := os.Readlink(mPath)
						if err != nil {
							setErr(err)
							return
						}
						changed := bt != mt
						var mXattrs map[string]string
						if !changed && (cloneTimeNS == 0 || statCtimeNS(sm) > cloneTimeNS) {
							mXattrs = readDarwinUserXattrs(mPath)
							bXattrs := readDarwinUserXattrs(bPath)
							changed = !maps.Equal(bXattrs, mXattrs)
						} else if changed {
							mXattrs = readDarwinUserXattrs(mPath)
						}
						if changed {
							localSyms = append(localSyms, symlinkDiff{
								rel:    relSlash,
								target: mt,
								xattrs: mXattrs,
							})
						}
						continue
					}

					if mInfo.Mode().IsRegular() {
						sameMeta := (sb.Mode&0o7777) == (sm.Mode&0o7777) &&
							sb.Size == sm.Size &&
							statMtimeNS(sb) == statMtimeNS(sm)
						ctimeUnchanged := false
						if cloneTimeNS > 0 {
							ctimeUnchanged = statCtimeNS(sm) <= cloneTimeNS
						} else {
							ctimeUnchanged = statCtimeNS(sb) == statCtimeNS(sm)
						}
						if sameMeta && ctimeUnchanged {
							continue
						}
						localRegs = append(localRegs, regDiff{
							rel:   relSlash,
							src:   mPath,
							mode:  mInfo.Mode(),
							dev:   uint64(sm.Dev),
							ino:   uint64(sm.Ino),
							nlink: uint64(sm.Nlink),
						})
					}
				}

				mu.Lock()
				if len(localQueue) > 0 {
					queue = append(queue, localQueue...)
					pending += len(localQueue)
				}
				for _, wh := range localWh {
					whiteouts[wh] = struct{}{}
				}
				if len(localRegs) > 0 {
					regDiffs = append(regDiffs, localRegs...)
				}
				if len(localSyms) > 0 {
					symDiffs = append(symDiffs, localSyms...)
				}
				if len(localDirs) > 0 {
					dirDiffs = append(dirDiffs, localDirs...)
				}
				pending--
				if len(localQueue) > 0 || pending == 0 {
					cond.Broadcast()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	sort.Slice(regDiffs, func(i, j int) bool { return regDiffs[i].rel < regDiffs[j].rel })
	sort.Slice(symDiffs, func(i, j int) bool { return symDiffs[i].rel < symDiffs[j].rel })
	sort.Slice(dirDiffs, func(i, j int) bool { return dirDiffs[i].rel < dirDiffs[j].rel })

	dirMeta := make(map[string]dirDiff, len(dirDiffs))
	for _, d := range dirDiffs {
		dirMeta[d.rel] = d
	}
	recordAncestors := func(relSlash string) error {
		for cur := relSlash; ; {
			idx := strings.LastIndexByte(cur, '/')
			if idx < 0 {
				return nil
			}
			cur = cur[:idx]
			if _, ok := dirMeta[cur]; ok {
				continue
			}
			mPath := filepath.Join(meta.MergedDir, filepath.FromSlash(cur))
			fi, err := os.Lstat(mPath)
			if err != nil {
				return err
			}
			dirMeta[cur] = dirDiff{
				rel:    cur,
				mode:   fi.Mode().Perm(),
				xattrs: readDarwinUserXattrs(mPath),
			}
		}
	}
	for _, d := range dirDiffs {
		if err := recordAncestors(d.rel); err != nil {
			return nil, err
		}
	}
	for _, r := range regDiffs {
		if err := recordAncestors(r.rel); err != nil {
			return nil, err
		}
	}
	for _, s := range symDiffs {
		if err := recordAncestors(s.rel); err != nil {
			return nil, err
		}
	}

	allDirs := make([]dirDiff, 0, len(dirMeta))
	for _, d := range dirMeta {
		allDirs = append(allDirs, d)
	}
	sort.Slice(allDirs, func(i, j int) bool {
		di := strings.Count(allDirs[i].rel, "/")
		dj := strings.Count(allDirs[j].rel, "/")
		if di != dj {
			return di < dj
		}
		return allDirs[i].rel < allDirs[j].rel
	})
	for _, d := range allDirs {
		dst := filepath.Join(out, filepath.FromSlash(d.rel))
		if err := os.MkdirAll(dst, (d.mode&0o777)|0o700); err != nil {
			return nil, err
		}
	}

	var copyTasks []copyTask
	var hardlinkTasks [][2]string
	seenInodes := make(map[[2]uint64]string)
	for _, r := range regDiffs {
		dst := filepath.Join(out, filepath.FromSlash(r.rel))
		if r.nlink > 1 {
			key := [2]uint64{r.dev, r.ino}
			if firstDst, exists := seenInodes[key]; exists {
				hardlinkTasks = append(hardlinkTasks, [2]string{firstDst, dst})
				continue
			}
			seenInodes[key] = dst
		}
		copyTasks = append(copyTasks, copyTask{src: r.src, dst: dst, mode: r.mode})
	}

	var filesCopied, filesReflinked, bytesCopied atomic.Uint64
	copyCh := make(chan copyTask, len(copyTasks))
	for _, t := range copyTasks {
		copyCh <- t
	}
	close(copyCh)

	var copyErr error
	var copyErrOnce sync.Once
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range copyCh {
				ref, n, err := tryReflinkOrCopy(task.src, task.dst, task.mode)
				if err != nil {
					copyErrOnce.Do(func() { copyErr = err })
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
	if copyErr != nil {
		return nil, copyErr
	}

	for _, s := range symDiffs {
		dst := filepath.Join(out, filepath.FromSlash(s.rel))
		if err := os.Symlink(s.target, dst); err != nil {
			return nil, err
		}
		if len(s.xattrs) > 0 {
			_ = writeDarwinUserXattrs(dst, s.xattrs)
		}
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

	for i := len(allDirs) - 1; i >= 0; i-- {
		d := allDirs[i]
		dst := filepath.Join(out, filepath.FromSlash(d.rel))
		if len(d.xattrs) > 0 {
			_ = writeDarwinUserXattrs(dst, d.xattrs)
		}
		if err := os.Chmod(dst, d.mode); err != nil {
			return nil, fmt.Errorf("chmod dir %s: %w", dst, err)
		}
	}

	return &FreezeReport{
		FilesCopied:    filesCopied.Load(),
		FilesReflinked: filesReflinked.Load(),
		Symlinks:       uint64(len(symDiffs)),
		Hardlinks:      uint64(len(hardlinkTasks)),
		Whiteouts:      uint64(len(whiteouts)),
		BytesCopied:    bytesCopied.Load(),
		ElapsedMS:      float64(time.Since(t0).Nanoseconds()) / 1e6,
	}, nil
}

func (*APFSClone) Discard(meta WorkspaceMeta) error {
	return RemoveAllForce(resolveWsDir(meta))
}
