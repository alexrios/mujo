# internal/metrics

## Overview
`internal/metrics` provides OpenTelemetry metric instrumentation (`otel.Meter("mujo")`) for CAS, S3, and PostgreSQL operations, exporting via OTLP/HTTP (`otlpmetrichttp`) to an OpenTelemetry Collector (`otelcol`) when configured.

## Interface
- `[metrics.go:Init]`: configures the global OpenTelemetry `MeterProvider` and returns a `shutdown(ctx) error` callback. When `OTEL_EXPORTER_OTLP_ENDPOINT` (and `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`) are unset, installs the no-op provider with zero runtime overhead. When set, configures `otlpmetrichttp` with a periodic reader.
- `[metrics.go:SetMeterProvider]`: installs a custom `metric.MeterProvider` (e.g. `sdkmetric.NewManualReader()` in tests) and rebinds all instruments.
- `[metrics.go:Instruments]`, `[metrics.go:Current]`: holds the active OTel counters and histograms (`mujo.exports`, `mujo.restores`, `mujo.compacts`, `mujo.s3.heads`, `mujo.s3.gets`, `mujo.s3.puts`, `mujo.cache.hits`, `mujo.cache.misses`, `mujo.cas.conflicts`, `mujo.pins.expired`, `mujo.packs.encrypted`, `mujo.export.bytes_read`, `mujo.export.bytes_written`, `mujo.restore.bytes`, `mujo.export.duration`, `mujo.restore.duration`, `mujo.compact.duration`).
- Helper recorders: `[metrics.go:RecordExport]`, `[metrics.go:RecordRestore]`, `[metrics.go:RecordCompact]`, `[metrics.go:RecordS3]`, `[metrics.go:RecordEncryptedPack]`, `[metrics.go:RecordCASConflict]`.

## Invariants
- Pure Go (`CGO_ENABLED=0`) compatible; no C libraries required.
- Instrument pointers are stored in an `atomic.Pointer[Instruments]`, making concurrent recording and provider swapping race-free.
- When no OTLP endpoint environment variable is set, all recording calls execute against OpenTelemetry's no-op instruments with zero network I/O.

## Side Effects
- `[metrics.go:Init]` sets the process-global `otel.SetMeterProvider` and, when `OTEL_EXPORTER_OTLP_ENDPOINT` is set, starts a background periodic OTLP/HTTP export goroutine until `shutdown(ctx)` is called.

## Verification
- Run: `CGO_ENABLED=0 go test -v -count=1 ./internal/metrics` (or `mise run test`)
