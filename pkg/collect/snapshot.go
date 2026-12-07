package collect

import (
	"context"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chigopher/pathlib"
	"github.com/pkg/errors"
	"github.com/spf13/afero"
	logutil "github.com/wrouesnel/go.logutil"
	"go.uber.org/zap"

	"github.com/wrouesnel/zfs-tuner/pkg/system"
	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

// DatasetProperties are the dataset properties collected for every filesystem and volume.
//
//nolint:gochecknoglobals
var DatasetProperties = []string{
	"type", "used", "available", "mountpoint", "atime", "relatime", "compression", "compressratio",
	"xattr", "acltype", "dnodesize", "sync", "recordsize", "volblocksize", "primarycache",
	"secondarycache", "logbias", "dedup", "checksum", "redundant_metadata", "special_small_blocks",
	"copies",
}

// SysctlKeys are the kernel sysctls collected (relative to /proc/sys, dots for slashes).
//
//nolint:gochecknoglobals
var SysctlKeys = []string{
	"vm.swappiness", "vm.min_free_kbytes", "vm.zone_reclaim_mode", "vm.overcommit_memory",
	"vm.dirty_ratio", "vm.dirty_background_ratio",
}

// Collector reads the system's state. Fs is the filesystem holding /proc and /sys (afero.OsFs in
// production); Runner runs zpool, zfs and zdb.
type Collector struct {
	Fs     afero.Fs
	Runner system.Runner
	// ResolveDevice turns a device path such as /dev/disk/by-id/... into its /dev/<kernel name>
	// form. Defaults to filepath.EvalSymlinks.
	ResolveDevice func(path string) (string, error)
	// Pools limits collection to these pools; empty means every imported pool.
	Pools []string
	Now   func() time.Time
}

func (c *Collector) path(p string) *pathlib.Path {
	return pathlib.NewPath(p, pathlib.PathWithAfero(c.Fs))
}

func (c *Collector) readString(p string) (string, error) {
	b, err := c.path(p).ReadFile()
	return strings.TrimSpace(string(b)), err
}

func (c *Collector) readInt(p string) int {
	s, err := c.readString(p)
	if err != nil {
		return 0
	}
	v, _ := strconv.Atoi(s)
	return v
}

func (c *Collector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Snapshot collects the static configuration and current counters. It fails only if ZFS itself
// can't be queried; anything else missing is noted in Snapshot.Warnings.
func (c *Collector) Snapshot(ctx context.Context) (*Snapshot, error) {
	l := logutil.FromCtx(ctx)
	snap := &Snapshot{CollectedAt: c.now(), ModuleParams: map[string]string{}, Sysctls: map[string]string{}}
	warn := func(format string, err error) {
		msg := errors.Wrap(err, format).Error()
		l.Warn("Collection incomplete", zap.String("detail", msg))
		snap.Warnings = append(snap.Warnings, msg)
	}

	c.collectHost(ctx, snap, warn)

	if entries, err := c.path("/sys/module/zfs/parameters").ReadDir(); err != nil {
		warn("reading ZFS module parameters", err)
	} else {
		for _, e := range entries {
			if v, err := c.readString(e.String()); err == nil {
				snap.ModuleParams[e.Name()] = v
			}
		}
	}
	for _, key := range SysctlKeys {
		if v, err := c.readString("/proc/sys/" + strings.ReplaceAll(key, ".", "/")); err == nil {
			snap.Sysctls[key] = v
		}
	}
	if arc, err := c.kstat("/proc/spl/kstat/zfs/arcstats"); err != nil {
		warn("reading arcstats", err)
	} else {
		snap.ARC = arc
	}

	names := c.Pools
	if len(names) == 0 {
		out, err := c.Runner.Run(ctx, "zpool", "list", "-H", "-o", "name")
		if err != nil {
			return nil, errors.Wrap(err, "listing pools")
		}
		names = strings.Fields(string(out))
	}
	for _, name := range names {
		pool, err := c.collectPool(ctx, name, warn)
		if err != nil {
			return nil, errors.Wrapf(err, "pool %s", name)
		}
		snap.Pools = append(snap.Pools, pool)
	}
	return snap, nil
}

func (c *Collector) kstat(p string) (map[string]uint64, error) {
	b, err := c.path(p).ReadFile()
	if err != nil {
		return nil, err
	}
	return zfsparse.ParseKstat(b)
}

func (c *Collector) collectHost(ctx context.Context, snap *Snapshot, warn func(string, error)) {
	h := &snap.Host
	h.Hostname, _ = c.readString("/proc/sys/kernel/hostname")
	h.KernelRelease, _ = c.readString("/proc/sys/kernel/osrelease")
	h.ZFSVersion, _ = c.readString("/sys/module/zfs/version")
	h.Cmdline, _ = c.readString("/proc/cmdline")
	if mem, err := c.meminfo(); err != nil {
		warn("reading /proc/meminfo", err)
	} else {
		h.MemTotalBytes = mem["MemTotal"]
	}
	if cpus, err := c.path("/sys/devices/system/cpu").ReadDir(); err == nil {
		h.CPUGovernors = map[string]int{}
		for _, cpu := range cpus {
			name := cpu.Name()
			if !strings.HasPrefix(name, "cpu") || strings.TrimLeft(name[3:], "0123456789") != "" || len(name) == 3 {
				continue
			}
			h.CPUs++
			if gov, err := c.readString(cpu.Join("cpufreq", "scaling_governor").String()); err == nil {
				h.CPUGovernors[gov]++
			}
		}
	}
	if thp, err := c.readString("/sys/kernel/mm/transparent_hugepage/enabled"); err == nil {
		h.TransparentHugepage = activeChoice(thp)
	}
	if h.KernelRelease != "" {
		if cfg, err := c.path("/boot/config-" + h.KernelRelease).ReadFile(); err == nil {
			on := strings.Contains(string(cfg), "\nCONFIG_INIT_ON_ALLOC_DEFAULT_ON=y")
			h.InitOnAllocDefault = &on
		}
	}
	_ = ctx
}

func (c *Collector) meminfo() (map[string]uint64, error) {
	b, err := c.path("/proc/meminfo").ReadFile()
	if err != nil {
		return nil, err
	}
	mem := map[string]uint64{}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		if len(fields) == 3 && fields[2] == "kB" {
			v *= 1024
		}
		mem[strings.TrimSuffix(fields[0], ":")] = v
	}
	return mem, nil
}

// activeChoice returns the bracketed choice of a sysfs selector such as "always [madvise] never".
func activeChoice(s string) string {
	for _, f := range strings.Fields(s) {
		if strings.HasPrefix(f, "[") && strings.HasSuffix(f, "]") {
			return strings.Trim(f, "[]")
		}
	}
	return s
}

func (c *Collector) collectPool(ctx context.Context, name string, warn func(string, error)) (*Pool, error) {
	pool := &Pool{Name: name, Devices: map[string]*BlockDevice{}}

	out, err := c.Runner.Run(ctx, "zpool", "get", "-Hp", "all", name)
	if err != nil {
		return nil, err
	}
	props, err := zfsparse.ParseProperties(out)
	if err != nil {
		return nil, err
	}
	pool.Props = props[name]

	out, err = c.Runner.Run(ctx, "zpool", "status", "-P", "-p", name)
	if err != nil {
		return nil, err
	}
	statuses, err := zfsparse.ParseStatus(out)
	if err != nil {
		return nil, err
	}
	if len(statuses) != 1 {
		return nil, errors.Errorf("zpool status: expected 1 pool, got %d", len(statuses))
	}
	pool.Status = statuses[0]

	out, err = c.Runner.Run(ctx, "zfs", "get", "-Hp", "-r", "-t", "filesystem,volume",
		"-o", "name,property,value,source", strings.Join(DatasetProperties, ","), name)
	if err != nil {
		return nil, err
	}
	datasets, err := zfsparse.ParseProperties(out)
	if err != nil {
		return nil, err
	}
	pool.Datasets = datasets

	if out, err := c.Runner.Run(ctx, "zfs", "list", "-H", "-t", "snapshot", "-o", "name", "-r", name); err != nil {
		warn("counting snapshots of "+name, err)
	} else {
		pool.SnapshotCount = strings.Count(string(out), "\n")
	}

	if out, err := c.Runner.Run(ctx, "zpool", "status", "-D", name); err != nil {
		warn("reading dedup table of "+name, err)
	} else if entries, size, ok := zfsparse.ParseDDTSummary(out); ok {
		pool.DDTEntries, pool.DDTInCoreSize = entries, size
	}

	if out, err := c.Runner.Run(ctx, "zdb", "-C", name); err != nil {
		warn("reading vdev ashift with zdb -C "+name+" (zdb needs root; the ashift rule is skipped)", err)
	} else {
		pool.TopVdevs = zfsparse.ParseZdbConfig(out)
	}

	if out, err := c.Runner.Run(ctx, "zpool", "list", "-v", "-Hp", "-P", name); err != nil {
		warn("reading vdev usage of "+name, err)
	} else {
		pool.TopVdevUsage = parseVdevUsage(out, pool.Status)
	}

	for _, leaf := range pool.Status.AllLeaves() {
		if !strings.HasPrefix(leaf.Name, "/dev/") {
			continue // file vdevs, or a device that is missing
		}
		dev, err := c.blockDevice(leaf.Name)
		if err != nil {
			warn("inspecting block device "+leaf.Name, err)
			continue
		}
		pool.Devices[leaf.Name] = dev
	}
	return pool, nil
}

// parseVdevUsage reads the top-level vdev lines of `zpool list -v -Hp -P`. With -H the tree's
// indentation is lost, so top-level vdevs are recognised by name from zpool status.
func parseVdevUsage(out []byte, status *zfsparse.PoolStatus) map[string]VdevUsage {
	top := map[string]string{}
	for _, v := range status.TopLevel {
		top[v.Name] = v.Class
	}
	usage := map[string]VdevUsage{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 8 {
			continue
		}
		class, ok := top[strings.TrimSpace(f[0])]
		if !ok {
			continue
		}
		size, _ := strconv.ParseUint(f[1], 10, 64)
		alloc, _ := strconv.ParseUint(f[2], 10, 64)
		frag, err := strconv.Atoi(strings.TrimSuffix(f[6], "%"))
		if err != nil {
			frag = -1
		}
		usage[strings.TrimSpace(f[0])] = VdevUsage{Class: class, Size: size, Alloc: alloc, Frag: frag}
	}
	return usage
}

func (c *Collector) resolve(path string) (string, error) {
	if c.ResolveDevice != nil {
		return c.ResolveDevice(path)
	}
	return filepath.EvalSymlinks(path)
}

// blockDevice describes the block device at path (a partition or whole disk).
func (c *Collector) blockDevice(path string) (*BlockDevice, error) {
	real, err := c.resolve(path)
	if err != nil {
		return nil, err
	}
	kname := filepath.Base(real)
	dev := &BlockDevice{Path: path, KernelName: kname, Disk: kname}
	if exists, _ := c.path("/sys/class/block/" + kname + "/partition").Exists(); exists {
		dev.IsPartition = true
		disks, err := c.path("/sys/block").ReadDir()
		if err != nil {
			return nil, err
		}
		for _, d := range disks {
			if ok, _ := d.Join(kname).Exists(); ok {
				dev.Disk = d.Name()
				break
			}
		}
	}
	q := "/sys/block/" + dev.Disk + "/queue/"
	if ok, _ := c.path(q).Exists(); !ok {
		return nil, errors.Errorf("no queue directory %s", q)
	}
	dev.Rotational = c.readInt(q+"rotational") == 1
	if sched, err := c.readString(q + "scheduler"); err == nil {
		dev.Scheduler = activeChoice(sched)
		for _, s := range strings.Fields(sched) {
			dev.Schedulers = append(dev.Schedulers, strings.Trim(s, "[]"))
		}
		sort.Strings(dev.Schedulers)
	}
	dev.LogicalBlockSize = c.readInt(q + "logical_block_size")
	dev.PhysicalBlockSize = c.readInt(q + "physical_block_size")
	dev.MaxSectorsKB = c.readInt(q + "max_sectors_kb")
	dev.MaxHWSectorsKB = c.readInt(q + "max_hw_sectors_kb")
	dev.NrRequests = c.readInt(q + "nr_requests")
	dev.WriteCache, _ = c.readString(q + "write_cache")
	dev.Zoned, _ = c.readString(q + "zoned")
	dev.Discard = c.readInt(q+"discard_max_bytes") > 0
	dev.QueueDepth = c.readInt("/sys/block/" + dev.Disk + "/device/queue_depth")
	dev.Model, _ = c.readString("/sys/block/" + dev.Disk + "/device/model")
	return dev, nil
}
