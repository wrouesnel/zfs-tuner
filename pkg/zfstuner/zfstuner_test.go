package zfstuner_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/spf13/afero"

	"github.com/wrouesnel/zfs-tuner/pkg/experiment"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/system"
	"github.com/wrouesnel/zfs-tuner/pkg/zfstuner"
)

func TestPlan(t *testing.T) {
	compress := rules.Action{Kind: rules.ZFSSet, Target: "tank", Property: "compression", Value: "lz4", Risk: rules.Safe}
	a := &zfstuner.Analysis{Findings: []rules.Finding{
		{RuleID: "dataset.compression", Actions: []rules.Action{compress}},
		{RuleID: "dataset.sync", Actions: []rules.Action{{Kind: rules.ZFSSet, Target: "tank/db", Property: "sync", Value: "standard", Risk: rules.Review}}},
		{RuleID: "pool.ashift", Actions: []rules.Action{{Kind: rules.Manual, Description: "recreate the vdev"}}},
		{RuleID: "pool.slog", Actions: []rules.Action{{Kind: rules.Manual, Description: "add a SLOG"}, compress}},
	}}
	p := a.Plan(zfstuner.PlanOptions{})
	if len(p.Apply) != 1 || len(p.Skipped) != 3 {
		t.Errorf("safe actions only, each setting once, every manual step listed: %+v", p)
	}
	p = a.Plan(zfstuner.PlanOptions{Rules: []string{"dataset.*"}})
	if len(p.Apply) != 2 {
		t.Errorf("review actions of named rules: %+v", p.Apply)
	}
	p = a.Plan(zfstuner.PlanOptions{Only: []string{"dataset.sync"}, Rules: []string{"dataset.sync"}})
	if len(p.Apply) != 1 || p.Apply[0].Property != "sync" {
		t.Errorf("only: %+v", p.Apply)
	}
}

func TestCheck(t *testing.T) {
	fs := afero.NewMemMapFs()
	for name, v := range map[string]string{"a": "1", "b": "2", "c": "3"} {
		_ = afero.WriteFile(fs, "/sys/module/zfs/parameters/zfs_"+name, []byte(v+"\n"), 0o644)
	}
	h := &zfstuner.Host{Fs: fs, Runner: &system.FakeRunner{Outputs: map[string]string{
		"zfs get -Hp -o value,source recordsize tank": "131072\tdefault\n",
	}}}
	mod := func(name, value, current string) rules.Action {
		return rules.Action{Kind: rules.ModuleParam, Target: "zfs_" + name, Value: value, Current: current}
	}
	checks, err := h.Check(context.Background(), []rules.Action{
		mod("a", "10", "1"), // still as it was
		mod("b", "2", "5"),  // already has the new value
		mod("c", "30", "4"), // changed by something else
		mod("a", "10", ""),  // nothing recorded: can't tell
		{Kind: rules.ZFSSet, Target: "tank", Property: "recordsize", Value: "128K"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []zfstuner.ChangeState{zfstuner.ToApply, zfstuner.AlreadySet, zfstuner.Drifted, zfstuner.ToApply, zfstuner.AlreadySet}
	for i, c := range checks {
		if c.State != want[i] {
			t.Errorf("%d (%s, now %s): %s, want %s", i, c.Action.Target, c.Now, c.State, want[i])
		}
	}
}

// Record the local machine for a minute, report what departs from best practice, and apply
// the safe fixes.
func Example() {
	ctx := context.Background()
	host := zfstuner.Local()
	rec, err := host.Record(ctx, zfstuner.RecordOptions{Duration: time.Minute})
	if err != nil {
		panic(err)
	}
	analysis := zfstuner.Analyze(rec, rules.Options{})
	for _, f := range analysis.Findings {
		fmt.Println(f.Severity, f.RuleID, f.Title)
	}
	plan := analysis.Plan(zfstuner.PlanOptions{})
	journal, err := host.Apply(ctx, "tune", plan.Apply, false)
	if err != nil {
		panic(err)
	}
	fmt.Println("undo with:", journal.Path())
}

// Test a tuning the analysis proposed against the running workload, and save the results so
// the winning changes can be applied later.
func ExampleHost_Experimenter() {
	ctx := context.Background()
	host := zfstuner.Local()
	rec, _ := host.Record(ctx, zfstuner.RecordOptions{Duration: 5 * time.Minute})
	analysis := zfstuner.Analyze(rec, rules.Options{})
	runner := host.Experimenter(rec.Snapshot)
	results := host.NewResults()
	for _, trial := range analysis.Trials("queue.*") {
		res, err := runner.Run(ctx, trial, experiment.DefaultOptions())
		if err != nil {
			panic(err)
		}
		results.Results = append(results.Results, res)
	}
	_ = results.Save(host.Fs, "results.json")

	// Later, perhaps after a reboot:
	changes, _ := results.Changes()
	checks, _ := host.Check(ctx, changes)
	var apply []rules.Action
	for _, c := range checks {
		if c.State == zfstuner.ToApply {
			apply = append(apply, c.Action)
		}
	}
	_, _ = host.Apply(ctx, "apply results.json", apply, true)
}
