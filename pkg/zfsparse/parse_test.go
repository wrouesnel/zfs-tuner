package zfsparse_test

import (
	"os"
	"strings"
	"testing"

	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseProperties(t *testing.T) {
	out := "tank\tcompression\tlz4\tlocal\ntank/a\tcompression\tlz4\tinherited from tank\ntank/a\tatime\ton\tdefault\n"
	table, err := zfsparse.ParseProperties([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if !table["tank"]["compression"].IsLocal() {
		t.Error("tank compression should be local")
	}
	if !table["tank/a"]["compression"].IsInherited() {
		t.Error("tank/a compression should be inherited")
	}
	if got := table["tank/a"]["atime"]; got.Value != "on" || got.IsLocal() || got.IsInherited() {
		t.Errorf("tank/a atime: %+v", got)
	}
	if _, err := zfsparse.ParseProperties([]byte("bad line\n")); err == nil {
		t.Error("expected an error for a malformed line")
	}
}

func TestParseKstat(t *testing.T) {
	stats, err := zfsparse.ParseKstat(readFixture(t, "arcstats.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"hits", "misses", "size", "c_max", "demand_data_hits"} {
		if _, ok := stats[k]; !ok {
			t.Errorf("missing %s", k)
		}
	}
	if _, err := zfsparse.ParseKstat([]byte("nonsense")); err == nil {
		t.Error("expected an error for a non-kstat file")
	}
}

func TestParseTxgs(t *testing.T) {
	txgs, err := zfsparse.ParseTxgs(readFixture(t, "txgs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(txgs) == 0 {
		t.Fatal("no committed txgs parsed")
	}
	for _, x := range txgs {
		if x.State != "C" || x.Txg == 0 || x.SyncNs == 0 {
			t.Errorf("bad txg %+v", x)
		}
	}
}

func TestParseStatus(t *testing.T) {
	pools, err := zfsparse.ParseStatus(readFixture(t, "status-tank.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pools) != 2 {
		t.Fatalf("got %d pools, want 2", len(pools))
	}
	tank := pools[0]
	if tank.Name != "tank" || tank.State != "DEGRADED" {
		t.Errorf("tank: %s %s", tank.Name, tank.State)
	}
	if !tank.ScanInProgress() || !strings.Contains(tank.Scan, "15.00% done") {
		t.Errorf("scan not parsed across lines: %q", tank.Scan)
	}
	if !strings.Contains(tank.Status, "degraded state") {
		t.Errorf("status not joined: %q", tank.Status)
	}
	var classes []string
	for _, v := range tank.TopLevel {
		classes = append(classes, v.Name+":"+v.Class)
	}
	want := "raidz2-0:normal mirror-1:normal mirror-2:special /dev/nvme0n1p2:logs /dev/nvme1n1p2:cache /dev/disk/by-id/ata-G-part1:spares"
	if got := strings.Join(classes, " "); got != want {
		t.Errorf("top-level vdevs:\n got %s\nwant %s", got, want)
	}
	raidz := tank.TopLevel[0]
	if raidz.Type() != "raidz2" || len(raidz.Leaves()) != 4 {
		t.Errorf("raidz2-0: type %s, %d leaves", raidz.Type(), len(raidz.Leaves()))
	}
	b := raidz.Children[1]
	if b.Read != 3 || b.Cksum != 12 {
		t.Errorf("error counts of B: %+v", b)
	}
	c := raidz.Children[2].Children[0]
	if c.State != "UNAVAIL" || c.Note != "was /dev/sdc1" {
		t.Errorf("replacing leaf: %+v", c)
	}
	if got := len(tank.AllLeaves()); got != 11 {
		t.Errorf("all leaves: got %d, want 11", got)
	}
	if spare := tank.TopLevel[5]; spare.State != "AVAIL" {
		t.Errorf("spare state: %q", spare.State)
	}
	if pools[1].Name != "small" || len(pools[1].TopLevel) != 1 || pools[1].TopLevel[0].Name != "/tmp/f1" {
		t.Errorf("small pool: %+v", pools[1])
	}
}

func TestParseIostatLatencyWithQueues(t *testing.T) {
	// Two reports from `zpool iostat -vHplqP tank 1 2`: pool row then one leaf. The second
	// report is the one returned.
	row := func(name string, rops, wops, diskR, asyncWActive string) string {
		lat := []string{name, "100", "200", rops, wops, "4096", "8192", "1000000", "2000000", diskR, "500000", "10", "20", "30", "40", "-", "-", "-"}
		q := []string{"0", "1", "0", "0", "0", "0", "5", asyncWActive, "0", "0", "0", "0", "0", "0"}
		return strings.Join(append(lat, q...), "\t")
	}
	out := strings.Join([]string{
		row("tank", "1", "1", "1", "1"),
		row("/dev/sda1", "1", "1", "1", "1"),
		row("tank", "50", "60", "700000", "10"),
		row("/dev/sda1", "50", "60", "700000", "10"),
	}, "\n")
	r, err := zfsparse.ParseIostatLatency([]byte(out), "tank")
	if err != nil {
		t.Fatal(err)
	}
	if len(r) != 2 {
		t.Fatalf("got %d rows, want 2", len(r))
	}
	if r[0].ReadOps != 50 || r[0].DiskReadWait != 700000 || r[0].TotalWriteWait != 2000000 {
		t.Errorf("latency fields: %+v", r[0])
	}
	if r[0].Queues == nil || r[0].Queues.AsyncWriteActive != 10 || r[0].Queues.AsyncWritePending != 5 || r[0].Queues.SyncReadActive != 1 {
		t.Errorf("queue fields: %+v", r[0].Queues)
	}

	// Without -q there are no queue columns.
	noQ := strings.Join(strings.Split(row("tank", "1", "1", "1", "1"), "\t")[:18], "\t")
	r, err = zfsparse.ParseIostatLatency([]byte(noQ), "tank")
	if err != nil || r[0].Queues != nil {
		t.Errorf("without -q: %+v %v", r, err)
	}
}

func TestParseZdbConfig(t *testing.T) {
	vdevs := zfsparse.ParseZdbConfig(readFixture(t, "zdb-tank.txt"))
	if len(vdevs) != 2 {
		t.Fatalf("got %d top-level vdevs, want 2: %+v", len(vdevs), vdevs)
	}
	if vdevs[0].Type != "raidz" || vdevs[0].Ashift != 9 || vdevs[0].IsLog || len(vdevs[0].Paths) != 2 {
		t.Errorf("vdev 0: %+v", vdevs[0])
	}
	if vdevs[1].Ashift != 12 || !vdevs[1].IsLog || vdevs[1].Paths[0] != "/dev/nvme0n1p2" {
		t.Errorf("vdev 1: %+v", vdevs[1])
	}
}

func TestParseDDTSummary(t *testing.T) {
	n, size, ok := zfsparse.ParseDDTSummary([]byte("errors: No known data errors\n\n dedup: DDT entries 123456, size 512B on disk, 320B in core\n"))
	if !ok || n != 123456 || size != 320 {
		t.Errorf("got %d %d %v", n, size, ok)
	}
	if _, _, ok := zfsparse.ParseDDTSummary([]byte(" dedup: no DDT entries\n")); ok {
		t.Error("no DDT should not parse")
	}
}

func TestParseHumanBytes(t *testing.T) {
	for in, want := range map[string]uint64{"512": 512, "320B": 320, "1.5K": 1536, "2.00M": 2 << 20, "1G": 1 << 30} {
		got, err := zfsparse.ParseHumanBytes(in)
		if err != nil || got != want {
			t.Errorf("%s: got %d %v, want %d", in, got, err, want)
		}
	}
}
