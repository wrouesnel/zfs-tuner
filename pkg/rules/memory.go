package rules

import (
	"fmt"
	"strconv"

	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
)

func memoryRules() []Rule {
	return []Rule{
		{
			ID: "arc.hit-ratio", Category: "memory",
			Summary:    "The ARC holds the working set: most demand reads hit in memory.",
			References: []string{docWorkload + "adaptive-replacement-cache", docModule + "zfs-arc-max"},
			Check:      checkARCHitRatio,
		},
		{
			ID: "arc.max-small", Category: "memory",
			Summary:    "zfs_arc_max isn't capped far below what the machine can spare.",
			References: []string{docModule + "zfs-arc-max"},
			Check:      checkARCMaxSmall,
		},
		{
			ID: "arc.dnode-pressure", Category: "memory",
			Summary:    "The ARC's dnode (file metadata) cache isn't pinned at its limit.",
			References: []string{docModule + "zfs-arc-dnode-limit-percent"},
			Check:      checkDnodePressure,
		},
		{
			ID: "arc.memory-throttle", Category: "memory",
			Summary:    "The ARC isn't throttling writes for lack of memory.",
			References: []string{docWorkload + "adaptive-replacement-cache"},
			Check:      checkMemoryThrottle,
		},
		{
			ID: "l2arc.overhead", Category: "memory",
			Summary:    "An L2ARC earns its keep: its headers don't crowd out the ARC and it gets hits.",
			References: []string{docWorkload + "adaptive-replacement-cache", docModule + "l2arc-write-max"},
			Check:      checkL2ARC,
		},
	}
}

// demandHitRatio returns the demand hit ratio over the recording, or since boot from the
// snapshot when there is no recording.
func (c *Context) demandHitRatio() (float64, string, bool) {
	if s, ok := c.Metrics.Summary(metrics.ARCHitRatio, nil); ok {
		return s.Mean, fmt.Sprintf("during the recording (mean of %d intervals, min %.1f%%)", s.N, s.Min), true
	}
	a := c.Snap.ARC
	hits := float64(a["demand_data_hits"] + a["demand_metadata_hits"])
	misses := float64(a["demand_data_misses"] + a["demand_metadata_misses"])
	if hits+misses == 0 {
		return 0, "", false
	}
	return 100 * hits / (hits + misses), "since boot", true
}

func checkARCHitRatio(c *Context) []Finding {
	ratio, when, ok := c.demandHitRatio()
	if !ok || ratio >= c.T.ARCHitRatioWarnPct {
		return nil
	}
	a := c.Snap.ARC
	size, cmax := float64(a["size"]), float64(a["c_max"])
	ev := []string{
		fmt.Sprintf("demand hit ratio %.1f%% %s", ratio, when),
		fmt.Sprintf("ARC size %s of maximum %s; RAM %s", metrics.HumanBytes(size), metrics.HumanBytes(cmax), metrics.HumanBytes(c.memTotal())),
	}
	f := Finding{
		Severity: Warning, Subject: "system", Title: fmt.Sprintf("ARC demand hit ratio is %.0f%%", ratio),
		Evidence: ev,
		Recommendation: "Reads that miss the ARC go to disk. If the ARC is at its maximum and memory is free, a larger ARC " +
			"should raise the hit ratio; if the workload streams through data once (backups, media), a low hit ratio is " +
			"normal and more memory won't help.",
	}
	if cmax > 0 && size >= 0.95*cmax {
		if s, ok := c.Metrics.Summary(metrics.MemAvailable, nil); ok && s.Min > 0.15*c.memTotal() {
			target := uint64(cmax + 0.5*s.Min)
			cur := c.Snap.ModuleParams["zfs_arc_max"]
			f.Evidence = append(f.Evidence, fmt.Sprintf("ARC is at its maximum while at least %s of memory stayed available", metrics.HumanBytes(s.Min)))
			f.Trials = []Trial{{
				ID:         "arc.grow",
				Hypothesis: "The ARC is too small for the working set: raising zfs_arc_max raises the hit ratio and lowers read latency.",
				Changes:    []Action{moduleParam("zfs_arc_max", strconv.FormatUint(target, 10), cur, Review)},
				Objective:  Objective{Metric: metrics.ARCHitRatio, Stat: "mean", Goal: Higher},
				Guardrails: []Objective{
					{Metric: metrics.MemAvailable, Stat: "mean", Goal: Higher},
					{Metric: metrics.SwapOut, Stat: "mean", Goal: Lower},
				},
			}}
		}
	}
	return []Finding{f}
}

func checkARCMaxSmall(c *Context) []Finding {
	v, ok := c.param("zfs_arc_max")
	if !ok || v == 0 || c.memTotal() == 0 || float64(v) >= 0.25*c.memTotal() {
		return nil
	}
	target := uint64(0.5 * c.memTotal())
	return []Finding{{
		Severity: Info, Subject: "system", Title: fmt.Sprintf("zfs_arc_max is set to %s (%.0f%% of RAM)", metrics.HumanBytes(float64(v)), 100*float64(v)/c.memTotal()),
		Evidence: []string{fmt.Sprintf("zfs_arc_max=%d; RAM %s", v, metrics.HumanBytes(c.memTotal()))},
		Recommendation: "A small cap leaves memory unused for caching. Keep it if the memory is needed by applications " +
			"(VMs, databases with their own cache); otherwise raise it.",
		Actions: []Action{moduleParam("zfs_arc_max", strconv.FormatUint(target, 10), strconv.FormatInt(v, 10), Review)},
	}}
}

func checkDnodePressure(c *Context) []Finding {
	a := c.Snap.ARC
	limit, size := float64(a["arc_dnode_limit"]), float64(a["dnode_size"])
	if limit == 0 || size < 0.9*limit {
		return nil
	}
	pct, _ := c.param("zfs_arc_dnode_limit_percent")
	f := Finding{
		Severity: Warning, Subject: "system", Title: "ARC dnode cache is at its limit",
		Evidence: []string{fmt.Sprintf("dnode_size %s of arc_dnode_limit %s (zfs_arc_dnode_limit_percent=%d)",
			metrics.HumanBytes(size), metrics.HumanBytes(limit), pct)},
		Recommendation: "Metadata-heavy workloads (many small files, rsync, find, backups) evict dnodes and re-read them " +
			"from disk. Raising the limit lets more file metadata stay cached.",
	}
	if pct > 0 && pct < 50 {
		f.Trials = []Trial{{
			ID:         "arc.dnode-limit",
			Hypothesis: "Metadata is being evicted: a larger dnode share of the ARC raises the hit ratio.",
			Changes:    []Action{moduleParam("zfs_arc_dnode_limit_percent", strconv.FormatInt(min(pct*2, 50), 10), strconv.FormatInt(pct, 10), Review)},
			Objective:  Objective{Metric: metrics.ARCHitRatio, Stat: "mean", Goal: Higher},
		}}
	}
	return []Finding{f}
}

func checkMemoryThrottle(c *Context) []Finding {
	s, ok := c.Metrics.Summary(metrics.ARCMemThrottle, nil)
	if !ok || s.Max == 0 {
		return nil
	}
	return []Finding{{
		Severity: Warning, Subject: "system", Title: "Writes were throttled for lack of memory",
		Evidence: []string{fmt.Sprintf("ARC memory throttle: mean %.2f/s, max %.2f/s", s.Mean, s.Max)},
		Recommendation: "ZFS delayed writes because free memory ran low. Reduce other memory use, add RAM, or check " +
			"that zfs_arc_max and zfs_dirty_data_max leave room for applications.",
		Actions: []Action{manual("Investigate memory use (free -h, /proc/meminfo, arc_summary)")},
	}}
}

func checkL2ARC(c *Context) []Finding {
	a := c.Snap.ARC
	if a["l2_size"] == 0 {
		return nil
	}
	var out []Finding
	hdr, size := float64(a["l2_hdr_size"]), float64(a["size"])
	if size > 0 && hdr > 0.1*size {
		out = append(out, Finding{
			Severity: Warning, Subject: "system", Title: "L2ARC headers take a large share of the ARC",
			Evidence: []string{fmt.Sprintf("l2_hdr_size %s of ARC %s", metrics.HumanBytes(hdr), metrics.HumanBytes(size))},
			Recommendation: "Every L2ARC block needs a header in RAM, displacing ARC data. On a machine with little memory " +
				"a large L2ARC can make reads slower overall. Use a smaller cache device, or add RAM.",
			Actions: []Action{manual("zpool remove <pool> <cache-device>, or partition it smaller")},
		})
	}
	if s, ok := c.Metrics.Summary(metrics.L2HitRatio, nil); ok && s.Mean < 10 {
		out = append(out, Finding{
			Severity: Info, Subject: "system", Title: fmt.Sprintf("L2ARC hit ratio is %.1f%%", s.Mean),
			Evidence:       []string{fmt.Sprintf("L2ARC hit ratio mean %.1f%% over %d intervals", s.Mean, s.N)},
			Recommendation: "Few ARC misses are served from the L2ARC. It may still be warming up; if not, the workload doesn't reuse enough data for it to help.",
			Actions:        []Action{manual("Re-check after the cache has warmed; consider repurposing the device as a special vdev")},
		})
	}
	return out
}
