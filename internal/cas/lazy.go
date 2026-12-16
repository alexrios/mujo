package cas

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mujo/internal/overlay"
)

const (
	LazyRefPrefix       = "lazy:"
	inFlightForkGrace   = 60 * time.Second
)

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
	if id == "" || strings.ContainsAny(id, "/\\.") {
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

// walkRefFiles walks all non-hidden ref files under <store>/refs recursively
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
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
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
		return fn(p, strings.TrimSpace(string(b)))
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
	if err := s.ensureDirs(); err != nil {
		return nil, err
	}
	lazyRoot := filepath.Join(s.Dir, "lazy")
	if err := os.MkdirAll(lazyRoot, 0o755); err != nil {
		return nil, err
	}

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

// ResolveForkBase resolves ref under store.lock for `mujo fork`.
// If ref points to an unpromoted lazy snapshot whose directory exists, it registers
// wsDir as an active workspace (protecting the snapshot from concurrent `compact`)
// and returns (parent="lazy:<id>", lazyDir, isLazy=true, nil).
func (s *LocalCAS) ResolveForkBase(ref, wsDir string) (parent string, lazyDir string, isLazy bool, err error) {
	lk, err := s.lock()
	if err != nil {
		return "", "", false, err
	}
	defer unlock(lk)

	resolved, err := s.ResolveRef(ref)
	if err != nil {
		return "", "", false, err
	}
	id, ok := ParseLazyID(resolved)
	if !ok {
		return resolved, "", false, nil
	}

	dir := s.LazyDir(id)
	if fi, serr := os.Stat(dir); serr == nil && fi.IsDir() {
		if wsDir != "" {
			wsAbs, aerr := filepath.Abs(wsDir)
			if aerr != nil {
				wsAbs = wsDir
			}
			wsRegDir := s.lazyWSDir(id)
			if merr := os.MkdirAll(wsRegDir, 0o755); merr != nil {
				return "", "", false, merr
			}
			if werr := atomicWrite(filepath.Join(wsRegDir, wsMarkerName(wsAbs)), []byte(wsAbs)); werr != nil {
				return "", "", false, werr
			}
		}
		return resolved, dir, true, nil
	}

	// If already promoted and cleaned up, fall back to the promoted real CAS commit.
	if commit := s.peekPromotedLazy(resolved); commit != resolved {
		return commit, "", false, nil
	}
	return "", "", false, fmt.Errorf("lazy snapshot %s not found at %s", resolved, dir)
}

// UnregisterLazyWorkspace removes wsDir from the active workspace set of lazyID.
func (s *LocalCAS) UnregisterLazyWorkspace(lazyID, wsDir string) error {
	if lazyID == "" || wsDir == "" {
		return nil
	}
	lk, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock(lk)

	wsAbs, aerr := filepath.Abs(wsDir)
	if aerr != nil {
		wsAbs = wsDir
	}
	p := filepath.Join(s.lazyWSDir(lazyID), wsMarkerName(wsAbs))
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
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

// collectActiveLazyPromotedCommitsLocked adds the promoted commit C0 of every
// lazy snapshot that still has active workspaces to liveChunks so `compact`
// never GCs packs/chunks needed when those active workspaces later commit.
func (s *LocalCAS) collectActiveLazyPromotedCommitsLocked(idx *StoreIndex, liveChunks map[Digest]struct{}) error {
	lazyRoot := filepath.Join(s.Dir, "lazy")
	entries, err := os.ReadDir(lazyRoot)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	seen := make(map[string]struct{})
	for _, de := range entries {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		var id string
		switch {
		case strings.HasSuffix(name, ".promoted"):
			id = strings.TrimSuffix(name, ".promoted")
		case strings.HasSuffix(name, ".ws"):
			id = strings.TrimSuffix(name, ".ws")
		case de.IsDir():
			id = name
		default:
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if !s.hasActiveLazyWorkspacesLocked(id) {
			continue
		}
		commit := s.peekPromotedLazy(LazyRefPrefix + id)
		if commit != LazyRefPrefix+id {
			if err := s.collectCommitChunks(idx, commit, liveChunks); err != nil {
				return err
			}
		}
	}
	return nil
}

// cleanLazySnapshotsLocked deletes promoted or orphaned <store>/lazy/<id>
// directories that have no live unpromoted ref and no active workspaces.
// Keeps <id>.promoted while its promoted commit manifest still exists so raw
// lazy:<id> refs remain resolvable for restore/pin.
func (s *LocalCAS) cleanLazySnapshotsLocked(liveLazyIDs map[string]struct{}) uint64 {
	lazyRoot := filepath.Join(s.Dir, "lazy")
	entries, err := os.ReadDir(lazyRoot)
	if err != nil {
		return 0
	}

	candidateIDs := make(map[string]struct{})
	for _, de := range entries {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		switch {
		case strings.HasSuffix(name, ".promoted"):
			candidateIDs[strings.TrimSuffix(name, ".promoted")] = struct{}{}
		case strings.HasSuffix(name, ".ws"):
			candidateIDs[strings.TrimSuffix(name, ".ws")] = struct{}{}
		case de.IsDir():
			candidateIDs[name] = struct{}{}
		}
	}

	var deleted uint64
	for id := range candidateIDs {
		if _, live := liveLazyIDs[id]; live {
			continue
		}
		if s.hasActiveLazyWorkspacesLocked(id) {
			continue
		}
		lazyDir := s.LazyDir(id)
		_, statErr := os.Lstat(lazyDir)
		hadDir := statErr == nil
		if hadDir {
			if err := overlay.RemoveAllForce(lazyDir); err != nil {
				continue
			}
			deleted++
		}
		_ = overlay.RemoveAllForce(s.lazyWSDir(id))
		// Keep <id>.promoted while its promoted commit manifest still exists on disk.
		if s.peekPromotedLazy(LazyRefPrefix+id) == LazyRefPrefix+id {
			_ = os.Remove(s.lazyPromotedPath(id))
		}
	}
	return deleted
}

func (s *LocalCAS) hasActiveLazyWorkspacesLocked(id string) bool {
	wsRegDir := s.lazyWSDir(id)
	entries, err := os.ReadDir(wsRegDir)
	if err != nil {
		return false
	}
	active := false
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".ws") {
			continue
		}
		markerPath := filepath.Join(wsRegDir, de.Name())
		b, rerr := os.ReadFile(markerPath)
		if rerr != nil {
			continue
		}
		wsDir := strings.TrimSpace(string(b))
		if wsDir == "" {
			_ = os.Remove(markerPath)
			continue
		}
		if _, serr := os.Lstat(filepath.Join(wsDir, "ws.json")); os.IsNotExist(serr) {
			// Protect recently registered in-flight forks before ws.json is written.
			if info, ierr := de.Info(); ierr == nil && time.Since(info.ModTime()) < inFlightForkGrace {
				active = true
				continue
			}
			_ = os.Remove(markerPath)
			continue
		}
		active = true
	}
	return active
}
