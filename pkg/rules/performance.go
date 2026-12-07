package rules

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
)

func performanceRules() []Rule {
	return []Rule{
		{
			ID: "perf.bottleneck", Category: "performance",
			Summary: "Isolates where each pool's I/O time goes - on the devices, queued inside ZFS, or throttled by the write " +
				"path - and proposes I/O tuning experiments for that bottleneck.",
			References: []string{docModule + "zfs-vdev-max-active", docModule + "zfs-dirty-data-max", "https://openzfs.github.io/openzfs-docs/Performance%20and%20Tuning/ZIO%20Scheduler.html"},
			Check:      checkBottleneck,
		},
		{
			ID: "perf.slow-device", Category: "performance",
			Summary:    "No device is much slower than its peers or than its media type should be: a single slow disk drags down its whole vdev.",
			References: []string{docHardware + "error-recovery-control", docHardware + "smr-vs-cmr"},
			Check:      checkSlowDevice,
		},
		{
			ID: "perf.write-throttle", Category: "performance",
			Summary:    "Transaction groups sync quickly and the write throttle rarely delays writers.",
			References: []string{docModule + "zfs-dirty-data-max", docModule + "zfs-txg-timeout"},
			Check:      checkWriteThrottle,
		},
		{
			ID: "perf.compression-cpu", Category: "performance",
			Summary:    "Heavy compression (high gzip or zstd levels) isn't making writes CPU-bound.",
			References: []string{docWorkload + "compression", docProps + "compression"},
			Check:      checkCompressionCPU,
		},
		{
			ID: "perf.prefetch", Category: "performance",
			Summary:    "Prefetch is left enabled for sequential reads.",
			References: []string{docModule + "zfs-prefetch-disable"},
			Check:      checkPrefetch,
		},
	}
}

// ioClass describes one of the ZFS I/O scheduler's classes.
type ioClass struct {
	name    string // as in the module parameter: sync_read, ...
	active  string // metric names
	pending string
	queueMs string
	read    bool
}

var ioClasses = []ioClass{ //nolint:gochecknoglobals
	{"sync_read", metrics.VdevSyncReadActive, metrics.VdevSyncReadPending, metrics.VdevSyncReadMs, true},
	{"sync_write", metrics.VdevSyncWriteActive, metrics.VdevSyncWritePending, metrics.VdevSyncWriteMs, false},
	{"async_read", metrics.VdevAsyncReadActive, metrics.VdevAsyncReadPending, metrics.VdevAsyncReadMs, true},
	{"async_write", metrics.VdevAsyncWriteActive, metrics.VdevAsyncWritePending, metrics.VdevAsyncWriteMs, false},
}

// poolIO summarises a pool's I/O over a recording.
type poolIO struct {
	readOps, writeOps         float64
	readBytes, writeBytes     float64
	totalRead, totalWrite     float64 // ms
	diskRead, diskWrite       float64 // ms
	queueRead, queueWrite     float64 // ms
	avgReadSize, avgWriteSize float64
	rotational                bool
	ssd                       bool
}

func (c *Context) mean(name string, labels map[string]string) float64 {
	s, _ := c.Metrics.Summary(name, labels)
	return s.Mean
}

func (c *Context) poolIO(p *collect.Pool) (poolIO, bool) {
	l := poolLabels(p.Name)
	if c.Metrics.Get(metrics.VdevReadOps, l) == nil {
		return poolIO{}, false
	}
	io := poolIO{
		readOps: c.mean(metrics.VdevReadOps, l), writeOps: c.mean(metrics.VdevWriteOps, l),
		readBytes: c.mean(metrics.VdevReadBytesSec, l), writeBytes: c.mean(metrics.VdevWriteBytesSec, l),
		totalRead: c.mean(metrics.VdevTotalReadMs, l), totalWrite: c.mean(metrics.VdevTotalWriteMs, l),
		diskRead: c.mean(metrics.VdevDiskReadMs, l), diskWrite: c.mean(metrics.VdevDiskWriteMs, l),
		queueRead: c.mean(metrics.VdevQueueReadMs, l), queueWrite: c.mean(metrics.VdevQueueWriteMs, l),
		avgReadSize: c.mean(metrics.VdevAvgReadSize, l), avgWriteSize: c.mean(metrics.VdevAvgWriteSize, l),
	}
	for _, d := range p.Devices {
		if d.Rotational {
			io.rotational = true
		} else {
			io.ssd = true
		}
	}
	return io, true
}

// deviceSlowMs is the disk wait above which a pool's devices are considered the bottleneck.
func (io poolIO) deviceSlowMs() float64 {
	if io.rotational {
		return 15
	}
	return 2
}

// leafLabels returns the labels of every leaf vdev of the pool with iostat data.
func (c *Context) leafLabels(p *collect.Pool) []map[string]string {
	var out []map[string]string
	for _, l := range p.Status.AllLeaves() {
		labels := map[string]string{"pool": p.Name, "vdev": l.Name}
		if c.Metrics.Get(metrics.VdevReadOps, labels) != nil {
			out = append(out, labels)
		}
	}
	return out
}

// saturatedClasses returns the I/O classes whose active count reached their max_active on some
// leaf, with I/Os left pending behind them.
func (c *Context) saturatedClasses(p *collect.Pool) map[string][]string {
	sat := map[string][]string{}
	for _, cl := range ioClasses {
		maxActive, ok := c.param("zfs_vdev_" + cl.name + "_max_active")
		if !ok || maxActive == 0 {
			continue
		}
		for _, l := range c.leafLabels(p) {
			act, ok1 := c.Metrics.Summary(cl.active, l)
			pend, ok2 := c.Metrics.Summary(cl.pending, l)
			if !ok1 || !ok2 {
				continue
			}
			if act.P95 >= 0.9*float64(maxActive) && pend.P95 > 0 {
				sat[cl.name] = append(sat[cl.name], fmt.Sprintf("%s: %s active p95 %.0f of max %d, pending p95 %.0f",
					l["vdev"], cl.name, act.P95, maxActive, pend.P95))
			}
		}
	}
	return sat
}

func checkBottleneck(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		io, ok := c.poolIO(p)
		if !ok {
			continue
		}
		pl := poolLabels(p.Name)
		ev := []string{
			fmt.Sprintf("reads: %.0f ops/s, %s/s, avg %s; latency total %.2fms = disk %.2fms + ZFS queue %.2fms",
				io.readOps, metrics.HumanBytes(io.readBytes), metrics.HumanBytes(io.avgReadSize), io.totalRead, io.diskRead, io.queueRead),
			fmt.Sprintf("writes: %.0f ops/s, %s/s, avg %s; latency total %.2fms = disk %.2fms + ZFS queue %.2fms",
				io.writeOps, metrics.HumanBytes(io.writeBytes), metrics.HumanBytes(io.avgWriteSize), io.totalWrite, io.diskWrite, io.queueWrite),
		}
		if io.readOps+io.writeOps < 5 {
			out = append(out, Finding{
				Severity: Info, Subject: p.Name, Title: "Pool was nearly idle during the recording",
				Evidence:       ev,
				Recommendation: "There wasn't enough I/O to find a bottleneck. Record while the slow workload is running (zfs-tuner collect --duration ...).",
			})
			continue
		}

		var causes []string
		var trials []Trial
		sat := c.saturatedClasses(p)

		// What applications wait for: reads, and sync writes when something calls fsync or
		// O_SYNC. Async writes wait for their txg by design, so their queue time only matters
		// when the write throttle delays writers or txgs take long to sync.
		readsBusy := io.readOps >= minOpsToJudge
		zil, _ := c.Metrics.Summary(metrics.ZILCommits, nil)
		syncWrites := zil.Mean >= 1
		delay, _ := c.Metrics.Summary(metrics.DirtyDelay, nil)
		txg, _ := c.Metrics.Summary(metrics.TxgSyncSeconds, map[string]string{"pool": p.Name})
		throttled := delay.Mean >= 1 || txg.P95 >= c.T.TxgSyncWarnSeconds
		ev = append(ev, fmt.Sprintf("queue wait by class: sync read %.2fms, async read %.2fms, sync write %.2fms, async write %.2fms (async writes wait for their txg by design)",
			c.mean(metrics.VdevSyncReadMs, pl), c.mean(metrics.VdevAsyncReadMs, pl), c.mean(metrics.VdevSyncWriteMs, pl), c.mean(metrics.VdevAsyncWriteMs, pl)))
		ev = append(ev, fmt.Sprintf("ZIL commits %.1f/s; txg sync p95 %.2fs; writers delayed by the throttle %.1f/s", zil.Mean, txg.P95, delay.Mean))

		// ZFS queue: an I/O class at its max_active limit with I/Os pending behind it, waiting
		// longer in ZFS's queue than on the device, which may have headroom for more.
		for _, cl := range ioClasses {
			hits, ok := sat[cl.name]
			if !ok {
				continue
			}
			disk := io.diskWrite
			relevant := false
			switch cl.name {
			case "sync_read", "async_read":
				disk, relevant = io.diskRead, readsBusy
			case "sync_write":
				relevant = syncWrites
			case "async_write":
				relevant = throttled
			}
			queue := c.mean(cl.queueMs, pl)
			if !relevant || queue < disk || queue < 1 {
				continue
			}
			causes = append(causes, "ZFS "+cl.name+" queue")
			ev = append(ev, hits...)
			trials = append(trials, c.raiseMaxActiveTrial(p, cl, delay.Mean >= 1))
		}

		// Device: time on the device dominates, and it's slow for its media type.
		deviceBound := false
		slow := io.deviceSlowMs()
		if readsBusy && io.diskRead > slow && io.diskRead >= io.queueRead {
			deviceBound = true
			causes = append(causes, fmt.Sprintf("device reads (%.1fms each)", io.diskRead))
			// On rotating disks, many concurrent async writes make sync reads wait behind seeks.
			if io.rotational && io.writeOps >= minOpsToJudge {
				if t, ok := c.lowerAsyncWriteTrial(p); ok {
					trials = append(trials, t)
				}
			}
		}
		if (throttled || syncWrites) && io.writeOps >= minOpsToJudge && io.diskWrite > slow {
			deviceBound = true
			causes = append(causes, fmt.Sprintf("device writes (%.1fms each)", io.diskWrite))
		}

		// Write throttle: writers delayed because dirty data reached the throttle.
		if throttled {
			causes = append(causes, "write throttle")
			if !deviceBound {
				trials = append(trials, c.writeThrottleTrials(p)...)
			}
		}

		// Small I/Os: aggregation isn't merging them into larger device I/Os.
		if t, ok := c.aggregationTrial(p, io); ok && (throttled || deviceBound) {
			trials = append(trials, t)
			causes = append(causes, "small I/O")
		}

		title := "No single bottleneck stands out"
		sev := Info
		if len(causes) > 0 {
			title = "Bottleneck: " + strings.Join(causes, ", ")
			sev = Warning
		}
		rec := "See the evidence for where I/O time goes."
		if len(trials) > 0 {
			rec = "Run the trials below with `zfs-tuner experiment` to test each change against this workload; each is kept only if it measurably helps, and rolled back otherwise."
		}
		if deviceBound {
			rec = "The devices themselves are slow for their type. Look for a slow or failing disk (perf.slow-device), SMR disks, " +
				"or a workload that needs more vdevs or faster media. " + rec
		}
		out = append(out, Finding{
			Severity: sev, Subject: p.Name, Title: title, Evidence: ev, Recommendation: rec, Trials: trials,
		})
	}
	return out
}

// minOpsToJudge is the I/O rate below which average latencies are too noisy to judge.
const minOpsToJudge = 10

func (c *Context) raiseMaxActiveTrial(p *collect.Pool, cl ioClass, delayed bool) Trial {
	param := "zfs_vdev_" + cl.name + "_max_active"
	cur, _ := c.param(param)
	target := cur * 2
	if total, ok := c.param("zfs_vdev_max_active"); ok && total > 0 && target > total {
		target = total
	}
	pl := poolLabels(p.Name)
	t := Trial{
		ID: "queue." + cl.name + "." + p.Name,
		Hypothesis: fmt.Sprintf("%s I/Os queue inside ZFS while the devices keep up: allowing more concurrent %s I/Os per vdev lowers their wait.",
			cl.name, cl.name),
		Changes: []Action{moduleParam(param, strconv.FormatInt(target, 10), strconv.FormatInt(cur, 10), Review)},
	}
	switch cl.name {
	case "sync_read", "async_read":
		t.Objective = Objective{Metric: metrics.VdevTotalReadMs, Labels: pl, Stat: "mean", Goal: Lower}
		t.Guardrails = []Objective{{Metric: metrics.VdevReadBytesSec, Labels: pl, Stat: "mean", Goal: Higher}}
	case "sync_write":
		t.Objective = Objective{Metric: metrics.VdevSyncWriteMs, Labels: pl, Stat: "mean", Goal: Lower}
		t.Guardrails = []Objective{{Metric: metrics.VdevTotalReadMs, Labels: pl, Stat: "mean", Goal: Lower}}
	case "async_write":
		t.Hypothesis = "Txgs sync slowly because async writes are limited to too few concurrent I/Os per vdev: allowing more drains dirty data faster."
		t.Objective = Objective{Metric: metrics.TxgSyncSeconds, Labels: map[string]string{"pool": p.Name}, Stat: "p95", Goal: Lower}
		if delayed {
			t.Objective = Objective{Metric: metrics.DirtyDelayPct, Stat: "mean", Goal: Lower}
		}
		t.Guardrails = []Objective{
			{Metric: metrics.VdevTotalReadMs, Labels: pl, Stat: "mean", Goal: Lower},
			{Metric: metrics.VdevWriteBytesSec, Labels: pl, Stat: "mean", Goal: Higher},
		}
	}
	return t
}

func (c *Context) lowerAsyncWriteTrial(p *collect.Pool) (Trial, bool) {
	cur, ok := c.param("zfs_vdev_async_write_max_active")
	if !ok || cur <= 2 {
		return Trial{}, false
	}
	pl := poolLabels(p.Name)
	return Trial{
		ID:         "queue.async_write.lower." + p.Name,
		Hypothesis: "On rotating disks, many concurrent background writes push synchronous reads behind long seeks: fewer async writes in flight lowers read latency.",
		Changes:    []Action{moduleParam("zfs_vdev_async_write_max_active", strconv.FormatInt(max(2, cur/2), 10), strconv.FormatInt(cur, 10), Review)},
		Objective:  Objective{Metric: metrics.VdevTotalReadMs, Labels: pl, Stat: "mean", Goal: Lower},
		Guardrails: []Objective{{Metric: metrics.VdevWriteBytesSec, Labels: pl, Stat: "mean", Goal: Higher}},
	}, true
}

func (c *Context) writeThrottleTrials(p *collect.Pool) []Trial {
	var trials []Trial
	pl := map[string]string{"pool": p.Name}
	if cur, ok := c.param("zfs_dirty_data_max"); ok && cur > 0 {
		limit := int64(0.25 * c.memTotal())
		if mm, ok := c.param("zfs_dirty_data_max_max"); ok && mm > 0 && mm < limit {
			limit = mm
		}
		if target := min(cur*2, limit); target > cur {
			trials = append(trials, Trial{
				ID:         "dirty.max." + p.Name,
				Hypothesis: "Bursts of writes hit the dirty data limit before the pool can sync them: a larger buffer absorbs the bursts.",
				Changes:    []Action{moduleParam("zfs_dirty_data_max", strconv.FormatInt(target, 10), strconv.FormatInt(cur, 10), Review)},
				Objective:  Objective{Metric: metrics.DirtyDelayPct, Stat: "mean", Goal: Lower},
				Guardrails: []Objective{
					{Metric: metrics.VdevWriteBytesSec, Labels: poolLabels(p.Name), Stat: "mean", Goal: Higher},
					{Metric: metrics.MemAvailable, Stat: "mean", Goal: Higher},
					{Metric: metrics.TxgSyncSeconds, Labels: pl, Stat: "p95", Goal: Lower},
				},
			})
		}
	}
	if cur, ok := c.param("zfs_vdev_async_write_active_min_dirty_percent"); ok && cur > 10 {
		trials = append(trials, Trial{
			ID:         "dirty.ramp." + p.Name,
			Hypothesis: "Async writes ramp up to full concurrency only once much dirty data has built up: ramping earlier syncs txgs sooner.",
			Changes:    []Action{moduleParam("zfs_vdev_async_write_active_min_dirty_percent", strconv.FormatInt(cur/2, 10), strconv.FormatInt(cur, 10), Review)},
			Objective:  Objective{Metric: metrics.DirtyDelayPct, Stat: "mean", Goal: Lower},
			Guardrails: []Objective{
				{Metric: metrics.VdevTotalReadMs, Labels: poolLabels(p.Name), Stat: "mean", Goal: Lower},
			},
		})
	}
	return trials
}

func (c *Context) aggregationTrial(p *collect.Pool, io poolIO) (Trial, bool) {
	if io.writeOps < 50 || io.avgWriteSize == 0 || io.avgWriteSize >= 64*1024 {
		return Trial{}, false
	}
	param, ceiling := "zfs_vdev_aggregation_limit", int64(16<<20)
	if !io.rotational {
		param, ceiling = "zfs_vdev_aggregation_limit_non_rotating", 1<<20
	}
	cur, ok := c.param(param)
	if !ok || cur >= ceiling {
		return Trial{}, false
	}
	target := min(cur*4, ceiling)
	pl := poolLabels(p.Name)
	return Trial{
		ID: "aggregation." + p.Name,
		Hypothesis: fmt.Sprintf("Writes reach the devices as small %s I/Os: a larger aggregation limit merges adjacent ones into fewer, larger I/Os.",
			metrics.HumanBytes(io.avgWriteSize)),
		Changes:    []Action{moduleParam(param, strconv.FormatInt(target, 10), strconv.FormatInt(cur, 10), Review)},
		Objective:  Objective{Metric: metrics.VdevTotalWriteMs, Labels: pl, Stat: "mean", Goal: Lower},
		Guardrails: []Objective{{Metric: metrics.VdevWriteBytesSec, Labels: pl, Stat: "mean", Goal: Higher}, {Metric: metrics.VdevTotalReadMs, Labels: pl, Stat: "mean", Goal: Lower}},
	}, true
}

func median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func checkSlowDevice(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		leaves := c.leafLabels(p)
		for _, dir := range []struct {
			name, metric string
		}{{"read", metrics.VdevDiskReadMs}, {"write", metrics.VdevDiskWriteMs}} {
			// Compare like with like: rotating disks with rotating disks, SSDs with SSDs.
			for _, rot := range []bool{true, false} {
				lat := map[string]float64{}
				for _, l := range leaves {
					d := p.Devices[l["vdev"]]
					if d == nil || d.Rotational != rot {
						continue
					}
					if s, ok := c.Metrics.Summary(dir.metric, l); ok && s.N >= 3 {
						lat[l["vdev"]] = s.Mean
					}
				}
				limit := c.T.SSDLatencyWarnMs
				if rot {
					limit = c.T.HDDLatencyWarnMs
				}
				for dev, v := range lat {
					var peers []float64
					for other, pv := range lat {
						if other != dev {
							peers = append(peers, pv)
						}
					}
					med := median(peers)
					outlier := len(peers) > 0 && v > c.T.SlowDeviceFactor*med && v > 5
					if !outlier && v <= limit {
						continue
					}
					ev := []string{fmt.Sprintf("mean disk %s wait %.2fms", dir.name, v)}
					if len(peers) > 0 {
						ev = append(ev, fmt.Sprintf("median of %d peers of the same media type: %.2fms", len(peers), med))
					}
					ev = append(ev, fmt.Sprintf("threshold for this media type: %.0fms", limit))
					out = append(out, Finding{
						Severity: Warning, Subject: dev, Title: fmt.Sprintf("Device is slow on %ss", dir.name),
						Evidence: ev,
						Recommendation: "A device much slower than its peers holds back every vdev it's in. Common causes: a failing " +
							"disk retrying reads (check SMART, kernel log), an SMR disk under sustained writes, a bad cable or port, " +
							"or a disk on a slower controller.",
						Actions: []Action{manual("smartctl -a " + dev + "; journalctl -k | grep -i " + shortDev(p, dev))},
					})
				}
			}
		}
	}
	return out
}

func shortDev(p *collect.Pool, dev string) string {
	if d := p.Devices[dev]; d != nil {
		return d.Disk
	}
	return dev
}

func checkWriteThrottle(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		s, ok := c.Metrics.Summary(metrics.TxgSyncSeconds, map[string]string{"pool": p.Name})
		if !ok || s.P95 < c.T.TxgSyncWarnSeconds {
			continue
		}
		f := Finding{
			Severity: Warning, Subject: p.Name, Title: fmt.Sprintf("Transaction groups take %.1fs to sync (p95)", s.P95),
			Evidence: []string{fmt.Sprintf("txg sync time over %d txgs: mean %.2fs, p95 %.2fs, max %.2fs", s.N, s.Mean, s.P95, s.Max)},
			Recommendation: "While a txg syncs, the next one fills; once dirty data reaches its limit writers are delayed. Slow " +
				"syncs usually mean the vdevs can't absorb the write rate (see perf.bottleneck and perf.slow-device).",
		}
		if d, ok := c.Metrics.Summary(metrics.DirtyDelay, nil); ok {
			f.Evidence = append(f.Evidence, fmt.Sprintf("writers delayed: mean %.1f/s", d.Mean))
		}
		out = append(out, f)
	}
	return out
}

func checkCompressionCPU(c *Context) []Finding {
	s, ok := c.Metrics.Summary(metrics.CPUSystem, nil)
	if !ok || s.Mean < 40 {
		return nil
	}
	var out []Finding
	for _, p := range c.Snap.Pools {
		var heavy []string
		for name, props := range p.Datasets {
			v := props["compression"].Value
			if !props["compression"].IsLocal() && !props["compression"].IsInherited() {
				continue
			}
			if strings.HasPrefix(v, "gzip") || isHeavyZstd(v) {
				heavy = append(heavy, name+" compression="+v)
			}
		}
		if len(heavy) == 0 {
			continue
		}
		sort.Strings(heavy)
		out = append(out, Finding{
			Severity: Info, Subject: p.Name, Title: "Heavy compression while the CPU is busy in the kernel",
			Evidence: append([]string{fmt.Sprintf("system CPU mean %.0f%%", s.Mean)}, heavy...),
			Recommendation: "gzip and high zstd levels cost much more CPU than lz4 or zstd at its default level, for a little " +
				"more space saved. If writes are CPU-bound, use lz4 or zstd (level 3).",
			Actions: []Action{manual("zfs set compression=zstd <dataset>   # or lz4; affects new writes only")},
		})
	}
	return out
}

func isHeavyZstd(v string) bool {
	if !strings.HasPrefix(v, "zstd-") || strings.HasPrefix(v, "zstd-fast") {
		return false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(v, "zstd-"))
	return err == nil && n >= 10
}

func checkPrefetch(c *Context) []Finding {
	v, ok := c.param("zfs_prefetch_disable")
	if !ok || v == 0 {
		return nil
	}
	f := Finding{
		Severity: Info, Subject: "system", Title: "Prefetch is disabled",
		Evidence: []string{"zfs_prefetch_disable=1"},
		Recommendation: "Without prefetch, sequential reads wait for each block in turn. Disabling it helps only " +
			"purely random workloads on small-memory systems.",
	}
	f.Trials = []Trial{{
		ID:         "prefetch.enable",
		Hypothesis: "The workload has sequential reads that prefetch would serve from memory.",
		Changes:    []Action{moduleParam("zfs_prefetch_disable", "0", "1", Review)},
		Objective:  Objective{Metric: metrics.ARCHitRatio, Stat: "mean", Goal: Higher},
	}}
	for _, p := range c.Snap.Pools {
		f.Trials[0].Guardrails = append(f.Trials[0].Guardrails, Objective{Metric: metrics.VdevTotalReadMs, Labels: poolLabels(p.Name), Stat: "mean", Goal: Lower})
	}
	return []Finding{f}
}
