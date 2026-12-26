package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mujo/internal/cas"
	"mujo/internal/manifest"
	"mujo/internal/metrics"
	"mujo/internal/objectcas"
	"mujo/internal/overlay"
	"mujo/internal/pgstore"
)

const usageText = `mujo (pure-Go, CGO_ENABLED=0): unified APFS/OverlayFS/Btrfs + packed CAS CLI

Core CAS subcommands:
  freeze    --upper <dir> --out <frozen_dir>
  export    --store <dir> --branch <name> [--base <dir>] [--upper <frozen_dir>] [--parent <hash>]
            [--chunk-kb 64] [--chunker fastcdc|fixed] [--compress zstd|none] [--deltas]
            [--max-delta-chain 4] [--file-cache <dir>] [--file-cache-keep-mode] [--no-xattrs]
            [--encrypt-key-hex <64-hex>] [--exclude-file <path>]
  restore   --store <dir> --ref <branch_or_commit> --out <dir> [--prefetch-list <file>]
            [--file-cache <dir>] [--file-cache-keep-mode] [--readonly-base] [--no-xattrs]
            [--encrypt-key-hex <64-hex>]
  merge     --store <dir> --branch <target> --from <other> [--policy fail|ours|theirs]
  compact   --store <dir> [--dead-threshold 0.5] [--encrypt-key-hex <64-hex>] [--pg-dsn <dsn>]
  pin       --store <dir> --ref <branch_or_commit> --id <pin_id> [--ttl 10m] [--pg-dsn <dsn>]
  renew-pin --store <dir> --id <pin_id> [--ttl 10m] [--pg-dsn <dsn>]
  unpin     --store <dir> --id <pin_id> [--pg-dsn <dsn>]

ObjectCAS (S3 + NVMe pack cache + optional PostgreSQL pgx/v5 metadata):
  s3-push   --store <dir> --branch <name> --endpoint <url> [--bucket layerfs-packs]
            [--pack-cache <dir>] [--upload-workers 4] [--pg-dsn <dsn>] [--encrypt-key-hex <64-hex>]
  s3-pull   --store <dir> --branch <name> --endpoint <url> --out <dir> [--bucket layerfs-packs]
            [--pack-cache <dir>] [--file-cache <dir>] [--file-cache-keep-mode] [--readonly-base]
            [--no-xattrs] [--pg-dsn <dsn>] [--encrypt-key-hex <64-hex>]

Workspace lifecycle subcommands:
  serve     --stdio  (JSON Lines: fork, discard)
  init      --store <dir> --src <dir> [--branch main] [--lazy]
  fork      --store <dir> --branch <name> --ws <dir> [--from main] [--deps <dir>] [--overlay <dir> ...]
  exec      --ws <dir> -- <cmd...>
  commit    --store <dir> --branch <name> --ws <dir> [--exclude-file <path>] [--inline|--queued] [--deltas]
  discard   --ws <dir>
  branches  --store <dir>
  verify    --a <dir> --b <dir>
`

func usage() {
	fmt.Fprint(os.Stderr, usageText)
	os.Exit(2)
}

func emitJSON(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(string(b))
}

func die(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(v string) error {
	if v == "" {
		return fmt.Errorf("empty value not allowed")
	}
	*s = append(*s, v)
	return nil
}

type wsMeta struct {
	Backend    string   `json:"backend,omitempty"`
	IgnoreFile string   `json:"ignore_file,omitempty"`
	Store      string   `json:"store"`
	Branch     string   `json:"branch"`
	Parent     string   `json:"parent"`
	LowerDirs  []string `json:"lower_dirs"`
	UpperDir   string   `json:"upper_dir"`
	WorkDir    string   `json:"work_dir"`
	MergedDir  string   `json:"merged_dir"`
}

func checkForkPath(ws string) error {
	info, err := os.Lstat(filepath.Clean(ws))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected workspace directory: %s", ws)
	}
	dir, err := os.Open(ws)
	if err != nil {
		return err
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("workspace is not empty: %s", ws)
	}
	return nil
}

func readWorkspace(ws string) (wsMeta, error) {
	var m wsMeta
	info, err := os.Lstat(filepath.Clean(ws))
	if err != nil {
		return m, err
	}
	if !info.IsDir() {
		return m, fmt.Errorf("expected workspace directory: %s", ws)
	}
	path := filepath.Join(ws, "ws.json")
	info, err = os.Lstat(path)
	if err != nil {
		return m, err
	}
	if !info.Mode().IsRegular() {
		return m, fmt.Errorf("expected regular file: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	root, err := filepath.Abs(ws)
	if err != nil {
		return m, err
	}
	if m.Store == "" || m.Parent == "" || m.Branch == "" {
		return m, fmt.Errorf("invalid workspace metadata: %s", path)
	}
	for name, dir := range map[string]string{"merged": m.MergedDir, "upper": m.UpperDir, "work": m.WorkDir} {
		if abs, err := filepath.Abs(dir); err != nil || dir == "" || abs != filepath.Join(root, name) {
			return m, fmt.Errorf("invalid workspace %s directory: %s", name, dir)
		}
	}
	return m, nil
}

func loadCommitExcludes(ws string, meta wsMeta, excludeFile string) (explicit, all map[string]struct{}, err error) {
	ignore := filepath.Join(ws, overlay.IgnoreFileName)
	all, err = overlay.LoadIgnoreFile(ignore)
	if err != nil {
		if meta.IgnoreFile != "" || !errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("read ignore file: %w", err)
		}
		all = nil
	}
	if excludeFile != "" {
		explicit, err = overlay.LoadIgnoreFile(excludeFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read exclude file: %w", err)
		}
		if all == nil {
			all = explicit
		} else {
			maps.Copy(all, explicit)
		}
	}
	return explicit, all, nil
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	if os.Args[1] == "-h" || os.Args[1] == "--help" {
		fmt.Print(usageText)
		return
	}
	if os.Args[1] == "_apfs-maintain" && len(os.Args) == 3 {
		die(maintain(os.Args[2]))
		return
	}
	if os.Args[1] == "_probe-userns" && len(os.Args) == 2 {
		die(probeUserNS())
		return
	}
	rootCtx := context.Background()
	shutdownMetrics, err := metrics.Init(rootCtx)
	die(err)
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownMetrics(sctx)
	}()

	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		stdio := fs.Bool("stdio", false, "serve JSONL requests over stdin/stdout")
		backend := fs.String("backend", "fuse", "workspace backend on Linux: fuse|kernel|auto")
		tmpfs := fs.String("tmpfs", "", "optional tmpfs size (e.g. 8G) for --ws-root inside kernel userns")
		wsRoot := fs.String("ws-root", "", "directory to mount private tmpfs on when --tmpfs is set")
		_ = fs.Parse(args)
		if !*stdio || fs.NArg() != 0 {
			usage()
		}
		die(runServe(serveConfig{Backend: *backend, Tmpfs: *tmpfs, WSRoot: *wsRoot}))
	case "freeze":
		fs := flag.NewFlagSet("freeze", flag.ExitOnError)
		upper := fs.String("upper", "", "upperdir path")
		out := fs.String("out", "", "frozen output directory")
		_ = fs.Parse(args)
		if *upper == "" || *out == "" {
			usage()
		}
		rep, err := overlay.Freeze(*upper, *out)
		die(err)
		emitJSON(rep)

	case "export":
		fs := flag.NewFlagSet("export", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		branch := fs.String("branch", "", "branch name")
		base := fs.String("base", "", "base directory")
		upper := fs.String("upper", "", "upper/frozen directory")
		parent := fs.String("parent", "", "expected parent commit hash")
		chunkKB := fs.Int("chunk-kb", 64, "chunk size in KiB")
		chunker := fs.String("chunker", "fastcdc", "chunker: fastcdc|fixed")
		compress := fs.String("compress", "zstd", "zstd or none")
		deltas := fs.Bool("deltas", false, "enable bounded XOR delta encoding")
		maxDelta := fs.Int("max-delta-chain", 4, "max delta chain depth")
		fileCache := fs.String("file-cache", "", "optional local immutable file CAS cache dir")
		fileCacheKeepMode := fs.Bool("file-cache-keep-mode", false, "preserve file mode in --file-cache instead of 0444")
		noXattrs := fs.Bool("no-xattrs", false, "skip user.* xattr capture for pure source repos")
		encKeyHex := fs.String("encrypt-key-hex", "", "optional 64-hex AES-256-GCM key (or MUJO_ENCRYPT_KEY)")
		excludeFile := fs.String("exclude-file", "", "optional newline-delimited POSIX relative paths to exclude")
		_ = fs.Parse(args)
		if *storeDir == "" || *branch == "" {
			usage()
		}
		encKey, err := cas.ParseEncryptKeyHex(*encKeyHex)
		die(err)
		var excludePaths map[string]struct{}
		if *excludeFile != "" {
			excludePaths, err = overlay.LoadIgnoreFile(*excludeFile)
			die(err)
		}
		rep, err := cas.NewLocalCAS(*storeDir).Export(cas.ExportOptions{
			Store:             *storeDir,
			Branch:            *branch,
			Base:              *base,
			Upper:             *upper,
			Parent:            *parent,
			ChunkKB:           *chunkKB,
			Chunker:           *chunker,
			Compress:          *compress,
			Deltas:            *deltas,
			MaxDeltaChain:     uint8(*maxDelta),
			FileCache:         *fileCache,
			FileCacheKeepMode: *fileCacheKeepMode,
			NoXattrs:          *noXattrs,
			EncryptKey:        encKey,
			ExcludePaths:      excludePaths,
		})
		die(err)
		emitJSON(rep)

	case "restore":
		fs := flag.NewFlagSet("restore", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		ref := fs.String("ref", "", "branch or commit hash")
		out := fs.String("out", "", "output directory")
		prefetch := fs.String("prefetch-list", "", "optional prefetch path list")
		fileCache := fs.String("file-cache", "", "optional local immutable file CAS cache dir")
		fileCacheKeepMode := fs.Bool("file-cache-keep-mode", false, "preserve file mode in --file-cache instead of 0444")
		readonlyBase := fs.Bool("readonly-base", false, "use O(1) hardlink from --file-cache for immutable OverlayFS lowerdirs")
		noXattrs := fs.Bool("no-xattrs", false, "skip user.* xattr restore")
		encKeyHex := fs.String("encrypt-key-hex", "", "optional 64-hex AES-256-GCM key (or MUJO_ENCRYPT_KEY)")
		_ = fs.Parse(args)
		if *storeDir == "" || *ref == "" || *out == "" {
			usage()
		}
		encKey, err := cas.ParseEncryptKeyHex(*encKeyHex)
		die(err)
		rep, err := cas.NewLocalCAS(*storeDir).RestoreWithOptions(cas.RestoreOptions{
			Ref:               *ref,
			Out:               *out,
			PrefetchList:      *prefetch,
			FileCache:         *fileCache,
			FileCacheKeepMode: *fileCacheKeepMode,
			ReadonlyBase:      *readonlyBase,
			NoXattrs:          *noXattrs,
			EncryptKey:        encKey,
		})
		die(err)
		emitJSON(rep)

	case "merge":
		fs := flag.NewFlagSet("merge", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		branch := fs.String("branch", "", "target branch")
		from := fs.String("from", "", "source branch or commit")
		policy := fs.String("policy", "fail", "conflict policy: fail|ours|theirs")
		_ = fs.Parse(args)
		if *storeDir == "" || *branch == "" || *from == "" {
			usage()
		}
		rep, err := cas.NewLocalCAS(*storeDir).Merge(*branch, *from, *policy)
		die(err)
		emitJSON(rep)
		if !rep.Merged {
			os.Exit(1)
		}

	case "s3-push":
		fs := flag.NewFlagSet("s3-push", flag.ExitOnError)
		storeDir := fs.String("store", "", "local store directory")
		branch := fs.String("branch", "", "branch name")
		endpoint := fs.String("endpoint", "", "S3 HTTP endpoint")
		bucket := fs.String("bucket", "layerfs-packs", "S3 bucket")
		ak := fs.String("access-key", "minioadmin", "S3 access key")
		sk := fs.String("secret-key", "minioadmin123", "S3 secret key")
		sigv4 := fs.Bool("sigv4", true, "sign requests with AWS SigV4")
		packCache := fs.String("pack-cache", "", "optional NVMe pack cache directory")
		uploadWorkers := fs.Int("upload-workers", 4, "concurrent S3 pack upload workers")
		pgDSN := fs.String("pg-dsn", "", "optional PostgreSQL DSN for pgx/v5 metadata")
		expectedParent := fs.String("parent", "", "optional expected branch head for PG CAS update")
		encKeyHex := fs.String("encrypt-key-hex", "", "optional 64-hex AES-256-GCM key")
		_ = fs.Parse(args)
		if *storeDir == "" || *branch == "" || *endpoint == "" {
			usage()
		}
		encKey, err := cas.ParseEncryptKeyHex(*encKeyHex)
		die(err)
		s3c := objectcas.NewS3Client(*endpoint, *bucket, *ak, *sk, *sigv4)
		ost := objectcas.NewObjectCASStoreWithCache(*storeDir, s3c, *packCache)
		ost.UploadWorkers = *uploadWorkers
		if refVal, rerr := ost.Local.ResolveRef(*branch); rerr == nil && cas.IsLazyRef(refVal) {
			_, perr := ost.Local.PromoteLazy(*branch, encKey)
			die(perr)
		}
		die(ost.Push(*branch))
		if *pgDSN != "" {
			ctx := context.Background()
			pg, err := pgstore.Open(ctx, *pgDSN)
			die(err)
			defer pg.Close()
			commit, err := ost.Local.ResolveRef(*branch)
			die(err)
			if cas.IsLazyRef(commit) {
				commit, err = ost.Local.PromoteLazy(*branch, encKey)
				die(err)
			}
			expParent := *expectedParent
			if cas.IsLazyRef(expParent) {
				expParent, err = ost.Local.PromoteLazy(expParent, encKey)
				die(err)
			}
			die(pg.RecordCommit(ctx, commit, nil, "manifests/"+commit+".json"))
			die(pg.UpdateBranchHeadCAS(ctx, *branch, commit, expParent))
		}
		m := ost.Metrics()
		metrics.RecordS3(rootCtx, m.S3Heads, m.S3Gets, m.S3Puts, m.CacheHits, m.CacheMisses)
		emitJSON(m)

	case "s3-pull":
		fs := flag.NewFlagSet("s3-pull", flag.ExitOnError)
		storeDir := fs.String("store", "", "local store directory")
		branch := fs.String("branch", "", "branch name")
		endpoint := fs.String("endpoint", "", "S3 HTTP endpoint")
		bucket := fs.String("bucket", "layerfs-packs", "S3 bucket")
		out := fs.String("out", "", "restore output directory")
		ak := fs.String("access-key", "minioadmin", "S3 access key")
		sk := fs.String("secret-key", "minioadmin123", "S3 secret key")
		sigv4 := fs.Bool("sigv4", true, "sign requests with AWS SigV4")
		packCache := fs.String("pack-cache", "", "optional NVMe pack cache directory")
		fileCache := fs.String("file-cache", "", "optional local immutable file CAS cache dir")
		fileCacheKeepMode := fs.Bool("file-cache-keep-mode", false, "preserve file mode in --file-cache")
		readonlyBase := fs.Bool("readonly-base", false, "use O(1) hardlink from --file-cache")
		noXattrs := fs.Bool("no-xattrs", false, "skip user.* xattr restore")
		pgDSN := fs.String("pg-dsn", "", "optional PostgreSQL DSN for pgx/v5 metadata")
		encKeyHex := fs.String("encrypt-key-hex", "", "optional 64-hex AES-256-GCM key")
		_ = fs.Parse(args)
		if *storeDir == "" || *branch == "" || *endpoint == "" || *out == "" {
			usage()
		}
		encKey, err := cas.ParseEncryptKeyHex(*encKeyHex)
		die(err)
		if *pgDSN != "" {
			ctx := context.Background()
			pg, err := pgstore.Open(ctx, *pgDSN)
			die(err)
			_, err = pg.Queries.GetBranch(ctx, *branch)
			pg.Close()
			die(err)
		}
		s3c := objectcas.NewS3Client(*endpoint, *bucket, *ak, *sk, *sigv4)
		ost := objectcas.NewObjectCASStoreWithCache(*storeDir, s3c, *packCache)
		rep, err := ost.PullAndRestoreWithOptions(*branch, cas.RestoreOptions{
			Out:               *out,
			FileCache:         *fileCache,
			FileCacheKeepMode: *fileCacheKeepMode,
			ReadonlyBase:      *readonlyBase,
			NoXattrs:          *noXattrs,
			EncryptKey:        encKey,
		})
		die(err)
		m := ost.Metrics()
		metrics.RecordS3(rootCtx, m.S3Heads, m.S3Gets, m.S3Puts, m.CacheHits, m.CacheMisses)
		emitJSON(map[string]any{"restore": rep, "objectcas": m})

	case "compact":
		fs := flag.NewFlagSet("compact", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		threshold := fs.Float64("dead-threshold", 0.5, "dead byte ratio threshold")
		encKeyHex := fs.String("encrypt-key-hex", "", "optional 64-hex AES-256-GCM key")
		pgDSN := fs.String("pg-dsn", "", "optional PostgreSQL DSN to also purge expired PG pins")
		_ = fs.Parse(args)
		if *storeDir == "" {
			usage()
		}
		encKey, err := cas.ParseEncryptKeyHex(*encKeyHex)
		die(err)
		rep, err := cas.NewLocalCAS(*storeDir).CompactWithOptions(*threshold, encKey)
		die(err)
		if *pgDSN != "" {
			ctx := context.Background()
			pg, err := pgstore.Open(ctx, *pgDSN)
			die(err)
			n, err := pg.PurgeExpiredPins(ctx)
			pg.Close()
			die(err)
			rep.ExpiredPinsPurged += uint64(n)
		}
		emitJSON(rep)

	case "pin":
		fs := flag.NewFlagSet("pin", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		ref := fs.String("ref", "", "branch or commit hash")
		id := fs.String("id", "", "pin id")
		ttlStr := fs.String("ttl", "10m", "pin lease TTL duration (e.g. 1s, 5m)")
		pgDSN := fs.String("pg-dsn", "", "optional PostgreSQL DSN")
		_ = fs.Parse(args)
		if *storeDir == "" || *ref == "" || *id == "" {
			usage()
		}
		ttl, err := time.ParseDuration(*ttlStr)
		die(err)
		rec, err := cas.NewLocalCAS(*storeDir).PinWithTTL(*ref, *id, ttl)
		die(err)
		if *pgDSN != "" {
			ctx := context.Background()
			pg, err := pgstore.Open(ctx, *pgDSN)
			die(err)
			die(pg.Pin(ctx, rec.ID, rec.Commit, rec.Packs, ttl))
			pg.Close()
		}
		emitJSON(rec)

	case "renew-pin":
		fs := flag.NewFlagSet("renew-pin", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		id := fs.String("id", "", "pin id")
		ttlStr := fs.String("ttl", "10m", "new lease TTL duration")
		pgDSN := fs.String("pg-dsn", "", "optional PostgreSQL DSN")
		_ = fs.Parse(args)
		if *storeDir == "" || *id == "" {
			usage()
		}
		ttl, err := time.ParseDuration(*ttlStr)
		die(err)
		rec, err := cas.NewLocalCAS(*storeDir).RenewPin(*id, ttl)
		die(err)
		if *pgDSN != "" {
			ctx := context.Background()
			pg, err := pgstore.Open(ctx, *pgDSN)
			die(err)
			_, err = pg.RenewPin(ctx, *id, ttl)
			pg.Close()
			die(err)
		}
		emitJSON(rec)

	case "unpin":
		fs := flag.NewFlagSet("unpin", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		id := fs.String("id", "", "pin id")
		pgDSN := fs.String("pg-dsn", "", "optional PostgreSQL DSN")
		_ = fs.Parse(args)
		if *storeDir == "" || *id == "" {
			usage()
		}
		die(cas.NewLocalCAS(*storeDir).Unpin(*id))
		if *pgDSN != "" {
			ctx := context.Background()
			pg, err := pgstore.Open(ctx, *pgDSN)
			die(err)
			die(pg.Unpin(ctx, *id))
			pg.Close()
		}
		emitJSON(map[string]any{"ok": true})

	case "init":
		fs := flag.NewFlagSet("init", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		src := fs.String("src", "", "source tree directory")
		branch := fs.String("branch", "main", "initial branch name")
		lazy := fs.Bool("lazy", false, "create a CoW snapshot and defer packing until needed")
		_ = fs.Parse(args)
		if *storeDir == "" || *src == "" {
			usage()
		}
		if *lazy {
			rep, err := cas.NewLocalCAS(*storeDir).InitLazy(*src, *branch)
			die(err)
			emitJSON(rep)
			return
		}
		rep, err := cas.NewLocalCAS(*storeDir).Export(cas.ExportOptions{
			Store:    *storeDir,
			Branch:   *branch,
			Base:     *src,
			ChunkKB:  64,
			Compress: "zstd",
		})
		die(err)
		emitJSON(rep)

	case "fork":
		fs := flag.NewFlagSet("fork", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		branch := fs.String("branch", "", "new workspace branch")
		wsDir := fs.String("ws", "", "workspace directory")
		from := fs.String("from", "main", "base ref/branch")
		deps := fs.String("deps", "", "optional shared immutable deps lowerdir")
		var overlays stringSliceFlag
		fs.Var(&overlays, "overlay", "optional read-only overlay directory layered above base (repeatable)")
		_ = fs.Parse(args)
		if *storeDir == "" || *branch == "" || *wsDir == "" {
			usage()
		}
		die(checkForkPath(*wsDir))
		result, err := forkWorkspace(*storeDir, *branch, *wsDir, *from, *deps, overlays, nil)
		die(err)
		emitJSON(result)

	case "exec":
		fs := flag.NewFlagSet("exec", flag.ExitOnError)
		wsDir := fs.String("ws", "", "workspace directory")
		_ = fs.Parse(args)
		rest := fs.Args()
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		if *wsDir == "" || len(rest) == 0 {
			usage()
		}
		meta, err := readWorkspace(*wsDir)
		die(err)
		c := exec.Command(rest[0], rest[1:]...)
		c.Dir = meta.MergedDir
		c.Stdin = os.Stdin
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		if err := c.Run(); err != nil {
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					os.Exit(128 + int(ws.Signal()))
				}
				os.Exit(exitErr.ExitCode())
			}
			die(err)
		}

	case "commit":
		fs := flag.NewFlagSet("commit", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		branch := fs.String("branch", "", "branch name")
		wsDir := fs.String("ws", "", "workspace directory")
		excludeFile := fs.String("exclude-file", "", "optional newline-delimited POSIX relative paths to exclude")
		inline := fs.Bool("inline", true, "synchronous inline commit")
		queued := fs.Bool("queued", false, "queued async commit over frozen generation")
		deltas := fs.Bool("deltas", false, "enable bounded XOR delta encoding")
		_ = fs.Parse(args)
		if *wsDir == "" {
			usage()
		}
		meta, err := readWorkspace(*wsDir)
		die(err)
		if *storeDir == "" {
			*storeDir = meta.Store
		}
		if *branch == "" {
			*branch = meta.Branch
		}
		explicitExcludes, allExcludes, err := loadCommitExcludes(*wsDir, meta, *excludeFile)
		die(err)
		frozen, err := os.MkdirTemp(*wsDir, ".frozen-*")
		die(err)
		cleanupFrozen := func() { _ = overlay.RemoveAllForce(frozen) }
		frep, err := meta.freeze(frozen, allExcludes)
		if err != nil {
			cleanupFrozen()
			die(err)
		}
		encKey, err := cas.ParseEncryptKeyHex("")
		if err != nil {
			cleanupFrozen()
			die(err)
		}
		// Pass only explicit --exclude-file to Upper Export so an overlay that
		// shadows an existing L1 file never deletes the inherited L1 entry.
		opts := cas.ExportOptions{
			Store: *storeDir, Branch: *branch, Upper: frozen, Parent: meta.Parent,
			ExcludePaths: explicitExcludes,
			ChunkKB:      64, Compress: "zstd", Deltas: *deltas, MaxDeltaChain: 4,
			EncryptKey: encKey,
		}
		st := cas.NewLocalCAS(*storeDir)
		if *queued {
			q := cas.NewQueuedExporter(st, 4)
			ch, enqMS := q.Enqueue(opts)
			res := <-ch
			q.Close()
			cleanupFrozen()
			die(res.Err)
			emitJSON(map[string]any{
				"mode": "queued", "freeze_ms": frep.ElapsedMS, "enqueue_ms": enqMS, "export": res.Report,
			})
		} else {
			_ = inline
			rep, err := st.Export(opts)
			cleanupFrozen()
			die(err)
			emitJSON(map[string]any{
				"mode": "inline", "freeze_ms": frep.ElapsedMS, "export": rep,
			})
		}

	case "discard":
		fs := flag.NewFlagSet("discard", flag.ExitOnError)
		wsDir := fs.String("ws", "", "workspace directory")
		_ = fs.Parse(args)
		if *wsDir == "" {
			usage()
		}
		result := map[string]any{"discarded": *wsDir}
		die(discardWorkspace(*wsDir, result, nil))
		emitJSON(result)

	case "branches":
		fs := flag.NewFlagSet("branches", flag.ExitOnError)
		storeDir := fs.String("store", "", "store directory")
		_ = fs.Parse(args)
		if *storeDir == "" {
			usage()
		}
		br, err := cas.NewLocalCAS(*storeDir).Branches()
		die(err)
		emitJSON(br)

	case "verify":
		fs := flag.NewFlagSet("verify", flag.ExitOnError)
		a := fs.String("a", "", "tree A")
		b := fs.String("b", "", "tree B")
		_ = fs.Parse(args)
		if *a == "" || *b == "" {
			usage()
		}
		ok, ha, hb, err := manifest.VerifyTrees(*a, *b)
		die(err)
		emitJSON(map[string]any{"match": ok, "hash_a": ha, "hash_b": hb})
		if !ok {
			os.Exit(1)
		}

	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %s\n", strings.TrimSpace(cmd))
		usage()
	}
}
