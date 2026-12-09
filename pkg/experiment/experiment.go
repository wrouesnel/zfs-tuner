// Package experiment tests whether a tuning helps the workload running on the system.
//
// A trial is measured in rounds. Each round records a baseline window with the system as it
// is, applies the trial's changes, waits for them to settle, records a trial window, then rolls
// the changes back. Alternating like this keeps a drifting workload from being mistaken for
// the effect of the change. Afterwards the trial is kept (applied again, journaled) only if its
// objective improved by at least the minimum in most rounds and on average, and no guardrail
// got worse by more than the tolerance; otherwise the system is left as it was.
package experiment

import (
	"context"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/pkg/errors"
	logutil "github.com/wrouesnel/go.logutil"
	"go.uber.org/zap"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/tuner"
)

// Options controls an experiment.
type Options struct {
	// Window is how long each baseline and trial measurement lasts.
	Window time.Duration `yaml:"window"`
	// Interval is the sampling interval within a window.
	Interval time.Duration `yaml:"interval"`
	// Settle is how long to wait after applying or reverting a change before measuring.
	Settle time.Duration `yaml:"settle"`
	// Rounds is the number of baseline/trial pairs.
	Rounds int `yaml:"rounds"`
	// MinImprovementPct is the improvement of the objective needed to keep a change.
	MinImprovementPct float64 `yaml:"min_improvement_pct"`
	// GuardrailTolerancePct is how much worse a guardrail may get before the trial is rejected.
	GuardrailTolerancePct float64 `yaml:"guardrail_tolerance_pct"`
	// Workload, if set, is a shell command run for the duration of every window (e.g. an fio
	// job reproducing the slow workload). Without it the live workload is measured.
	Workload string `yaml:"workload"`
	// Keep applies a winning trial at the end (otherwise the result is only reported).
	Keep bool `yaml:"-"`
	// Persist makes a kept trial survive reboots.
	Persist bool `yaml:"-"`
}

// DefaultOptions are used for anything Options leaves zero.
func DefaultOptions() Options {
	return Options{
		Window: 60 * time.Second, Interval: 5 * time.Second, Settle: 10 * time.Second, Rounds: 3,
		MinImprovementPct: 5, GuardrailTolerancePct: 10,
	}
}

func (o Options) withDefaults() Options {
	d := DefaultOptions()
	if o.Window == 0 {
		o.Window = d.Window
	}
	if o.Interval == 0 {
		o.Interval = d.Interval
	}
	if o.Settle == 0 {
		o.Settle = d.Settle
	}
	if o.Rounds == 0 {
		o.Rounds = d.Rounds
	}
	if o.MinImprovementPct == 0 {
		o.MinImprovementPct = d.MinImprovementPct
	}
	if o.GuardrailTolerancePct == 0 {
		o.GuardrailTolerancePct = d.GuardrailTolerancePct
	}
	return o
}

// Measurement is one statistic measured in a baseline and a trial window.
type Measurement struct {
	Objective rules.Objective `json:"objective"`
	Baseline  float64         `json:"baseline"`
	Trial     float64         `json:"trial"`
	// ImprovementPct is positive when the trial is better, whichever direction that is.
	ImprovementPct float64 `json:"improvement_pct"`
	// Missing is set when either window had no data for the metric.
	Missing bool `json:"missing,omitempty"`
}

// Round is one baseline/trial pair.
type Round struct {
	Objective  Measurement   `json:"objective"`
	Guardrails []Measurement `json:"guardrails,omitempty"`
}

// Verdicts.
const (
	VerdictKeep         = "keep"
	VerdictReject       = "reject"
	VerdictInconclusive = "inconclusive"
)

// Result is the outcome of an experiment.
type Result struct {
	Trial     rules.Trial `json:"trial"`
	Options   Options     `json:"options"`
	StartedAt time.Time   `json:"started_at"`
	EndedAt   time.Time   `json:"ended_at"`
	Rounds    []Round     `json:"rounds"`
	// MeanImprovementPct is the objective's improvement averaged over the rounds.
	MeanImprovementPct float64 `json:"mean_improvement_pct"`
	RoundsImproved     int     `json:"rounds_improved"`
	Verdict            string  `json:"verdict"`
	Reason             string  `json:"reason"`
	// Kept is true if the change was applied at the end; KeptJournal is its journal.
	Kept        bool   `json:"kept"`
	KeptJournal string `json:"kept_journal,omitempty"`
}

// Runner runs experiments.
type Runner struct {
	Collector *collect.Collector
	Tuner     *tuner.Tuner
	Snapshot  *collect.Snapshot
	Version   string
	// Sleep waits between phases; tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
	// OnPhase, if set, is told what the experiment is doing.
	OnPhase func(round int, phase string)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (r *Runner) sleep(ctx context.Context, d time.Duration) error {
	if r.Sleep != nil {
		return r.Sleep(ctx, d)
	}
	return sleepCtx(ctx, d)
}

func (r *Runner) phase(round int, phase string) {
	if r.OnPhase != nil {
		r.OnPhase(round, phase)
	}
}

// Run carries out the experiment. Whatever happens - an error, or ctx being cancelled - the
// trial's changes are rolled back before Run returns, unless it ends with the trial kept.
func (r *Runner) Run(ctx context.Context, trial rules.Trial, opts Options) (res *Result, err error) {
	l := logutil.FromCtx(ctx).With(zap.String("trial", trial.ID))
	opts = opts.withDefaults()
	trial.Changes = append([]rules.Action(nil), trial.Changes...) // filled in below; the caller's stays as it was
	res = &Result{Trial: trial, Options: opts, StartedAt: time.Now()}
	defer func() { res.EndedAt = time.Now() }()
	if len(trial.Changes) == 0 {
		return res, errors.New("trial has no changes")
	}
	for _, c := range trial.Changes {
		if c.Kind == rules.Manual {
			return res, errors.Errorf("trial %s has a manual step, which can't be tested automatically", trial.ID)
		}
	}

	// The cleanup must run even if ctx is cancelled, so it gets a context of its own.
	var open *tuner.Journal
	defer func() {
		if open == nil {
			return
		}
		if rbErr := r.Tuner.Rollback(context.WithoutCancel(ctx), open); rbErr != nil {
			l.Error("Rolling back the trial failed: run zfs-tuner rollback", zap.String("journal", open.Path()), zap.Error(rbErr))
			err = errors.Wrap(rbErr, "rolling back trial")
		}
	}()

	for round := 1; round <= opts.Rounds; round++ {
		r.phase(round, "baseline")
		base, err := r.measure(ctx, opts)
		if err != nil {
			return res, errors.Wrap(err, "measuring baseline")
		}
		r.phase(round, "apply")
		open, err = r.Tuner.Begin(fmt.Sprintf("experiment %s round %d", trial.ID, round), trial.Changes)
		if err != nil {
			return res, err
		}
		if err := r.Tuner.Apply(ctx, open); err != nil {
			return res, err
		}
		if round == 1 {
			// Record what each setting was before the experiment, so applying the result later
			// can tell whether the system has changed since.
			for i, ch := range open.Changes {
				res.Trial.Changes[i].Current, res.Trial.Changes[i].CurrentSource = ch.Previous, ch.PreviousSource
			}
		}
		if err := r.sleep(ctx, opts.Settle); err != nil {
			return res, err
		}
		r.phase(round, "trial")
		tri, err := r.measure(ctx, opts)
		if err != nil {
			return res, errors.Wrap(err, "measuring trial")
		}
		r.phase(round, "revert")
		if err := r.Tuner.Rollback(ctx, open); err != nil {
			return res, err
		}
		open = nil
		round := Round{Objective: compare(trial.Objective, base, tri)}
		for _, g := range trial.Guardrails {
			round.Guardrails = append(round.Guardrails, compare(g, base, tri))
		}
		res.Rounds = append(res.Rounds, round)
		l.Info("Round complete", zap.Float64("baseline", round.Objective.Baseline),
			zap.Float64("trial", round.Objective.Trial), zap.Float64("improvement_pct", round.Objective.ImprovementPct))
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if err := r.sleep(ctx, opts.Settle); err != nil {
			return res, err
		}
	}

	decide(res, opts)
	if res.Verdict == VerdictKeep && opts.Keep {
		r.phase(0, "keep")
		j, err := r.Tuner.Begin("experiment "+trial.ID+" kept", trial.Changes)
		if err != nil {
			return res, err
		}
		if err := r.Tuner.Apply(ctx, j); err != nil {
			open = j
			return res, err
		}
		if opts.Persist {
			if err := r.Tuner.Persist(ctx, j); err != nil {
				return res, err
			}
		}
		res.Kept, res.KeptJournal = true, j.Path()
	}
	return res, nil
}

// measure records one window, running the workload command alongside if there is one.
func (r *Runner) measure(ctx context.Context, opts Options) (*metrics.Set, error) {
	winCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if opts.Workload != "" {
		// Run through the collector's Runner, so the workload runs on the system being measured.
		out, err := r.Collector.Runner.Stream(winCtx, "/bin/sh", "-c", opts.Workload)
		if err != nil {
			return nil, errors.Wrap(err, "starting workload")
		}
		drained := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, out)
			close(drained)
		}()
		defer func() {
			cancel()
			_ = out.Close()
			<-drained
		}()
	}
	rec, err := r.Collector.Record(winCtx, r.Snapshot, r.Version, collect.RecordOptions{Duration: opts.Window, Interval: opts.Interval})
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return metrics.Derive(rec), nil
}

// Stat returns the objective's statistic from a metric set.
func Stat(o rules.Objective, m *metrics.Set) (float64, bool) {
	s, ok := m.Summary(o.Metric, o.Labels)
	if !ok {
		return 0, false
	}
	if o.Stat == "p95" {
		return s.P95, true
	}
	return s.Mean, true
}

func compare(o rules.Objective, base, tri *metrics.Set) Measurement {
	m := Measurement{Objective: o}
	b, ok1 := Stat(o, base)
	t, ok2 := Stat(o, tri)
	m.Baseline, m.Trial = b, t
	if !ok1 || !ok2 {
		m.Missing = true
		return m
	}
	m.ImprovementPct = Improvement(o.Goal, b, t)
	return m
}

// Improvement is how much better trial is than base, in percent of base. Positive is better.
func Improvement(goal rules.Goal, base, trial float64) float64 {
	if base == 0 {
		if trial == 0 {
			return 0
		}
		// From nothing to something: a large change, in whichever direction it is.
		v := 100.0
		if goal == rules.Lower {
			v = -100
		}
		return v
	}
	d := (trial - base) / math.Abs(base) * 100
	if goal == rules.Lower {
		d = -d
	}
	return d
}

func decide(res *Result, opts Options) {
	var sum float64
	n := 0
	for _, r := range res.Rounds {
		if r.Objective.Missing {
			continue
		}
		sum += r.Objective.ImprovementPct
		n++
		if r.Objective.ImprovementPct >= opts.MinImprovementPct {
			res.RoundsImproved++
		}
	}
	if n == 0 {
		res.Verdict, res.Reason = VerdictInconclusive, "the objective metric had no data: is the workload running?"
		return
	}
	res.MeanImprovementPct = sum / float64(n)
	var regressions []string
	for _, r := range res.Rounds {
		for _, g := range r.Guardrails {
			if !g.Missing && g.ImprovementPct < -opts.GuardrailTolerancePct {
				regressions = append(regressions, fmt.Sprintf("%s %s worse by %.1f%%", metrics.Key(g.Objective.Metric, g.Objective.Labels), g.Objective.Stat, -g.ImprovementPct))
			}
		}
	}
	majority := res.RoundsImproved*2 > n
	switch {
	case len(regressions) > 0:
		res.Verdict, res.Reason = VerdictReject, "guardrail regressed: "+strings.Join(dedupe(regressions), "; ")
	case majority && res.MeanImprovementPct >= opts.MinImprovementPct:
		res.Verdict = VerdictKeep
		res.Reason = fmt.Sprintf("objective improved %.1f%% on average, by at least %.0f%% in %d of %d rounds",
			res.MeanImprovementPct, opts.MinImprovementPct, res.RoundsImproved, n)
	case res.MeanImprovementPct <= -opts.MinImprovementPct:
		res.Verdict, res.Reason = VerdictReject, fmt.Sprintf("objective got worse by %.1f%% on average", -res.MeanImprovementPct)
	default:
		res.Verdict = VerdictInconclusive
		res.Reason = fmt.Sprintf("objective changed %.1f%% on average and improved by at least %.0f%% in only %d of %d rounds",
			res.MeanImprovementPct, opts.MinImprovementPct, res.RoundsImproved, n)
	}
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// ParseObjective parses an objective written as metric{label=value,...}:stat:goal, e.g.
// vdev.total_write_wait_ms{pool=tank,vdev=tank}:mean:lower. Stat defaults to mean and goal to
// lower.
func ParseObjective(s string) (rules.Objective, error) {
	o := rules.Objective{Stat: "mean", Goal: rules.Lower}
	var rest string
	if i := strings.Index(s, "{"); i >= 0 {
		j := strings.Index(s, "}")
		if j < i {
			return o, errors.Errorf("objective %q: unbalanced braces", s)
		}
		o.Metric = s[:i]
		o.Labels = map[string]string{}
		for _, kv := range strings.Split(s[i+1:j], ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return o, errors.Errorf("objective %q: label %q is not key=value", s, kv)
			}
			o.Labels[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
		rest = s[j+1:]
	} else {
		o.Metric, rest, _ = strings.Cut(s, ":")
		rest = ":" + rest
		if rest == ":" {
			rest = ""
		}
	}
	parts := strings.Split(strings.TrimPrefix(rest, ":"), ":")
	if len(parts) > 0 && parts[0] != "" {
		o.Stat = parts[0]
	}
	if len(parts) > 1 && parts[1] != "" {
		o.Goal = rules.Goal(parts[1])
	}
	if o.Stat != "mean" && o.Stat != "p95" {
		return o, errors.Errorf("objective %q: stat must be mean or p95", s)
	}
	if o.Goal != rules.Lower && o.Goal != rules.Higher {
		return o, errors.Errorf("objective %q: goal must be lower or higher", s)
	}
	if o.Metric == "" {
		return o, errors.Errorf("objective %q: no metric", s)
	}
	return o, nil
}

// ParseChange parses a change written as kind:target[.property]=value:
//
//	module:zfs_vdev_async_write_max_active=20
//	sysctl:vm.swappiness=10
//	block:sda/scheduler=none
//	zfs:tank/db/recordsize=16K   (the property is the last path element)
//	zpool:tank/autotrim=on
func ParseChange(s string) (rules.Action, error) {
	kind, rest, ok := strings.Cut(s, ":")
	if !ok {
		return rules.Action{}, errors.Errorf("change %q: want kind:target=value", s)
	}
	target, value, ok := strings.Cut(rest, "=")
	if !ok {
		return rules.Action{}, errors.Errorf("change %q: want kind:target=value", s)
	}
	a := rules.Action{Value: value, Risk: rules.Review}
	splitProp := func() error {
		i := strings.LastIndex(target, "/")
		if i <= 0 {
			return errors.Errorf("change %q: want %s:<target>/<property>=value", s, kind)
		}
		a.Target, a.Property = target[:i], target[i+1:]
		return nil
	}
	switch kind {
	case "module":
		a.Kind, a.Target = rules.ModuleParam, target
		a.Description = fmt.Sprintf("echo %s > /sys/module/zfs/parameters/%s", value, target)
	case "sysctl":
		a.Kind, a.Target = rules.Sysctl, target
		a.Description = fmt.Sprintf("sysctl -w %s=%s", target, value)
	case "block":
		a.Kind = rules.BlockQueue
		if err := splitProp(); err != nil {
			return a, err
		}
		a.UdevMatch = fmt.Sprintf(`KERNEL=="%s"`, a.Target)
		a.Description = fmt.Sprintf("echo %s > /sys/block/%s/queue/%s", value, a.Target, a.Property)
	case "zfs":
		a.Kind = rules.ZFSSet
		if err := splitProp(); err != nil {
			return a, err
		}
		a.Description = fmt.Sprintf("zfs set %s=%s %s", a.Property, value, a.Target)
	case "zpool":
		a.Kind = rules.ZpoolSet
		if err := splitProp(); err != nil {
			return a, err
		}
		a.Description = fmt.Sprintf("zpool set %s=%s %s", a.Property, value, a.Target)
	default:
		return a, errors.Errorf("change %q: kind must be module, sysctl, block, zfs or zpool", s)
	}
	return a, nil
}
