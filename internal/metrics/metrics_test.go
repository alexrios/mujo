package metrics_test

import (
	"context"
	"testing"
	"time"

	"mujo/internal/metrics"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestInitNoopWhenEndpointUnset(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")

	ctx := context.Background()
	shutdown, err := metrics.Init(ctx)
	if err != nil {
		t.Fatalf("Init no-op failed: %v", err)
	}
	metrics.RecordExport(ctx, 1024, 512, 10*time.Millisecond)
	metrics.RecordRestore(ctx, 1024, 2, 1, 5*time.Millisecond)
	metrics.RecordCompact(ctx, 1, 3*time.Millisecond)
	metrics.RecordS3(ctx, 1, 2, 3, 4, 5)
	metrics.RecordEncryptedPack(ctx)
	metrics.RecordCASConflict(ctx)

	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown no-op failed: %v", err)
	}
}

func TestManualReaderCollectsInstruments(t *testing.T) {
	ctx := context.Background()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(ctx) })

	if err := metrics.SetMeterProvider(mp); err != nil {
		t.Fatalf("SetMeterProvider failed: %v", err)
	}

	metrics.RecordExport(ctx, 4096, 1024, 25*time.Millisecond)
	metrics.RecordRestore(ctx, 4096, 3, 1, 15*time.Millisecond)
	metrics.RecordCompact(ctx, 2, 12*time.Millisecond)
	metrics.RecordS3(ctx, 1, 4, 2, 5, 1)
	metrics.RecordEncryptedPack(ctx)
	metrics.RecordCASConflict(ctx)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatalf("reader.Collect failed: %v", err)
	}

	sums := map[string]int64{}
	histCounts := map[string]uint64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				var total int64
				for _, dp := range data.DataPoints {
					total += dp.Value
				}
				sums[m.Name] = total
			case metricdata.Histogram[float64]:
				var count uint64
				for _, dp := range data.DataPoints {
					count += dp.Count
				}
				histCounts[m.Name] = count
			}
		}
	}

	wantSums := map[string]int64{
		"mujo.exports":              1,
		"mujo.restores":             1,
		"mujo.compacts":             1,
		"mujo.s3.gets":              4,
		"mujo.s3.puts":              2,
		"mujo.cache.hits":           8, // 3 from restore + 5 from s3
		"mujo.cas.conflicts":        1,
		"mujo.pins.expired":         2,
		"mujo.packs.encrypted":      1,
		"mujo.export.bytes_read":    4096,
		"mujo.export.bytes_written": 1024,
		"mujo.restore.bytes":        4096,
	}
	for name, want := range wantSums {
		if got := sums[name]; got != want {
			t.Errorf("metric %s = %d, want %d", name, got, want)
		}
	}
	for _, name := range []string{"mujo.export.duration", "mujo.restore.duration", "mujo.compact.duration"} {
		if got := histCounts[name]; got != 1 {
			t.Errorf("histogram %s count = %d, want 1", name, got)
		}
	}
}
