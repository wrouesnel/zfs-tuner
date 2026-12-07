package metrics_test

import (
	"math"
	"testing"
	"time"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

func TestDerive(t *testing.T) {
	at := func(s int) time.Time { return time.Unix(int64(s), 0) }
	rec := &collect.Recording{Interval: 2 * time.Second, Samples: []collect.Sample{
		{
			Time:   at(0),
			ARC:    map[string]uint64{"demand_data_hits": 100, "demand_metadata_hits": 0, "demand_data_misses": 0, "demand_metadata_misses": 0, "size": 10},
			DmuTx:  map[string]uint64{"dmu_tx_dirty_delay": 0},
			CPU:    []uint64{0, 0, 0, 0, 0, 0, 0, 0},
			VMStat: map[string]uint64{"pswpout": 0},
		},
		{
			Time:   at(2),
			ARC:    map[string]uint64{"demand_data_hits": 190, "demand_metadata_hits": 0, "demand_data_misses": 10, "demand_metadata_misses": 0, "size": 20},
			DmuTx:  map[string]uint64{"dmu_tx_dirty_delay": 8},
			CPU:    []uint64{50, 0, 20, 20, 10, 0, 0, 0},
			VMStat: map[string]uint64{"pswpout": 4},
			Pools: map[string]*collect.PoolSample{"tank": {
				Vdevs: []zfsparse.IostatLatency{{Name: "tank", ReadOps: 10, ReadBytes: 40960, TotalReadWait: 3e6, DiskReadWait: 1e6, WriteOps: 0}},
				Txgs:  []zfsparse.Txg{{Txg: 5, State: "C", SyncNs: 1.5e9}},
			}},
		},
	}}
	m := metrics.Derive(rec)
	if m.Duration() != 2*time.Second || m.Samples != 2 {
		t.Errorf("duration %s, samples %d", m.Duration(), m.Samples)
	}
	check := func(name string, labels map[string]string, want float64) {
		t.Helper()
		s, ok := m.Summary(name, labels)
		if !ok {
			t.Errorf("%s: no data", metrics.Key(name, labels))
			return
		}
		if math.Abs(s.Mean-want) > 1e-9 {
			t.Errorf("%s: mean %v, want %v", metrics.Key(name, labels), s.Mean, want)
		}
	}
	check(metrics.ARCHitRatio, nil, 90)
	check(metrics.DirtyDelay, nil, 4)
	check(metrics.SwapOut, nil, 2)
	check(metrics.CPUIowait, nil, 10)
	check(metrics.ARCSize, nil, 15)
	vl := map[string]string{"pool": "tank", "vdev": "tank"}
	check(metrics.VdevQueueReadMs, vl, 2)
	check(metrics.VdevAvgReadSize, vl, 4096)
	check(metrics.TxgSyncSeconds, map[string]string{"pool": "tank"}, 1.5)
	if _, ok := m.Summary(metrics.VdevTotalWriteMs, vl); ok {
		t.Error("write latency must not be recorded for an interval with no writes")
	}
}

func TestSummarizePercentiles(t *testing.T) {
	s := &metrics.Series{}
	for i := 1; i <= 101; i++ {
		s.Points = append(s.Points, metrics.Point{V: float64(i)})
	}
	sum := s.Summarize()
	if sum.Min != 1 || sum.Max != 101 || sum.P50 != 51 || sum.P95 != 96 || sum.Mean != 51 {
		t.Errorf("%+v", sum)
	}
}

func TestFormat(t *testing.T) {
	for name, want := range map[string]string{
		metrics.ARCSize:           "1.0GiB",
		metrics.VdevWriteBytesSec: "1.0GiB/s",
		metrics.ARCHitRatio:       "1073741824.0%",
		metrics.VdevDiskReadMs:    "1073741824.00ms",
	} {
		if got := metrics.Format(name, 1<<30); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}
