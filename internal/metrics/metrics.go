package metrics

import (
	"context"
	"os"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

const meterName = "mujo"

// Instruments holds the OpenTelemetry metric instruments emitted by mujo.
type Instruments struct {
	Exports            metric.Int64Counter
	Restores           metric.Int64Counter
	Compacts           metric.Int64Counter
	S3Heads            metric.Int64Counter
	S3Gets             metric.Int64Counter
	S3Puts             metric.Int64Counter
	CacheHits          metric.Int64Counter
	CacheMisses        metric.Int64Counter
	CASConflicts       metric.Int64Counter
	PinsExpired        metric.Int64Counter
	EncryptedPacks     metric.Int64Counter
	ExportBytesRead    metric.Int64Counter
	ExportBytesWritten metric.Int64Counter
	RestoreBytes       metric.Int64Counter
	ExportDurationSec  metric.Float64Histogram
	RestoreDurationSec metric.Float64Histogram
	CompactDurationSec metric.Float64Histogram
}

var current atomic.Pointer[Instruments]

func init() {
	inst, _ := newInstruments(noop.NewMeterProvider().Meter(meterName))
	current.Store(inst)
}

func newInstruments(m metric.Meter) (*Instruments, error) {
	inst := &Instruments{}
	var err error
	if inst.Exports, err = m.Int64Counter("mujo.exports",
		metric.WithDescription("Total CAS export operations")); err != nil {
		return nil, err
	}
	if inst.Restores, err = m.Int64Counter("mujo.restores",
		metric.WithDescription("Total CAS restore operations")); err != nil {
		return nil, err
	}
	if inst.Compacts, err = m.Int64Counter("mujo.compacts",
		metric.WithDescription("Total online pack compaction runs")); err != nil {
		return nil, err
	}
	if inst.S3Heads, err = m.Int64Counter("mujo.s3.heads",
		metric.WithDescription("Total S3 HEAD requests")); err != nil {
		return nil, err
	}
	if inst.S3Gets, err = m.Int64Counter("mujo.s3.gets",
		metric.WithDescription("Total S3 GET requests")); err != nil {
		return nil, err
	}
	if inst.S3Puts, err = m.Int64Counter("mujo.s3.puts",
		metric.WithDescription("Total S3 PUT requests")); err != nil {
		return nil, err
	}
	if inst.CacheHits, err = m.Int64Counter("mujo.cache.hits",
		metric.WithDescription("Total pack and file cache hits")); err != nil {
		return nil, err
	}
	if inst.CacheMisses, err = m.Int64Counter("mujo.cache.misses",
		metric.WithDescription("Total pack and file cache misses")); err != nil {
		return nil, err
	}
	if inst.CASConflicts, err = m.Int64Counter("mujo.cas.conflicts",
		metric.WithDescription("Total branch head compare-and-swap conflicts")); err != nil {
		return nil, err
	}
	if inst.PinsExpired, err = m.Int64Counter("mujo.pins.expired",
		metric.WithDescription("Total expired reader pins purged during compaction")); err != nil {
		return nil, err
	}
	if inst.EncryptedPacks, err = m.Int64Counter("mujo.packs.encrypted",
		metric.WithDescription("Total AES-256-GCM encrypted packfiles written")); err != nil {
		return nil, err
	}
	if inst.ExportBytesRead, err = m.Int64Counter("mujo.export.bytes_read",
		metric.WithUnit("By"),
		metric.WithDescription("Total logical bytes read during export")); err != nil {
		return nil, err
	}
	if inst.ExportBytesWritten, err = m.Int64Counter("mujo.export.bytes_written",
		metric.WithUnit("By"),
		metric.WithDescription("Total physical bytes written during export")); err != nil {
		return nil, err
	}
	if inst.RestoreBytes, err = m.Int64Counter("mujo.restore.bytes",
		metric.WithUnit("By"),
		metric.WithDescription("Total bytes restored")); err != nil {
		return nil, err
	}
	if inst.ExportDurationSec, err = m.Float64Histogram("mujo.export.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of CAS export operations in seconds")); err != nil {
		return nil, err
	}
	if inst.RestoreDurationSec, err = m.Float64Histogram("mujo.restore.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of CAS restore operations in seconds")); err != nil {
		return nil, err
	}
	if inst.CompactDurationSec, err = m.Float64Histogram("mujo.compact.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of online compaction runs in seconds")); err != nil {
		return nil, err
	}
	return inst, nil
}

// Init configures the global OpenTelemetry MeterProvider.
//
// When OTEL_EXPORTER_OTLP_ENDPOINT (and OTEL_EXPORTER_OTLP_METRICS_ENDPOINT)
// are unset, Init installs the no-op provider for zero runtime overhead.
// When set, Init configures an OTLP/HTTP exporter targeting the OpenTelemetry
// Collector (otelcol) and returns a shutdown function that flushes metrics.
func Init(ctx context.Context) (func(context.Context) error, error) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	metricsEndpoint := os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")
	if endpoint == "" && metricsEndpoint == "" {
		mp := noop.NewMeterProvider()
		if err := SetMeterProvider(mp); err != nil {
			return nil, err
		}
		return func(context.Context) error { return nil }, nil
	}

	exp, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, err
	}
	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithAttributes(semconv.ServiceName("mujo")),
	)
	if err != nil {
		return nil, err
	}
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp)),
	)
	if err := SetMeterProvider(mp); err != nil {
		_ = mp.Shutdown(ctx)
		return nil, err
	}
	return mp.Shutdown, nil
}

// SetMeterProvider installs mp as the global OpenTelemetry MeterProvider and
// binds mujo's metric instruments to otel.Meter("mujo").
func SetMeterProvider(mp metric.MeterProvider) error {
	otel.SetMeterProvider(mp)
	inst, err := newInstruments(otel.Meter(meterName))
	if err != nil {
		return err
	}
	current.Store(inst)
	return nil
}

// Current returns the active set of OpenTelemetry instruments.
func Current() *Instruments {
	return current.Load()
}

func RecordExport(ctx context.Context, bytesRead, bytesWritten uint64, elapsed time.Duration) {
	inst := current.Load()
	inst.Exports.Add(ctx, 1)
	if bytesRead > 0 {
		inst.ExportBytesRead.Add(ctx, int64(bytesRead))
	}
	if bytesWritten > 0 {
		inst.ExportBytesWritten.Add(ctx, int64(bytesWritten))
	}
	inst.ExportDurationSec.Record(ctx, elapsed.Seconds())
}

func RecordRestore(ctx context.Context, bytesRestored, cacheHits, cacheMisses uint64, elapsed time.Duration) {
	inst := current.Load()
	inst.Restores.Add(ctx, 1)
	if bytesRestored > 0 {
		inst.RestoreBytes.Add(ctx, int64(bytesRestored))
	}
	if cacheHits > 0 {
		inst.CacheHits.Add(ctx, int64(cacheHits))
	}
	if cacheMisses > 0 {
		inst.CacheMisses.Add(ctx, int64(cacheMisses))
	}
	inst.RestoreDurationSec.Record(ctx, elapsed.Seconds())
}

func RecordCompact(ctx context.Context, expiredPinsPurged uint64, elapsed time.Duration) {
	inst := current.Load()
	inst.Compacts.Add(ctx, 1)
	if expiredPinsPurged > 0 {
		inst.PinsExpired.Add(ctx, int64(expiredPinsPurged))
	}
	inst.CompactDurationSec.Record(ctx, elapsed.Seconds())
}

func RecordS3(ctx context.Context, heads, gets, puts, cacheHits, cacheMisses uint64) {
	inst := current.Load()
	if heads > 0 {
		inst.S3Heads.Add(ctx, int64(heads))
	}
	if gets > 0 {
		inst.S3Gets.Add(ctx, int64(gets))
	}
	if puts > 0 {
		inst.S3Puts.Add(ctx, int64(puts))
	}
	if cacheHits > 0 {
		inst.CacheHits.Add(ctx, int64(cacheHits))
	}
	if cacheMisses > 0 {
		inst.CacheMisses.Add(ctx, int64(cacheMisses))
	}
}

func RecordEncryptedPack(ctx context.Context) {
	current.Load().EncryptedPacks.Add(ctx, 1)
}

func RecordCASConflict(ctx context.Context) {
	current.Load().CASConflicts.Add(ctx, 1)
}
