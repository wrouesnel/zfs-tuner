package zfs_tuner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/pkg/errors"
	"github.com/spf13/afero"
	"github.com/wrouesnel/ctxstdio"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/experiment"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
	"github.com/wrouesnel/zfs-tuner/pkg/report"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/system"
	"github.com/wrouesnel/zfs-tuner/pkg/tuner"
	"github.com/wrouesnel/zfs-tuner/version"
)

// System is the machine the commands inspect and change.
type System struct {
	Fs            afero.Fs
	Runner        system.Runner
	ResolveDevice func(string) (string, error)
}

// LocalSystem is the machine zfs-tuner runs on. Tests replace it.
//
//nolint:gochecknoglobals
var LocalSystem = func() *System {
	return &System{Fs: afero.NewOsFs(), Runner: system.ExecRunner{}}
}

func (s *System) collector(pools []string) *collect.Collector {
	return &collect.Collector{Fs: s.Fs, Runner: s.Runner, ResolveDevice: s.ResolveDevice, Pools: pools}
}

func (s *System) tuner(cfg *EntrypointConfig) *tuner.Tuner {
	return &tuner.Tuner{Fs: s.Fs, Runner: s.Runner, JournalDir: cfg.JournalDir}
}

// SamplingFlags control a live recording.
type SamplingFlags struct {
	Pool     []string      `help:"Pools to examine (default: all imported pools)"`
	Duration time.Duration `default:"30s"                                         help:"How long to sample metrics for"`
	Interval time.Duration `default:"5s"                                          help:"Sampling interval"`
}

// record takes a snapshot and samples metrics, telling the user on stderr what it's doing.
func (f *SamplingFlags) record(ctx context.Context, sys *System) (*collect.Recording, error) {
	stdErr := ctxstdio.StdErr(ctx)
	c := sys.collector(f.Pool)
	snap, err := c.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if f.Duration <= 0 {
		return &collect.Recording{Format: collect.RecordingFormat, Version: version.Version, Snapshot: snap}, nil
	}
	total := int(f.Duration/f.Interval) + 1
	fmt.Fprintf(stdErr, "Sampling %s for %s every %s (Ctrl-C to stop early)...\n", strings.Join(snap.AllPoolNames(), ", "), f.Duration, f.Interval)
	return c.Record(ctx, snap, version.Version, collect.RecordOptions{
		Duration: f.Duration, Interval: f.Interval,
		OnSample: func(n int, _ *collect.Sample) { fmt.Fprintf(stdErr, "\r  sample %d/%d", n, total) },
	})
}

func loadRecording(sys *System, p string) (*collect.Recording, error) {
	b, err := afero.ReadFile(sys.Fs, p)
	if err != nil {
		return nil, err
	}
	rec := &collect.Recording{}
	if err := json.Unmarshal(b, rec); err != nil {
		return nil, errors.Wrapf(err, "parsing recording %s", p)
	}
	if rec.Format != collect.RecordingFormat || rec.Snapshot == nil {
		return nil, errors.Errorf("%s is not a zfs-tuner recording (format %q)", p, rec.Format)
	}
	return rec, nil
}

// analyse loads or records a recording and runs the rules on it.
func analyse(ctx context.Context, sys *System, cfg *EntrypointConfig, input string, sampling *SamplingFlags) (*collect.Recording, *metrics.Set, []rules.Finding, error) {
	var rec *collect.Recording
	var err error
	if input != "" {
		rec, err = loadRecording(sys, input)
	} else {
		rec, err = sampling.record(ctx, sys)
		fmt.Fprintln(ctxstdio.StdErr(ctx))
	}
	if err != nil {
		return nil, nil, nil, err
	}
	m := metrics.Derive(rec)
	return rec, m, rules.Analyze(rec.Snapshot, m, cfg.Analysis), nil
}

// ReportCmd collects and reports.
type ReportCmd struct {
	SamplingFlags `embed:""`
	Input         string `help:"Analyse a recording made by collect instead of the live system" short:"i"`
	Format        string `default:"text"                                                        enum:"text,json"             help:"Output format (${enum})"`
	MinSeverity   string `default:"info"                                                        enum:"info,warning,critical" help:"Show findings at least this severe (${enum})"`
	AllMetrics    bool   `help:"Show every metric series, including each vdev's"`
	NoMetrics     bool   `help:"Don't show the metrics table"`
}

// Run implements the command.
func (r *ReportCmd) Run(ctx context.Context, cfg *EntrypointConfig, sys *System) error {
	rec, m, findings, err := analyse(ctx, sys, cfg, r.Input, &r.SamplingFlags)
	if err != nil {
		return err
	}
	rep := report.Build(rec.Snapshot, m, findings)
	out := ctxstdio.StdOut(ctx)
	if r.Format == "json" {
		return rep.JSON(out)
	}
	var sev rules.Severity
	_ = sev.UnmarshalText([]byte(r.MinSeverity))
	rep.Text(out, report.TextOptions{MinSeverity: sev, AllMetrics: r.AllMetrics, NoMetrics: r.NoMetrics})
	return nil
}

// CollectCmd records to a file.
type CollectCmd struct {
	SamplingFlags `embed:""`
	Output        string `help:"File to write (default: zfs-tuner-<host>-<time>.json)" short:"o"`
}

// Run implements the command.
func (c *CollectCmd) Run(ctx context.Context, sys *System) error {
	rec, err := c.record(ctx, sys)
	if err != nil {
		return err
	}
	stdErr := ctxstdio.StdErr(ctx)
	fmt.Fprintln(stdErr)
	out := c.Output
	if out == "" {
		out = fmt.Sprintf("zfs-tuner-%s-%s.json", rec.Snapshot.Host.Hostname, rec.Snapshot.CollectedAt.UTC().Format("20060102T150405Z"))
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := afero.WriteFile(sys.Fs, out, b, 0o640); err != nil {
		return err
	}
	fmt.Fprintf(stdErr, "Wrote %d samples to %s\n", len(rec.Samples), out)
	return nil
}

// TuneCmd applies fixes.
type TuneCmd struct {
	SamplingFlags `embed:""`
	Input         string   `help:"Plan from a recording instead of the live system (changes still apply to this system)" short:"i"`
	Rule          []string `help:"Also apply the review-risk actions of these rules (IDs or patterns such as dataset.*)"`
	Only          []string `help:"Apply only the actions of these rules (IDs or patterns)"`
	Apply         bool     `help:"Make the changes (otherwise only show them)"`
	Persist       bool     `help:"Also persist module parameters, sysctls and block settings across reboots"`
}

func matches(id string, patterns []string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, id); ok {
			return true
		}
	}
	return false
}

// Run implements the command.
func (t *TuneCmd) Run(ctx context.Context, cfg *EntrypointConfig, sys *System) error {
	_, _, findings, err := analyse(ctx, sys, cfg, t.Input, &t.SamplingFlags)
	if err != nil {
		return err
	}
	var plan, skipped []rules.Action
	seen := map[string]bool{}
	for _, f := range findings {
		if len(t.Only) > 0 && !matches(f.RuleID, t.Only) {
			continue
		}
		for _, a := range f.Actions {
			key := string(a.Kind) + "|" + a.Target + "|" + a.Property
			if seen[key] {
				continue
			}
			seen[key] = true
			if a.Kind != rules.Manual && (a.Risk == rules.Safe || matches(f.RuleID, t.Rule)) {
				plan = append(plan, a)
			} else {
				skipped = append(skipped, a)
			}
		}
	}
	out := ctxstdio.StdOut(ctx)
	report.Plan(out, plan, skipped)
	if !t.Apply || len(plan) == 0 {
		if len(plan) > 0 {
			fmt.Fprintln(out, "\nDry run: rerun with --apply to make these changes.")
		}
		return nil
	}
	tn := sys.tuner(cfg)
	j, err := tn.Begin("tune", plan)
	if err != nil {
		return err
	}
	applyErr := tn.Apply(ctx, j)
	if applyErr == nil && t.Persist {
		applyErr = tn.Persist(ctx, j)
	}
	fmt.Fprintf(out, "\nJournal: %s\n", j.Path())
	for _, n := range j.Notes {
		fmt.Fprintf(out, "Note: %s\n", n)
	}
	if applyErr != nil {
		return errors.Wrapf(applyErr, "changes stopped partway; undo what was applied with: zfs-tuner rollback --journal %s", j.Path())
	}
	fmt.Fprintf(out, "Applied %d changes. Undo with: zfs-tuner rollback --journal %s\n", len(j.Changes), j.Path())
	return nil
}

// ExperimentCmd runs tuning experiments.
type ExperimentCmd struct {
	SamplingFlags  `embed:""`
	Input          string        `help:"Find trials from a recording rather than a fresh live sample (the experiment itself always runs live)"                                                   short:"i"`
	Trial          []string      `help:"Run the proposed trials with these IDs or patterns (see report); default: list them"`
	All            bool          `help:"Run every proposed trial, one after another"`
	Change         []string      `help:"Run a custom trial with these changes: module:<param>=<v>, sysctl:<key>=<v>, block:<disk>/<attr>=<v>, zfs:<dataset>/<prop>=<v>, zpool:<pool>/<prop>=<v>"`
	Objective      string        `help:"Objective of a custom trial: metric{labels}:mean|p95:lower|higher"`
	Guardrail      []string      `help:"Guardrails of a custom trial, in the same form as --objective"`
	Window         time.Duration `help:"Length of each baseline and trial measurement (default 60s)"`
	Settle         time.Duration `help:"Wait after each change before measuring (default 10s)"`
	Rounds         int           `help:"Baseline/trial pairs per trial (default 3)"`
	MinImprovement float64       `help:"Improvement (percent) needed to keep a change (default 5)"                                                                                               name:"min-improvement"`
	Workload       string        `help:"Shell command to run as the workload during each measurement (default: measure the live workload)"`
	Keep           bool          `help:"Apply trials that win, journaled for rollback"`
	Persist        bool          `help:"Persist kept trials across reboots"`
	Output         string        `help:"Also write the results as JSON to this file"                                                                                                             short:"o"`
}

// Run implements the command.
func (e *ExperimentCmd) Run(ctx context.Context, cfg *EntrypointConfig, sys *System) error {
	out := ctxstdio.StdOut(ctx)
	stdErr := ctxstdio.StdErr(ctx)
	opts := cfg.Experiment
	if e.Window > 0 {
		opts.Window = e.Window
	}
	if e.Settle > 0 {
		opts.Settle = e.Settle
	}
	if e.Rounds > 0 {
		opts.Rounds = e.Rounds
	}
	if e.MinImprovement > 0 {
		opts.MinImprovementPct = e.MinImprovement
	}
	if e.Workload != "" {
		opts.Workload = e.Workload
	}
	opts.Keep, opts.Persist = e.Keep, e.Persist
	if opts.Interval == 0 || opts.Interval > opts.Window/3 {
		opts.Interval = max(time.Second, min(e.Interval, opts.Window/3))
	}

	var trials []rules.Trial
	var snap *collect.Snapshot
	if len(e.Change) > 0 {
		t, err := e.customTrial()
		if err != nil {
			return err
		}
		trials = append(trials, t)
		snap, err = sys.collector(e.Pool).Snapshot(ctx)
		if err != nil {
			return err
		}
	} else {
		rec, _, findings, err := analyse(ctx, sys, cfg, e.Input, &e.SamplingFlags)
		if err != nil {
			return err
		}
		snap = rec.Snapshot
		var proposed []rules.Trial
		for _, f := range findings {
			proposed = append(proposed, f.Trials...)
		}
		if len(e.Trial) == 0 && !e.All {
			listTrials(out, proposed)
			return nil
		}
		for _, t := range proposed {
			if e.All || matches(t.ID, e.Trial) {
				trials = append(trials, t)
			}
		}
		if len(trials) == 0 {
			return errors.Errorf("no proposed trial matches %v (run without --trial to list them)", e.Trial)
		}
	}

	runner := &experiment.Runner{
		Collector: sys.collector(snap.AllPoolNames()), Tuner: sys.tuner(cfg), Snapshot: snap, Version: version.Version,
		OnPhase: func(round int, phase string) {
			if round > 0 {
				fmt.Fprintf(stdErr, "  round %d: %s\n", round, phase)
			} else {
				fmt.Fprintf(stdErr, "  %s\n", phase)
			}
		},
	}
	var results []*experiment.Result
	var runErr error
	for _, t := range trials {
		perTrial := time.Duration(opts.Rounds) * (2*opts.Window + 2*opts.Settle)
		fmt.Fprintf(stdErr, "Running trial %s (about %s)...\n", t.ID, perTrial.Round(time.Second))
		res, err := runner.Run(ctx, t, opts)
		results = append(results, res)
		if ctx.Err() != nil {
			fmt.Fprintf(out, "Trial %s interrupted: its changes were rolled back.\n", t.ID)
			runErr = errors.New("interrupted")
			break
		}
		report.Experiment(out, res)
		fmt.Fprintln(out)
		if err != nil {
			runErr = errors.Wrapf(err, "trial %s", t.ID)
			break
		}
	}
	if e.Output != "" {
		b, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			return err
		}
		if err := afero.WriteFile(sys.Fs, e.Output, b, 0o640); err != nil {
			return err
		}
	}
	return runErr
}

func (e *ExperimentCmd) customTrial() (rules.Trial, error) {
	t := rules.Trial{ID: "custom", Hypothesis: "Custom trial: " + strings.Join(e.Change, ", ")}
	for _, c := range e.Change {
		a, err := experiment.ParseChange(c)
		if err != nil {
			return t, err
		}
		t.Changes = append(t.Changes, a)
	}
	if e.Objective == "" {
		return t, errors.New("a custom trial needs --objective")
	}
	o, err := experiment.ParseObjective(e.Objective)
	if err != nil {
		return t, err
	}
	t.Objective = o
	for _, g := range e.Guardrail {
		o, err := experiment.ParseObjective(g)
		if err != nil {
			return t, err
		}
		t.Guardrails = append(t.Guardrails, o)
	}
	return t, nil
}

func listTrials(w io.Writer, trials []rules.Trial) {
	if len(trials) == 0 {
		fmt.Fprintln(w, "No trials proposed: no I/O bottleneck with a tuning to test was found in this sample.")
		fmt.Fprintln(w, "Sample while the slow workload runs (--duration), or run a custom trial with --change and --objective.")
		return
	}
	fmt.Fprintln(w, "Proposed trials (run with --trial <id>, or --all):")
	for _, t := range trials {
		fmt.Fprintf(w, "\n  %s\n    %s\n", t.ID, t.Hypothesis)
		for _, c := range t.Changes {
			fmt.Fprintf(w, "    change: %s (now %s)\n", c.Description, c.Current)
		}
		fmt.Fprintf(w, "    objective: %s %s, %s is better\n", t.Objective.Stat, metrics.Key(t.Objective.Metric, t.Objective.Labels), t.Objective.Goal)
	}
}

// RollbackCmd undoes journaled changes.
type RollbackCmd struct {
	Journal string `help:"Journal file to roll back (default: the newest one still applied)"`
	All     bool   `help:"Roll back every journal still applied, newest first"`
}

// Run implements the command.
func (r *RollbackCmd) Run(ctx context.Context, cfg *EntrypointConfig, sys *System) error {
	tn := sys.tuner(cfg)
	out := ctxstdio.StdOut(ctx)
	var targets []*tuner.Journal
	if r.Journal != "" {
		j, err := tn.LoadJournal(r.Journal)
		if err != nil {
			return err
		}
		targets = append(targets, j)
	} else {
		all, err := tn.Journals()
		if err != nil {
			return err
		}
		for i := len(all) - 1; i >= 0; i-- {
			if all[i].Status != tuner.StatusRolledBack && anyApplied(all[i]) {
				targets = append(targets, all[i])
				if !r.All {
					break
				}
			}
		}
	}
	if len(targets) == 0 {
		fmt.Fprintln(out, "Nothing to roll back.")
		return nil
	}
	for _, j := range targets {
		fmt.Fprintf(out, "Rolling back %s (%s, %s)\n", j.Path(), j.Reason, j.CreatedAt.Format(time.RFC3339))
		err := tn.Rollback(ctx, j)
		for _, ch := range j.Changes {
			if ch.Applied {
				state := "restored"
				if !ch.RolledBack {
					state = "NOT restored"
				}
				fmt.Fprintf(out, "  %s: %s -> %s\n", state, ch.Action.Description, orDash(ch.Previous))
			}
		}
		for _, f := range j.Files {
			fmt.Fprintf(out, "  restored file %s\n", f.Path)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func anyApplied(j *tuner.Journal) bool {
	for _, ch := range j.Changes {
		if ch.Applied && !ch.RolledBack {
			return true
		}
	}
	return false
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// HistoryCmd lists journals.
type HistoryCmd struct{}

// Run implements the command.
func (h *HistoryCmd) Run(ctx context.Context, cfg *EntrypointConfig, sys *System) error {
	all, err := sys.tuner(cfg).Journals()
	if err != nil {
		return err
	}
	out := ctxstdio.StdOut(ctx)
	if len(all) == 0 {
		fmt.Fprintf(out, "No journals in %s\n", cfg.JournalDir)
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "created\tstatus\tchanges\treason\tjournal")
	for _, j := range all {
		n := 0
		for _, ch := range j.Changes {
			if ch.Applied {
				n++
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", j.CreatedAt.Format(time.RFC3339), j.Status, n, j.Reason, j.Path())
	}
	return tw.Flush()
}

// RulesCmd lists the rules.
type RulesCmd struct{}

// Run implements the command.
func (r *RulesCmd) Run(ctx context.Context) error {
	out := ctxstdio.StdOut(ctx)
	for _, rule := range rules.All() {
		fmt.Fprintf(out, "%s (%s)\n  %s\n", rule.ID, rule.Category, rule.Summary)
		for _, ref := range rule.References {
			fmt.Fprintf(out, "  see %s\n", ref)
		}
	}
	return nil
}
