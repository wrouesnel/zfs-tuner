package zfsparse

import (
	"strconv"
	"strings"

	"github.com/pkg/errors"
)

// Vdev classes, as zpool status groups them.
const (
	ClassNormal  = "normal"
	ClassLog     = "logs"
	ClassCache   = "cache"
	ClassSpare   = "spares"
	ClassSpecial = "special"
	ClassDedup   = "dedup"
)

// Vdev is one node of a pool's vdev tree from `zpool status -P -p`.
type Vdev struct {
	// Name is the vdev's name: mirror-0, raidz2-1, or a device path for a leaf.
	Name     string  `json:"name"`
	State    string  `json:"state"`
	Read     uint64  `json:"read_errors"`
	Write    uint64  `json:"write_errors"`
	Cksum    uint64  `json:"checksum_errors"`
	Note     string  `json:"note,omitempty"`
	Class    string  `json:"class"`
	Children []*Vdev `json:"children,omitempty"`
}

// IsLeaf reports whether the vdev is a device rather than a grouping vdev.
func (v *Vdev) IsLeaf() bool { return len(v.Children) == 0 }

// Type is the redundancy type of a top-level vdev: mirror, raidz1, raidz2, raidz3, draid, or
// disk for a single device.
func (v *Vdev) Type() string {
	if v.IsLeaf() {
		return "disk"
	}
	for _, t := range []string{"mirror", "raidz3", "raidz2", "raidz1", "raidz", "draid", "replacing", "spare"} {
		if strings.HasPrefix(v.Name, t) {
			if t == "raidz" {
				return "raidz1"
			}
			return t
		}
	}
	return v.Name
}

// Leaves returns the leaf devices beneath the vdev (the vdev itself if it is a leaf).
func (v *Vdev) Leaves() []*Vdev {
	if v.IsLeaf() {
		return []*Vdev{v}
	}
	var leaves []*Vdev
	for _, c := range v.Children {
		leaves = append(leaves, c.Leaves()...)
	}
	return leaves
}

// PoolStatus is one pool from `zpool status`.
type PoolStatus struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Status string `json:"status,omitempty"`
	Action string `json:"action,omitempty"`
	Scan   string `json:"scan,omitempty"`
	Errors string `json:"errors,omitempty"`
	// TopLevel holds the top-level vdevs of every class, in the order zpool status lists them.
	TopLevel []*Vdev `json:"vdevs"`
}

// AllLeaves returns every leaf device of the pool, of every class.
func (p *PoolStatus) AllLeaves() []*Vdev {
	var leaves []*Vdev
	for _, v := range p.TopLevel {
		leaves = append(leaves, v.Leaves()...)
	}
	return leaves
}

// ScanInProgress reports whether a scrub, resilver or rebuild is running.
func (p *PoolStatus) ScanInProgress() bool {
	return strings.Contains(p.Scan, "in progress")
}

var statusSections = map[string]string{
	"logs": ClassLog, "cache": ClassCache, "spares": ClassSpare, "special": ClassSpecial, "dedup": ClassDedup,
}

// ParseStatus parses `zpool status -P -p` for one or more pools.
func ParseStatus(out []byte) ([]*PoolStatus, error) {
	var pools []*PoolStatus
	var cur *PoolStatus
	var field *string // the multi-line header field being read (status/action/scan)
	inConfig := false
	type stackEntry struct {
		depth int
		vdev  *Vdev
	}
	var stack []stackEntry
	class := ClassNormal

	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		if key, value, ok := headerField(line); ok {
			inConfig = false
			field = nil
			switch key {
			case "pool":
				cur = &PoolStatus{Name: value}
				pools = append(pools, cur)
			case "state":
				if cur != nil {
					cur.State = value
				}
			case "status", "action", "scan", "errors":
				if cur == nil {
					continue
				}
				target := map[string]*string{"status": &cur.Status, "action": &cur.Action, "scan": &cur.Scan, "errors": &cur.Errors}[key]
				*target = value
				field = target
			case "config":
				inConfig = true
				stack = nil
				class = ClassNormal
			}
			continue
		}
		if cur == nil || trimmed == "" {
			continue
		}
		if !inConfig {
			if field != nil {
				*field = strings.TrimSpace(*field + " " + trimmed)
			}
			continue
		}
		// Config lines start with a tab; the vdev depth is two spaces per level after it.
		body := strings.TrimPrefix(line, "\t")
		fields := strings.Fields(body)
		if len(fields) == 0 || fields[0] == "NAME" {
			continue
		}
		depth := (len(body) - len(strings.TrimLeft(body, " "))) / 2
		if depth == 0 {
			if c, ok := statusSections[fields[0]]; ok && len(fields) == 1 {
				class = c
				stack = nil
				continue
			}
			if fields[0] == cur.Name {
				stack = nil
				class = ClassNormal
				continue
			}
		}
		vdev := &Vdev{Name: fields[0], Class: class}
		if len(fields) > 1 {
			vdev.State = fields[1]
		}
		if len(fields) >= 5 {
			vdev.Read = parseUintOrZero(fields[2])
			vdev.Write = parseUintOrZero(fields[3])
			vdev.Cksum = parseUintOrZero(fields[4])
			vdev.Note = strings.Join(fields[5:], " ")
		} else if len(fields) > 2 {
			vdev.Note = strings.Join(fields[2:], " ")
		}
		for len(stack) > 0 && stack[len(stack)-1].depth >= depth {
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			cur.TopLevel = append(cur.TopLevel, vdev)
		} else {
			parent := stack[len(stack)-1].vdev
			parent.Children = append(parent.Children, vdev)
		}
		stack = append(stack, stackEntry{depth: depth, vdev: vdev})
	}
	if len(pools) == 0 && strings.TrimSpace(string(out)) != "" && !strings.Contains(string(out), "no pools available") {
		return nil, errors.New("zpool status: no 'pool:' lines in output")
	}
	return pools, nil
}

// headerField matches the "   key: value" lines heading each pool in zpool status.
func headerField(line string) (string, string, bool) {
	if strings.HasPrefix(line, "\t") {
		return "", "", false
	}
	trimmed := strings.TrimLeft(line, " ")
	key, value, found := strings.Cut(trimmed, ":")
	if !found {
		return "", "", false
	}
	switch key {
	case "pool", "state", "status", "action", "scan", "config", "errors", "see", "remove", "checkpoint", "expand":
		return key, strings.TrimSpace(value), true
	}
	return "", "", false
}

// IostatLatency is the average latency of one vdev over a sampling interval from
// `zpool iostat -vHplP <pool> <interval> 2`. Latencies are nanoseconds.
type IostatLatency struct {
	Name           string `json:"name"`
	ReadOps        uint64 `json:"read_ops"`
	WriteOps       uint64 `json:"write_ops"`
	ReadBytes      uint64 `json:"read_bytes"`
	WriteBytes     uint64 `json:"write_bytes"`
	TotalReadWait  uint64 `json:"total_read_wait_ns"`
	TotalWriteWait uint64 `json:"total_write_wait_ns"`
	DiskReadWait   uint64 `json:"disk_read_wait_ns"`
	DiskWriteWait  uint64 `json:"disk_write_wait_ns"`
	SyncQReadWait  uint64 `json:"syncq_read_wait_ns"`
	SyncQWriteWait uint64 `json:"syncq_write_wait_ns"`
	ASyncQRead     uint64 `json:"asyncq_read_wait_ns"`
	ASyncQWrite    uint64 `json:"asyncq_write_wait_ns"`
	// Queues holds the I/O queue depths at the end of the interval (zpool iostat -q), when
	// requested.
	Queues *IostatQueues `json:"queues,omitempty"`
}

// IostatQueues are the pending and active I/Os of each ZFS I/O class on a vdev.
type IostatQueues struct {
	SyncReadPending   uint64 `json:"sync_read_pending"`
	SyncReadActive    uint64 `json:"sync_read_active"`
	SyncWritePending  uint64 `json:"sync_write_pending"`
	SyncWriteActive   uint64 `json:"sync_write_active"`
	AsyncReadPending  uint64 `json:"async_read_pending"`
	AsyncReadActive   uint64 `json:"async_read_active"`
	AsyncWritePending uint64 `json:"async_write_pending"`
	AsyncWriteActive  uint64 `json:"async_write_active"`
	ScrubPending      uint64 `json:"scrub_pending"`
	ScrubActive       uint64 `json:"scrub_active"`
}

// iostatQueueColumns is the number of -q columns: pending and active for syncq_read,
// syncq_write, asyncq_read, asyncq_write, scrubq_read, trimq_write and rebuildq_write.
const iostatQueueColumns = 14

// iostatLatencyColumns is the number of columns -p -l prints: name, alloc, free, 4 for
// operations and bandwidth, 8 for the total/disk/syncq/asyncq waits, then scrub, trim and
// rebuild waits.
const iostatLatencyColumns = 18

// ParseIostatLatency parses the last report of `zpool iostat -vHplP pool interval count`
// (optionally with -q as well, whose queue columns come after the latency ones). The
// first report is the average since import, so the last is the live sample. Reports are told
// apart by the pool's own line, which starts each one.
func ParseIostatLatency(out []byte, pool string) ([]IostatLatency, error) {
	var report []IostatLatency
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(fields) < 15 {
			continue
		}
		if fields[0] == pool {
			report = nil
		}
		num := func(i int) uint64 {
			v, err := strconv.ParseUint(fields[i], 10, 64)
			if err != nil {
				return 0
			}
			return v
		}
		report = append(report, IostatLatency{
			Name:     fields[0],
			ReadOps:  num(3),
			WriteOps: num(4), ReadBytes: num(5), WriteBytes: num(6),
			TotalReadWait: num(7), TotalWriteWait: num(8),
			DiskReadWait: num(9), DiskWriteWait: num(10),
			SyncQReadWait: num(11), SyncQWriteWait: num(12),
			ASyncQRead: num(13), ASyncQWrite: num(14),
			Queues: queues(fields, num),
		})
	}
	if report == nil {
		return nil, errors.Errorf("zpool iostat: no report for pool %s", pool)
	}
	return report, nil
}

// queues reads the -q columns, which are the last iostatQueueColumns of a line that has them.
func queues(fields []string, num func(int) uint64) *IostatQueues {
	if len(fields) < iostatLatencyColumns-1+iostatQueueColumns {
		return nil
	}
	b := len(fields) - iostatQueueColumns
	return &IostatQueues{
		SyncReadPending: num(b), SyncReadActive: num(b + 1),
		SyncWritePending: num(b + 2), SyncWriteActive: num(b + 3),
		AsyncReadPending: num(b + 4), AsyncReadActive: num(b + 5),
		AsyncWritePending: num(b + 6), AsyncWriteActive: num(b + 7),
		ScrubPending: num(b + 8), ScrubActive: num(b + 9),
	}
}
