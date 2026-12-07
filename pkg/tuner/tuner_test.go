package tuner_test

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/afero"

	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/system"
	"github.com/wrouesnel/zfs-tuner/pkg/tuner"
)

// fakeZFS answers zfs get/set/inherit for one property of one dataset.
type fakeZFS struct {
	value, source string
}

func (z *fakeZFS) handle(cmd string) (string, error) {
	switch {
	case strings.HasPrefix(cmd, "zfs get -Hp -o value,source compression tank"):
		return z.value + "\t" + z.source + "\n", nil
	case cmd == "zfs set compression=lz4 tank":
		z.value, z.source = "lz4", "local"
		return "", nil
	case cmd == "zfs inherit compression tank":
		z.value, z.source = "off", "default"
		return "", nil
	}
	return "", nil
}

func setup(t *testing.T) (afero.Fs, *system.FakeRunner, *fakeZFS, *tuner.Tuner) {
	t.Helper()
	fs := afero.NewMemMapFs()
	write := func(p, v string) {
		if err := afero.WriteFile(fs, p, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("/sys/module/zfs/parameters/zfs_vdev_async_write_max_active", "10\n")
	write("/proc/sys/vm/swappiness", "60\n")
	write("/sys/block/sda/queue/scheduler", "mq-deadline [bfq] none\n")
	// An existing sysctl file of ours, to check its old contents are restored.
	write(tuner.SysctlFile, "# Managed by zfs-tuner\nvm.zone_reclaim_mode = 0\n")
	z := &fakeZFS{value: "off", source: "default"}
	r := &system.FakeRunner{Handler: z.handle}
	return fs, r, z, &tuner.Tuner{Fs: fs, Runner: r, JournalDir: "/var/lib/zfs-tuner"}
}

func read(t *testing.T, fs afero.Fs, p string) string {
	t.Helper()
	b, err := afero.ReadFile(fs, p)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func actions() []rules.Action {
	return []rules.Action{
		{Kind: rules.ModuleParam, Target: "zfs_vdev_async_write_max_active", Value: "20", Description: "param"},
		{Kind: rules.Sysctl, Target: "vm.swappiness", Value: "10", Description: "sysctl"},
		{Kind: rules.BlockQueue, Target: "sda", Property: "scheduler", Value: "none", UdevMatch: `KERNEL=="sda"`, Description: "sched"},
		{Kind: rules.ZFSSet, Target: "tank", Property: "compression", Value: "lz4", Description: "zfs"},
		{Kind: rules.Manual, Description: "buy more disks"},
	}
}

func TestApplyPersistRollback(t *testing.T) {
	ctx := context.Background()
	fs, r, z, tn := setup(t)

	j, err := tn.Begin("test", actions())
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Changes) != 4 {
		t.Fatalf("manual actions must not be journaled as changes: %d", len(j.Changes))
	}
	if err := tn.Apply(ctx, j); err != nil {
		t.Fatal(err)
	}
	if err := tn.Persist(ctx, j); err != nil {
		t.Fatal(err)
	}

	if got := read(t, fs, "/sys/module/zfs/parameters/zfs_vdev_async_write_max_active"); got != "20" {
		t.Errorf("module param: %s", got)
	}
	if got := read(t, fs, "/proc/sys/vm/swappiness"); got != "10" {
		t.Errorf("sysctl: %s", got)
	}
	if z.value != "lz4" {
		t.Errorf("zfs property: %s", z.value)
	}
	if j.Changes[2].Previous != "bfq" {
		t.Errorf("previous scheduler should be the active one: %q", j.Changes[2].Previous)
	}
	if got := read(t, fs, tuner.ModprobeFile); !strings.Contains(got, "options zfs zfs_vdev_async_write_max_active=20") {
		t.Errorf("modprobe file: %s", got)
	}
	sysctl := read(t, fs, tuner.SysctlFile)
	if !strings.Contains(sysctl, "vm.swappiness = 10") || !strings.Contains(sysctl, "vm.zone_reclaim_mode = 0") {
		t.Errorf("sysctl file should merge with existing entries: %s", sysctl)
	}
	if got := read(t, fs, tuner.UdevFile); !strings.Contains(got, `ACTION=="add|change", SUBSYSTEM=="block", KERNEL=="sda", ATTR{queue/scheduler}="none"`) {
		t.Errorf("udev file: %s", got)
	}

	// The journal on disk matches, and can be loaded back for rollback.
	all, err := tn.Journals()
	if err != nil || len(all) != 1 || all[0].Status != tuner.StatusApplied {
		t.Fatalf("journals: %+v %v", all, err)
	}
	loaded := all[0]
	if err := tn.Rollback(ctx, loaded); err != nil {
		t.Fatal(err)
	}
	if got := read(t, fs, "/sys/module/zfs/parameters/zfs_vdev_async_write_max_active"); got != "10" {
		t.Errorf("module param after rollback: %s", got)
	}
	if got := read(t, fs, "/proc/sys/vm/swappiness"); got != "60" {
		t.Errorf("sysctl after rollback: %s", got)
	}
	if !r.Called("zfs inherit compression tank") || z.value != "off" {
		t.Errorf("a defaulted zfs property must be restored with zfs inherit; calls %v", r.Calls)
	}
	if ok, _ := afero.Exists(fs, tuner.ModprobeFile); ok {
		t.Error("modprobe file created by the run should be removed")
	}
	if got := read(t, fs, tuner.SysctlFile); got != "# Managed by zfs-tuner\nvm.zone_reclaim_mode = 0" {
		t.Errorf("sysctl file not restored: %q", got)
	}
	again, _ := tn.Journals()
	if again[0].Status != tuner.StatusRolledBack {
		t.Errorf("status after rollback: %s", again[0].Status)
	}
}

func TestApplyStopsAtFailureAndRecordsProgress(t *testing.T) {
	ctx := context.Background()
	_, _, _, tn := setup(t)
	acts := []rules.Action{
		{Kind: rules.Sysctl, Target: "vm.swappiness", Value: "10"},
		{Kind: rules.ModuleParam, Target: "no_such_param", Value: "1"},
	}
	j, err := tn.Begin("test", acts)
	if err != nil {
		t.Fatal(err)
	}
	if err := tn.Apply(ctx, j); err == nil {
		t.Fatal("expected failure for a missing parameter")
	}
	loaded, err := tn.LoadJournal(j.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Changes[0].Applied || loaded.Changes[1].Applied || loaded.Status != tuner.StatusFailed {
		t.Errorf("journal after failure: %+v %+v %s", loaded.Changes[0], loaded.Changes[1], loaded.Status)
	}
	if err := tn.Rollback(ctx, loaded); err != nil {
		t.Fatal(err)
	}
}
