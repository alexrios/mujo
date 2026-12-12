# internal/objectcas

## Overview
`internal/objectcas` implements S3-compatible remote pack synchronization and an offline HTTP test server for `mujo`. It wraps `internal/cas.LocalCAS` to upload immutable packfiles, manifests, indexes, and branch refs using pack-granular HTTP `HEAD`/`PUT`/`GET` requests with optional AWS Signature Version 4 signing and a local NVMe pack cache (`PackCacheDir`).

## Interface
- **S3 HTTP Client (`objectcas.go`)**:
  - `[objectcas.go:S3Client]`, `[objectcas.go:NewS3Client]`: pure-Go HTTP client (`30s` timeout, default region `"us-east-1"`) with optional AWS SigV4 (`SigV4` flag) and atomic telemetry counters (`BytesUp`, `BytesDown`, `Requests`, `S3Heads`, `S3Gets`, `S3Puts`).
  - `[objectcas.go:S3Client.Put]`, `[objectcas.go:S3Client.Get]`, `[objectcas.go:S3Client.Head]`: path-style requests to `<Endpoint>/<Bucket>/<key>`.
- **ObjectCAS Store (`objectcas.go`)**:
  - `[objectcas.go:ObjectCASStore]`, `[objectcas.go:NewObjectCASStore]`, `[objectcas.go:NewObjectCASStoreWithCache]`: pairs a `*cas.LocalCAS` with an `*S3Client`, optional `PackCacheDir`, `UploadWorkers` (default `4`), and an in-memory `knownPacks` set pre-seeded from `PackCacheDir/*.pack`.
  - `[objectcas.go:ObjectCASStore.Metrics]` (`[objectcas.go:ObjectCASMetrics]`): returns S3 RPC counts, pack-cache hits/misses, and bytes transferred.
  - `[objectcas.go:ObjectCASStore.Push]`: resolves `branch` locally, uploads only unknown packs concurrently (checking `S3.Head` before `S3.Put`), then uploads `manifests/<commit>.json`, `index.json`, and `refs/<branch>`.
  - `[objectcas.go:ObjectCASStore.PullAndRestore]` and `[objectcas.go:ObjectCASStore.PullAndRestoreWithOptions]`: downloads `refs/<branch>`, `index.json`, and `manifests/<commit>.json`, fetches missing packs (checking local store and `PackCacheDir` via hardlink/copy before `S3.Get`), and delegates tree materialization to `Local.RestoreWithOptions`.
- **Offline Test Server (`objectcas.go`)**:
  - `[objectcas.go:LocalHTTPServer]`, `[objectcas.go:StartLocalHTTPServer]`, `[objectcas.go:LocalHTTPServer.Close]`: in-process `127.0.0.1:0` HTTP object store supporting `HEAD`, `PUT`, `GET`, and `DELETE` over an in-memory map.

## Invariants
- **Publish ordering on push**: `[objectcas.go:ObjectCASStore.Push]` uploads all required `packs/<id>.pack` files and waits for all worker goroutines to succeed before uploading `manifests/<commit>.json`, `index.json`, and finally `refs/<branch>`. A partial pack upload failure returns an error before advancing the remote ref.
- **Pack-granular deduplication**: packfiles are immutable and content-addressed. `[objectcas.go:ObjectCASStore.Push]` skips packs present in `knownPacks` (`CacheHits`) and checks `S3.Head` before `S3.Put` for remaining packs. `[objectcas.go:ObjectCASStore.PullAndRestoreWithOptions]` skips `S3.Get` when a pack already exists in `<localDir>/packs/` or `PackCacheDir`.
- **Thread-safe state**: `knownPacks` is guarded by `sync.RWMutex`; RPC and cache counters use `sync/atomic.Uint64`; `LocalHTTPServer.objects` is guarded by `sync.RWMutex`.
- **Read-only cache entries**: packs written into `PackCacheDir` are stored with mode `0444`.

## Side Effects
- Performs outbound HTTP(S) `HEAD`, `GET`, and `PUT` requests to the configured S3 endpoint.
- Creates `<localDir>/{packs,manifests,refs,pins}/` and writes downloaded refs, index, manifests, and packs on disk; creates `PackCacheDir` (if configured) and hardlinks or copies cached `.pack` files into `<localDir>/packs/`.
- `[objectcas.go:StartLocalHTTPServer]` binds an ephemeral TCP listener on `127.0.0.1:0` and spawns a background `http.Server` goroutine until `Close()` is called.

## Verification
- Run: `CGO_ENABLED=0 go test -v -count=1 ./internal/objectcas`
- Full suite & race detector: `mise run test` and `mise run test-race`
