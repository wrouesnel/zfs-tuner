package rules

import (
	"fmt"
	"math/bits"
	"sort"
	"strconv"
	"strings"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

func poolRules() []Rule {
	return []Rule{
		{
			ID: "pool.health", Category: "pool",
			Summary:    "The pool is ONLINE: a degraded pool reconstructs data from parity or the other side of a mirror on every read.",
			References: []string{docMan8 + "zpool-status.8.html"},
			Check:      checkPoolHealth,
		},
		{
			ID: "pool.scan", Category: "pool",
			Summary:    "No scrub or resilver is running: they compete with the workload for I/O.",
			References: []string{docMan8 + "zpool-scrub.8.html"},
			Check:      checkPoolScan,
		},
		{
			ID: "pool.device-errors", Category: "pool",
			Summary:    "No device reports read, write or checksum errors: errors mean retries and timeouts.",
			References: []string{docMan8 + "zpool-status.8.html", docHardware + "error-recovery-control"},
			Check:      checkDeviceErrors,
		},
		{
			ID: "pool.capacity", Category: "pool",
			Summary:    "Keep pool free space above 10%: allocation slows as metaslabs fill.",
			References: []string{docWorkload + "free-space", docWorkload + "metaslab-allocator"},
			Check:      checkCapacity,
		},
		{
			ID: "pool.fragmentation", Category: "pool",
			Summary:    "Free space fragmentation stays low on a pool that is filling up.",
			References: []string{docWorkload + "metaslab-allocator", docWorkload + "free-space"},
			Check:      checkFragmentation,
		},
		{
			ID: "pool.ashift", Category: "pool",
			Summary:    "Each vdev's ashift matches (or exceeds) its disks' physical sector size; ashift=12 is usually right.",
			References: []string{docWorkload + "alignment-shift-ashift", docHardware + "sector-size", docPoolProp + "ashift"},
			Check:      checkAshift,
		},
		{
			ID: "pool.mixed-media", Category: "pool",
			Summary:    "A vdev doesn't mix rotating disks and SSDs: it runs at the speed of its slowest member.",
			References: []string{docWorkload + "pool-geometry"},
			Check:      checkMixedMedia,
		},
		{
			ID: "pool.vdev-imbalance", Category: "pool",
			Summary:    "Top-level vdevs are filled evenly, so writes are spread across all of them.",
			References: []string{docWorkload + "pool-geometry", docWorkload + "metaslab-allocator"},
			Check:      checkVdevImbalance,
		},
		{
			ID: "pool.special-vdev-full", Category: "pool",
			Summary:    "Special and dedup vdevs have room: when full, metadata spills to the slower main vdevs.",
			References: []string{docMan8 + "zpool-add.8.html"},
			Check:      checkSpecialFull,
		},
		{
			ID: "pool.slog", Category: "pool",
			Summary:    "Sync-heavy pools on rotating disks have a fast SLOG, and the SLOG is not itself a rotating disk.",
			References: []string{docWorkload + "synchronous-i-o"},
			Check:      checkSLOG,
		},
		{
			ID: "pool.autotrim", Category: "pool",
			Summary:    "All-flash pools TRIM freed space (autotrim, or a periodic zpool trim) so SSDs keep their write speed.",
			References: []string{docPoolProp + "autotrim", docHardware + "ata-trim-scsi-unmap"},
			Check:      checkAutotrim,
		},
		{
			ID: "pool.dedup", Category: "pool",
			Summary:    "Deduplication is only used where it saves space and its table fits in memory.",
			References: []string{docWorkload + "deduplication", docProps + "dedup"},
			Check:      checkDedup,
		},
		{
			ID: "pool.snapshots", Category: "pool",
			Summary:    "The pool doesn't hold so many snapshots that listing, sending and destroying them is slow.",
			References: []string{docMan8 + "zfs-destroy.8.html"},
			Check:      checkSnapshots,
		},
		{
			ID: "pool.features", Category: "pool",
			Summary:    "Pool features are enabled (zpool upgrade): newer features such as log_spacemap speed up allocation.",
			References: []string{docMan8 + "zpool-upgrade.8.html", "https://openzfs.github.io/openzfs-docs/man/master/7/zpool-features.7.html"},
			Check:      checkFeatures,
		},
	}
}

func checkPoolHealth(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		if p.Status.State == "ONLINE" {
			continue
		}
		sev := Warning
		if p.Status.State == "FAULTED" || p.Status.State == "UNAVAIL" || p.Status.State == "SUSPENDED" {
			sev = Critical
		}
		ev := []string{"state: " + p.Status.State}
		if p.Status.Status != "" {
			ev = append(ev, "status: "+p.Status.Status)
		}
		for _, l := range p.Status.AllLeaves() {
			if l.State != "ONLINE" && l.State != "AVAIL" && l.State != "INUSE" {
				ev = append(ev, fmt.Sprintf("device %s is %s %s", l.Name, l.State, l.Note))
			}
		}
		out = append(out, Finding{
			Severity: sev, Subject: p.Name, Title: "Pool is " + p.Status.State,
			Evidence:       ev,
			Recommendation: "Replace or reattach the failed devices; until the pool is healthy, reads are reconstructed from redundancy and performance suffers.",
			Actions:        []Action{manual("Follow the 'action:' advice of zpool status " + p.Name)},
		})
	}
	return out
}

func checkPoolScan(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		if !p.Status.ScanInProgress() {
			continue
		}
		out = append(out, Finding{
			Severity: Warning, Subject: p.Name, Title: "A scrub or resilver is running",
			Evidence:       []string{"scan: " + p.Status.Scan},
			Recommendation: "Measure performance again once it finishes. A scrub can be paused with `zpool scrub -p` during busy hours; a resilver should be left to finish.",
			Actions:        []Action{manual("zpool scrub -p " + p.Name + "   # pause a scrub (not a resilver)")},
		})
	}
	return out
}

func checkDeviceErrors(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		for _, l := range p.Status.AllLeaves() {
			if l.Read+l.Write+l.Cksum == 0 {
				continue
			}
			out = append(out, Finding{
				Severity: Warning, Subject: l.Name, Title: "Device has I/O errors",
				Evidence: []string{fmt.Sprintf("pool %s: read %d, write %d, checksum %d errors", p.Name, l.Read, l.Write, l.Cksum)},
				Recommendation: "A device that errors is usually also slow (retries, timeouts). Check its SMART data and cabling, " +
					"and replace it if errors recur after `zpool clear`.",
				Actions: []Action{manual("smartctl -a " + l.Name + "; zpool clear " + p.Name + " " + l.Name)},
			})
		}
	}
	return out
}

func poolInt(p *collect.Pool, prop string) (int, bool) {
	v, err := strconv.Atoi(strings.TrimSuffix(p.Props[prop].Value, "%"))
	return v, err == nil
}

func checkCapacity(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		cap, ok := poolInt(p, "capacity")
		if !ok || cap < c.T.CapacityWarnPct {
			continue
		}
		sev := Warning
		if cap >= c.T.CapacityCritPct {
			sev = Critical
		}
		out = append(out, Finding{
			Severity: sev, Subject: p.Name, Title: fmt.Sprintf("Pool is %d%% full", cap),
			Evidence: []string{fmt.Sprintf("capacity %d%% (warn at %d%%, critical at %d%%)", cap, c.T.CapacityWarnPct, c.T.CapacityCritPct)},
			Recommendation: "Free space or add vdevs. As metaslabs run out of contiguous free space the allocator " +
				"switches to a slower best-fit search, and write throughput drops sharply.",
			Actions: []Action{manual("Delete unneeded data or snapshots, or add a vdev: zpool add " + p.Name + " ...")},
		})
	}
	return out
}

func checkFragmentation(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		frag, ok := poolInt(p, "fragmentation")
		cap, ok2 := poolInt(p, "capacity")
		if !ok || !ok2 || frag < c.T.FragmentationWarnPct {
			continue
		}
		sev := Info
		if cap >= 70 {
			sev = Warning
		}
		out = append(out, Finding{
			Severity: sev, Subject: p.Name, Title: fmt.Sprintf("Free space is %d%% fragmented", frag),
			Evidence: []string{fmt.Sprintf("fragmentation %d%%, capacity %d%%", frag, cap)},
			Recommendation: "Fragmented free space hurts most when the pool is also full. Freeing space helps; " +
				"the only way to defragment is to send the data to a new pool or vdev.",
			Actions: []Action{manual("Free space, or zfs send | zfs receive the data to fresh vdevs")},
		})
	}
	return out
}

func checkAshift(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		if len(p.TopVdevs) == 0 {
			continue // zdb didn't run (not root)
		}
		for _, v := range p.TopVdevs {
			if v.Ashift == 0 {
				continue
			}
			top := matchTopVdev(p, v)
			if top == nil {
				continue
			}
			maxPhys := 0
			for _, l := range top.Leaves() {
				if d := p.Devices[l.Name]; d != nil && d.PhysicalBlockSize > maxPhys {
					maxPhys = d.PhysicalBlockSize
				}
			}
			want := 0
			if maxPhys > 0 {
				want = bits.Len(uint(maxPhys)) - 1
			}
			if v.Ashift >= want && v.Ashift >= 12 {
				continue
			}
			if v.Ashift >= want && maxPhys > 0 && maxPhys < 4096 && !anySSD(p, top) {
				continue // genuine 512-byte disks: ashift=9 is correct, if unusual
			}
			sev := Warning
			if v.Ashift < want {
				sev = Critical
			}
			out = append(out, Finding{
				Severity: sev, Subject: p.Name + "/" + top.Name, Title: fmt.Sprintf("vdev %s has ashift=%d", top.Name, v.Ashift),
				Evidence: []string{fmt.Sprintf("ashift %d (%d-byte blocks); largest physical sector size of its disks: %d", v.Ashift, 1<<v.Ashift, maxPhys)},
				Recommendation: "Writes smaller than the disk's physical sector cause read-modify-write cycles inside the drive. " +
					"ashift is fixed when the vdev is created: recreate the pool (or replace the vdev) with ashift=12.",
				Actions: []Action{manual(fmt.Sprintf("Recreate the vdev: zpool create -o ashift=12 ... (or zpool add -o ashift=12 %s ... and remove the old vdev)", p.Name))},
			})
		}
	}
	return out
}

// matchTopVdev returns the zpool status top-level vdev that zdb's vdev belongs to, matched
// by the paths of their leaves (zdb and zpool status list vdevs in different orders).
func matchTopVdev(p *collect.Pool, zv zfsparse.ZdbVdev) *zfsparse.Vdev {
	for _, top := range p.Status.TopLevel {
		for _, l := range top.Leaves() {
			for _, path := range zv.Paths {
				if l.Name == path {
					return top
				}
			}
		}
	}
	return nil
}

func anySSD(p *collect.Pool, v *zfsparse.Vdev) bool {
	for _, l := range v.Leaves() {
		if d := p.Devices[l.Name]; d != nil && !d.Rotational {
			return true
		}
	}
	return false
}

func checkMixedMedia(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		for _, top := range p.Status.TopLevel {
			if top.IsLeaf() || top.Class == zfsparse.ClassCache {
				continue
			}
			var rot, ssd []string
			for _, l := range top.Leaves() {
				d := p.Devices[l.Name]
				if d == nil {
					continue
				}
				if d.Rotational {
					rot = append(rot, l.Name)
				} else {
					ssd = append(ssd, l.Name)
				}
			}
			if len(rot) == 0 || len(ssd) == 0 {
				continue
			}
			out = append(out, Finding{
				Severity: Warning, Subject: p.Name + "/" + top.Name, Title: "vdev mixes rotating disks and SSDs",
				Evidence:       []string{"rotating: " + strings.Join(rot, ", "), "solid state: " + strings.Join(ssd, ", ")},
				Recommendation: "Writes complete at the speed of the slowest member. Put SSDs in their own vdevs, or use them as special, log or cache vdevs.",
				Actions:        []Action{manual("zpool replace the SSDs with matching disks, and reuse them as special/log/cache vdevs")},
			})
		}
	}
	return out
}

func checkVdevImbalance(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		var names []string
		lo, hi := 101, -1
		for name, u := range p.TopVdevUsage {
			if u.Class != zfsparse.ClassNormal || u.Size == 0 {
				continue
			}
			pct := int(100 * u.Alloc / u.Size)
			names = append(names, fmt.Sprintf("%s %d%%", name, pct))
			lo, hi = min(lo, pct), max(hi, pct)
		}
		if len(names) < 2 || hi-lo < c.T.VdevImbalanceWarnPct {
			continue
		}
		sort.Strings(names)
		out = append(out, Finding{
			Severity: Info, Subject: p.Name, Title: fmt.Sprintf("Top-level vdevs are unevenly full (%d%%-%d%%)", lo, hi),
			Evidence: names,
			Recommendation: "New writes favour the emptier vdevs, so they do most of the I/O. Typical after adding a vdev; " +
				"it evens out as data is rewritten (rewriting or send/receive speeds that up).",
			Actions: []Action{manual("Rewrite data (zfs send | zfs receive into a new dataset) to spread it across vdevs")},
		})
	}
	return out
}

func checkSpecialFull(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		for name, u := range p.TopVdevUsage {
			if (u.Class != zfsparse.ClassSpecial && u.Class != zfsparse.ClassDedup) || u.Size == 0 {
				continue
			}
			pct := int(100 * u.Alloc / u.Size)
			if pct < c.T.SpecialVdevWarnPct {
				continue
			}
			out = append(out, Finding{
				Severity: Warning, Subject: p.Name + "/" + name, Title: fmt.Sprintf("%s vdev is %d%% full", u.Class, pct),
				Evidence:       []string{fmt.Sprintf("%s: %s of %s allocated", name, metrics.HumanBytes(float64(u.Alloc)), metrics.HumanBytes(float64(u.Size)))},
				Recommendation: "Once the special class is full, metadata and small blocks go to the main vdevs instead. Add capacity, or lower special_small_blocks.",
				Actions:        []Action{manual("zpool add " + p.Name + " special mirror <dev> <dev>")},
			})
		}
	}
	return out
}

func hasClass(p *collect.Pool, class string) []*zfsparse.Vdev {
	var vs []*zfsparse.Vdev
	for _, v := range p.Status.TopLevel {
		if v.Class == class {
			vs = append(vs, v)
		}
	}
	return vs
}

func checkSLOG(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		logs := hasClass(p, zfsparse.ClassLog)
		for _, lv := range logs {
			for _, l := range lv.Leaves() {
				if d := p.Devices[l.Name]; d != nil && d.Rotational {
					out = append(out, Finding{
						Severity: Warning, Subject: p.Name + "/" + l.Name, Title: "SLOG is a rotating disk",
						Evidence:       []string{l.Name + " is rotational"},
						Recommendation: "A SLOG only helps if it has lower latency than the main vdevs. Use an SSD with power-loss protection.",
						Actions:        []Action{manual("zpool remove " + p.Name + " " + l.Name + "; zpool add " + p.Name + " log <ssd>")},
					})
				}
			}
		}
		if len(logs) > 0 {
			continue
		}
		allRot := true
		for _, d := range p.Devices {
			allRot = allRot && d.Rotational
		}
		if !allRot || len(p.Devices) == 0 {
			continue
		}
		var ev []string
		if s, ok := c.Metrics.Summary(metrics.ZILCommits, nil); ok && s.Mean >= c.T.ZILCommitsForSLOG {
			ev = append(ev, fmt.Sprintf("ZIL commits: mean %.1f/s, p95 %.1f/s (all pools)", s.Mean, s.P95))
		}
		for name, props := range p.Datasets {
			if props["sync"].Value == "always" && props["sync"].IsLocal() {
				ev = append(ev, name+" has sync=always")
			}
		}
		if len(ev) == 0 {
			continue
		}
		out = append(out, Finding{
			Severity: Info, Subject: p.Name, Title: "Sync writes land on rotating disks with no SLOG",
			Evidence: ev,
			Recommendation: "Synchronous writes (databases, NFS, VMs) wait for the ZIL. On rotating disks a fast SLOG " +
				"(SSD with power-loss protection) cuts their latency substantially.",
			Actions: []Action{manual("zpool add " + p.Name + " log mirror <ssd1> <ssd2>")},
		})
	}
	return out
}

func checkAutotrim(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		if p.Props["autotrim"].Value != "off" || len(p.Devices) == 0 {
			continue
		}
		all := true
		for _, d := range p.Devices {
			all = all && !d.Rotational && d.Discard
		}
		if !all {
			continue
		}
		cur := p.Props["autotrim"]
		out = append(out, Finding{
			Severity: Info, Subject: p.Name, Title: "All-flash pool doesn't TRIM automatically",
			Evidence: []string{"autotrim=off; every device is non-rotational and supports discard"},
			Recommendation: "Without TRIM, SSDs slow down as they run out of pre-erased blocks. Enable autotrim, or run " +
				"`zpool trim` on a schedule instead (better for older SATA drives, where TRIM stalls the I/O queue).",
			Actions: []Action{{
				Kind: ZpoolSet, Target: p.Name, Property: "autotrim", Value: "on", Current: cur.Value, CurrentSource: cur.Source,
				Risk: Review, Description: "zpool set autotrim=on " + p.Name,
			}},
		})
	}
	return out
}

func checkDedup(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		ratio, _ := strconv.ParseFloat(p.Props["dedupratio"].Value, 64)
		roots := c.coveringDatasets(p, "dedup", func(props map[string]zfsparse.Property) bool {
			return props["dedup"].Value != "off" && props["dedup"].Value != "-"
		})
		tableBytes := float64(p.DDTEntries * p.DDTInCoreSize)
		if p.DDTEntries > 0 {
			arcMax := float64(c.Snap.ARC["c_max"])
			if arcMax > 0 && tableBytes > arcMax/4 {
				sev := Warning
				if tableBytes > arcMax/2 {
					sev = Critical
				}
				out = append(out, Finding{
					Severity: sev, Subject: p.Name, Title: "Dedup table is large compared with the ARC",
					Evidence: []string{fmt.Sprintf("%d DDT entries x %s in core = %s; ARC maximum %s",
						p.DDTEntries, metrics.HumanBytes(float64(p.DDTInCoreSize)), metrics.HumanBytes(tableBytes), metrics.HumanBytes(arcMax))},
					Recommendation: "When the dedup table doesn't stay in memory, every write and free needs extra random reads. " +
						"Stop deduplicating new writes, add RAM, or add a dedup vdev on fast SSDs.",
					Actions: []Action{manual("Add RAM or a dedup vdev: zpool add " + p.Name + " dedup mirror <ssd1> <ssd2>")},
				})
			}
		}
		if len(roots) == 0 || ratio >= c.T.DedupRatioWorthKeeping {
			continue
		}
		f := Finding{
			Severity: Warning, Subject: p.Name, Title: fmt.Sprintf("Dedup is on but saves little (ratio %.2fx)", ratio),
			Evidence: []string{fmt.Sprintf("dedupratio %.2fx; dedup set on %s", ratio, strings.Join(roots, ", "))},
			Recommendation: "Deduplication costs memory and I/O on every write. With so little duplication, turn it off: " +
				"new writes stop using the table (existing blocks stay deduplicated until rewritten).",
		}
		for _, r := range roots {
			f.Actions = append(f.Actions, zfsSet(r, "dedup", "off", p.Datasets[r]["dedup"], Safe))
		}
		out = append(out, f)
	}
	return out
}

func checkSnapshots(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		if p.SnapshotCount < c.T.SnapshotCountWarn {
			continue
		}
		out = append(out, Finding{
			Severity: Info, Subject: p.Name, Title: fmt.Sprintf("Pool has %d snapshots", p.SnapshotCount),
			Evidence:       []string{fmt.Sprintf("%d snapshots (warn at %d)", p.SnapshotCount, c.T.SnapshotCountWarn)},
			Recommendation: "Very many snapshots slow down listing, replication and pool import, and hold freed space. Tighten the snapshot retention policy.",
			Actions:        []Action{manual("Review snapshot retention (sanoid, zfs-auto-snapshot) and destroy old snapshots")},
		})
	}
	return out
}

func checkFeatures(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		// A pool with a compatibility setting, or one GRUB boots from, has its features limited on purpose.
		if compat := p.Props["compatibility"].Value; compat != "" && compat != "off" && compat != "-" || isBootPool(p) {
			continue
		}
		var disabled []string
		for k, v := range p.Props {
			if strings.HasPrefix(k, "feature@") && v.Value == "disabled" {
				disabled = append(disabled, strings.TrimPrefix(k, "feature@"))
			}
		}
		if len(disabled) == 0 {
			continue
		}
		sort.Strings(disabled)
		out = append(out, Finding{
			Severity: Info, Subject: p.Name, Title: fmt.Sprintf("%d pool features are not enabled", len(disabled)),
			Evidence: []string{"disabled: " + strings.Join(disabled, ", ")},
			Recommendation: "Features such as log_spacemap, spacemap_v2 and the faster checksums improve performance. Enabling " +
				"them is irreversible and older ZFS versions (and bootloaders) may no longer import the pool.",
			Actions: []Action{manual("zpool upgrade " + p.Name + "   # irreversible: check bootloader/replication compatibility first")},
		})
	}
	return out
}
