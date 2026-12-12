# internal/metrics

## Overview
`internal/metrics` provides lock-free atomic counters and nanosecond duration accumulators for CAS and S3 operations, exporting them in Prometheus text exposition format.

## Interface
- `[metrics.go:Collector]`: struct containing `atomic.Uint64` fields (`ExportsTotal`, `RestoresTotal`, `CompactsTotal`, `ExportBytesRead`, `ExportBytesWritten`, `RestoreBytesTotal`, `ExportDurationNS`, `RestoreDurationNS`, `CompactDurationNS`, `EncryptedPacks`, `ExpiredPinsPurged`, `S3HeadsTotal`, `S3GetsTotal`, `S3PutsTotal`, `CacheHitsTotal`, `CacheMissesTotal`).
- `[metrics.go:Default]`: process-wide `*Collector` instance.
- `[metrics.go:Collector.RenderPrometheus]`: renders all 16 counters with `# HELP`, `# TYPE`, and `mujo_` metric names (converting nanosecond durations to seconds with 6 decimal places).
- `[metrics.go:Collector.WriteFile]`: writes the rendered Prometheus text to a file path with mode `0644`.

## Invariants
- All metric updates use `sync/atomic` operations with no mutexes.
- Every emitted metric name starts with the `mujo_` prefix and is declared as `# TYPE <name> counter`.

## Side Effects
- `[metrics.go:Collector.WriteFile]` creates or overwrites the target file on disk.
- `[metrics.go:Default]` holds process-global mutable atomic state shared across packages.

## Verification
- Run: `CGO_ENABLED=0 go test -v -count=1 ./internal/cas` (or `mise run test`)
