// Package collect gathers what zfs-tuner analyses: a snapshot of the system's ZFS
// configuration, and a time series of counters sampled over a window.
//
// Everything collected is plain data and serialises to JSON, so a recording made on one machine
// can be analysed on another (`zfs-tuner collect` then `zfs-tuner report --input`).
package collect

import (
	"time"

	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

// RecordingFormat identifies the JSON format of a Recording, for compatibility checks.
const RecordingFormat = "zfs-tuner-recording/v1"

// Recording is a snapshot plus the samples taken after it.
type Recording struct {
	Format   string        `json:"format"`
	Version  string        `json:"tool_version"`
	Snapshot *Snapshot     `json:"snapshot"`
	Interval time.Duration `json:"interval_ns"`
	Samples  []Sample      `json:"samples"`
}

// Snapshot is the static configuration and current counters of the system at one instant.
type Snapshot struct {
	CollectedAt  time.Time         `json:"collected_at"`
	Host         Host              `json:"host"`
	ModuleParams map[string]string `json:"module_params"`
	Sysctls      map[string]string `json:"sysctls"`
	ARC          map[string]uint64 `json:"arcstats"`
	Pools        []*Pool           `json:"pools"`
	// Warnings lists what could not be collected, and why. Rules that need it are skipped.
	Warnings []string `json:"warnings,omitempty"`
}

// Host describes the machine.
type Host struct {
	Hostname      string `json:"hostname"`
	KernelRelease string `json:"kernel_release"`
	ZFSVersion    string `json:"zfs_version"`
	MemTotalBytes uint64 `json:"mem_total_bytes"`
	CPUs          int    `json:"cpus"`
	Cmdline       string `json:"cmdline"`
	// InitOnAllocDefault is the kernel's CONFIG_INIT_ON_ALLOC_DEFAULT_ON, if its config was found.
	InitOnAllocDefault *bool `json:"init_on_alloc_default,omitempty"`
	// CPUGovernors maps each cpufreq governor in use to the number of CPUs using it.
	CPUGovernors map[string]int `json:"cpu_governors,omitempty"`
	// TransparentHugepage is the active mode of /sys/kernel/mm/transparent_hugepage/enabled.
	TransparentHugepage string `json:"transparent_hugepage,omitempty"`
}

// Pool is everything collected about one pool.
type Pool struct {
	Name   string                       `json:"name"`
	Props  map[string]zfsparse.Property `json:"props"`
	Status *zfsparse.PoolStatus         `json:"status"`
	// Datasets maps dataset name to its properties (filesystems and volumes only).
	Datasets map[string]map[string]zfsparse.Property `json:"datasets"`
	// TopVdevs is from zdb -C, which gives the real ashift of each top-level vdev. Empty when zdb
	// could not run (it needs root).
	TopVdevs      []zfsparse.ZdbVdev `json:"top_vdevs,omitempty"`
	SnapshotCount int                `json:"snapshot_count"`
	DDTEntries    uint64             `json:"ddt_entries"`
	DDTInCoreSize uint64             `json:"ddt_in_core_bytes_per_entry"`
	// Devices maps each leaf vdev's path, as zpool status names it, to its block device.
	Devices map[string]*BlockDevice `json:"devices"`
	// TopVdevUsage maps top-level vdev name to its allocated and total bytes (zpool list -v).
	TopVdevUsage map[string]VdevUsage `json:"top_vdev_usage,omitempty"`
}

// VdevUsage is the space used on one top-level vdev.
type VdevUsage struct {
	Class string `json:"class"`
	Size  uint64 `json:"size"`
	Alloc uint64 `json:"alloc"`
	Frag  int    `json:"fragmentation"` // -1 if not reported
}

// BlockDevice describes the Linux block device behind a leaf vdev. Queue settings are those of
// the whole disk, since partitions share their disk's queue.
type BlockDevice struct {
	Path              string   `json:"path"`
	KernelName        string   `json:"kernel_name"`
	Disk              string   `json:"disk"`
	IsPartition       bool     `json:"is_partition"`
	Model             string   `json:"model,omitempty"`
	Rotational        bool     `json:"rotational"`
	Scheduler         string   `json:"scheduler"`
	Schedulers        []string `json:"schedulers,omitempty"`
	LogicalBlockSize  int      `json:"logical_block_size"`
	PhysicalBlockSize int      `json:"physical_block_size"`
	MaxSectorsKB      int      `json:"max_sectors_kb"`
	MaxHWSectorsKB    int      `json:"max_hw_sectors_kb"`
	NrRequests        int      `json:"nr_requests"`
	// QueueDepth is the SCSI/SATA device queue depth (NCQ); 0 when not applicable (NVMe, virtio).
	QueueDepth int    `json:"queue_depth,omitempty"`
	WriteCache string `json:"write_cache,omitempty"`
	Zoned      string `json:"zoned,omitempty"`
	Discard    bool   `json:"discard"`
}

// Sample is the counters read at one instant of a recording. Rates come from the differences
// between consecutive samples (see package metrics).
type Sample struct {
	Time  time.Time         `json:"time"`
	ARC   map[string]uint64 `json:"arcstats"`
	DmuTx map[string]uint64 `json:"dmu_tx"`
	ZIL   map[string]uint64 `json:"zil"`
	// CPU is the aggregate line of /proc/stat: user nice system idle iowait irq softirq steal.
	CPU    []uint64          `json:"cpu"`
	VMStat map[string]uint64 `json:"vmstat"`
	// MemAvailable is MemAvailable from /proc/meminfo, in bytes.
	MemAvailable uint64 `json:"mem_available_bytes"`
	// PSI holds the "some" and "full" avg10 pressure of io and memory (e.g. "io.some").
	PSI   map[string]float64     `json:"psi,omitempty"`
	Pools map[string]*PoolSample `json:"pools"`
}

// PoolSample is the per-pool part of a sample.
type PoolSample struct {
	// Vdevs is the latest zpool iostat report: the averages over the interval ending at the sample.
	Vdevs []zfsparse.IostatLatency `json:"vdevs,omitempty"`
	// Txgs are the transaction groups committed since the previous sample.
	Txgs []zfsparse.Txg `json:"txgs,omitempty"`
}

// AllPoolNames returns the names of the snapshot's pools.
func (s *Snapshot) AllPoolNames() []string {
	names := make([]string, 0, len(s.Pools))
	for _, p := range s.Pools {
		names = append(names, p.Name)
	}
	return names
}
