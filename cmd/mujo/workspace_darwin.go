package main

import (
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"mujo/internal/cas"
	"mujo/internal/overlay"
)

// Record the cloned inode, not the source. Restoring mtime after a write
// cannot restore ctime. Directory mtimes also change on child creation.
type stamp struct {
	Ino              uint64
	Change, Modified int64
	Size             int64
	Mode             os.FileMode
	Links            uint16
	Dependency       bool
}

func fingerprint(info fs.FileInfo, dep bool) stamp {
	st := info.Sys().(*syscall.Stat_t)
	return stamp{st.Ino, st.Ctimespec.Nano(), st.Mtimespec.Nano(), st.Size, info.Mode(), st.Nlink, dep}
}

type links struct {
	anchors   map[[2]uint64]string
	allowCopy bool
}

func (l *links) clone(src, dst string, info fs.FileInfo) error {
	switch {
	case info.IsDir():
		if err := os.Mkdir(dst, 0700); err != nil {
			return err
		}
		return cas.WriteUserXattrs(dst, cas.ReadUserXattrs(src))
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err = os.Symlink(target, dst); err != nil {
			return err
		}
		return cas.WriteUserXattrs(dst, cas.ReadUserXattrs(src))
	case info.Mode().IsRegular():
		st := info.Sys().(*syscall.Stat_t)
		if st.Nlink > 1 {
			key := [2]uint64{uint64(st.Dev), st.Ino}
			if anchor, ok := l.anchors[key]; ok {
				return os.Link(anchor, dst)
			}
			if l.anchors == nil {
				l.anchors = make(map[[2]uint64]string)
			}
			l.anchors[key] = dst
		}
		if l.allowCopy {
			_, _, err := overlay.CloneOrCopyFile(src, dst, info.Mode())
			return err
		}
		if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
			return fmt.Errorf("clone %s to %s (requires the same APFS volume): %w", src, dst, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported file type: %s", src)
	}
}

func probeUserNS() error { return fmt.Errorf("kernel userns requires Linux") }

func runServe(cfg serveConfig) error {
	switch cfg.Backend {
	case "", "fuse", "auto":
		return serveWithConfig(os.Stdin, os.Stdout, serveConfig{})
	case "kernel":
		return fmt.Errorf("--backend kernel requires Linux")
	default:
		return fmt.Errorf("unsupported backend %q (expected fuse, kernel, or auto)", cfg.Backend)
	}
}

func (m wsMeta) baseline() string { return filepath.Join(m.WorkDir, "baseline.gob") }

func (m wsMeta) fork() (err error) {
	if err = os.MkdirAll(filepath.Dir(m.MergedDir), 0755); err != nil {
		return err
	}
	if err = os.Mkdir(m.MergedDir, 0755); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(m.MergedDir)
		}
	}()
	if err = os.Mkdir(m.WorkDir, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(m.WorkDir)
		}
	}()
	merged, err := os.Stat(m.MergedDir)
	if err != nil {
		return err
	}
	base := make(map[string]stamp)
	var dirs []string
	for i, root := range m.LowerDirs {
		var parents map[string]string
		if i > 0 {
			// Follow the supplied root only. Symlinks inside the layer stay links.
			root, err = filepath.EvalSymlinks(root)
			if err != nil {
				return err
			}
			parents = make(map[string]string)
		}
		li := links{allowCopy: i > 0}
		var workers errgroup.Group
		workers.SetLimit(8)
		err = filepath.WalkDir(root, func(src string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if os.SameFile(merged, info) {
				return fmt.Errorf("workspace inside layer %s", root)
			}
			if src == root {
				if !d.IsDir() {
					return fmt.Errorf("expected a directory: %s", src)
				}
				return nil
			}
			rel, err := filepath.Rel(root, src)
			if err != nil {
				return err
			}
			if i > 0 {
				// Ask the destination filesystem about aliases rather than folding
				// names unconditionally. Descendants need the spelling used by freeze.
				sourceRel := rel
				rel = filepath.Join(parents[filepath.Dir(sourceRel)], d.Name())
				if d.IsDir() {
					parents[sourceRel] = rel
				}
				dst := filepath.Join(m.MergedDir, rel)
				existing, e := os.Lstat(dst)
				if e == nil {
					if d.IsDir() {
						if !existing.IsDir() {
							return fs.SkipDir
						}
						if _, exact := base[rel]; !exact {
							name, err := actualName(filepath.Dir(dst), d.Name(), existing)
							if err != nil {
								return err
							}
							parents[sourceRel] = filepath.Join(filepath.Dir(rel), name)
						}
					}
					return nil
				}
				if !os.IsNotExist(e) {
					return e
				}
			}
			dst := filepath.Join(m.MergedDir, rel)
			if info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1 {
				workers.Go(func() error { return li.clone(src, dst, info) })
			} else if err = li.clone(src, dst, info); err != nil {
				return err
			}
			base[rel] = fingerprint(info, i > 0)
			if d.IsDir() {
				dirs = append(dirs, rel)
			}
			return nil
		})
		if waitErr := workers.Wait(); waitErr != nil {
			return waitErr
		}
		if err != nil {
			return err
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		rel := dirs[i]
		if err = os.Chmod(filepath.Join(m.MergedDir, rel), base[rel].Mode.Perm()); err != nil {
			return err
		}
	}
	// Hard links and child creation can change ctime during construction.
	for rel, old := range base {
		info, e := os.Lstat(filepath.Join(m.MergedDir, rel))
		if e != nil {
			return e
		}
		base[rel] = fingerprint(info, old.Dependency)
	}
	f, err := os.Create(m.baseline())
	if err != nil {
		return err
	}
	if err = gob.NewEncoder(f).Encode(base); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (m wsMeta) freeze(out string, excludes map[string]struct{}) (*overlay.FreezeReport, error) {
	start := time.Now()
	f, err := os.Open(m.baseline())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var base map[string]stamp
	if err = gob.NewDecoder(f).Decode(&base); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(out), ".freeze-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	rep := &overlay.FreezeReport{}
	li := links{}
	var removed []string
	var dirs []string
	dirInfo := make(map[string]fs.FileInfo)
	err = filepath.WalkDir(m.MergedDir, func(src string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if src == m.MergedDir {
			return nil
		}
		rel, err := filepath.Rel(m.MergedDir, src)
		if err != nil {
			return err
		}
		if overlay.IsExcludedPath(rel, excludes) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if rel == overlay.WhiteoutsFile || rel == overlay.OpaqueDirsFile || strings.HasPrefix(d.Name(), ".wh.") {
			return fmt.Errorf("reserved overlay path: %s", rel)
		}
		if d.IsDir() {
			dirInfo[rel] = info
		}
		old, ok := base[rel]
		delete(base, rel)
		if ok && old == fingerprint(info, old.Dependency) {
			return nil
		}
		if ok && old.Mode.IsDir() && !d.IsDir() && !old.Dependency {
			removed = append(removed, rel)
		}
		dst := filepath.Join(tmp, rel)
		// Include the original metadata of unchanged ancestors in the upper layer.
		var parents []string
		for p := filepath.Dir(rel); p != "."; p = filepath.Dir(p) {
			if _, ok := dirInfo[p]; !ok {
				break
			}
			parents = append(parents, p)
		}
		for i := len(parents) - 1; i >= 0; i-- {
			p := parents[i]
			if err = li.clone(filepath.Join(m.MergedDir, p), filepath.Join(tmp, p), dirInfo[p]); err != nil {
				return err
			}
			dirs = append(dirs, p)
			delete(dirInfo, p)
		}
		if err = li.clone(src, dst, info); err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, rel)
			delete(dirInfo, rel)
		} else if info.Mode().IsRegular() {
			rep.FilesReflinked++
		} else {
			rep.Symlinks++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for rel, old := range base {
		if !old.Dependency && !overlay.IsExcludedPath(rel, excludes) {
			removed = append(removed, rel)
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		rel := dirs[i]
		info, err := os.Lstat(filepath.Join(m.MergedDir, rel))
		if err != nil {
			return nil, err
		}
		if err = os.Chmod(filepath.Join(tmp, rel), info.Mode().Perm()); err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(removed)
	if err != nil {
		return nil, err
	}
	marker, err := os.OpenFile(filepath.Join(tmp, overlay.WhiteoutsFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	if _, err = marker.Write(data); err != nil {
		marker.Close()
		return nil, err
	}
	if err = marker.Close(); err != nil {
		return nil, err
	}
	if err = os.RemoveAll(out); err != nil {
		return nil, err
	}
	if err = os.Rename(tmp, out); err != nil {
		return nil, err
	}
	rep.Whiteouts = uint64(len(removed))
	rep.ElapsedMS = float64(time.Since(start)) / float64(time.Millisecond)
	return rep, nil
}
