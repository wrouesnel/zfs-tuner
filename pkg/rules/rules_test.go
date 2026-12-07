package rules_test

import (
	"strings"
	"testing"
	"time"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

const tankStatus = `  pool: tank
 state: ONLINE
config:

	NAME                              STATE     READ WRITE CKSUM
	tank                              ONLINE       0     0     0
	  mirror-0                        ONLINE       0     0     0
	    /dev/disk/by-id/ata-A-part1   ONLINE       0     0     0
	    /dev/disk/by-id/ata-B-part1   ONLINE       0     0     0
	    /dev/disk/by-id/ata-C-part1   ONLINE       0     0     0

errors: No known data errors
`

var leaves = []string{"/dev/disk/by-id/ata-A-part1", "/dev/disk/by-id/ata-B-part1", "/dev/disk/by-id/ata-C-part1"}

func prop(v, src string) zfsparse.Property { return zfsparse.Property{Value: v, Source: src} }

// newSnapshot is a healthy pool of three rotating disks with good settings, for tests to spoil.
func newSnapshot(t *testing.T) *collect.Snapshot {
	t.Helper()
	st, err := zfsparse.ParseStatus([]byte(tankStatus))
	if err != nil {
		t.Fatal(err)
	}
	ds := func(typ string) map[string]zfsparse.Property {
		return map[string]zfsparse.Property{
			"type": prop(typ, "-"), "compression": prop("lz4", "local"), "atime": prop("on", "default"),
			"relatime": prop("on", "local"), "xattr": prop("sa", "local"), "dnodesize": prop("auto", "local"),
			"sync": prop("standard", "default"), "primarycache": prop("all", "default"), "checksum": prop("on", "default"),
			"dedup": prop("off", "default"), "recordsize": prop("131072", "default"), "mountpoint": prop("/tank", "default"),
		}
	}
	devs := map[string]*collect.BlockDevice{}
	for i, l := range leaves {
		devs[l] = &collect.BlockDevice{
			Path: l, KernelName: "sd" + string(rune('a'+i)) + "1", Disk: "sd" + string(rune('a'+i)), IsPartition: true,
			Rotational: true, Scheduler: "none", Schedulers: []string{"bfq", "mq-deadline", "none"},
			PhysicalBlockSize: 4096, LogicalBlockSize: 512, MaxSectorsKB: 1024, MaxHWSectorsKB: 1024, NrRequests: 256, QueueDepth: 32,
			WriteCache: "write back", Discard: false,
		}
	}
	return &collect.Snapshot{
		CollectedAt: time.Unix(0, 0),
		Host:        collect.Host{Hostname: "h", MemTotalBytes: 64 << 30, CPUs: 8, Cmdline: "ro init_on_alloc=0"},
		ModuleParams: map[string]string{
			"zfs_arc_max": "0", "zfs_prefetch_disable": "0", "zfs_vdev_async_write_max_active": "10",
			"zfs_vdev_async_write_min_active": "2", "zfs_vdev_sync_read_max_active": "10", "zfs_vdev_sync_write_max_active": "10",
			"zfs_vdev_async_read_max_active": "3", "zfs_vdev_scrub_max_active": "3", "zfs_vdev_max_active": "1000",
			"zfs_dirty_data_max": "4294967296", "zfs_dirty_data_max_max": "17179869184",
			"zfs_vdev_async_write_active_min_dirty_percent": "30", "zfs_vdev_aggregation_limit": "1048576",
		},
		Sysctls: map[string]string{"vm.zone_reclaim_mode": "0", "vm.swappiness": "60", "vm.min_free_kbytes": "67584"},
		ARC:     map[string]uint64{"size": 30 << 30, "c_max": 32 << 30, "demand_data_hits": 990, "demand_data_misses": 10},
		Pools: []*collect.Pool{{
			Name:   "tank",
			Props:  map[string]zfsparse.Property{"capacity": prop("40", "-"), "fragmentation": prop("10", "-"), "autotrim": prop("off", "default"), "dedupratio": prop("1.00", "-")},
			Status: st[0],
			Datasets: map[string]map[string]zfsparse.Property{
				"tank": ds("filesystem"), "tank/a": ds("filesystem"), "tank/a/b": ds("filesystem"),
			},
			Devices:  devs,
			TopVdevs: []zfsparse.ZdbVdev{{ID: 0, Type: "mirror", Ashift: 12, Paths: leaves}},
		}},
	}
}

func ids(findings []rules.Finding) map[string]rules.Finding {
	out := map[string]rules.Finding{}
	for _, f := range findings {
		out[f.RuleID+"|"+f.Subject] = f
	}
	return out
}

func find(t *testing.T, findings []rules.Finding, rule, subject string) rules.Finding {
	t.Helper()
	f, ok := ids(findings)[rule+"|"+subject]
	if !ok {
		var got []string
		for k := range ids(findings) {
			got = append(got, k)
		}
		t.Fatalf("no %s finding for %s; got %v", rule, subject, got)
	}
	return f
}

func TestHealthySystemHasNoWarnings(t *testing.T) {
	for _, f := range rules.Analyze(newSnapshot(t), nil, rules.Options{}) {
		if f.Severity >= rules.Warning {
			t.Errorf("unexpected %s finding %s: %s", f.Severity, f.RuleID, f.Title)
		}
	}
}

func TestPropertyFixCoversInheritingDatasets(t *testing.T) {
	snap := newSnapshot(t)
	p := snap.Pools[0]
	// compression off by default on the root and its child: one fix on the root covers both.
	p.Datasets["tank"]["compression"] = prop("off", "default")
	p.Datasets["tank/a"]["compression"] = prop("off", "default")
	// tank/a/b sets it locally off: it needs its own fix.
	p.Datasets["tank/a/b"]["compression"] = prop("off", "local")
	f := find(t, rules.Analyze(snap, nil, rules.Options{}), "dataset.compression", "tank")
	var targets []string
	for _, a := range f.Actions {
		if a.Kind != rules.ZFSSet || a.Value != "lz4" || a.Risk != rules.Safe {
			t.Errorf("unexpected action %+v", a)
		}
		targets = append(targets, a.Target)
	}
	if got := strings.Join(targets, " "); got != "tank tank/a/b" {
		t.Errorf("fix targets: got %q, want %q", got, "tank tank/a/b")
	}

	// An inherited bad value is fixed at its source only.
	snap = newSnapshot(t)
	p = snap.Pools[0]
	p.Datasets["tank/a"]["sync"] = prop("disabled", "local")
	p.Datasets["tank/a/b"]["sync"] = prop("disabled", "inherited from tank/a")
	f = find(t, rules.Analyze(snap, nil, rules.Options{}), "dataset.sync", "tank")
	if len(f.Actions) != 1 || f.Actions[0].Target != "tank/a" || f.Actions[0].Risk != rules.Review {
		t.Errorf("sync actions: %+v", f.Actions)
	}

	// Excluded datasets are left alone.
	f2 := rules.Analyze(snap, nil, rules.Options{ExcludeDatasets: []string{"tank/a"}})
	if _, ok := ids(f2)["dataset.sync|tank"]; ok {
		t.Error("excluded dataset was flagged")
	}
}

func TestExcludeRules(t *testing.T) {
	snap := newSnapshot(t)
	snap.Pools[0].Props["capacity"] = prop("95", "-")
	if _, ok := ids(rules.Analyze(snap, nil, rules.Options{ExcludeRules: []string{"pool.*"}}))["pool.capacity|tank"]; ok {
		t.Error("excluded rule ran")
	}
	f := find(t, rules.Analyze(snap, nil, rules.Options{}), "pool.capacity", "tank")
	if f.Severity != rules.Critical {
		t.Errorf("95%% full: severity %s", f.Severity)
	}
	if len(f.References) == 0 || !strings.Contains(f.References[0], "free-space") {
		t.Errorf("capacity references: %v", f.References)
	}
}

func TestAshiftTooSmall(t *testing.T) {
	snap := newSnapshot(t)
	snap.Pools[0].TopVdevs[0].Ashift = 9
	f := find(t, rules.Analyze(snap, nil, rules.Options{}), "pool.ashift", "tank/mirror-0")
	if f.Severity != rules.Critical {
		t.Errorf("ashift 9 on 4K disks: %s", f.Severity)
	}
}

func TestBootPoolLeftAlone(t *testing.T) {
	snap := newSnapshot(t)
	p := snap.Pools[0]
	p.Datasets["tank"]["mountpoint"] = prop("/boot", "local")
	p.Datasets["tank"]["dnodesize"] = prop("legacy", "default")
	p.Props["feature@large_dnode"] = prop("enabled", "local")
	p.Props["feature@log_spacemap"] = prop("disabled", "local")
	got := ids(rules.Analyze(snap, nil, rules.Options{}))
	if _, ok := got["dataset.dnodesize|tank"]; ok {
		t.Error("dnodesize=auto proposed on a boot pool")
	}
	if _, ok := got["pool.features|tank"]; ok {
		t.Error("zpool upgrade proposed on a boot pool")
	}
}

func TestSchedulerFixPersistsByID(t *testing.T) {
	snap := newSnapshot(t)
	snap.Pools[0].Devices[leaves[0]].Scheduler = "bfq"
	f := find(t, rules.Analyze(snap, nil, rules.Options{}), "os.io-scheduler", "sda")
	a := f.Actions[0]
	if a.Kind != rules.BlockQueue || a.Target != "sda" || a.Property != "scheduler" || a.Value != "mq-deadline" || a.Risk != rules.Safe {
		t.Errorf("scheduler action: %+v", a)
	}
	if !strings.Contains(a.UdevMatch, "by-id/ata-A*") || strings.Contains(a.UdevMatch, "part1") {
		t.Errorf("udev match should name the disk's by-id link without the partition: %s", a.UdevMatch)
	}
}

// recording builds a recording whose samples carry the given iostat rows for tank. The pool's
// own row and each leaf get the same values.
type sampleSpec struct {
	vdev       zfsparse.IostatLatency
	dirtyDelay uint64 // cumulative
	txgSyncNs  uint64
}

func recording(snap *collect.Snapshot, specs []sampleSpec, perLeaf func(i int, leaf string, v *zfsparse.IostatLatency)) *collect.Recording {
	rec := &collect.Recording{Snapshot: snap, Interval: 5 * time.Second}
	for i, s := range specs {
		sample := collect.Sample{
			Time:  time.Unix(int64(i*5), 0),
			ARC:   map[string]uint64{"demand_data_hits": uint64(1000 * i), "demand_data_misses": uint64(10 * i)},
			DmuTx: map[string]uint64{"dmu_tx_dirty_delay": s.dirtyDelay, "dmu_tx_assigned": uint64(i * 1000)},
			Pools: map[string]*collect.PoolSample{},
		}
		ps := &collect.PoolSample{}
		row := s.vdev
		row.Name = "tank"
		ps.Vdevs = append(ps.Vdevs, row)
		for j, l := range leaves {
			lr := s.vdev
			lr.Name = l
			if perLeaf != nil {
				perLeaf(j, l, &lr)
			}
			ps.Vdevs = append(ps.Vdevs, lr)
		}
		if s.txgSyncNs > 0 {
			ps.Txgs = []zfsparse.Txg{{Txg: uint64(100 + i), State: "C", SyncNs: s.txgSyncNs}}
		}
		sample.Pools["tank"] = ps
		rec.Samples = append(rec.Samples, sample)
	}
	return rec
}

func TestBottleneckIdlePoolProposesNothing(t *testing.T) {
	snap := newSnapshot(t)
	specs := make([]sampleSpec, 6)
	m := metrics.Derive(recording(snap, specs, nil))
	f := find(t, rules.Analyze(snap, m, rules.Options{}), "perf.bottleneck", "tank")
	if !strings.Contains(f.Title, "idle") || len(f.Trials) != 0 {
		t.Errorf("idle pool: %s, %d trials", f.Title, len(f.Trials))
	}
}

func TestBottleneckAsyncWriteQueueWhenThrottled(t *testing.T) {
	snap := newSnapshot(t)
	var specs []sampleSpec
	for i := 0; i < 8; i++ {
		specs = append(specs, sampleSpec{
			vdev: zfsparse.IostatLatency{
				WriteOps: 400, WriteBytes: 400 * 128 << 10, TotalWriteWait: 80e6, DiskWriteWait: 8e6, ASyncQWrite: 72e6,
				Queues: &zfsparse.IostatQueues{AsyncWriteActive: 10, AsyncWritePending: 200},
			},
			dirtyDelay: uint64(i * 50), // 10 delays/s
			txgSyncNs:  6e9,
		})
	}
	m := metrics.Derive(recording(snap, specs, nil))
	findings := rules.Analyze(snap, m, rules.Options{})
	f := find(t, findings, "perf.bottleneck", "tank")
	if !strings.Contains(f.Title, "async_write") || !strings.Contains(f.Title, "write throttle") {
		t.Errorf("title: %s", f.Title)
	}
	byID := map[string]rules.Trial{}
	for _, tr := range f.Trials {
		byID[tr.ID] = tr
	}
	tr, ok := byID["queue.async_write.tank"]
	if !ok {
		t.Fatalf("no async write trial; trials %v", byID)
	}
	if tr.Changes[0].Target != "zfs_vdev_async_write_max_active" || tr.Changes[0].Value != "20" || tr.Changes[0].Current != "10" {
		t.Errorf("trial change: %+v", tr.Changes[0])
	}
	if tr.Objective.Metric != metrics.DirtyDelayPct || tr.Objective.Goal != rules.Lower {
		t.Errorf("objective: %+v", tr.Objective)
	}
	if _, ok := byID["dirty.max.tank"]; !ok {
		t.Error("no dirty data trial")
	}
	find(t, findings, "perf.write-throttle", "tank")
}

func TestAsyncWriteQueueIgnoredWithoutThrottle(t *testing.T) {
	snap := newSnapshot(t)
	var specs []sampleSpec
	for i := 0; i < 8; i++ {
		specs = append(specs, sampleSpec{vdev: zfsparse.IostatLatency{
			WriteOps: 400, WriteBytes: 400 * 128 << 10, TotalWriteWait: 80e6, DiskWriteWait: 8e6, ASyncQWrite: 72e6,
			Queues: &zfsparse.IostatQueues{AsyncWriteActive: 10, AsyncWritePending: 200},
		}})
	}
	m := metrics.Derive(recording(snap, specs, nil))
	f := find(t, rules.Analyze(snap, m, rules.Options{}), "perf.bottleneck", "tank")
	if f.Severity != rules.Info || len(f.Trials) != 0 {
		t.Errorf("async writes waiting for their txg are normal: %s, trials %d", f.Title, len(f.Trials))
	}
}

func TestSlowDeviceOutlier(t *testing.T) {
	snap := newSnapshot(t)
	var specs []sampleSpec
	for i := 0; i < 6; i++ {
		specs = append(specs, sampleSpec{vdev: zfsparse.IostatLatency{ReadOps: 100, DiskReadWait: 8e6, TotalReadWait: 8e6}})
	}
	m := metrics.Derive(recording(snap, specs, func(i int, _ string, v *zfsparse.IostatLatency) {
		if i == 2 {
			v.DiskReadWait = 60e6
		}
	}))
	findings := rules.Analyze(snap, m, rules.Options{})
	f := find(t, findings, "perf.slow-device", leaves[2])
	if !strings.Contains(f.Evidence[0], "60.00ms") {
		t.Errorf("evidence: %v", f.Evidence)
	}
	if _, ok := ids(findings)["perf.slow-device|"+leaves[0]]; ok {
		t.Error("healthy peer flagged as slow")
	}
}
