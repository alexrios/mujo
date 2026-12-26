package cas

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/zeebo/blake3"
	"golang.org/x/sys/unix"

	"mujo/internal/overlay"
	"mujo/internal/reflink"
)

const (
	PackTargetBytes      = 4 * 1024 * 1024
	MaxAllowedDeltaChain = 16
)

var (
	zstdEncPool = sync.Pool{
		New: func() any {
			enc, _ := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
			return enc
		},
	}
	zstdDecPool = sync.Pool{
		New: func() any {
			dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
			return dec
		},
	}
	chunkBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 65536)
			return &b
		},
	}
	processUmask, umaskKnown = readProcessUmask()
)

// readProcessUmask reads the process umask thread-safely from /proc/self/status.
func readProcessUmask() (uint32, bool) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "Umask:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if v, err := strconv.ParseUint(fields[1], 8, 32); err == nil {
					return uint32(v), true
				}
			}
		}
	}
	return 0, false
}

// Without a reliable umask (notably on macOS), always restore the manifest
// mode. Changing the process-wide umask to query it would race with workers.
func restoreFileMode(fd int, mode uint32) error {
	if umaskKnown && mode&(processUmask|0o7000) == 0 {
		return nil
	}
	return unix.Fchmod(fd, mode)
}

type ChunkLoc struct {
	PackID     string `json:"pack_id"`
	Offset     uint64 `json:"offset"`
	CompLen    uint32 `json:"comp_len"`
	RawLen     uint32 `json:"raw_len"`
	Compress   string `json:"compress"`
	DeltaBase  Digest `json:"delta_base,omitempty"`
	DeltaDepth uint8  `json:"delta_depth"`
}

type StoreIndex struct {
	Chunks map[Digest]ChunkLoc `json:"chunks"`
}

type DataExtent struct {
	Offset uint64   `json:"offset"`
	Length uint64   `json:"length"`
	Chunks []Digest `json:"chunks"`
}

type ManifestEntry struct {
	Type       string            `json:"t"` // "D", "L", "F"
	Mode       uint32            `json:"mode,omitempty"`
	Size       uint64            `json:"size,omitempty"`
	FileHash   Digest            `json:"file_hash,omitempty"`
	Chunks     []Digest          `json:"chunks,omitempty"`
	Extents    []DataExtent      `json:"extents,omitempty"`
	HardlinkTo string            `json:"hardlink_to,omitempty"`
	Target     string            `json:"target,omitempty"`
	Xattrs     map[string]string `json:"xattrs,omitempty"`
}

type CommitManifest struct {
	Parent  string                   `json:"parent,omitempty"`
	Parents []string                 `json:"parents,omitempty"`
	Entries map[string]ManifestEntry `json:"entries"`
}

type PinRecord struct {
	ID        string    `json:"id"`
	Commit    string    `json:"commit"`
	Packs     []string  `json:"packs"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

type ExportOptions struct {
	Store             string
	Branch            string
	Base              string
	Upper             string
	Parent            string
	ChunkKB           int
	Chunker           string // "fastcdc" (default for >=128 KiB) | "fixed"
	Compress          string // "zstd" | "none"
	Deltas            bool
	MaxDeltaChain     uint8
	FileCache         string // optional local immutable file CAS cache
	FileCacheKeepMode bool
	NoXattrs          bool
	ExcludePaths      map[string]struct{} // optional POSIX relative paths to omit from export
}

type RestoreOptions struct {
	Ref               string
	Out               string
	FileCache         string
	FileCacheKeepMode bool
	ReadonlyBase      bool
	NoXattrs          bool
}

type ExportReport struct {
	Commit       string  `json:"commit"`
	Branch       string  `json:"branch"`
	BytesRead    uint64  `json:"bytes_read"`
	BytesWritten uint64  `json:"bytes_written"`
	ChunksTotal  uint64  `json:"chunks_total"`
	ChunksNew    uint64  `json:"chunks_new"`
	ChunksReused uint64  `json:"chunks_reused"`
	DeltaChunks  uint64  `json:"delta_chunks"`
	PacksWritten uint64  `json:"packs_written"`
	SparseFiles  uint64  `json:"sparse_files"`
	ElapsedMS    float64 `json:"elapsed_ms"`
}

type RestoreReport struct {
	Commit               string  `json:"commit"`
	FilesRestored        uint64  `json:"files_restored"`
	BytesRestored        uint64  `json:"bytes_restored"`
	ChunksRead           uint64  `json:"chunks_read"`
	DeltaReconstructions uint64  `json:"delta_reconstructions"`
	FileCacheHits        uint64  `json:"file_cache_hits"`
	FileCacheMisses      uint64  `json:"file_cache_misses"`
	SparseFiles          uint64  `json:"sparse_files"`
	ElapsedMS            float64 `json:"elapsed_ms"`
}

type CompactReport struct {
	PacksBefore          uint64  `json:"packs_before"`
	PacksAfter           uint64  `json:"packs_after"`
	PacksRepacked        uint64  `json:"packs_repacked"`
	PacksDeleted         uint64  `json:"packs_deleted"`
	PacksPinnedSkipped   uint64  `json:"packs_pinned_skipped"`
	ExpiredPinsPurged    uint64  `json:"expired_pins_purged"`
	LazySnapshotsDeleted uint64  `json:"lazy_snapshots_deleted,omitempty"`
	BytesReclaimed       uint64  `json:"bytes_reclaimed"`
	ElapsedMS            float64 `json:"elapsed_ms"`
}

type LocalCAS struct {
	Dir string
}

func NewLocalCAS(dir string) *LocalCAS {
	return &LocalCAS{Dir: dir}
}

func (s *LocalCAS) ensureDirs() error {
	for _, sub := range []string{"packs", "manifests", "refs", "pins"} {
		if err := os.MkdirAll(filepath.Join(s.Dir, sub), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func (s *LocalCAS) lock() (*os.File, error) {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.Dir, "store.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("flock failed: %w", err)
	}
	return f, nil
}

func unlock(f *os.File) {
	if f != nil {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}
}

func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".tmp.%s.%d.%d", filepath.Base(path), os.Getpid(), time.Now().UnixNano()))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func (s *LocalCAS) loadIndex() (*StoreIndex, error) {
	p := filepath.Join(s.Dir, "index.json")
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return &StoreIndex{Chunks: make(map[Digest]ChunkLoc)}, nil
	}
	if err != nil {
		return nil, err
	}
	return DecodeIndex(data)
}

func (s *LocalCAS) saveIndex(idx *StoreIndex) error {
	data, err := EncodeIndexMJCI(idx)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(s.Dir, "index.json"), data)
}

func (s *LocalCAS) loadManifest(commit string) (*CommitManifest, error) {
	d, err := ParseDigest(commit)
	if err != nil || d.IsZero() {
		return nil, fmt.Errorf("invalid commit digest %q", commit)
	}
	data, err := os.ReadFile(filepath.Join(s.Dir, "manifests", commit+".json"))
	if err != nil {
		return nil, err
	}
	return DecodeManifest(data)
}

func (s *LocalCAS) ResolveRef(ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("empty ref or commit")
	}
	if filepath.IsLocal(ref) && filepath.Clean(ref) == ref && ref != "." {
		if data, err := os.ReadFile(filepath.Join(s.Dir, "refs", ref)); err == nil {
			return strings.TrimSpace(string(data)), nil
		}
	}
	if id, ok := ParseLazyID(ref); ok {
		if fi, err := os.Stat(s.LazyDir(id)); err == nil && fi.IsDir() {
			return ref, nil
		}
		if data, err := os.ReadFile(s.lazyPromotedPath(id)); err == nil {
			commit := strings.TrimSpace(string(data))
			if d, derr := ParseDigest(commit); derr == nil && !d.IsZero() {
				if _, merr := os.Stat(filepath.Join(s.Dir, "manifests", commit+".json")); merr == nil {
					return commit, nil
				}
			}
		}
	}
	if d, err := ParseDigest(ref); err == nil && !d.IsZero() {
		if _, err := os.Stat(filepath.Join(s.Dir, "manifests", ref+".json")); err == nil {
			return ref, nil
		}
	}
	return "", fmt.Errorf("unknown ref or commit: %s", ref)
}

func (s *LocalCAS) Branches() (map[string]string, error) {
	res := make(map[string]string)
	err := s.walkRefFiles(func(path, val string) error {
		name, err := filepath.Rel(filepath.Join(s.Dir, "refs"), path)
		if err != nil {
			return err
		}
		res[filepath.ToSlash(name)] = val
		return nil
	})
	return res, err
}

// Reserve a third of the descriptor limit each for directories and packs.
// Leave room for concurrent file copies, open stores and the Go runtime.
func descriptorBudget() (dirs, workers, packsPerWorker int) {
	var lim unix.Rlimit
	limit := 256
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &lim) == nil {
		limit = int(min(lim.Cur, 1<<30))
	}
	workers = min(runtime.GOMAXPROCS(0), max(1, limit/12))
	return min(1024, limit/3), workers, max(1, limit/3/workers)
}

func openParentDirs(root string, dirs map[string]struct{}, limit int) map[string]int {
	fds := make(map[string]int, min(len(dirs), limit))
	for rel := range dirs {
		if len(fds) >= limit {
			break
		}
		path := filepath.Join(root, filepath.FromSlash(rel))
		if fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0); err == nil {
			fds[rel] = fd
		}
	}
	return fds
}

type packReaderCache struct {
	maxFiles int
	dir      string
	files    map[string]*os.File
}

func newPackReaderCache(dir string) *packReaderCache {
	_, _, maxFiles := descriptorBudget()
	return &packReaderCache{
		maxFiles: maxFiles,
		dir:      dir,
		files:    make(map[string]*os.File),
	}
}

func (p *packReaderCache) readAt(packID string, dst []byte, offset uint64) error {
	f, ok := p.files[packID]
	if !ok {
		if len(p.files) >= p.maxFiles {
			for id, old := range p.files {
				_ = old.Close()
				delete(p.files, id)
				break
			}
		}
		path := filepath.Join(p.dir, "packs", packID+".pack")
		var err error
		f, err = os.Open(path)
		if err != nil {
			return fmt.Errorf("corruption: missing pack %s: %w", packID, err)
		}
		p.files[packID] = f
	}
	if _, err := f.ReadAt(dst, int64(offset)); err != nil {
		return fmt.Errorf("corruption: read pack %s: %w", packID, err)
	}
	return nil
}

func (p *packReaderCache) close() {
	for _, f := range p.files {
		_ = f.Close()
	}
}

// readChunkRawInto decodes digest into caller-owned dst[:0] (reusing capacity to avoid per-chunk allocs).
func (s *LocalCAS) readChunkRawInto(idx *StoreIndex, digest Digest, dec *zstd.Decoder, pcache *packReaderCache, dst []byte, deltaCount *atomic.Uint64) ([]byte, error) {
	var chainBuf [8]ChunkLoc
	chain := chainBuf[:0]
	cur := digest
	for hops := 0; ; hops++ {
		loc, ok := idx.Chunks[cur]
		if !ok {
			return nil, fmt.Errorf("missing chunk in index: %s", cur.Hex())
		}
		chain = append(chain, loc)
		if loc.DeltaBase.IsZero() {
			break
		}
		if hops > 16 {
			return nil, fmt.Errorf("delta chain cycle/overflow at %s", cur.Hex())
		}
		cur = loc.DeltaBase
	}

	bufPtr := chunkBufPool.Get().(*[]byte)
	defer chunkBufPool.Put(bufPtr)

	var current []byte
	for i := len(chain) - 1; i >= 0; i-- {
		loc := chain[i]
		buf := *bufPtr
		if cap(buf) < int(loc.CompLen) {
			buf = make([]byte, loc.CompLen)
			*bufPtr = buf
		} else {
			buf = buf[:loc.CompLen]
		}
		if pcache != nil {
			if err := pcache.readAt(loc.PackID, buf, loc.Offset); err != nil {
				return nil, err
			}
		} else {
			tmpCache := newPackReaderCache(s.Dir)
			err := tmpCache.readAt(loc.PackID, buf, loc.Offset)
			tmpCache.close()
			if err != nil {
				return nil, err
			}
		}

		if i == len(chain)-1 {
			if loc.Compress == "zstd" {
				var derr error
				current, derr = dec.DecodeAll(buf, dst[:0])
				if derr != nil {
					return nil, fmt.Errorf("corruption: zstd decompress: %w", derr)
				}
			} else {
				current = append(dst[:0], buf...)
			}
		} else {
			var payload []byte
			if loc.Compress == "zstd" {
				var derr error
				payload, derr = dec.DecodeAll(buf, nil)
				if derr != nil {
					return nil, fmt.Errorf("corruption: zstd decompress: %w", derr)
				}
			} else {
				payload = buf
			}
			var aerr error
			current, aerr = ApplyXORDelta(current, payload)
			if aerr != nil {
				return nil, aerr
			}
			if deltaCount != nil {
				deltaCount.Add(1)
			}
		}
	}

	actual := Digest(blake3.Sum256(current))
	if actual != digest {
		return nil, fmt.Errorf("corruption: chunk hash mismatch expected %s got %s", digest.Hex(), actual.Hex())
	}
	return current, nil
}

func merkleFileHash(digests []Digest) Digest {
	if len(digests) == 0 {
		return Digest(blake3.Sum256(nil))
	}
	if len(digests) == 1 {
		return digests[0]
	}
	h := blake3.New()
	for i := range digests {
		_, _ = h.Write(digests[i][:])
	}
	var out Digest
	copy(out[:], h.Sum(nil))
	return out
}

func fileCachePath(cacheDir string, fileHash Digest) string {
	h := fileHash.Hex()
	return filepath.Join(cacheDir, h[:2], h)
}

func populateFileCache(cacheDir string, fileHash Digest, srcPath string, mode uint32, keepMode bool) {
	if cacheDir == "" || fileHash.IsZero() {
		return
	}
	dst := fileCachePath(cacheDir, fileHash)
	if _, err := os.Stat(dst); err == nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	targetMode := os.FileMode(0o444)
	if keepMode {
		targetMode = os.FileMode(mode & 0o777)
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", dst, os.Getpid(), time.Now().UnixNano())
	if err := copyCacheFile(srcPath, tmp, unix.AT_FDCWD, tmp, uint32(targetMode)); err != nil {
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
	}
}

// copyCacheFile prefers path cloning on APFS and descriptor cloning on
// Linux. Only the file cache may fall back to a byte copy.
func copyCacheFile(src, dst string, dirFD int, name string, mode uint32) error {
	if cloneCachePath(src, dst, mode) {
		return nil
	}
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()
	fd, err := unix.Openat(dirFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, mode)
	if err != nil {
		return err
	}
	df := os.NewFile(uintptr(fd), dst)
	if err = reflink.Clone(sf, df); err != nil {
		_, err = io.Copy(df, sf)
	}
	if err == nil {
		err = restoreFileMode(fd, mode)
	}
	if closeErr := df.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}

type walkedItem struct {
	rel  string
	full string
	info os.FileInfo
}

// Re-anchor inherited groups only after removals and upper replacements.
// A new file at an old anchor path must not supply data for the old links.
func repairInheritedLinks(entries, parent map[string]ManifestEntry, links []string) {
	var orphaned []string
	for _, k := range links {
		if e, ok := entries[k]; ok {
			if _, alive := entries[e.HardlinkTo]; !alive {
				orphaned = append(orphaned, k)
			}
		}
	}
	sort.Strings(orphaned)
	anchors := make(map[string]string)
	for _, k := range orphaned {
		e := entries[k]
		old := e.HardlinkTo
		if anchor, ok := anchors[old]; ok {
			e.HardlinkTo = anchor
		} else {
			e = parent[old]
			anchors[old] = k
		}
		entries[k] = e
	}
}

func walkTreeEntries(root string, excludes map[string]struct{}) ([]walkedItem, []string, []string, error) {
	var items []walkedItem
	whSet := make(map[string]struct{})
	opqSet := make(map[string]struct{})

	if data, err := os.ReadFile(filepath.Join(root, overlay.WhiteoutsFile)); err == nil {
		var loaded []string
		if err := json.Unmarshal(data, &loaded); err == nil {
			for _, w := range loaded {
				ws := overlay.NormalizeRelPath(w)
				if ws == "" || overlay.IsExcludedPath(ws, excludes) {
					continue
				}
				whSet[ws] = struct{}{}
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, overlay.OpaqueDirsFile)); err == nil {
		var loaded []string
		if err := json.Unmarshal(data, &loaded); err == nil {
			for _, o := range loaded {
				oslash := overlay.NormalizeRelPath(o)
				if oslash == "" || overlay.IsExcludedPath(oslash, excludes) {
					continue
				}
				opqSet[oslash] = struct{}{}
			}
		}
	}

	stack := []string{""}
	for len(stack) > 0 {
		relDir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		dirPath := root
		if relDir != "" {
			dirPath = filepath.Join(root, relDir)
		}
		entries, err := os.ReadDir(dirPath)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, de := range entries {
			name := de.Name()
			if relDir == "" && (name == overlay.WhiteoutsFile || name == overlay.OpaqueDirsFile) {
				continue
			}
			relPath := name
			if relDir != "" {
				relPath = filepath.Join(relDir, name)
			}
			relSlash := filepath.ToSlash(relPath)
			if overlay.IsExcludedPath(relSlash, excludes) {
				continue
			}
			if name == ".wh..wh..opq" {
				if relDir != "" {
					opqRel := filepath.ToSlash(relDir)
					if !overlay.IsExcludedPath(opqRel, excludes) {
						opqSet[opqRel] = struct{}{}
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
				if !overlay.IsExcludedPath(whRel, excludes) {
					whSet[whRel] = struct{}{}
				}
				continue
			}
			full := filepath.Join(dirPath, name)
			info, err := os.Lstat(full)
			if err != nil {
				return nil, nil, nil, err
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok && (st.Mode&syscall.S_IFMT) == syscall.S_IFCHR && unix.Major(uint64(st.Rdev)) == 0 && unix.Minor(uint64(st.Rdev)) == 0 {
				whSet[relSlash] = struct{}{}
				continue
			}
			if info.IsDir() {
				stack = append(stack, relPath)
			}
			items = append(items, walkedItem{rel: relSlash, full: full, info: info})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	var whs, opqs []string
	for k := range whSet {
		whs = append(whs, k)
	}
	for k := range opqSet {
		opqs = append(opqs, k)
	}
	sort.Strings(whs)
	sort.Strings(opqs)
	return items, whs, opqs, nil
}

type preparedChunk struct {
	digest     Digest
	payload    []byte
	rawLen     uint32
	compress   string
	deltaBase  Digest
	deltaDepth uint8
}

type fileJob struct {
	rel        string
	parent     string
	baseName   string
	full       string
	mode       uint32
	size       uint64
	blocks     int64
	xattrs     map[string]string
	prevChunks []Digest
}

type fileResult struct {
	rel       string
	entry     ManifestEntry
	newChunks []preparedChunk
}

// fdReader wraps a raw unix file descriptor for zero-allocation io.Reader (no os.File finalizer).
type fdReader struct{ fd int }

func (r fdReader) Read(p []byte) (int, error) {
	n, err := unix.Read(r.fd, p)
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

func (s *LocalCAS) Export(opts ExportOptions) (*ExportReport, error) {
	if err := ValidateBranch(opts.Branch); err != nil {
		return nil, err
	}
	lk, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock(lk)
	return s.exportLocked(opts, true)
}

func (s *LocalCAS) exportLocked(opts ExportOptions, writeRef bool) (*ExportReport, error) {
	t0 := time.Now()
	if opts.ChunkKB <= 0 {
		opts.ChunkKB = 64
	}
	if opts.Compress == "" {
		opts.Compress = "zstd"
	}
	if opts.MaxDeltaChain == 0 {
		opts.MaxDeltaChain = 4
	}
	if opts.MaxDeltaChain > MaxAllowedDeltaChain {
		return nil, fmt.Errorf("max delta chain %d exceeds limit %d", opts.MaxDeltaChain, MaxAllowedDeltaChain)
	}

	if err := s.ensureDirs(); err != nil {
		return nil, err
	}

	var refPath string
	var currentHead string
	if writeRef {
		refPath = filepath.Join(s.Dir, "refs", filepath.FromSlash(opts.Branch))
		if b, err := os.ReadFile(refPath); err == nil {
			currentHead = strings.TrimSpace(string(b))
		}
		// Validate expected parent BEFORE promoting lazy refs so a rejected conflict
		// never mutates packs, manifests, or branch refs.
		if opts.Parent != "" && currentHead != "" && currentHead != opts.Parent {
			if s.peekPromotedLazy(currentHead) != s.peekPromotedLazy(opts.Parent) {
					return nil, fmt.Errorf("conflict: branch %q head is %q, expected parent %q", opts.Branch, currentHead, opts.Parent)
			}
		}
		if IsLazyRef(currentHead) {
			promoted, perr := s.promoteLazyLocked(currentHead)
			if perr != nil {
				return nil, perr
			}
			currentHead = promoted
		}
		if IsLazyRef(opts.Parent) {
			promoted, perr := s.promoteLazyLocked(opts.Parent)
			if perr != nil {
				return nil, perr
			}
			opts.Parent = promoted
		}
		if opts.Parent != "" && currentHead != "" && currentHead != opts.Parent {
			return nil, fmt.Errorf("conflict: branch %q head is %q, expected parent %q", opts.Branch, currentHead, opts.Parent)
		}
	}

	idx, err := s.loadIndex()
	if err != nil {
		return nil, err
	}

	parentCommit := opts.Parent
	if parentCommit == "" && writeRef {
		parentCommit = currentHead
	}
	parentEntries := make(map[string]ManifestEntry)
	if parentCommit != "" {
		pm, err := s.loadManifest(parentCommit)
		if err != nil {
			return nil, err
		}
		parentEntries = pm.Entries
	}
	excludes := overlay.NormalizeExcludePaths(opts.ExcludePaths)
	var entries map[string]ManifestEntry
	var inheritedLinks []string
	if opts.Upper != "" {
		entries = make(map[string]ManifestEntry, len(parentEntries))
		for k, e := range parentEntries {
			if overlay.IsExcludedPath(k, excludes) {
				continue
			}
			entries[k] = e
			if e.HardlinkTo != "" {
				inheritedLinks = append(inheritedLinks, k)
			}
		}
	} else {
		entries = make(map[string]ManifestEntry)
	}

	scanRoot := opts.Upper
	if scanRoot == "" {
		scanRoot = opts.Base
	}
	if scanRoot == "" {
		return nil, fmt.Errorf("export requires --upper or --base")
	}

	items, whiteouts, opaqueDirs, err := walkTreeEntries(scanRoot, excludes)
	if err != nil {
		return nil, err
	}

	for _, opq := range opaqueDirs {
		prefix := opq + "/"
		for k := range entries {
			if strings.HasPrefix(k, prefix) {
				delete(entries, k)
			}
		}
	}
	for _, wh := range whiteouts {
		prefix := wh + "/"
		for k := range entries {
			if k == wh || strings.HasPrefix(k, prefix) {
				delete(entries, k)
			}
		}
	}

	// On Linux OverlayFS, replacing a directory with a file/symlink overwrites
	// the whiteout without marking the old directory opaque, so drop inherited
	// descendants before repairing external hardlinks.
	if opts.Upper != "" {
		for _, it := range items {
			if !it.info.IsDir() {
				if pe, ok := entries[it.rel]; ok && pe.Type == "D" {
					prefix := it.rel + "/"
					for k := range entries {
						if strings.HasPrefix(k, prefix) {
							delete(entries, k)
						}
					}
				}
			}
		}
	}

	if len(inheritedLinks) > 0 {
		for _, it := range items {
			delete(entries, it.rel)
		}
		repairInheritedLinks(entries, parentEntries, inheritedLinks)
	}
	seenInodes := make(map[[2]uint64]string)
	var jobs []fileJob
	srcDirs := map[string]struct{}{".": {}}

	for _, it := range items {
		mode := uint32(it.info.Mode().Perm())
		var xattrs map[string]string
		if !opts.NoXattrs {
			xattrs = ReadUserXattrs(it.full)
		}
		if it.info.IsDir() {
			entries[it.rel] = ManifestEntry{Type: "D", Mode: mode, Xattrs: xattrs}
			srcDirs[it.rel] = struct{}{}
		} else if it.info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(it.full)
			if err != nil {
				return nil, err
			}
			entries[it.rel] = ManifestEntry{Type: "L", Target: target, Xattrs: xattrs}
		} else if it.info.Mode().IsRegular() {
			var blocks int64
			if st, ok := it.info.Sys().(*syscall.Stat_t); ok {
				blocks = st.Blocks
				if st.Nlink > 1 {
					key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
					if anchor, exists := seenInodes[key]; exists {
						entries[it.rel] = ManifestEntry{
							Type:       "F",
							Mode:       mode,
							Size:       uint64(it.info.Size()),
							HardlinkTo: anchor,
							Xattrs:     xattrs,
						}
						continue
					}
					seenInodes[key] = it.rel
				}
			}
			var prev []Digest
			if pe, ok := parentEntries[it.rel]; ok && pe.Type == "F" {
				prev = pe.Chunks
			}
			parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(it.rel)))
			srcDirs[parentRel] = struct{}{}
			jobs = append(jobs, fileJob{
				rel:        it.rel,
				parent:     parentRel,
				baseName:   filepath.Base(filepath.FromSlash(it.rel)),
				full:       it.full,
				mode:       mode,
				size:       uint64(it.info.Size()),
				blocks:     blocks,
				xattrs:     xattrs,
				prevChunks: prev,
			})
		}
	}

	// Open parent dir FDs once for unix.Openat on Export (eliminates os.newFile + full-path walks)
	dirLimit, workers, _ := descriptorBudget()
	srcDirFDs := openParentDirs(scanRoot, srcDirs, dirLimit)
	defer func() {
		for _, fd := range srcDirFDs {
			_ = unix.Close(fd)
		}
	}()

	chunkSize := opts.ChunkKB * 1024
	var bytesRead, chunksTotal, chunksReused, deltaChunks, sparseFiles atomic.Uint64
	results := make([]fileResult, len(jobs))

	jobCh := make(chan int, len(jobs))
	for i := range jobs {
		jobCh <- i
	}
	close(jobCh)

	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			enc := zstdEncPool.Get().(*zstd.Encoder)
			defer zstdEncPool.Put(enc)
			dec := zstdDecPool.Get().(*zstd.Decoder)
			defer zstdDecPool.Put(dec)
			pcache := newPackReaderCache(s.Dir)
			defer pcache.close()

			buf := make([]byte, chunkSize)
			compBuf := make([]byte, 0, chunkSize+1024)
			deltaCompBuf := make([]byte, 0, chunkSize+1024)
			baseReadBuf := make([]byte, 0, chunkSize)
			var streamBuf []byte

			processChunk := func(raw []byte, prevDig Digest, newChunks *[]preparedChunk) Digest {
				bytesRead.Add(uint64(len(raw)))
				chunksTotal.Add(1)
				dig := Digest(blake3.Sum256(raw))

				if _, exists := idx.Chunks[dig]; exists {
					chunksReused.Add(1)
					return dig
				}
				var chosenSlice []byte
				if opts.Compress == "zstd" {
					compBuf = enc.EncodeAll(raw, compBuf[:0])
					chosenSlice = compBuf
				} else {
					chosenSlice = raw
				}
				chosenBase := ZeroDigest
				var chosenDepth uint8

				if opts.Deltas && !prevDig.IsZero() {
					if baseLoc, ok := idx.Chunks[prevDig]; ok && baseLoc.DeltaDepth < opts.MaxDeltaChain {
						if baseRaw, err := s.readChunkRawInto(idx, prevDig, dec, pcache, baseReadBuf, nil); err == nil {
							baseReadBuf = baseRaw
							deltaRaw := EncodeXORDelta(baseRaw, raw)
							var deltaSlice []byte
							if opts.Compress == "zstd" {
								deltaCompBuf = enc.EncodeAll(deltaRaw, deltaCompBuf[:0])
								deltaSlice = deltaCompBuf
							} else {
								deltaSlice = deltaRaw
							}
							if len(deltaSlice)*100 < len(chosenSlice)*85 {
								chosenSlice = deltaSlice
								chosenBase = prevDig
								chosenDepth = baseLoc.DeltaDepth + 1
								deltaChunks.Add(1)
							}
						}
					}
				}
				payloadCopy := make([]byte, len(chosenSlice))
				copy(payloadCopy, chosenSlice)
				*newChunks = append(*newChunks, preparedChunk{
					digest:     dig,
					payload:    payloadCopy,
					rawLen:     uint32(len(raw)),
					compress:   opts.Compress,
					deltaBase:  chosenBase,
					deltaDepth: chosenDepth,
				})
				return dig
			}

			for ji := range jobCh {
				job := jobs[ji]

				// Sparse file path (only entered when st.Blocks*512 < st.Size)
				if job.size > 0 && job.blocks*512 < int64(job.size) {
					f, err := os.Open(job.full)
					if err != nil {
						errOnce.Do(func() { firstErr = err })
						return
					}
					if rawExtents, isSparse := DetectSparseExtents(f, job.size, job.blocks); isSparse {
						sparseFiles.Add(1)
						var newChunks []preparedChunk
						extents := make([]DataExtent, 0, len(rawExtents))
						for _, re := range rawExtents {
							var extDigests []Digest
							remaining := re.Length
							off := int64(re.Offset)
							for remaining > 0 {
								toRead := chunkSize
								if uint64(toRead) > remaining {
									toRead = int(remaining)
								}
								n, rerr := f.ReadAt(buf[:toRead], off)
								if n == 0 && rerr != nil {
									if rerr != io.EOF {
										f.Close()
										errOnce.Do(func() { firstErr = fmt.Errorf("read sparse %s: %w", job.full, rerr) })
										return
									}
									break
								}
								extDigests = append(extDigests, processChunk(buf[:n], ZeroDigest, &newChunks))
								off += int64(n)
								remaining -= uint64(n)
								if rerr != nil {
									if rerr != io.EOF {
										f.Close()
										errOnce.Do(func() { firstErr = fmt.Errorf("read sparse %s: %w", job.full, rerr) })
										return
									}
									break
								}
							}
							if remaining > 0 {
								f.Close()
								errOnce.Do(func() { firstErr = fmt.Errorf("short read on sparse %s: %d bytes remaining", job.full, remaining) })
								return
							}
							extents = append(extents, DataExtent{
								Offset: re.Offset,
								Length: re.Length,
								Chunks: extDigests,
							})
						}
						f.Close()
						results[ji] = fileResult{
							rel: job.rel,
							entry: ManifestEntry{
								Type:    "F",
								Mode:    job.mode,
								Size:    job.size,
								Extents: extents,
								Xattrs:  job.xattrs,
							},
							newChunks: newChunks,
						}
						continue
					}
					f.Close()
				}

				// Fast path: unix.Openat + unix.Read + unix.Close (no os.File alloc or finalizer)
				var fd int
				var err error
				if dirFD, ok := srcDirFDs[job.parent]; ok {
					fd, err = unix.Openat(dirFD, job.baseName, unix.O_RDONLY|unix.O_CLOEXEC, 0)
				} else {
					fd, err = unix.Open(job.full, unix.O_RDONLY|unix.O_CLOEXEC, 0)
				}
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}

				var digests []Digest
				var newChunks []preparedChunk
				useFastCDC := (opts.Chunker == "" || opts.Chunker == "fastcdc") && job.size >= FastCDCThreshold
				chunkIdx := 0
				if useFastCDC {
					if streamBuf == nil {
						streamBuf = make([]byte, fastCDCStreamBuf)
					}
					err = StreamFastCDC(fdReader{fd: fd}, streamBuf, func(raw []byte) error {
						prevDig := ZeroDigest
						if chunkIdx < len(job.prevChunks) {
							prevDig = job.prevChunks[chunkIdx]
						}
						digests = append(digests, processChunk(raw, prevDig, &newChunks))
						chunkIdx++
						return nil
					})
					_ = unix.Close(fd)
					if err != nil {
						errOnce.Do(func() { firstErr = err })
						return
					}
				} else {
					r := fdReader{fd: fd}
					for {
						n, rerr := io.ReadFull(r, buf)
						if n == 0 && (rerr == io.EOF || rerr == io.ErrUnexpectedEOF) {
							break
						}
						if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
							_ = unix.Close(fd)
							errOnce.Do(func() { firstErr = rerr })
							return
						}
						prevDig := ZeroDigest
						if chunkIdx < len(job.prevChunks) {
							prevDig = job.prevChunks[chunkIdx]
						}
						digests = append(digests, processChunk(buf[:n], prevDig, &newChunks))
						chunkIdx++
						if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
							break
						}
					}
					_ = unix.Close(fd)
				}

				fh := merkleFileHash(digests)
				if opts.FileCache != "" {
					populateFileCache(opts.FileCache, fh, job.full, job.mode, opts.FileCacheKeepMode)
				}
				results[ji] = fileResult{
					rel: job.rel,
					entry: ManifestEntry{
						Type:     "F",
						Mode:     job.mode,
						Size:     job.size,
						FileHash: fh,
						Chunks:   digests,
						Xattrs:   job.xattrs,
					},
					newChunks: newChunks,
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	packBuf := make([]byte, 0, PackTargetBytes)
	type packItem struct {
		dig Digest
		loc ChunkLoc
	}
	var packItems []packItem
	var chunksNew, packsWritten, bytesWritten uint64

	flushPack := func() error {
		if len(packItems) == 0 {
			return nil
		}
		sum := blake3.Sum256(packBuf)
		packID := hex.EncodeToString(sum[:16])
		packPath := filepath.Join(s.Dir, "packs", packID+".pack")
		if _, err := os.Stat(packPath); os.IsNotExist(err) {
			if err := atomicWrite(packPath, packBuf); err != nil {
				return err
			}
			packsWritten++
			bytesWritten += uint64(len(packBuf))
		}
		for _, pi := range packItems {
			pi.loc.PackID = packID
			if _, exists := idx.Chunks[pi.dig]; !exists {
				idx.Chunks[pi.dig] = pi.loc
			}
		}
		packBuf = packBuf[:0]
		packItems = packItems[:0]
		return nil
	}

	staged := make(map[Digest]struct{})
	for _, fr := range results {
		entries[fr.rel] = fr.entry
		for _, c := range fr.newChunks {
			if _, exists := idx.Chunks[c.digest]; exists {
				chunksReused.Add(1)
				continue
			}
			if _, dup := staged[c.digest]; dup {
				chunksReused.Add(1)
				continue
			}
			staged[c.digest] = struct{}{}
			off := uint64(len(packBuf))
			packBuf = append(packBuf, c.payload...)
			packItems = append(packItems, packItem{
				dig: c.digest,
				loc: ChunkLoc{
					Offset:     off,
					CompLen:    uint32(len(c.payload)),
					RawLen:     c.rawLen,
					Compress:   c.compress,
					DeltaBase:  c.deltaBase,
					DeltaDepth: c.deltaDepth,
				},
			})
			chunksNew++
			if len(packBuf) >= PackTargetBytes {
				if err := flushPack(); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := flushPack(); err != nil {
		return nil, err
	}

	if err := s.saveIndex(idx); err != nil {
		return nil, err
	}

	var parents []string
	if parentCommit != "" {
		parents = []string{parentCommit}
	}
	man := CommitManifest{Parent: parentCommit, Parents: parents, Entries: entries}
	manBytes, err := EncodeManifestMJCM(&man)
	if err != nil {
		return nil, err
	}
	csum := blake3.Sum256(manBytes)
	commitHash := hex.EncodeToString(csum[:])
	if err := atomicWrite(filepath.Join(s.Dir, "manifests", commitHash+".json"), manBytes); err != nil {
		return nil, err
	}
	bytesWritten += uint64(len(manBytes))
	if writeRef {
		if err := atomicWrite(refPath, []byte(commitHash)); err != nil {
			return nil, err
		}
	}

	elapsed := time.Since(t0)
	bRead := bytesRead.Load()

	return &ExportReport{
		Commit:       commitHash,
		Branch:       opts.Branch,
		BytesRead:    bRead,
		BytesWritten: bytesWritten,
		ChunksTotal:  chunksTotal.Load(),
		ChunksNew:    chunksNew,
		ChunksReused: chunksReused.Load(),
		DeltaChunks:  deltaChunks.Load(),
		PacksWritten: packsWritten,
		SparseFiles:  sparseFiles.Load(),
		ElapsedMS:    float64(elapsed.Nanoseconds()) / 1e6,
	}, nil
}

func posixToFileMode(mode uint32) os.FileMode {
	fm := os.FileMode(mode & 0o777)
	if mode&0o4000 != 0 {
		fm |= os.ModeSetuid
	}
	if mode&0o2000 != 0 {
		fm |= os.ModeSetgid
	}
	if mode&0o1000 != 0 {
		fm |= os.ModeSticky
	}
	return fm
}

func relPathDepth(rel string) int {
	if rel == "" || rel == "." {
		return 0
	}
	return strings.Count(strings.Trim(rel, "/"), "/") + 1
}

func (s *LocalCAS) Restore(ref, out, _ string) (*RestoreReport, error) {
	return s.RestoreWithOptions(RestoreOptions{
		Ref: ref,
		Out: out,
	})
}

// RestoreWithOptions implements directory-sharded workers (eliminating ext4 i_rwsem
// contention), umask-aware Fchmod skipping, pooled zstd.Decoder + chunk buffers,
// --file-cache + --readonly-base, and sparse + user.* xattrs.
func (s *LocalCAS) RestoreWithOptions(opts RestoreOptions) (*RestoreReport, error) {
	t0 := time.Now()
	commit, err := s.ResolveRef(opts.Ref)
	if err != nil {
		return nil, err
	}
	if IsLazyRef(commit) {
		commit, err = s.PromoteLazy(opts.Ref)
		if err != nil {
			return nil, err
		}
	}
	idx, err := s.loadIndex()
	if err != nil {
		return nil, err
	}
	man, err := s.loadManifest(commit)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.Out, 0o755); err != nil {
		return nil, err
	}

	if err := checkRestoreNames(opts.Out, man.Entries); err != nil {
		return nil, err
	}

	type regFile struct {
		rel      string
		parent   string
		baseName string
		mode     uint32
		size     uint64
		fileHash Digest
		chunks   []Digest
		extents  []DataExtent
		xattrs   map[string]string
	}
	type dirRestore struct {
		rel    string
		dst    string
		mode   uint32
		xattrs map[string]string
	}
	dirBuckets := make(map[string][]regFile)
	var dirRestores []dirRestore
	var hardlinks [][2]string
	neededDirs := map[string]struct{}{".": {}}
	var totalRegFiles uint64

	keys := make([]string, 0, len(man.Entries))
	for k, e := range man.Entries {
		if overlay.NormalizeRelPath(k) != k {
			return nil, fmt.Errorf("invalid manifest entry path %q", k)
		}
		if e.HardlinkTo != "" && overlay.NormalizeRelPath(e.HardlinkTo) != e.HardlinkTo {
			return nil, fmt.Errorf("invalid hardlink target %q for %q", e.HardlinkTo, k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// Reject manifests where a non-directory entry is a path ancestor of another entry
	// (prevents EISDIR and symlink directory-escape writes outside opts.Out).
	for _, k := range keys {
		for cur := k; ; {
			idxSlash := strings.LastIndexByte(cur, '/')
			if idxSlash < 0 {
				break
			}
			cur = cur[:idxSlash]
			if anc, ok := man.Entries[cur]; ok && anc.Type != "D" {
				return nil, fmt.Errorf("invalid manifest: non-directory %q conflicts with descendant %q", cur, k)
			}
		}
	}

	for _, rel := range keys {
		e := man.Entries[rel]
		dst := filepath.Join(opts.Out, filepath.FromSlash(rel))
		switch e.Type {
		case "D":
			// Keep owner rwx while populating children without widening group/other bits.
			initMode := os.FileMode((e.Mode & 0o777) | 0o700)
			if err := os.MkdirAll(dst, initMode); err != nil {
				return nil, err
			}
			if err := os.Chmod(dst, initMode); err != nil {
				return nil, err
			}
			if e.Mode != uint32(initMode) {
				dirRestores = append(dirRestores, dirRestore{
					rel:    rel,
					dst:    dst,
					mode:   e.Mode,
					xattrs: e.Xattrs,
				})
			} else if !opts.NoXattrs && len(e.Xattrs) > 0 {
				_ = WriteUserXattrs(dst, e.Xattrs)
			}
			neededDirs[rel] = struct{}{}
		case "L":
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return nil, err
			}
			_ = os.Remove(dst)
			if err := os.Symlink(e.Target, dst); err != nil {
				return nil, err
			}
			if !opts.NoXattrs && len(e.Xattrs) > 0 {
				_ = WriteUserXattrs(dst, e.Xattrs)
			}
		case "F":
			parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
			if parentRel != "." {
				if _, ok := neededDirs[parentRel]; !ok {
					if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
						return nil, err
					}
					neededDirs[parentRel] = struct{}{}
				}
			}
			if e.HardlinkTo != "" {
				hardlinks = append(hardlinks, [2]string{rel, e.HardlinkTo})
			} else {
				dirBuckets[parentRel] = append(dirBuckets[parentRel], regFile{
					rel:      rel,
					parent:   parentRel,
					baseName: filepath.Base(filepath.FromSlash(rel)),
					mode:     e.Mode,
					size:     e.Size,
					fileHash: e.FileHash,
					chunks:   e.Chunks,
					extents:  e.Extents,
					xattrs:   e.Xattrs,
				})
				totalRegFiles++
			}
		}
	}

	// Open parent directory FDs for unix.Openat
	dirLimit, workers, _ := descriptorBudget()
	dirFDs := openParentDirs(opts.Out, neededDirs, dirLimit)
	defer func() {
		for _, fd := range dirFDs {
			_ = unix.Close(fd)
		}
	}()

	var bytesRestored, chunksRead, deltaReconstructions, cacheHits, cacheMisses, sparseCount atomic.Uint64

	// Shard by parent directory so each worker owns disjoint directories (zero ext4 i_rwsem contention)
	dirList := make([][]regFile, 0, len(dirBuckets))
	for _, files := range dirBuckets {
		dirList = append(dirList, files)
	}
	bucketCh := make(chan []regFile, len(dirList))
	for _, b := range dirList {
		bucketCh <- b
	}
	close(bucketCh)

	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dec := zstdDecPool.Get().(*zstd.Decoder)
			defer zstdDecPool.Put(dec)
			pcache := newPackReaderCache(s.Dir)
			defer pcache.close()
			rawBuf := make([]byte, 0, 65536)

			for files := range bucketCh {
				for _, rf := range files {
					dst := filepath.Join(opts.Out, filepath.FromSlash(rf.rel))
					dirFD, hasDirFD := dirFDs[rf.parent]

					// Hyp #1B: Local Read-Only File CAS Cache fast path
					if opts.FileCache != "" && len(rf.extents) == 0 && !rf.fileHash.IsZero() && (opts.NoXattrs || len(rf.xattrs) == 0) {
						cached := fileCachePath(opts.FileCache, rf.fileHash)
						if cInfo, statErr := os.Stat(cached); statErr == nil {
							var hitOK bool
							modeOK := !opts.FileCacheKeepMode || cInfo.Mode().Perm() == os.FileMode(rf.mode&0o777)
							if opts.ReadonlyBase && modeOK && hasDirFD {
								_ = unix.Unlinkat(dirFD, rf.baseName, 0)
								if err := unix.Linkat(unix.AT_FDCWD, cached, dirFD, rf.baseName, 0); err == nil {
									hitOK = true
								}
							} else if opts.ReadonlyBase && modeOK {
								_ = os.Remove(dst)
								if err := os.Link(cached, dst); err == nil {
									hitOK = true
								}
							}
							if !hitOK {
								name := rf.baseName
								if !hasDirFD {
									dirFD, name = unix.AT_FDCWD, dst
								}
								_ = unix.Unlinkat(dirFD, name, 0)
								hitOK = copyCacheFile(cached, dst, dirFD, name, rf.mode) == nil
							}
							if hitOK {
								cacheHits.Add(1)
								bytesRestored.Add(rf.size)
								continue
							}
						}
						cacheMisses.Add(1)
					}

					// Keep owner rw while writing user.* xattrs on Linux, then apply final mode.
					openMode := rf.mode
					needXattrs := !opts.NoXattrs && len(rf.xattrs) > 0
					if needXattrs && openMode&0o200 == 0 {
						openMode |= 0o200
					}
					var fd int
					var err error
					if hasDirFD {
						_ = unix.Unlinkat(dirFD, rf.baseName, 0)
						fd, err = unix.Openat(dirFD, rf.baseName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, openMode)
					} else {
						_ = os.Remove(dst)
						fd, err = unix.Open(dst, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, openMode)
					}
					if err != nil {
						errOnce.Do(func() { firstErr = fmt.Errorf("openat %s: %w", dst, err) })
						return
					}

					if len(rf.extents) > 0 || (rf.size > 0 && len(rf.chunks) == 0) {
						sparseCount.Add(1)
						if err := unix.Ftruncate(fd, int64(rf.size)); err != nil {
							_ = unix.Close(fd)
							errOnce.Do(func() { firstErr = fmt.Errorf("ftruncate %s: %w", dst, err) })
							return
						}
						var written uint64
						for _, ext := range rf.extents {
							off := int64(ext.Offset)
							for _, dig := range ext.Chunks {
								raw, rerr := s.readChunkRawInto(idx, dig, dec, pcache, rawBuf, &deltaReconstructions)
								if rerr != nil {
									_ = unix.Close(fd)
									errOnce.Do(func() { firstErr = rerr })
									return
								}
								rawBuf = raw
								for rem := raw; len(rem) > 0; {
									n, werr := unix.Pwrite(fd, rem, off)
									if werr != nil {
										_ = unix.Close(fd)
										errOnce.Do(func() { firstErr = werr })
										return
									}
									off += int64(n)
									rem = rem[n:]
								}
								written += uint64(len(raw))
								chunksRead.Add(1)
							}
						}
						if needXattrs {
							if err := WriteUserXattrs(dst, rf.xattrs); err != nil {
								_ = unix.Close(fd)
								errOnce.Do(func() { firstErr = fmt.Errorf("xattrs %s: %w", dst, err) })
								return
							}
						}
						if openMode != rf.mode {
							if err := unix.Fchmod(fd, rf.mode); err != nil {
								_ = unix.Close(fd)
								errOnce.Do(func() { firstErr = fmt.Errorf("chmod %s: %w", dst, err) })
								return
							}
						} else if err := restoreFileMode(fd, rf.mode); err != nil {
							_ = unix.Close(fd)
							errOnce.Do(func() { firstErr = fmt.Errorf("chmod %s: %w", dst, err) })
							return
						}
						_ = unix.Close(fd)
						bytesRestored.Add(written)
						continue
					}

					var written uint64
					for _, dig := range rf.chunks {
						raw, rerr := s.readChunkRawInto(idx, dig, dec, pcache, rawBuf, &deltaReconstructions)
						if rerr != nil {
							_ = unix.Close(fd)
							errOnce.Do(func() { firstErr = rerr })
							return
						}
						rawBuf = raw
						for rem := raw; len(rem) > 0; {
							n, werr := unix.Write(fd, rem)
							if werr != nil {
								_ = unix.Close(fd)
								errOnce.Do(func() { firstErr = werr })
								return
							}
							rem = rem[n:]
						}
						written += uint64(len(raw))
						chunksRead.Add(1)
					}
					if needXattrs {
						if err := WriteUserXattrs(dst, rf.xattrs); err != nil {
							_ = unix.Close(fd)
							errOnce.Do(func() { firstErr = fmt.Errorf("xattrs %s: %w", dst, err) })
							return
						}
					}
					if openMode != rf.mode {
						if err := unix.Fchmod(fd, rf.mode); err != nil {
							_ = unix.Close(fd)
							errOnce.Do(func() { firstErr = fmt.Errorf("chmod %s: %w", dst, err) })
							return
						}
					} else if err := restoreFileMode(fd, rf.mode); err != nil {
						_ = unix.Close(fd)
						errOnce.Do(func() { firstErr = fmt.Errorf("chmod %s: %w", dst, err) })
						return
					}
					_ = unix.Close(fd)
					if opts.FileCache != "" && !rf.fileHash.IsZero() {
						populateFileCache(opts.FileCache, rf.fileHash, dst, rf.mode, opts.FileCacheKeepMode)
						if opts.ReadonlyBase && !opts.FileCacheKeepMode {
							_ = os.Chmod(dst, 0o444)
						}
					}
					bytesRestored.Add(written)
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	for _, hl := range hardlinks {
		dst := filepath.Join(opts.Out, filepath.FromSlash(hl[0]))
		src := filepath.Join(opts.Out, filepath.FromSlash(hl[1]))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		_ = os.Remove(dst)
		if err := os.Link(src, dst); err != nil {
			return nil, fmt.Errorf("hardlink %s -> %s: %w", src, dst, err)
		}
	}

	// Apply directory xattrs and final modes deepest-first after all children exist.
	sort.Slice(dirRestores, func(i, j int) bool {
		di := relPathDepth(dirRestores[i].rel)
		dj := relPathDepth(dirRestores[j].rel)
		if di != dj {
			return di > dj
		}
		return dirRestores[i].rel > dirRestores[j].rel
	})
	for _, d := range dirRestores {
		if !opts.NoXattrs && len(d.xattrs) > 0 {
			_ = WriteUserXattrs(d.dst, d.xattrs)
		}
		if err := os.Chmod(d.dst, posixToFileMode(d.mode)); err != nil {
			return nil, err
		}
	}

	elapsed := time.Since(t0)
	bRest := bytesRestored.Load()

	return &RestoreReport{
		Commit:               commit,
		FilesRestored:        totalRegFiles + uint64(len(hardlinks)),
		BytesRestored:        bRest,
		ChunksRead:           chunksRead.Load(),
		DeltaReconstructions: deltaReconstructions.Load(),
		FileCacheHits:        cacheHits.Load(),
		FileCacheMisses:      cacheMisses.Load(),
		SparseFiles:          sparseCount.Load(),
		ElapsedMS:            float64(elapsed.Nanoseconds()) / 1e6,
	}, nil
}

func (s *LocalCAS) collectCommitChunks(idx *StoreIndex, commit string, live map[Digest]struct{}) error {
	man, err := s.loadManifest(commit)
	if err != nil {
		return err
	}
	mark := func(dig Digest) {
		cur := dig
		for {
			if _, seen := live[cur]; seen {
				break
			}
			live[cur] = struct{}{}
			if loc, ok := idx.Chunks[cur]; ok && !loc.DeltaBase.IsZero() {
				cur = loc.DeltaBase
				continue
			}
			break
		}
	}
	for _, e := range man.Entries {
		if e.Type != "F" {
			continue
		}
		for _, dig := range e.Chunks {
			mark(dig)
		}
		for _, ext := range e.Extents {
			for _, dig := range ext.Chunks {
				mark(dig)
			}
		}
	}
	return nil
}

// ValidatePinID ensures pinID is a single safe filename inside <store>/pins/.
func ValidatePinID(pinID string) error {
	if pinID == "" || pinID == "." || pinID == ".." {
		return fmt.Errorf("invalid pin id %q", pinID)
	}
	if strings.ContainsAny(pinID, `/\`) {
		return fmt.Errorf("invalid pin id %q: path separator not allowed", pinID)
	}
	for i := range len(pinID) {
		if pinID[i] < 0x20 || pinID[i] == 0x7f {
			return fmt.Errorf("invalid pin id %q: control character not allowed", pinID)
		}
	}
	return nil
}

func (s *LocalCAS) Pin(ref, pinID string) (*PinRecord, error) {
	return s.PinWithTTL(ref, pinID, 10*time.Minute)
}

func (s *LocalCAS) PinWithTTL(ref, pinID string, ttl time.Duration) (*PinRecord, error) {
	if err := ValidatePinID(pinID); err != nil {
		return nil, err
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	lk, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock(lk)
	if err := s.ensureDirs(); err != nil {
		return nil, err
	}
	commit, err := s.ResolveRef(ref)
	if err != nil {
		return nil, err
	}
	if IsLazyRef(commit) {
		commit, err = s.promoteLazyLocked(ref)
		if err != nil {
			return nil, err
		}
	}
	idx, err := s.loadIndex()
	if err != nil {
		return nil, err
	}
	live := make(map[Digest]struct{})
	if err := s.collectCommitChunks(idx, commit, live); err != nil {
		return nil, err
	}
	packSet := make(map[string]struct{})
	for dig := range live {
		if loc, ok := idx.Chunks[dig]; ok {
			packSet[loc.PackID] = struct{}{}
		}
	}
	packs := make([]string, 0, len(packSet))
	for p := range packSet {
		packs = append(packs, p)
	}
	sort.Strings(packs)
	rec := &PinRecord{
		ID:        pinID,
		Commit:    commit,
		Packs:     packs,
		ExpiresAt: time.Now().UTC().Add(ttl),
	}
	data, _ := json.Marshal(rec)
	if err := atomicWrite(filepath.Join(s.Dir, "pins", pinID+".json"), data); err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *LocalCAS) RenewPin(pinID string, ttl time.Duration) (*PinRecord, error) {
	if err := ValidatePinID(pinID); err != nil {
		return nil, err
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	lk, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock(lk)
	p := filepath.Join(s.Dir, "pins", pinID+".json")
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("pin %q not found: %w", pinID, err)
	}
	var rec PinRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	rec.ExpiresAt = time.Now().UTC().Add(ttl)
	out, _ := json.Marshal(&rec)
	if err := atomicWrite(p, out); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *LocalCAS) Unpin(pinID string) error {
	if err := ValidatePinID(pinID); err != nil {
		return err
	}
	lk, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock(lk)
	p := filepath.Join(s.Dir, "pins", pinID+".json")
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *LocalCAS) Compact(deadThreshold float64) (*CompactReport, error) {
	t0 := time.Now()
	lk, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock(lk)
	if err := s.ensureDirs(); err != nil {
		return nil, err
	}
	idx, err := s.loadIndex()
	if err != nil {
		return nil, err
	}

	liveChunks := make(map[Digest]struct{})
	liveLazyIDs := make(map[string]struct{})
	pinnedPacks := make(map[string]struct{})
	var expiredPinsPurged uint64
	now := time.Now().UTC()

	if err := s.walkRefFiles(func(_ string, commit string) error {
		if commit == "" {
			return nil
		}
		if id, ok := ParseLazyID(commit); ok {
			liveLazyIDs[id] = struct{}{}
			return nil
		}
		return s.collectCommitChunks(idx, commit, liveChunks)
	}); err != nil {
		return nil, err
	}
	if err := s.collectPromotedChunks(idx, liveChunks); err != nil {
		return nil, err
	}
	pinEntries, _ := os.ReadDir(filepath.Join(s.Dir, "pins"))
	for _, de := range pinEntries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		pinPath := filepath.Join(s.Dir, "pins", de.Name())
		b, err := os.ReadFile(pinPath)
		if err != nil {
			continue
		}
		var pin PinRecord
		if err := json.Unmarshal(b, &pin); err != nil {
			return nil, err
		}
		// Automatically purge expired TTL pins so leaked readers never block reclamation
		if !pin.ExpiresAt.IsZero() && !pin.ExpiresAt.After(now) {
			_ = os.Remove(pinPath)
			expiredPinsPurged++
			continue
		}
		for _, pid := range pin.Packs {
			pinnedPacks[pid] = struct{}{}
		}
		if err := s.collectCommitChunks(idx, pin.Commit, liveChunks); err != nil {
			return nil, err
		}
	}

	packSizes := make(map[string]uint64)
	packEntries, _ := os.ReadDir(filepath.Join(s.Dir, "packs"))
	for _, de := range packEntries {
		name := de.Name()
		if strings.HasSuffix(name, ".pack") {
			if info, err := de.Info(); err == nil {
				packSizes[strings.TrimSuffix(name, ".pack")] = uint64(info.Size())
			}
		}
	}
	packsBefore := uint64(len(packSizes))

	liveBytesPerPack := make(map[string]uint64)
	liveChunksPerPack := make(map[string][]Digest)
	for dig := range liveChunks {
		if loc, ok := idx.Chunks[dig]; ok {
			liveBytesPerPack[loc.PackID] += uint64(loc.CompLen)
			liveChunksPerPack[loc.PackID] = append(liveChunksPerPack[loc.PackID], dig)
		}
	}

	var packsRepacked, packsDeleted, packsPinnedSkipped, repackedWritten uint64
	newPackBuf := make([]byte, 0, PackTargetBytes)
	writtenPIDs := make(map[string]struct{})
	type repackedEntry struct {
		dig Digest
		off uint64
		loc ChunkLoc
	}
	var newPackEntries []repackedEntry
	flushRepacked := func() error {
		if len(newPackEntries) == 0 {
			return nil
		}
		sum := blake3.Sum256(newPackBuf)
		pid := hex.EncodeToString(sum[:16])
		if err := atomicWrite(filepath.Join(s.Dir, "packs", pid+".pack"), newPackBuf); err != nil {
			return err
		}
		writtenPIDs[pid] = struct{}{}
		repackedWritten += uint64(len(newPackBuf))
		for _, re := range newPackEntries {
			re.loc.PackID = pid
			re.loc.Offset = re.off
			idx.Chunks[re.dig] = re.loc
		}
		newPackBuf = newPackBuf[:0]
		newPackEntries = newPackEntries[:0]
		return nil
	}
	var obsoletePacks []struct {
		pid string
		sz  uint64
	}

	pcache := newPackReaderCache(s.Dir)
	defer pcache.close()

	for pid, totalBytes := range packSizes {
		liveB := liveBytesPerPack[pid]
		deadRatio := 1.0
		if totalBytes > 0 {
			deadRatio = 1.0 - (float64(liveB) / float64(totalBytes))
		}
		if deadRatio <= deadThreshold {
			continue
		}
		if _, pinned := pinnedPacks[pid]; pinned {
			packsPinnedSkipped++
			continue
		}
		if digs := liveChunksPerPack[pid]; len(digs) > 0 {
			for _, dig := range digs {
				loc := idx.Chunks[dig]
				if len(newPackEntries) > 0 && len(newPackBuf)+int(loc.CompLen) > PackTargetBytes {
					if err := flushRepacked(); err != nil {
						return nil, err
					}
				}
				buf := make([]byte, loc.CompLen)
				if err := pcache.readAt(pid, buf, loc.Offset); err != nil {
					return nil, err
				}
				off := uint64(len(newPackBuf))
				newPackBuf = append(newPackBuf, buf...)
				newPackEntries = append(newPackEntries, repackedEntry{dig: dig, off: off, loc: loc})
			}
			packsRepacked++
		}
		obsoletePacks = append(obsoletePacks, struct {
			pid string
			sz  uint64
		}{pid: pid, sz: totalBytes})
	}

	if err := flushRepacked(); err != nil {
		return nil, err
	}

	for dig, loc := range idx.Chunks {
		_, isLive := liveChunks[dig]
		_, isPinned := pinnedPacks[loc.PackID]
		if !isLive && !isPinned {
			delete(idx.Chunks, dig)
		}
	}
	if err := s.saveIndex(idx); err != nil {
		return nil, err
	}

	var deletedBytes uint64
	for _, ob := range obsoletePacks {
		// Never delete any newly written repacked pack if an obsolete orphan
		// pack happened to share the exact same content hash.
		if _, keep := writtenPIDs[ob.pid]; keep {
			continue
		}
		p := filepath.Join(s.Dir, "packs", ob.pid+".pack")
		if err := os.Remove(p); err == nil {
			packsDeleted++
			deletedBytes += ob.sz
		}
	}
	var bytesReclaimed uint64
	if deletedBytes > repackedWritten {
		bytesReclaimed = deletedBytes - repackedWritten
	}

	var packsAfter uint64
	afterEntries, _ := os.ReadDir(filepath.Join(s.Dir, "packs"))
	for _, de := range afterEntries {
		if strings.HasSuffix(de.Name(), ".pack") {
			packsAfter++
		}
	}

	lazyDeleted := s.cleanLazySnapshotsLocked(liveLazyIDs)

	elapsed := time.Since(t0)

	return &CompactReport{
		PacksBefore:          packsBefore,
		PacksAfter:           packsAfter,
		PacksRepacked:        packsRepacked,
		PacksDeleted:         packsDeleted,
		PacksPinnedSkipped:   packsPinnedSkipped,
		ExpiredPinsPurged:    expiredPinsPurged,
		LazySnapshotsDeleted: lazyDeleted,
		BytesReclaimed:       bytesReclaimed,
		ElapsedMS:            float64(elapsed.Nanoseconds()) / 1e6,
	}, nil
}
