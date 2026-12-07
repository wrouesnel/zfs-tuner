// Package metrics derives time series (rates, ratios and latencies) from a recording's raw
// samples and summarises them.
package metrics

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
)

// Metric names. Per-pool and per-vdev metrics carry pool and vdev labels.
const (
	ARCHitRatio    = "arc.demand_hit_ratio_pct"
	ARCSize        = "arc.size_bytes"
	ARCTarget      = "arc.target_bytes"
	ARCMemThrottle = "arc.memory_throttle_per_s"
	L2HitRatio     = "l2arc.hit_ratio_pct"
	DirtyDelay     = "dmu_tx.dirty_delay_per_s"
	DirtyOverMax   = "dmu_tx.dirty_over_max_per_s"
	// DirtyDelayPct is the share of transactions the write throttle delayed. Unlike the rate of
	// delays, it doesn't rise just because more writes get through.
	DirtyDelayPct     = "dmu_tx.delayed_pct"
	ZILCommits        = "zil.commits_per_s"
	ZILNormalBytes    = "zil.main_pool_bytes_per_s"
	ZILSlogBytes      = "zil.slog_bytes_per_s"
	CPUIowait         = "cpu.iowait_pct"
	CPUSystem         = "cpu.system_pct"
	SwapIn            = "swap.in_pages_per_s"
	SwapOut           = "swap.out_pages_per_s"
	AllocStall        = "mem.alloc_stalls_per_s"
	MemAvailable      = "mem.available_bytes"
	PSIIOSome         = "psi.io.some_avg10_pct"
	PSIIOFull         = "psi.io.full_avg10_pct"
	PSIMemSome        = "psi.memory.some_avg10_pct"
	PSIMemFull        = "psi.memory.full_avg10_pct"
	TxgSyncSeconds    = "pool.txg_sync_seconds"
	TxgDirtyBytes     = "pool.txg_dirty_bytes"
	VdevReadOps       = "vdev.read_ops_per_s"
	VdevWriteOps      = "vdev.write_ops_per_s"
	VdevDiskReadMs    = "vdev.disk_read_wait_ms"
	VdevDiskWriteMs   = "vdev.disk_write_wait_ms"
	VdevTotalReadMs   = "vdev.total_read_wait_ms"
	VdevTotalWriteMs  = "vdev.total_write_wait_ms"
	VdevReadBytesSec  = "vdev.read_bytes_per_s"
	VdevWriteBytesSec = "vdev.write_bytes_per_s"
	// VdevQueueReadMs and VdevQueueWriteMs are the time I/Os spend queued inside ZFS (total wait
	// minus time on the device).
	VdevQueueReadMs  = "vdev.zfs_queue_read_wait_ms"
	VdevQueueWriteMs = "vdev.zfs_queue_write_wait_ms"
	VdevSyncReadMs   = "vdev.syncq_read_wait_ms"
	VdevSyncWriteMs  = "vdev.syncq_write_wait_ms"
	VdevAsyncReadMs  = "vdev.asyncq_read_wait_ms"
	VdevAsyncWriteMs = "vdev.asyncq_write_wait_ms"
	VdevAvgReadSize  = "vdev.avg_read_size_bytes"
	VdevAvgWriteSize = "vdev.avg_write_size_bytes"
	// Queue depths at the end of each interval, by I/O class.
	VdevSyncReadActive    = "vdev.sync_read_active"
	VdevSyncReadPending   = "vdev.sync_read_pending"
	VdevSyncWriteActive   = "vdev.sync_write_active"
	VdevSyncWritePending  = "vdev.sync_write_pending"
	VdevAsyncReadActive   = "vdev.async_read_active"
	VdevAsyncReadPending  = "vdev.async_read_pending"
	VdevAsyncWriteActive  = "vdev.async_write_active"
	VdevAsyncWritePending = "vdev.async_write_pending"
)

// Point is one value of a series.
type Point struct {
	T time.Time `json:"t"`
	V float64   `json:"v"`
}

// Summary describes a series' distribution.
type Summary struct {
	N    int     `json:"n"`
	Min  float64 `json:"min"`
	Mean float64 `json:"mean"`
	P50  float64 `json:"p50"`
	P95  float64 `json:"p95"`
	Max  float64 `json:"max"`
}

// Series is one metric over time.
type Series struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels,omitempty"`
	Points []Point           `json:"points"`
}

// Key identifies the series: its name and labels, e.g. vdev.disk_read_wait_ms{pool=tank,vdev=/dev/sda1}.
func (s *Series) Key() string { return Key(s.Name, s.Labels) }

// Key builds a series key from a name and labels.
func Key(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+labels[k])
	}
	return name + "{" + strings.Join(parts, ",") + "}"
}

// Summarize computes the series' summary.
func (s *Series) Summarize() Summary {
	if len(s.Points) == 0 {
		return Summary{}
	}
	vals := make([]float64, len(s.Points))
	sum := 0.0
	for i, p := range s.Points {
		vals[i] = p.V
		sum += p.V
	}
	sort.Float64s(vals)
	return Summary{
		N: len(vals), Min: vals[0], Max: vals[len(vals)-1], Mean: sum / float64(len(vals)),
		P50: percentile(vals, 0.50), P95: percentile(vals, 0.95),
	}
}

// percentile of sorted values, by linear interpolation between closest ranks.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := p * float64(len(sorted)-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	return sorted[lo] + (sorted[hi]-sorted[lo])*(rank-float64(lo))
}

// Set is every series derived from a recording.
type Set struct {
	Start    time.Time          `json:"start"`
	End      time.Time          `json:"end"`
	Samples  int                `json:"samples"`
	Series   map[string]*Series `json:"series"`
	ordering []string
}

// Get returns the series with the given name and labels, or nil.
func (m *Set) Get(name string, labels map[string]string) *Series {
	return m.Series[Key(name, labels)]
}

// Summary returns the summary of a series, and whether it has any points.
func (m *Set) Summary(name string, labels map[string]string) (Summary, bool) {
	s := m.Get(name, labels)
	if s == nil || len(s.Points) == 0 {
		return Summary{}, false
	}
	return s.Summarize(), true
}

// Keys returns the series keys in the order they were first derived.
func (m *Set) Keys() []string { return m.ordering }

// Duration is the time the recording covers.
func (m *Set) Duration() time.Duration { return m.End.Sub(m.Start) }

func (m *Set) add(name string, labels map[string]string, t time.Time, v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	k := Key(name, labels)
	s, ok := m.Series[k]
	if !ok {
		s = &Series{Name: name, Labels: labels}
		m.Series[k] = s
		m.ordering = append(m.ordering, k)
	}
	s.Points = append(s.Points, Point{T: t, V: v})
}

// Derive computes the series of a recording.
func Derive(rec *collect.Recording) *Set {
	m := &Set{Series: map[string]*Series{}, Samples: len(rec.Samples)}
	if len(rec.Samples) == 0 {
		return m
	}
	m.Start = rec.Samples[0].Time
	m.End = rec.Samples[len(rec.Samples)-1].Time

	for i := range rec.Samples {
		cur := &rec.Samples[i]
		t := cur.Time
		// Gauges.
		if v, ok := cur.ARC["size"]; ok {
			m.add(ARCSize, nil, t, float64(v))
		}
		if v, ok := cur.ARC["c"]; ok {
			m.add(ARCTarget, nil, t, float64(v))
		}
		if cur.MemAvailable > 0 {
			m.add(MemAvailable, nil, t, float64(cur.MemAvailable))
		}
		for key, name := range map[string]string{"io.some": PSIIOSome, "io.full": PSIIOFull, "memory.some": PSIMemSome, "memory.full": PSIMemFull} {
			if v, ok := cur.PSI[key]; ok {
				m.add(name, nil, t, v)
			}
		}
		for pool, ps := range cur.Pools {
			labels := map[string]string{"pool": pool}
			for _, txg := range ps.Txgs {
				m.add(TxgSyncSeconds, labels, t, float64(txg.SyncNs)/1e9)
				m.add(TxgDirtyBytes, labels, t, float64(txg.NDirty))
			}
			for _, v := range ps.Vdevs {
				vl := map[string]string{"pool": pool, "vdev": v.Name}
				m.add(VdevReadOps, vl, t, float64(v.ReadOps))
				m.add(VdevWriteOps, vl, t, float64(v.WriteOps))
				m.add(VdevReadBytesSec, vl, t, float64(v.ReadBytes))
				m.add(VdevWriteBytesSec, vl, t, float64(v.WriteBytes))
				// Latency averages are meaningless with no I/O in the interval.
				if v.ReadOps > 0 {
					m.add(VdevDiskReadMs, vl, t, float64(v.DiskReadWait)/1e6)
					m.add(VdevTotalReadMs, vl, t, float64(v.TotalReadWait)/1e6)
					m.add(VdevQueueReadMs, vl, t, float64(sub(v.TotalReadWait, v.DiskReadWait))/1e6)
					m.add(VdevSyncReadMs, vl, t, float64(v.SyncQReadWait)/1e6)
					m.add(VdevAsyncReadMs, vl, t, float64(v.ASyncQRead)/1e6)
					m.add(VdevAvgReadSize, vl, t, float64(v.ReadBytes)/float64(v.ReadOps))
				}
				if v.WriteOps > 0 {
					m.add(VdevDiskWriteMs, vl, t, float64(v.DiskWriteWait)/1e6)
					m.add(VdevTotalWriteMs, vl, t, float64(v.TotalWriteWait)/1e6)
					m.add(VdevQueueWriteMs, vl, t, float64(sub(v.TotalWriteWait, v.DiskWriteWait))/1e6)
					m.add(VdevSyncWriteMs, vl, t, float64(v.SyncQWriteWait)/1e6)
					m.add(VdevAsyncWriteMs, vl, t, float64(v.ASyncQWrite)/1e6)
					m.add(VdevAvgWriteSize, vl, t, float64(v.WriteBytes)/float64(v.WriteOps))
				}
				if q := v.Queues; q != nil {
					m.add(VdevSyncReadActive, vl, t, float64(q.SyncReadActive))
					m.add(VdevSyncReadPending, vl, t, float64(q.SyncReadPending))
					m.add(VdevSyncWriteActive, vl, t, float64(q.SyncWriteActive))
					m.add(VdevSyncWritePending, vl, t, float64(q.SyncWritePending))
					m.add(VdevAsyncReadActive, vl, t, float64(q.AsyncReadActive))
					m.add(VdevAsyncReadPending, vl, t, float64(q.AsyncReadPending))
					m.add(VdevAsyncWriteActive, vl, t, float64(q.AsyncWriteActive))
					m.add(VdevAsyncWritePending, vl, t, float64(q.AsyncWritePending))
				}
			}
		}
		if i == 0 {
			continue
		}
		// Rates, from the difference to the previous sample.
		prev := &rec.Samples[i-1]
		dt := cur.Time.Sub(prev.Time).Seconds()
		if dt <= 0 {
			continue
		}
		d := func(a, b map[string]uint64, k string) (float64, bool) {
			x, ok1 := a[k]
			y, ok2 := b[k]
			if !ok1 || !ok2 || x < y {
				return 0, false
			}
			return float64(x - y), true
		}
		rate := func(name string, a, b map[string]uint64, k string) {
			if v, ok := d(a, b, k); ok {
				m.add(name, nil, t, v/dt)
			}
		}
		hits, ok1 := sumDelta(cur.ARC, prev.ARC, "demand_data_hits", "demand_metadata_hits")
		misses, ok2 := sumDelta(cur.ARC, prev.ARC, "demand_data_misses", "demand_metadata_misses")
		if ok1 && ok2 && hits+misses > 0 {
			m.add(ARCHitRatio, nil, t, 100*hits/(hits+misses))
		}
		if cur.ARC["l2_size"] > 0 {
			l2h, ok1 := d(cur.ARC, prev.ARC, "l2_hits")
			l2m, ok2 := d(cur.ARC, prev.ARC, "l2_misses")
			if ok1 && ok2 && l2h+l2m > 0 {
				m.add(L2HitRatio, nil, t, 100*l2h/(l2h+l2m))
			}
		}
		rate(ARCMemThrottle, cur.ARC, prev.ARC, "memory_throttle_count")
		rate(DirtyDelay, cur.DmuTx, prev.DmuTx, "dmu_tx_dirty_delay")
		if delayed, ok := d(cur.DmuTx, prev.DmuTx, "dmu_tx_dirty_delay"); ok {
			if assigned, ok := d(cur.DmuTx, prev.DmuTx, "dmu_tx_assigned"); ok && assigned > 0 {
				m.add(DirtyDelayPct, nil, t, 100*delayed/assigned)
			}
		}
		rate(DirtyOverMax, cur.DmuTx, prev.DmuTx, "dmu_tx_dirty_over_max")
		rate(ZILCommits, cur.ZIL, prev.ZIL, "zil_commit_count")
		rate(ZILNormalBytes, cur.ZIL, prev.ZIL, "zil_itx_metaslab_normal_bytes")
		rate(ZILSlogBytes, cur.ZIL, prev.ZIL, "zil_itx_metaslab_slog_bytes")
		rate(SwapIn, cur.VMStat, prev.VMStat, "pswpin")
		rate(SwapOut, cur.VMStat, prev.VMStat, "pswpout")
		if v, ok := sumDelta(cur.VMStat, prev.VMStat, "allocstall_normal", "allocstall_movable"); ok {
			m.add(AllocStall, nil, t, v/dt)
		}
		if len(cur.CPU) >= 5 && len(prev.CPU) == len(cur.CPU) {
			var total float64
			for j := range cur.CPU {
				total += float64(cur.CPU[j] - prev.CPU[j])
			}
			if total > 0 {
				m.add(CPUIowait, nil, t, 100*float64(cur.CPU[4]-prev.CPU[4])/total)
				m.add(CPUSystem, nil, t, 100*float64(cur.CPU[2]-prev.CPU[2])/total)
			}
		}
	}
	return m
}

func sub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

func sumDelta(cur, prev map[string]uint64, keys ...string) (float64, bool) {
	var sum float64
	for _, k := range keys {
		a, ok1 := cur[k]
		b, ok2 := prev[k]
		if !ok1 || !ok2 || a < b {
			return 0, false
		}
		sum += float64(a - b)
	}
	return sum, true
}

// Format renders a value with its unit, judged from the metric name.
func Format(name string, v float64) string {
	switch {
	case strings.HasSuffix(name, "_bytes") || strings.HasSuffix(name, "_bytes_per_s"):
		suffix := ""
		if strings.HasSuffix(name, "_per_s") {
			suffix = "/s"
		}
		return HumanBytes(v) + suffix
	case strings.HasSuffix(name, "_pct"):
		return fmt.Sprintf("%.1f%%", v)
	case strings.HasSuffix(name, "_ms"):
		return fmt.Sprintf("%.2fms", v)
	case strings.HasSuffix(name, "_seconds"):
		return fmt.Sprintf("%.2fs", v)
	case strings.HasSuffix(name, "_per_s"):
		return fmt.Sprintf("%.1f/s", v)
	}
	return fmt.Sprintf("%.2f", v)
}

// HumanBytes renders a byte count with a binary unit.
func HumanBytes(v float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for math.Abs(v) >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%.0f%s", v, units[i])
	}
	return fmt.Sprintf("%.1f%s", v, units[i])
}
