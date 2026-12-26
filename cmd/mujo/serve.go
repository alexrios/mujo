package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"

	"mujo/internal/cas"
	"mujo/internal/overlay"
)

// A nil wakeFunc keeps the standalone CLI's detached maintenance process.
type wakeFunc func(store string)

type serveConfig struct {
	Backend string
	Tmpfs   string
	WSRoot  string
}

func forkWorkspace(store, branch, ws, from, deps string, layers []string, wake wakeFunc) (map[string]any, error) {
	return forkWorkspaceWithBackend(store, branch, ws, from, deps, layers, "", wake)
}

func forkWorkspaceWithBackend(store, branch, ws, from, deps string, layers []string, backend string, wake wakeFunc) (map[string]any, error) {
	if err := cas.ValidateBranch(branch); err != nil {
		return nil, err
	}
	// Resolve paths at fork so later commands can run from another directory.
	requestedWS := ws
	var err error
	if ws, err = filepath.Abs(ws); err != nil {
		return nil, err
	}
	if store, err = filepath.Abs(store); err != nil {
		return nil, err
	}
	if deps != "" {
		if deps, err = filepath.Abs(deps); err != nil {
			return nil, err
		}
	}
	for i, layer := range layers {
		if layer == "" {
			return nil, errors.New("empty overlay path")
		}
		root, err := filepath.Abs(layer)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(root)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("expected overlay directory: %s", root)
		}
		// Reject recursive projection, including through aliases of a parent.
		if _, err = overlay.CheckDestination(info, filepath.Join(ws, "merged")); err != nil {
			return nil, fmt.Errorf("overlay %s: %w", layer, err)
		}
		layers[i] = root
	}
	st := cas.NewLocalCAS(store)
	commit, base, marker, err := st.ResolveForkBase(from, ws)
	if err != nil {
		return nil, err
	}
	published := false
	if marker != nil {
		defer func() {
			if !published {
				_ = os.Remove(marker.Name())
			}
			_ = marker.Close()
		}()
	} else {
		base = filepath.Join(store, "bases", commit)
		if _, err = os.Stat(base); os.IsNotExist(err) {
			if err = restoreBase(st, commit, base); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		}
	}
	lowers := []string{base}
	if deps != "" {
		lowers = append(lowers, deps)
	}
	meta := wsMeta{Backend: backend, Store: store, Branch: branch, Parent: commit, LowerDirs: lowers,
		UpperDir: filepath.Join(ws, "upper"), WorkDir: filepath.Join(ws, "work"), MergedDir: filepath.Join(ws, "merged")}
	result := map[string]any{"workspace": requestedWS, "merged": filepath.Join(requestedWS, "merged"), "branch": branch, "parent": commit}
	if backend != "" && backend != "fuse" {
		result["backend"] = backend
	}
	paths, err := meta.acquireLayers(result, wake, layers)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !published {
			if meta.IgnoreFile != "" {
				_ = os.Remove(meta.IgnoreFile)
			}
			meta.rollback()
		}
	}()
	if len(layers) > 0 {
		ignore := filepath.Join(ws, overlay.IgnoreFileName)
		if err = overlay.WriteIgnoreFile(ignore, paths); err != nil {
			return nil, err
		}
		meta.IgnoreFile = ignore
	}
	mb, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(ws, "ws.json"), mb, 0644); err != nil {
		return nil, err
	}
	published = true
	return result, nil
}

type request struct {
	Overlays []string        `json:"overlays,omitempty"`
	ID       json.RawMessage `json:"id,omitempty"`
	Op       string          `json:"op"`
	Store    string          `json:"store"`
	Branch   string          `json:"branch"`
	WS       string          `json:"ws"`
	From     string          `json:"from"`
	Deps     string          `json:"deps"`
	Cmd      []string        `json:"cmd,omitempty"`
}

func (r request) run(wake wakeFunc) (map[string]any, error) {
	return r.runWithBackend("", wake)
}

func (r request) runWithBackend(backend string, wake wakeFunc) (map[string]any, error) {
	if r.WS == "" {
		return nil, errors.New("ws is required")
	}
	switch r.Op {
	case "fork":
		if r.Store == "" || r.Branch == "" {
			return nil, errors.New("store and branch are required")
		}
		if r.From == "" {
			r.From = "main"
		}
		if !filepath.IsLocal(r.From) || !filepath.IsLocal(r.Branch) {
			return nil, errors.New("invalid ref or branch")
		}
		if _, err := os.Lstat(r.WS); err == nil {
			return nil, fmt.Errorf("workspace already exists: %s", r.WS)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		return forkWorkspaceWithBackend(r.Store, r.Branch, r.WS, r.From, r.Deps, r.Overlays, backend, wake)
	case "exec":
		if r.Store != "" || r.Branch != "" || r.From != "" || r.Deps != "" || len(r.Overlays) > 0 {
			return nil, errors.New("exec accepts only ws, cmd, and id")
		}
		if len(r.Cmd) == 0 {
			return nil, errors.New("cmd is required")
		}
		meta, err := readWorkspace(r.WS)
		if err != nil {
			return nil, err
		}
		c := exec.Command(r.Cmd[0], r.Cmd[1:]...)
		c.Dir = meta.MergedDir
		var stdout, stderr bytes.Buffer
		c.Stdout = &stdout
		c.Stderr = &stderr
		exitCode := 0
		if err := c.Run(); err != nil {
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					exitCode = 128 + int(ws.Signal())
				} else {
					exitCode = exitErr.ExitCode()
				}
			} else {
				return nil, err
			}
		}
		return map[string]any{
			"exit_code": exitCode,
			"stdout":    stdout.String(),
			"stderr":    stderr.String(),
		}, nil
	case "discard":
		if r.Store != "" || r.Branch != "" || r.From != "" || r.Deps != "" || len(r.Overlays) > 0 || len(r.Cmd) > 0 {
			return nil, errors.New("discard accepts only ws and id")
		}
		result := map[string]any{"discarded": r.WS}
		if err := discardWorkspace(r.WS, result, wake); err != nil {
			return nil, err
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported operation %q", r.Op)
	}
}

// The on-disk queue is authoritative. Notifications are bounded, and
// maintain uses the existing per-store lock shared with detached workers.
func workers() (wakeFunc, func()) {
	if runtime.GOOS != "darwin" {
		return nil, func() {}
	}
	jobs := make(chan string, 16)
	var group sync.WaitGroup
	for range 2 {
		group.Go(func() {
			for store := range jobs {
				if err := maintain(store); err != nil {
					fmt.Fprintln(os.Stderr, "APFS maintenance:", err)
				}
			}
		})
	}
	return func(store string) { jobs <- store }, func() { close(jobs); group.Wait() }
}

func serve(in io.Reader, out io.Writer) error {
	return serveWithConfig(in, out, serveConfig{})
}

func serveWithConfig(in io.Reader, out io.Writer, cfg serveConfig) error {
	wake, stop := workers()
	defer stop()
	enc := json.NewEncoder(out)
	reader := bufio.NewReaderSize(in, 64<<10)
	for {
		line, prefix, err := reader.ReadLine()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		var req request
		var reply map[string]any
		if prefix {
			for prefix {
				_, prefix, err = reader.ReadLine()
				if err != nil && err != io.EOF {
					return err
				}
			}
			err = errors.New("request exceeds 64 KiB")
		} else {
			dec := json.NewDecoder(bytes.NewReader(line))
			dec.DisallowUnknownFields()
			err = dec.Decode(&req)
			if err == nil && dec.Decode(new(any)) != io.EOF {
				err = errors.New("expected one JSON object")
			}
			if err == nil {
				reply, err = req.runWithBackend(cfg.Backend, wake)
			}
		}
		if err != nil {
			reply = map[string]any{"error": err.Error()}
		}
		if req.ID != nil {
			reply["id"] = req.ID
		}
		if err = enc.Encode(reply); err != nil {
			return err
		}
	}
}

// Concurrent forks must never see a partially restored tree.
func restoreBase(st *cas.LocalCAS, commit, path string) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".restore-")
	if err != nil {
		return err
	}
	defer overlay.RemoveAllForce(tmp)
	key, err := cas.ParseEncryptKeyHex("")
	if err != nil {
		return err
	}
	if _, err = st.RestoreWithOptions(cas.RestoreOptions{Ref: commit, Out: tmp, EncryptKey: key}); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		if fi, e := os.Stat(path); e == nil && fi.IsDir() {
			return nil
		}
	}
	return err
}
