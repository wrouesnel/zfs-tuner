package experiment_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/experiment"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/system"
	"github.com/wrouesnel/zfs-tuner/pkg/tuner"
)

const param = "/sys/module/zfs/parameters/zfs_vdev_async_write_max_active"

// simFs simulates a system whose write throttle responds to zfs_vdev_async_write_max_active:
// each read of dmu_tx advances the delay counter by delayAt(current value).
type simFs struct {
	afero.Fs
	mu       sync.Mutex
	delays   uint64
	assigned uint64
	delayAt  func(param string) uint64
}

func (s *simFs) Open(name string) (afero.File, error) {
	if name == "/proc/spl/kstat/zfs/dmu_tx" {
		v, _ := afero.ReadFile(s.Fs, param)
		s.mu.Lock()
		s.delays += s.delayAt(strings.TrimSpace(string(v)))
		s.assigned += 100
		content := fmt.Sprintf("18 1 0x01 13 3536 1 1\nname type data\ndmu_tx_dirty_delay 4 %d\ndmu_tx_assigned 4 %d\n", s.delays, s.assigned)
		s.mu.Unlock()
		f, err := afero.TempFile(s.Fs, "/tmp", "dmu_tx")
		if err != nil {
			return nil, err
		}
		_, _ = f.WriteString(content)
		_, _ = f.Seek(0, 0)
		return f, nil
	}
	return s.Fs.Open(name)
}

func (s *simFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	return s.Fs.OpenFile(name, flag, perm)
}

func newRunner(t *testing.T, delayAt func(string) uint64) (*experiment.Runner, *simFs) {
	t.Helper()
	mem := afero.NewMemMapFs()
	_ = mem.MkdirAll("/tmp", 0o755)
	if err := afero.WriteFile(mem, param, []byte("10\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fs := &simFs{Fs: mem, delayAt: delayAt}
	r := &system.FakeRunner{Handler: func(string) (string, error) { return "", fmt.Errorf("not simulated") }}
	return &experiment.Runner{
		Collector: &collect.Collector{Fs: fs, Runner: r},
		Tuner:     &tuner.Tuner{Fs: fs, Runner: r, JournalDir: "/var/lib/zfs-tuner"},
		Snapshot:  &collect.Snapshot{},
		Sleep:     func(context.Context, time.Duration) error { return nil },
	}, fs
}

func trial() rules.Trial {
	return rules.Trial{
		ID:        "t",
		Changes:   []rules.Action{{Kind: rules.ModuleParam, Target: "zfs_vdev_async_write_max_active", Value: "20", Risk: rules.Review}},
		Objective: rules.Objective{Metric: metrics.DirtyDelayPct, Stat: "mean", Goal: rules.Lower},
	}
}

func opts(keep bool) experiment.Options {
	return experiment.Options{Window: time.Second, Interval: time.Second, Settle: time.Millisecond, Rounds: 2, Keep: keep}
}

func paramValue(t *testing.T, fs afero.Fs) string {
	t.Helper()
	b, err := afero.ReadFile(fs, param)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestWinningTrialIsKept(t *testing.T) {
	r, fs := newRunner(t, func(v string) uint64 {
		if v == "20" {
			return 1
		}
		return 10
	})
	res, err := r.Run(context.Background(), trial(), opts(true))
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != experiment.VerdictKeep || !res.Kept {
		t.Fatalf("verdict %s (%s), kept %v; rounds %+v", res.Verdict, res.Reason, res.Kept, res.Rounds)
	}
	if got := paramValue(t, fs); got != "20" {
		t.Errorf("kept trial should leave the change applied: %s", got)
	}
	journals, _ := r.Tuner.Journals()
	last := journals[len(journals)-1]
	if last.Path() != res.KeptJournal || last.Status != tuner.StatusApplied {
		t.Errorf("kept journal: %s %s", last.Path(), last.Status)
	}
}

func TestLosingTrialIsRolledBack(t *testing.T) {
	r, fs := newRunner(t, func(v string) uint64 {
		if v == "20" {
			return 30
		}
		return 10
	})
	tr := trial()
	res, err := r.Run(context.Background(), tr, opts(true))
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Trial.Changes[0].Current; got != "10" {
		t.Errorf("the result should record the value before the experiment, got %q", got)
	}
	if tr.Changes[0].Current != "" {
		t.Error("Run must not change the caller's trial")
	}
	if res.Verdict != experiment.VerdictReject || res.Kept {
		t.Errorf("verdict %s (%s), kept %v", res.Verdict, res.Reason, res.Kept)
	}
	if got := paramValue(t, fs); got != "10" {
		t.Errorf("rejected trial must leave the system as it was: %s", got)
	}
}

func TestInterruptRollsBack(t *testing.T) {
	r, fs := newRunner(t, func(string) uint64 { return 1 })
	ctx, cancel := context.WithCancel(context.Background())
	r.OnPhase = func(_ int, phase string) {
		if phase == "trial" {
			cancel()
		}
	}
	_, err := r.Run(ctx, trial(), opts(true))
	if err == nil {
		t.Fatal("expected the cancellation to be reported")
	}
	if got := paramValue(t, fs); got != "10" {
		t.Errorf("an interrupted trial must be rolled back: %s", got)
	}
}

func TestImprovement(t *testing.T) {
	cases := []struct {
		goal        rules.Goal
		base, trial float64
		want        float64
	}{
		{rules.Lower, 100, 80, 20},
		{rules.Lower, 100, 120, -20},
		{rules.Higher, 100, 120, 20},
		{rules.Higher, 0, 0, 0},
		{rules.Lower, 0, 5, -100},
	}
	for _, c := range cases {
		if got := experiment.Improvement(c.goal, c.base, c.trial); got != c.want {
			t.Errorf("%s %v->%v: got %v, want %v", c.goal, c.base, c.trial, got, c.want)
		}
	}
}

func TestParseObjective(t *testing.T) {
	o, err := experiment.ParseObjective("vdev.total_write_wait_ms{pool=tank,vdev=tank}:p95:lower")
	if err != nil {
		t.Fatal(err)
	}
	if o.Metric != "vdev.total_write_wait_ms" || o.Labels["vdev"] != "tank" || o.Stat != "p95" || o.Goal != rules.Lower {
		t.Errorf("%+v", o)
	}
	o, err = experiment.ParseObjective("arc.demand_hit_ratio_pct:mean:higher")
	if err != nil || o.Metric != "arc.demand_hit_ratio_pct" || o.Goal != rules.Higher || o.Labels != nil {
		t.Errorf("%+v %v", o, err)
	}
	o, err = experiment.ParseObjective("dmu_tx.dirty_delay_per_s")
	if err != nil || o.Stat != "mean" || o.Goal != rules.Lower {
		t.Errorf("defaults: %+v %v", o, err)
	}
	for _, bad := range []string{"x:median", "x:mean:sideways", "{pool=a}", "x{pool}"} {
		if _, err := experiment.ParseObjective(bad); err == nil {
			t.Errorf("%q should not parse", bad)
		}
	}
}

func TestParseChange(t *testing.T) {
	cases := map[string]rules.Action{
		"module:zfs_txg_timeout=10":  {Kind: rules.ModuleParam, Target: "zfs_txg_timeout", Value: "10"},
		"sysctl:vm.swappiness=10":    {Kind: rules.Sysctl, Target: "vm.swappiness", Value: "10"},
		"block:sda/nr_requests=256":  {Kind: rules.BlockQueue, Target: "sda", Property: "nr_requests", Value: "256"},
		"zfs:tank/db/recordsize=16K": {Kind: rules.ZFSSet, Target: "tank/db", Property: "recordsize", Value: "16K"},
		"zpool:tank/autotrim=on":     {Kind: rules.ZpoolSet, Target: "tank", Property: "autotrim", Value: "on"},
	}
	for in, want := range cases {
		got, err := experiment.ParseChange(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if got.Kind != want.Kind || got.Target != want.Target || got.Property != want.Property || got.Value != want.Value {
			t.Errorf("%s: got %+v", in, got)
		}
	}
	for _, bad := range []string{"module", "foo:x=1", "zfs:tank=1", "block:sda=1"} {
		if _, err := experiment.ParseChange(bad); err == nil {
			t.Errorf("%q should not parse", bad)
		}
	}
}
