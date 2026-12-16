package cas

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"mujo/internal/overlay"
)

const LazyRefPrefix = "lazy:"

// LazyInitReport is returned by LocalCAS.InitLazy.
type LazyInitReport struct {
	Commit    string  `json:"commit"`
	Branch    string  `json:"branch"`
	Lazy      bool    `json:"lazy"`
	LazyID    string  `json:"lazy_id"`
	LazyDir   string  `json:"lazy_dir"`
	ElapsedMS float64 `json:"elapsed_ms"`
}

// IsLazyRef reports whether ref is a lazy snapshot pointer ("lazy:<id>").
func IsLazyRef(ref string) bool {
	_, ok := ParseLazyID(ref)
	return ok
}

// ParseLazyID extracts and validates the snapshot ID from a "lazy:<id>" ref.
func ParseLazyID(ref string) (string, bool) {
	if !strings.HasPrefix(ref, LazyRefPrefix) {
		return "", false
	}
	id := strings.TrimPrefix(ref, LazyRefPrefix)
	if len(id) != 32 {
		return "", false
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", false
	}
	return id, true
}

func (s *LocalCAS) LazyDir(id string) string {
	return filepath.Join(s.Dir, "lazy", id)
}

func (s *LocalCAS) lazyPromotedPath(id string) string {
	return filepath.Join(s.Dir, "lazy", id+".promoted")
}

func (s *LocalCAS) lazyWSDir(id string) string {
	return filepath.Join(s.Dir, "lazy", id+".ws")
}

func wsMarkerName(wsDir string) string {
	sum := sha256.Sum256([]byte(wsDir))
	return hex.EncodeToString(sum[:16]) + ".ws"
}

// ValidateBranch reserves staging names for new writes. Existing references
// must remain readable and live until their owners migrate them.
func ValidateBranch(branch string) error {
	if !filepath.IsLocal(branch) || filepath.Clean(branch) != branch || branch == "." || strings.HasPrefix(branch, LazyRefPrefix) || strings.HasPrefix(filepath.Base(branch), ".tmp.") {
		return fmt.Errorf("invalid branch %q", branch)
	}
	return nil
}

// walkRefFiles walks all published ref files under <store>/refs recursively
// (supporting nested branch names such as "feature/a").
func (s *LocalCAS) walkRefFiles(fn func(refPath, val string) error) error {
	refsDir := filepath.Join(s.Dir, "refs")
	if _, err := os.Stat(refsDir); os.IsNotExist(err) {
		return nil
	}
	return filepath.WalkDir(refsDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == refsDir {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				return nil
			}
			return rerr
		}
		value := strings.TrimSpace(string(b))
		// Older versions accepted .tmp.* as published branch names. A complete
		// staging file is indistinguishable, so conservatively retain its data.
		if strings.HasPrefix(d.Name(), ".tmp.") && !IsLazyRef(value) {
			if _, err := ParseDigest(value); value == "" || err != nil {
				return nil
			}
		}
		return fn(p, value)
	})
}

// peekPromotedLazy returns the promoted real commit hash for ref if ref is a
// lazy:<id> that has already been promoted, otherwise returns ref unchanged.
// Read-only: never triggers promotion.
func (s *LocalCAS) peekPromotedLazy(ref string) string {
	id, ok := ParseLazyID(ref)
	if !ok {
		return ref
	}
	if data, err := os.ReadFile(s.lazyPromotedPath(id)); err == nil {
		commit := strings.TrimSpace(string(data))
		if commit != "" {
			if _, merr := os.Stat(filepath.Join(s.Dir, "manifests", commit+".json")); merr == nil {
				return commit
			}
		}
	}
	return ref
}

// InitLazy creates an immutable CoW snapshot of src under <store>/lazy/<id> via
// overlay.CloneTree and writes a lightweight "lazy:<id>" pointer to refs/<branch>
// without hashing, chunking, or compressing into the CAS.
func (s *LocalCAS) InitLazy(src, branch string) (*LazyInitReport, error) {
	t0 := time.Now()
	if src == "" {
		return nil, fmt.Errorf("init --lazy requires --src")
	}
	if branch == "" {
		branch = "main"
	}
	if err := ValidateBranch(branch); err != nil {
		return nil, err
	}
	lazyRoot := filepath.Join(s.Dir, "lazy")

	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("generate lazy id: %w", err)
	}
	id := hex.EncodeToString(rnd[:])
	tmpDir := filepath.Join(lazyRoot, ".tmp."+id)
	finalDir := s.LazyDir(id)

	if err := overlay.CloneTree(src, tmpDir); err != nil {
		_ = overlay.RemoveAllForce(tmpDir)
		if errors.Is(err, overlay.ErrCoWUnsupported) {
			return nil, fmt.Errorf("init --lazy requires a copy-on-write filesystem (APFS, Btrfs, or XFS reflink); run 'mujo init' without --lazy instead: %w", err)
		}
		return nil, err
	}

	lk, err := s.lock()
	if err != nil {
		_ = overlay.RemoveAllForce(tmpDir)
		return nil, err
	}
	defer unlock(lk)

	if err := s.ensureDirs(); err != nil {
		_ = overlay.RemoveAllForce(tmpDir)
		return nil, err
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		_ = overlay.RemoveAllForce(tmpDir)
		return nil, fmt.Errorf("publish lazy snapshot: %w", err)
	}
	refPath := filepath.Join(s.Dir, "refs", filepath.FromSlash(branch))
	if err := os.MkdirAll(filepath.Dir(refPath), 0o755); err != nil {
		_ = overlay.RemoveAllForce(finalDir)
		return nil, err
	}
	refVal := LazyRefPrefix + id
	if err := atomicWrite(refPath, []byte(refVal)); err != nil {
		_ = overlay.RemoveAllForce(finalDir)
		return nil, err
	}

	return &LazyInitReport{
		Commit:    refVal,
		Branch:    branch,
		Lazy:      true,
		LazyID:    id,
		LazyDir:   finalDir,
		ElapsedMS: float64(time.Since(t0).Nanoseconds()) / 1e6,
	}, nil
}

// ResolveForkBase leaves packed forks on the normal read-only path. For a lazy
// fork the caller holds the marker until ws.json is published, removing only
// its own marker on failure. A crashed process releases the lock automatically.
func (s *LocalCAS) ResolveForkBase(ref, wsDir string) (string, string, *os.File, error) {
	parent, err := s.ResolveRef(ref)
	if err != nil || !IsLazyRef(parent) {
		return parent, "", nil, err
	}
	lk, err := s.lock()
	if err != nil {
		return "", "", nil, err
	}
	defer unlock(lk)
	parent, err = s.ResolveRef(ref)
	id, lazy := ParseLazyID(parent)
	if err != nil || !lazy {
		return parent, "", nil, err
	}
	dir := s.LazyDir(id)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", "", nil, fmt.Errorf("lazy snapshot %s missing", parent)
	}
	ws, err := filepath.Abs(wsDir)
	if err != nil {
		return "", "", nil, err
	}
	reg := s.lazyWSDir(id)
	if err := os.MkdirAll(reg, 0700); err != nil {
		return "", "", nil, err
	}
	path := filepath.Join(reg, wsMarkerName(ws))
	if markerActive(path, parent) {
		return "", "", nil, fmt.Errorf("workspace already registered: %s", ws)
	}
	marker, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", "", nil, err
	}
	if err = unix.Flock(int(marker.Fd()), unix.LOCK_EX); err == nil {
		_, err = marker.WriteString(ws)
	}
	if err != nil {
		marker.Close()
		os.Remove(path)
		return "", "", nil, err
	}
	return parent, dir, marker, nil
}

// Called under store.lock. Ambiguous I/O errors must not enable reclamation.
func markerActive(path, parent string) bool {
	f, err := os.Open(path)
	if err != nil {
		return !os.IsNotExist(err)
	}
	defer f.Close()
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return true
	}
	ws, err := io.ReadAll(f)
	if err != nil {
		return true
	}
	if len(ws) > 0 {
		// The same path can be reused for a different snapshot before GC.
		data, err := os.ReadFile(filepath.Join(string(ws), "ws.json"))
		if err == nil {
			var meta struct {
				Parent string `json:"parent"`
			}
			return json.Unmarshal(data, &meta) != nil || meta.Parent == "" || meta.Parent == parent
		}
		if !os.IsNotExist(err) {
			return true
		}
	}
	return os.Remove(path) != nil
}

// PromoteLazy promotes a lazy ref or branch into a real packed CAS commit under
// store.lock, updating all refs pointing to that lazy snapshot. Safe to call
// repeatedly (idempotent via <store>/lazy/<id>.promoted).
func (s *LocalCAS) PromoteLazy(ref string, encryptKey []byte) (string, error) {
	lk, err := s.lock()
	if err != nil {
		return "", err
	}
	defer unlock(lk)
	return s.promoteLazyLocked(ref, encryptKey)
}

func (s *LocalCAS) promoteLazyLocked(ref string, encryptKey []byte) (string, error) {
	if err := s.ensureDirs(); err != nil {
		return "", err
	}
	resolved, err := s.ResolveRef(ref)
	if err != nil {
		return "", err
	}
	id, ok := ParseLazyID(resolved)
	if !ok {
		return resolved, nil
	}

	// Fast path: already promoted earlier.
	if commit := s.peekPromotedLazy(resolved); commit != resolved {
		if uerr := s.updateLazyRefsLocked(resolved, commit); uerr != nil {
			return "", uerr
		}
		return commit, nil
	}

	if len(encryptKey) == 0 {
		var kerr error
		encryptKey, kerr = ParseEncryptKeyHex("")
		if kerr != nil {
			return "", kerr
		}
	}

	lazyDir := s.LazyDir(id)
	fi, err := os.Stat(lazyDir)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("cannot promote %s: snapshot directory %s missing", resolved, lazyDir)
	}

	rep, err := s.exportLocked(ExportOptions{
		Store:      s.Dir,
		Base:       lazyDir,
		ChunkKB:    64,
		Compress:   "zstd",
		EncryptKey: encryptKey,
	}, false)
	if err != nil {
		return "", fmt.Errorf("promote lazy snapshot %s: %w", resolved, err)
	}

	if err := atomicWrite(s.lazyPromotedPath(id), []byte(rep.Commit)); err != nil {
		return "", err
	}
	if err := s.updateLazyRefsLocked(resolved, rep.Commit); err != nil {
		return "", err
	}
	return rep.Commit, nil
}

func (s *LocalCAS) updateLazyRefsLocked(lazyRef, commit string) error {
	return s.walkRefFiles(func(refPath, val string) error {
		if val == lazyRef {
			return atomicWrite(refPath, []byte(commit))
		}
		return nil
	})
}

// Raw lazy IDs remain valid after promotion. Each mapping is a GC root
// even when all branches have advanced and no workspace is active.
func (s *LocalCAS) collectPromotedChunks(idx *StoreIndex, live map[Digest]struct{}) error {
	entries, err := os.ReadDir(filepath.Join(s.Dir, "lazy"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".promoted") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.Dir, "lazy", e.Name()))
		if err != nil {
			return err
		}
		if err := s.collectCommitChunks(idx, strings.TrimSpace(string(data)), live); err != nil {
			return err
		}
	}
	return nil
}

// Delete only snapshot directories, keeping durable mappings to packed data.
func (s *LocalCAS) cleanLazySnapshotsLocked(live map[string]struct{}) uint64 {
	entries, _ := os.ReadDir(filepath.Join(s.Dir, "lazy"))
	var deleted uint64
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !IsLazyRef(LazyRefPrefix+id) {
			continue
		}
		active := false
		markers, err := os.ReadDir(s.lazyWSDir(id))
		if err != nil && !os.IsNotExist(err) {
			continue
		}
		for _, m := range markers {
			if markerActive(filepath.Join(s.lazyWSDir(id), m.Name()), LazyRefPrefix+id) {
				active = true
			}
		}
		if _, keep := live[id]; keep || active {
			continue
		}
		if overlay.RemoveAllForce(s.LazyDir(id)) == nil {
			_ = os.Remove(s.lazyWSDir(id))
			deleted++
		}
	}
	return deleted
}
