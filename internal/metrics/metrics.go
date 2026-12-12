package metrics

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
)

// Collector provides lock-free atomic counters and duration accumulators
// with Prometheus text exposition format output.
type Collector struct {
	ExportsTotal       atomic.Uint64
	RestoresTotal      atomic.Uint64
	CompactsTotal      atomic.Uint64
	ExportBytesRead    atomic.Uint64
	ExportBytesWritten atomic.Uint64
	RestoreBytesTotal  atomic.Uint64
	ExportDurationNS   atomic.Uint64
	RestoreDurationNS  atomic.Uint64
	CompactDurationNS  atomic.Uint64
	EncryptedPacks     atomic.Uint64
	ExpiredPinsPurged  atomic.Uint64
	S3HeadsTotal       atomic.Uint64
	S3GetsTotal        atomic.Uint64
	S3PutsTotal        atomic.Uint64
	CacheHitsTotal     atomic.Uint64
	CacheMissesTotal   atomic.Uint64
}

var Default = &Collector{}

func (c *Collector) RenderPrometheus() string {
	var b strings.Builder
	b.Grow(1024)
	writeCounter := func(name, help string, val uint64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, val)
	}
	writeFloatCounter := func(name, help string, val float64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %.6f\n", name, help, name, name, val)
	}

	writeCounter("overlaycas_exports_total", "Total CAS export operations.", c.ExportsTotal.Load())
	writeCounter("overlaycas_restores_total", "Total CAS restore operations.", c.RestoresTotal.Load())
	writeCounter("overlaycas_compacts_total", "Total online pack compaction runs.", c.CompactsTotal.Load())
	writeCounter("overlaycas_export_bytes_read_total", "Total logical bytes read during export.", c.ExportBytesRead.Load())
	writeCounter("overlaycas_export_bytes_written_total", "Total physical bytes written during export.", c.ExportBytesWritten.Load())
	writeCounter("overlaycas_restore_bytes_total", "Total bytes restored.", c.RestoreBytesTotal.Load())
	writeFloatCounter("overlaycas_export_duration_seconds_total", "Cumulative export duration in seconds.", float64(c.ExportDurationNS.Load())/1e9)
	writeFloatCounter("overlaycas_restore_duration_seconds_total", "Cumulative restore duration in seconds.", float64(c.RestoreDurationNS.Load())/1e9)
	writeFloatCounter("overlaycas_compact_duration_seconds_total", "Cumulative compact duration in seconds.", float64(c.CompactDurationNS.Load())/1e9)
	writeCounter("overlaycas_encrypted_packs_total", "Total AES-256-GCM encrypted packfiles written.", c.EncryptedPacks.Load())
	writeCounter("overlaycas_expired_pins_purged_total", "Total expired reader pins purged during compaction.", c.ExpiredPinsPurged.Load())
	writeCounter("overlaycas_s3_heads_total", "Total S3 HEAD requests.", c.S3HeadsTotal.Load())
	writeCounter("overlaycas_s3_gets_total", "Total S3 GET requests.", c.S3GetsTotal.Load())
	writeCounter("overlaycas_s3_puts_total", "Total S3 PUT requests.", c.S3PutsTotal.Load())
	writeCounter("overlaycas_cache_hits_total", "Total pack/file cache hits.", c.CacheHitsTotal.Load())
	writeCounter("overlaycas_cache_misses_total", "Total pack/file cache misses.", c.CacheMissesTotal.Load())
	return b.String()
}

func (c *Collector) WriteFile(path string) error {
	return os.WriteFile(path, []byte(c.RenderPrometheus()), 0o644)
}
