package rules

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
)

func osRules() []Rule {
	return []Rule{
		{
			ID: "os.io-scheduler", Category: "os",
			Summary: "ZFS has its own I/O scheduler, so the kernel's should stay out of the way: none (or mq-deadline on " +
				"rotating disks), never bfq.",
			References: []string{docWorkload + "whole-disks-versus-partitions", docQueue},
			Check:      checkScheduler,
		},
		{
			ID: "os.max-sectors", Category: "os",
			Summary:    "The block layer doesn't split ZFS's large I/Os: max_sectors_kb is as large as the hardware allows (up to 1MiB).",
			References: []string{docQueue, docWorkload + "larger-record-sizes"},
			Check:      checkMaxSectors,
		},
		{
			ID: "os.nr-requests", Category: "os",
			Summary:    "The block queue (nr_requests) is deep enough for the I/Os ZFS issues concurrently.",
			References: []string{docQueue, docModule + "zfs-vdev-max-active"},
			Check:      checkNrRequests,
		},
		{
			ID: "os.command-queuing", Category: "os",
			Summary:    "SATA/SAS disks use command queuing (NCQ/TCQ): good ZFS performance requires it.",
			References: []string{docHardware + "command-queuing"},
			Check:      checkNCQ,
		},
		{
			ID: "os.write-cache", Category: "os",
			Summary:    "Disk write caches are enabled: ZFS flushes them itself, so it is safe, and much faster.",
			References: []string{docWorkload + "whole-disks-versus-partitions", docHardware + "power-failure-protection"},
			Check:      checkWriteCache,
		},
		{
			ID: "os.smr", Category: "os",
			Summary:    "Pools don't use SMR disks, whose rewrite behaviour makes resilvers and sustained writes very slow.",
			References: []string{docHardware + "smr-vs-cmr"},
			Check:      checkSMR,
		},
		{
			ID: "os.init-on-alloc", Category: "os",
			Summary:    "On Linux, init_on_alloc=0 avoids zeroing every ARC buffer allocation.",
			References: []string{docWorkload + "init-on-alloc", docKernelPar},
			Check:      checkInitOnAlloc,
		},
		{
			ID: "os.zone-reclaim", Category: "os",
			Summary:    "vm.zone_reclaim_mode is 0, so the kernel doesn't reclaim the ARC and page cache early on NUMA machines.",
			References: []string{docKernelVM + "zone-reclaim-mode"},
			Check:      checkZoneReclaim,
		},
		{
			ID: "os.swap", Category: "os",
			Summary:    "The system doesn't swap application memory out while the ARC holds cache.",
			References: []string{docKernelVM + "swappiness", docModule + "zfs-arc-max"},
			Check:      checkSwap,
		},
		{
			ID: "os.alloc-stalls", Category: "os",
			Summary:    "Memory allocations don't stall in direct reclaim (vm.min_free_kbytes leaves enough headroom).",
			References: []string{docKernelVM + "min-free-kbytes"},
			Check:      checkAllocStalls,
		},
		{
			ID: "os.cpu-governor", Category: "os",
			Summary:    "CPUs aren't held at low clock speeds: checksumming, compression and parity are CPU work on the I/O path.",
			References: []string{"https://docs.kernel.org/admin-guide/pm/cpufreq.html"},
			Check:      checkGovernor,
		},
	}
}

// disks returns each distinct whole disk under the pools, with the leaf paths on it.
func (c *Context) disks() ([]*collect.BlockDevice, map[string][]string) {
	byDisk := map[string]*collect.BlockDevice{}
	leaves := map[string][]string{}
	for _, p := range c.Snap.Pools {
		for path, d := range p.Devices {
			if _, ok := byDisk[d.Disk]; !ok {
				byDisk[d.Disk] = d
			}
			leaves[d.Disk] = append(leaves[d.Disk], p.Name+":"+path)
		}
	}
	names := make([]string, 0, len(byDisk))
	for n := range byDisk {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*collect.BlockDevice, 0, len(names))
	for _, n := range names {
		out = append(out, byDisk[n])
	}
	return out, leaves
}

var partSuffix = regexp.MustCompile(`-part[0-9]+$`) //nolint:gochecknoglobals

// udevMatch identifies a disk across reboots for a udev rule: by its /dev/disk/by-id name when
// the pool uses one, else by kernel name.
func udevMatch(d *collect.BlockDevice) string {
	if strings.HasPrefix(d.Path, "/dev/disk/by-id/") {
		id := partSuffix.ReplaceAllString(strings.TrimPrefix(d.Path, "/dev/disk/by-id/"), "")
		return fmt.Sprintf(`ENV{DEVTYPE}=="disk", ENV{DEVLINKS}=="*/dev/disk/by-id/%s*"`, id)
	}
	return fmt.Sprintf(`KERNEL=="%s"`, d.Disk)
}

func blockQueue(d *collect.BlockDevice, prop, value, current string, risk Risk) Action {
	return Action{
		Kind: BlockQueue, Target: d.Disk, Property: prop, Value: value, Current: current, Risk: risk,
		UdevMatch:   udevMatch(d),
		Description: fmt.Sprintf("echo %s > /sys/block/%s/queue/%s", value, d.Disk, prop),
	}
}

// poolsOnDisk returns the pools with a leaf on the disk.
func (c *Context) poolsOnDisk(disk string) []*collect.Pool {
	var out []*collect.Pool
	for _, p := range c.Snap.Pools {
		for _, d := range p.Devices {
			if d.Disk == disk {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// diskTrialObjective is the objective for a trial on a disk: the total latency of the pools on it.
func (c *Context) diskTrialObjective(disk string) (Objective, []Objective) {
	pools := c.poolsOnDisk(disk)
	if len(pools) == 0 {
		return Objective{}, nil
	}
	pl := poolLabels(pools[0].Name)
	return Objective{Metric: metrics.VdevTotalWriteMs, Labels: pl, Stat: "mean", Goal: Lower},
		[]Objective{{Metric: metrics.VdevTotalReadMs, Labels: pl, Stat: "mean", Goal: Lower}, {Metric: metrics.VdevWriteBytesSec, Labels: pl, Stat: "mean", Goal: Higher}}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func checkScheduler(c *Context) []Finding {
	var out []Finding
	disks, leaves := c.disks()
	for _, d := range disks {
		if d.Scheduler == "" || d.Scheduler == "none" {
			continue
		}
		obj, guards := c.diskTrialObjective(d.Disk)
		switch {
		case d.Scheduler == "bfq" || d.Scheduler == "cfq":
			target := "none"
			if d.Rotational && contains(d.Schedulers, "mq-deadline") {
				target = "mq-deadline"
			}
			if !contains(d.Schedulers, target) {
				continue
			}
			out = append(out, Finding{
				Severity: Warning, Subject: d.Disk, Title: "Disk uses the " + d.Scheduler + " I/O scheduler",
				Evidence: []string{fmt.Sprintf("/sys/block/%s/queue/scheduler: %s (holds %s)", d.Disk, d.Scheduler, strings.Join(leaves[d.Disk], ", "))},
				Recommendation: "BFQ's per-process fairness and idling fight ZFS's own I/O scheduler and cut throughput. ZFS " +
					"selects none for whole disks it manages; on partitions it can't, so it must be set.",
				Actions: []Action{blockQueue(d, "scheduler", target, d.Scheduler, Safe)},
			})
		case !d.Rotational && d.Scheduler != "none" && contains(d.Schedulers, "none"):
			out = append(out, Finding{
				Severity: Info, Subject: d.Disk, Title: "SSD uses the " + d.Scheduler + " I/O scheduler",
				Evidence: []string{fmt.Sprintf("/sys/block/%s/queue/scheduler: %s (holds %s)", d.Disk, d.Scheduler, strings.Join(leaves[d.Disk], ", "))},
				Recommendation: "ZFS already orders and prioritises I/O; on solid-state devices a second scheduler mostly adds " +
					"CPU and latency. Try none.",
				Trials: []Trial{{
					ID:         "scheduler.none." + d.Disk,
					Hypothesis: "The kernel scheduler adds latency on top of ZFS's own scheduling.",
					Changes:    []Action{blockQueue(d, "scheduler", "none", d.Scheduler, Review)},
					Objective:  obj, Guardrails: guards,
				}},
			})
		}
	}
	return out
}

func checkMaxSectors(c *Context) []Finding {
	var out []Finding
	disks, _ := c.disks()
	for _, d := range disks {
		want := min(d.MaxHWSectorsKB, 1024)
		if d.MaxSectorsKB == 0 || d.MaxSectorsKB >= want {
			continue
		}
		obj, guards := c.diskTrialObjective(d.Disk)
		out = append(out, Finding{
			Severity: Info, Subject: d.Disk, Title: fmt.Sprintf("Block layer splits I/O larger than %dKiB", d.MaxSectorsKB),
			Evidence: []string{fmt.Sprintf("max_sectors_kb=%d, hardware limit max_hw_sectors_kb=%d", d.MaxSectorsKB, d.MaxHWSectorsKB)},
			Recommendation: "ZFS issues I/Os up to the recordsize and aggregation limit (often 1MiB). Splitting them into small " +
				"requests adds overhead; allowing larger requests usually helps sequential workloads on rotating disks.",
			Trials: []Trial{{
				ID:         "max-sectors." + d.Disk,
				Hypothesis: "Large ZFS I/Os are split by the block layer: allowing larger requests lowers per-I/O overhead.",
				Changes:    []Action{blockQueue(d, "max_sectors_kb", strconv.Itoa(want), strconv.Itoa(d.MaxSectorsKB), Review)},
				Objective:  obj, Guardrails: guards,
			}},
		})
	}
	return out
}

func checkNrRequests(c *Context) []Finding {
	maxActive, ok := c.param("zfs_vdev_max_active")
	if !ok {
		return nil
	}
	var perVdev int64
	for _, cl := range []string{"sync_read", "sync_write", "async_read", "async_write", "scrub"} {
		v, _ := c.param("zfs_vdev_" + cl + "_max_active")
		perVdev += v
	}
	perVdev = min(perVdev, maxActive)
	var out []Finding
	disks, _ := c.disks()
	for _, d := range disks {
		if d.NrRequests == 0 || int64(d.NrRequests) >= perVdev || d.Scheduler == "none" && !d.Rotational {
			continue
		}
		// Only worth trying if ZFS actually had more I/O in flight than the queue holds.
		inflight := 0.0
		for _, p := range c.poolsOnDisk(d.Disk) {
			for path, dev := range p.Devices {
				if dev.Disk != d.Disk {
					continue
				}
				l := map[string]string{"pool": p.Name, "vdev": path}
				for _, m := range []string{metrics.VdevSyncReadActive, metrics.VdevSyncWriteActive, metrics.VdevAsyncReadActive, metrics.VdevAsyncWriteActive} {
					if s, ok := c.Metrics.Summary(m, l); ok {
						inflight += s.P95
					}
				}
			}
		}
		if inflight < float64(d.NrRequests) {
			continue
		}
		target := 1
		for target < int(perVdev) {
			target *= 2
		}
		obj, guards := c.diskTrialObjective(d.Disk)
		out = append(out, Finding{
			Severity: Info, Subject: d.Disk, Title: fmt.Sprintf("Block queue holds %d requests; ZFS issues up to %d", d.NrRequests, perVdev),
			Evidence:       []string{fmt.Sprintf("nr_requests=%d; ZFS active I/Os on this disk p95 %.0f", d.NrRequests, inflight)},
			Recommendation: "When the block queue is full, ZFS's I/Os wait in the kernel instead, outside ZFS's prioritisation.",
			Trials: []Trial{{
				ID:         "nr-requests." + d.Disk,
				Hypothesis: "I/Os ZFS has issued wait for room in the block queue.",
				Changes:    []Action{blockQueue(d, "nr_requests", strconv.Itoa(target), strconv.Itoa(d.NrRequests), Review)},
				Objective:  obj, Guardrails: guards,
			}},
		})
	}
	return out
}

func checkNCQ(c *Context) []Finding {
	var out []Finding
	disks, _ := c.disks()
	for _, d := range disks {
		if d.QueueDepth != 1 || !d.Rotational {
			continue
		}
		out = append(out, Finding{
			Severity: Warning, Subject: d.Disk, Title: "Command queuing is disabled",
			Evidence: []string{fmt.Sprintf("/sys/block/%s/device/queue_depth = 1", d.Disk)},
			Recommendation: "Without NCQ/TCQ the disk can't reorder I/Os to minimise seeks, which cuts random IOPS sharply. " +
				"It's usually disabled by the controller (some RAID/USB bridges), its driver mode (IDE instead of AHCI), or a " +
				"libata.force=noncq boot option.",
			Actions: []Action{manual(fmt.Sprintf("Check the controller is in AHCI/HBA mode and the kernel command line; then echo 31 > /sys/block/%s/device/queue_depth", d.Disk))},
		})
	}
	return out
}

func checkWriteCache(c *Context) []Finding {
	var out []Finding
	disks, _ := c.disks()
	for _, d := range disks {
		if d.WriteCache != "write through" || !d.Rotational {
			continue
		}
		out = append(out, Finding{
			Severity: Warning, Subject: d.Disk, Title: "Disk write cache is off",
			Evidence: []string{fmt.Sprintf("/sys/block/%s/queue/write_cache = write through", d.Disk)},
			Recommendation: "ZFS issues cache flushes at every txg and ZIL commit, so the drive's volatile write cache is safe to " +
				"use and greatly speeds up writes. It's often turned off by RAID controllers or a previous hdparm setting.",
			Actions: []Action{manual("hdparm -W1 /dev/" + d.Disk + "   (SATA)  or  sdparm --set=WCE /dev/" + d.Disk + "   (SAS)")},
		})
	}
	return out
}

func checkSMR(c *Context) []Finding {
	var out []Finding
	disks, _ := c.disks()
	for _, d := range disks {
		if d.Zoned != "host-aware" && d.Zoned != "host-managed" {
			continue
		}
		out = append(out, Finding{
			Severity: Warning, Subject: d.Disk, Title: "Disk is SMR (" + d.Zoned + ")",
			Evidence: []string{fmt.Sprintf("/sys/block/%s/queue/zoned = %s; model %s", d.Disk, d.Zoned, d.Model)},
			Recommendation: "Shingled disks rewrite whole zones for small updates, so sustained or random writes and resilvers " +
				"slow to a crawl. Drive-managed SMR disks don't report themselves; check the model if writes stall periodically.",
			Actions: []Action{manual("Replace with a CMR disk")},
		})
	}
	return out
}

func checkInitOnAlloc(c *Context) []Finding {
	h := c.Snap.Host
	cmd := " " + h.Cmdline + " "
	var on bool
	var why string
	switch {
	case strings.Contains(cmd, " init_on_alloc=0 "):
		return nil
	case strings.Contains(cmd, " init_on_alloc=1 "):
		on, why = true, "init_on_alloc=1 on the kernel command line"
	case h.InitOnAllocDefault != nil && *h.InitOnAllocDefault:
		on, why = true, "kernel built with CONFIG_INIT_ON_ALLOC_DEFAULT_ON=y and no init_on_alloc=0 on the command line"
	}
	if !on {
		return nil
	}
	return []Finding{{
		Severity: Info, Subject: "system", Title: "Kernel zeroes every memory allocation (init_on_alloc)",
		Evidence: []string{why},
		Recommendation: "This hardening option zeroes every page allocated, including the ARC's buffers, costing CPU and " +
			"memory bandwidth on every read into the cache. The OpenZFS docs recommend init_on_alloc=0 where the security " +
			"trade-off is acceptable.",
		Actions: []Action{manual("Add init_on_alloc=0 to the kernel command line (e.g. GRUB_CMDLINE_LINUX in /etc/default/grub, then update-grub) and reboot")},
	}}
}

func checkZoneReclaim(c *Context) []Finding {
	v := c.Snap.Sysctls["vm.zone_reclaim_mode"]
	if v == "" || v == "0" {
		return nil
	}
	return []Finding{{
		Severity: Warning, Subject: "system", Title: "vm.zone_reclaim_mode is " + v,
		Evidence: []string{"vm.zone_reclaim_mode=" + v},
		Recommendation: "Zone reclaim makes the kernel reclaim memory on the local NUMA node rather than use free memory " +
			"elsewhere, shrinking caches and causing stalls. It's for workloads partitioned per NUMA node, not file servers.",
		Actions: []Action{sysctl("vm.zone_reclaim_mode", "0", v, Safe)},
	}}
}

func checkSwap(c *Context) []Finding {
	s, ok := c.Metrics.Summary(metrics.SwapOut, nil)
	if !ok || s.Mean < 1 {
		return nil
	}
	cur := c.Snap.Sysctls["vm.swappiness"]
	f := Finding{
		Severity: Warning, Subject: "system", Title: "The system is swapping",
		Evidence: []string{fmt.Sprintf("swap out: mean %.0f pages/s, max %.0f pages/s; vm.swappiness=%s", s.Mean, s.Max, cur)},
		Recommendation: "Swapping makes applications wait on disk. With ZFS the ARC can hold much of RAM; it shrinks under " +
			"pressure, but not always fast enough. Cap zfs_arc_max to leave room for applications, and lower vm.swappiness.",
	}
	if n, err := strconv.Atoi(cur); err == nil && n > 10 {
		f.Actions = []Action{sysctl("vm.swappiness", "10", cur, Review)}
	}
	return []Finding{f}
}

func checkAllocStalls(c *Context) []Finding {
	s, ok := c.Metrics.Summary(metrics.AllocStall, nil)
	if !ok || s.Mean < 1 {
		return nil
	}
	cur := c.Snap.Sysctls["vm.min_free_kbytes"]
	f := Finding{
		Severity: Info, Subject: "system", Title: "Memory allocations stall in direct reclaim",
		Evidence: []string{fmt.Sprintf("allocation stalls: mean %.1f/s, max %.1f/s; vm.min_free_kbytes=%s", s.Mean, s.Max, cur)},
		Recommendation: "Processes (including ZFS threads) had to free memory themselves before allocating. More free-memory " +
			"headroom lets kswapd reclaim in the background instead.",
	}
	if n, err := strconv.ParseInt(cur, 10, 64); err == nil && c.memTotal() > 0 {
		target := min(int64(c.memTotal()/1024*0.01), 1<<20) // 1% of RAM, at most 1GiB
		if target > n {
			f.Trials = []Trial{{
				ID:         "vm.min-free",
				Hypothesis: "Reclaim can't keep up with allocation bursts: a larger free-memory reserve avoids direct reclaim.",
				Changes:    []Action{sysctl("vm.min_free_kbytes", strconv.FormatInt(target, 10), cur, Review)},
				Objective:  Objective{Metric: metrics.AllocStall, Stat: "mean", Goal: Lower},
				Guardrails: []Objective{{Metric: metrics.ARCHitRatio, Stat: "mean", Goal: Higher}},
			}}
		}
	}
	return []Finding{f}
}

func checkGovernor(c *Context) []Finding {
	n := c.Snap.Host.CPUGovernors["powersave"]
	if n == 0 {
		return nil
	}
	// intel_pstate and amd-pstate in active mode scale dynamically under "powersave"; only flag it
	// when the CPU was busy in the kernel, where clock speed limits checksumming and compression.
	s, ok := c.Metrics.Summary(metrics.CPUSystem, nil)
	if !ok || s.Mean < 30 {
		return nil
	}
	return []Finding{{
		Severity: Info, Subject: "system", Title: fmt.Sprintf("%d CPUs use the powersave governor under kernel CPU load", n),
		Evidence: []string{fmt.Sprintf("cpufreq governors: %v; system CPU mean %.0f%%", c.Snap.Host.CPUGovernors, s.Mean)},
		Recommendation: "With legacy cpufreq drivers, powersave pins CPUs at their lowest clock. With intel_pstate/amd-pstate " +
			"it is dynamic and usually fine; if not, the performance governor raises throughput for CPU-bound ZFS work.",
		Actions: []Action{manual("cpupower frequency-set -g performance   # test, then persist via your distribution's tooling")},
	}}
}
