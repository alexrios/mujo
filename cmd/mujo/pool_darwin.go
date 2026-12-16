package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"mujo/internal/cas"
)

// Keep one clean, unpublished workspace per store. A claimed tree is never
// returned to the pool, even if no changes were made to it.
func runtimeDir(store string) (string, error) {
	root := filepath.Join(store, ".apfs")
	if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return "", fmt.Errorf("expected a private APFS runtime directory: %s", root)
	}
	return root, nil
}

func (m *wsMeta) acquire(result map[string]any, wake wakeFunc) error {
	result["pool_hit"] = false
	ws := filepath.Dir(m.MergedDir)
	if err := os.MkdirAll(filepath.Dir(ws), 0755); err != nil {
		return err
	}
	store, err := filepath.Abs(m.Store)
	if err != nil {
		return err
	}
	m.Store = store
	root, err := runtimeDir(store)
	if err != nil {
		return m.fork()
	}
	// External dependencies can change independently of the parent digest.
	if len(m.LowerDirs) != 1 {
		wake.notify(store)
		return m.fork()
	}
	if _, err := cas.ParseDigest(m.Parent); err != nil || m.Parent == "" {
		return fmt.Errorf("invalid APFS parent")
	}
	ready := filepath.Join(root, "ready-"+m.Parent)
	err = unix.RenamexNp(ready, ws, unix.RENAME_EXCL)
	if err == nil {
		result["pool_hit"] = true
	} else {
		if !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("claim workspace: %w", err)
		}
		if err = m.fork(); err != nil {
			return err
		}
	}
	// An empty marker is atomic and coalesces concurrent refill requests.
	if f, e := os.OpenFile(filepath.Join(root, "want-"+m.Parent), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); e == nil {
		f.Close()
	} else if !os.IsExist(e) {
		fmt.Fprintln(os.Stderr, "pool refill:", e)
	}
	wake.notify(store)
	return nil
}

func discardWorkspace(ws string, result map[string]any, wake wakeFunc) error {
	result["cleanup_pending"] = false
	ws = filepath.Clean(ws)
	info, err := os.Lstat(ws)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected workspace directory: %s", ws)
	}
	data, err := os.ReadFile(filepath.Join(ws, "ws.json"))
	if err != nil {
		return err
	}
	var m wsMeta
	if err = json.Unmarshal(data, &m); err != nil {
		return err
	}
	if m.Store == "" || m.Parent == "" || m.MergedDir == "" {
		return fmt.Errorf("invalid workspace metadata")
	}
	store, err := filepath.Abs(m.Store)
	if err != nil {
		return err
	}
	root, err := runtimeDir(store)
	if err != nil {
		return removeTree(ws)
	}
	// Reserve one of four queue slots atomically. A sustained burst must
	// eventually pay for deletion instead of consuming unbounded disk space.
	for slot := range 4 {
		trash := filepath.Join(root, fmt.Sprintf("trash-%d", slot))
		err = unix.RenamexNp(ws, trash, unix.RENAME_EXCL)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if errors.Is(err, unix.EXDEV) {
			break
		}
		if err != nil {
			return fmt.Errorf("retire workspace: %w", err)
		}
		if !wake.notify(store) {
			return removeTree(trash)
		}
		result["cleanup_pending"] = true
		return nil
	}
	wake.notify(store)
	return removeTree(ws)
}

// No inherited pipes: callers waiting on CombinedOutput must not wait for
// cleanup. The filesystem queue survives a worker crash or a machine restart.
func (wake wakeFunc) notify(store string) bool {
	if wake != nil {
		wake(store)
		return true
	}

	exe, err := os.Executable()
	if err == nil {
		cmd := exec.Command(exe, "_apfs-maintain", store)
		cmd.Dir = "/"
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err = cmd.Start(); err == nil {
			_ = cmd.Process.Release()
			return true
		}
	}
	fmt.Fprintln(os.Stderr, "start APFS maintenance:", err)
	return false
}

func maintain(store string) error {
	root, err := runtimeDir(store)
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(root, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	for {
		if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			if errors.Is(err, unix.EWOULDBLOCK) {
				return nil
			}
			return err
		}
		err = drain(store, root)
		if err != nil {
			_ = os.WriteFile(filepath.Join(root, "last-error"), []byte(err.Error()), 0600)
			return err
		}
		if err = unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
			return err
		}
		// A second worker may have exited while this one still held the lock.
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		pending := false
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "want-") || strings.HasPrefix(e.Name(), "trash-") {
				pending = true
				break
			}
		}
		if !pending {
			return nil
		}
	}
}

func drain(store, root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var first error
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "trash-") || name == "building" {
			if err = removeTree(filepath.Join(root, name)); err != nil && first == nil {
				first = err
			}
		}
	}
	for _, e := range entries {
		parent, ok := strings.CutPrefix(e.Name(), "want-")
		if !ok {
			continue
		}
		if err = os.Remove(filepath.Join(root, e.Name())); err != nil {
			return err
		}
		if _, err = cas.ParseDigest(parent); err != nil || parent == "" {
			return fmt.Errorf("invalid refill request")
		}
		if err = refill(store, root, parent); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func refill(store, root, parent string) error {
	ready := filepath.Join(root, "ready-"+parent)
	if _, err := os.Stat(ready); err == nil {
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "ready-") {
			// A concurrent claim may win. Never remove files from a claimed tree.
			old := filepath.Join(root, e.Name())
			retired := filepath.Join(root, "building")
			if err = os.Rename(old, retired); err != nil && !os.IsNotExist(err) {
				return err
			}
			if err = removeTree(retired); err != nil {
				return err
			}
		}
	}
	tmp := filepath.Join(root, "building")
	m := wsMeta{LowerDirs: []string{filepath.Join(store, "bases", parent)}, MergedDir: filepath.Join(tmp, "merged"), WorkDir: filepath.Join(tmp, "work")}
	if err = m.fork(); err != nil {
		return err
	}
	return os.Rename(tmp, ready)
}

// Ordinary deletion avoids a metadata walk. A read-only build directory
// can block unlinking its children, so retry within the retired tree only.
func removeTree(path string) error {
	if err := os.RemoveAll(path); !errors.Is(err, os.ErrPermission) {
		return err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return root.Chmod(name, 0700)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(path)
}
