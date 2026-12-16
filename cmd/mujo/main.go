package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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

func usage() {
	fmt.Fprintf(os.Stderr, `mujo (pure-Go, CGO_ENABLED=0): unified OverlayFS/Btrfs + packed CAS CLI

Core CAS subcommands:
  freeze    --upper <dir> --out <frozen_dir>
  export    --store <dir> --branch <name> [--base <dir>] [--upper <frozen_dir>] [--parent <hash>]
            [--chunk-kb 64] [--chunker fastcdc|fixed] [--compress zstd|none] [--deltas]
            [--max-delta-chain 4] [--file-cache <dir>] [--file-cache-keep-mode] [--no-xattrs]
            [--encrypt-key-hex <64-hex>]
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
  init      --store <dir> --src <dir> [--branch main] [--lazy]
  fork      --store <dir> --branch <name> --ws <dir> [--from main] [--deps <dir>] [--overlay <dir> ...]
  exec      --ws <dir> -- <cmd...>
  commit    --store <dir> --branch <name> --ws <dir> [--exclude-file <path>] [--inline|--queued] [--deltas]
  discard   --ws <dir>
  branches  --store <dir>
  verify    --a <dir> --b <dir>
`)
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
	Backend     string   `json:"backend,omitempty"`
	Store       string   `json:"store"`
	Branch      string   `json:"branch"`
	Parent      string   `json:"parent"`
	BaseDir     string   `json:"base_dir,omitempty"`
	LowerDirs   []string `json:"lower_dirs"`
	UpperDir    string   `json:"upper_dir"`
	WorkDir     string   `json:"work_dir"`
	MergedDir   string   `json:"merged_dir"`
	IgnoreFile  string   `json:"ignore_file,omitempty"`
	CloneTimeNS int64    `json:"clone_time_ns,omitempty"`
}

func (m wsMeta) toOverlayMeta(wsDir string) overlay.WorkspaceMeta {
	return overlay.WorkspaceMeta{
		Backend:     m.Backend,
		WsDir:       wsDir,
		BaseDir:     m.BaseDir,
		LowerDirs:   m.LowerDirs,
		UpperDir:    m.UpperDir,
		WorkDir:     m.WorkDir,
		MergedDir:   m.MergedDir,
		IgnoreFile:  m.IgnoreFile,
		CloneTimeNS: m.CloneTimeNS,
	}
}

func loadCommitExcludes(wsDir string, meta wsMeta, excludeFile string) (ignoreExcludes, explicitExcludes, allExcludes map[string]struct{}, err error) {
	if meta.IgnoreFile != "" {
		ignoreExcludes, err = overlay.LoadIgnoreFile(meta.IgnoreFile)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read ignore file %s: %w", meta.IgnoreFile, err)
		}
	} else {
		legacyIgnore := filepath.Join(wsDir, overlay.IgnoreFileName)
		if ig, lerr := overlay.LoadIgnoreFile(legacyIgnore); lerr == nil {
			ignoreExcludes = ig
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return nil, nil, nil, fmt.Errorf("read ignore file %s: %w", legacyIgnore, lerr)
		}
	}
	if excludeFile != "" {
		explicitExcludes, err = overlay.LoadIgnoreFile(excludeFile)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read exclude file %s: %w", excludeFile, err)
		}
	}
	if len(ignoreExcludes) > 0 || len(explicitExcludes) > 0 {
		allExcludes = make(map[string]struct{}, len(ignoreExcludes)+len(explicitExcludes))
		for k := range ignoreExcludes {
			allExcludes[k] = struct{}{}
		}
		for k := range explicitExcludes {
			allExcludes[k] = struct{}{}
		}
	}
	if len(ignoreExcludes) == 0 {
		ignoreExcludes = nil
	}
	if len(explicitExcludes) == 0 {
		explicitExcludes = nil
	}
	return ignoreExcludes, explicitExcludes, allExcludes, nil
}

func main() {
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" {
		usage()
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
		lazy := fs.Bool("lazy", false, "create instant CoW snapshot without packing CAS until needed")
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
		st := cas.NewLocalCAS(*storeDir)
		commit, lazyDir, isLazy, err := st.ResolveForkBase(*from, *wsDir)
		die(err)
		var baseCache string
		if isLazy {
			baseCache = lazyDir
		} else {
			encKey, kerr := cas.ParseEncryptKeyHex("")
			die(kerr)
			baseCache = filepath.Join(*storeDir, "bases", commit)
			if _, err := os.Stat(baseCache); os.IsNotExist(err) {
				_, err := st.RestoreWithOptions(cas.RestoreOptions{
					Ref:        commit,
					Out:        baseCache,
					EncryptKey: encKey,
				})
				die(err)
			}
		}
		backend := overlay.DefaultBackend()
		wmeta, err := backend.Create(overlay.ForkSpec{
			Base:     baseCache,
			Deps:     *deps,
			Overlays: overlays,
			WsDir:    *wsDir,
		})
		if err != nil {
			if isLazy {
				if id, ok := cas.ParseLazyID(commit); ok {
					_ = st.UnregisterLazyWorkspace(id, *wsDir)
				}
			}
			die(err)
		}
		meta := wsMeta{
			Backend: wmeta.Backend, Store: *storeDir, Branch: *branch, Parent: commit,
			BaseDir: wmeta.BaseDir, LowerDirs: wmeta.LowerDirs, UpperDir: wmeta.UpperDir,
			WorkDir: wmeta.WorkDir, MergedDir: wmeta.MergedDir, IgnoreFile: wmeta.IgnoreFile,
			CloneTimeNS: wmeta.CloneTimeNS,
		}
		mb, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(*wsDir, "ws.json"), mb, 0o644); err != nil {
			if isLazy {
				if id, ok := cas.ParseLazyID(commit); ok {
					_ = st.UnregisterLazyWorkspace(id, *wsDir)
				}
			}
			die(err)
		}
		emitJSON(map[string]any{"workspace": *wsDir, "merged": wmeta.MergedDir, "branch": *branch, "parent": commit})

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
		mb, err := os.ReadFile(filepath.Join(*wsDir, "ws.json"))
		die(err)
		var meta wsMeta
		die(json.Unmarshal(mb, &meta))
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
		mb, err := os.ReadFile(filepath.Join(*wsDir, "ws.json"))
		die(err)
		var meta wsMeta
		die(json.Unmarshal(mb, &meta))
		if *storeDir == "" {
			*storeDir = meta.Store
		}
		if *branch == "" {
			*branch = meta.Branch
		}
		_, explicitExcludes, allExcludes, err := loadCommitExcludes(*wsDir, meta, *excludeFile)
		die(err)
		backend, err := overlay.BackendByName(meta.Backend)
		die(err)
		frozen, err := os.MkdirTemp(*wsDir, ".frozen-*")
		die(err)
		cleanupFrozen := func() { _ = overlay.RemoveAllForce(frozen) }
		frep, err := backend.Freeze(meta.toOverlayMeta(*wsDir), frozen, allExcludes)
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
		mb, err := os.ReadFile(filepath.Join(*wsDir, "ws.json"))
		if err == nil {
			var meta wsMeta
			if json.Unmarshal(mb, &meta) == nil {
				if backend, berr := overlay.BackendByName(meta.Backend); berr == nil {
					die(backend.Discard(meta.toOverlayMeta(*wsDir)))
					if meta.Store != "" {
						if id, ok := cas.ParseLazyID(meta.Parent); ok {
							_ = cas.NewLocalCAS(meta.Store).UnregisterLazyWorkspace(id, *wsDir)
						}
					}
					emitJSON(map[string]any{"discarded": *wsDir})
					return
				}
			}
		}
		die(os.RemoveAll(*wsDir))
		emitJSON(map[string]any{"discarded": *wsDir})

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
