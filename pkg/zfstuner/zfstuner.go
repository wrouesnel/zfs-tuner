// Package zfstuner is zfs-tuner as a library: inspect a machine's ZFS pools, match their
// configuration and behaviour against documented best practice, and apply, test and roll back
// tunings. The zfs-tuner command is built on it.
//
// A typical use records the system for a while, analyses the recording, and applies the safe
// fixes:
//
//	host := zfstuner.Local()
//	rec, err := host.Record(ctx, zfstuner.RecordOptions{Duration: time.Minute})
//	...
//	analysis := zfstuner.Analyze(rec, rules.Options{})
//	for _, f := range analysis.Findings {
//		fmt.Println(f.Severity, f.RuleID, f.Title)
//	}
//	plan := analysis.Plan(zfstuner.PlanOptions{})
//	journal, err := host.Apply(ctx, "tune", plan.Apply, false)
//	...
//	err = host.Tuner().Rollback(ctx, journal) // to undo it
//
// The knowledge zfs-tuner applies lives in the packages this one ties together, which can also
// be used directly:
//
//   - rules: the best practice rules (rules.All), with the documentation each one follows, and
//     the findings, fixes and experiment trials they produce.
//   - collect: snapshots of the configuration and recordings of metrics over time.
//   - metrics: rates, latencies and their summaries, derived from a recording.
//   - tuner: applying changes, persisting them across reboots, journals and rollback.
//   - experiment: A/B testing a tuning against the running workload, and results files.
//   - zfsparse: parsers for zpool, zfs and zdb output and ZFS kstats.
//
// Everything reaches the machine through a Host's Fs and Runner, so a Host can describe
// another machine as well as this one: give it a Runner that runs commands there and an Fs
// that reads its /proc and /sys (afero's sftpfs, for instance), and a ResolveDevice.
package zfstuner

import (
	"context"
	"path"
	"time"

	"github.com/spf13/afero"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/experiment"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/system"
	"github.com/wrouesnel/zfs-tuner/pkg/tuner"
	"github.com/wrouesnel/zfs-tuner/version"
)

// Host is a machine to inspect and tune.
type Host struct {
	// Fs is the machine's filesystem: /proc, /sys and /etc are read and written through it.
	Fs afero.Fs
	// Runner runs zpool, zfs, zdb and sysctl on the machine.
	Runner system.Runner
	// ResolveDevice turns a /dev/disk/by-id path into its /dev/<kernel name> form. Empty:
	// resolve symlinks on the local filesystem, which is only right for the local machine.
	ResolveDevice func(path string) (string, error)
	// JournalDir holds the journals of changes. Empty: tuner.DefaultJournalDir.
	JournalDir string
	// Name names the machine in journals and results. Empty: the machine's hostname.
	Name string
	// Version is recorded in recordings and results. Empty: this module's version.
	Version string
}

// Local is the machine the program runs on.
func Local() *Host {
	return &Host{Fs: afero.NewOsFs(), Runner: system.ExecRunner{}}
}

func (h *Host) version() string {
	if h.Version != "" {
		return h.Version
	}
	return version.Version
}

// Collector returns a collector for the given pools (none: every imported pool).
func (h *Host) Collector(pools ...string) *collect.Collector {
	return &collect.Collector{Fs: h.Fs, Runner: h.Runner, ResolveDevice: h.ResolveDevice, Pools: pools}
}

// Tuner returns the tuner that applies, persists and rolls back changes on the machine.
func (h *Host) Tuner() *tuner.Tuner {
	return &tuner.Tuner{Fs: h.Fs, Runner: h.Runner, JournalDir: h.JournalDir, Host: h.Name}
}

// RecordOptions controls Record.
type RecordOptions struct {
	// Pools to examine; empty means every imported pool.
	Pools []string
	// Duration to sample metrics for. Zero takes only the configuration snapshot, which is
	// enough for the configuration rules but not for the performance ones.
	Duration time.Duration
	// Interval between samples. Zero: 5s.
	Interval time.Duration
	// OnSample, if set, is called after each sample.
	OnSample func(n int, s *collect.Sample)
}

// Record takes a snapshot of the configuration, then samples metrics for opts.Duration.
// Cancelling ctx ends sampling early and returns what was recorded so far.
func (h *Host) Record(ctx context.Context, opts RecordOptions) (*collect.Recording, error) {
	c := h.Collector(opts.Pools...)
	snap, err := c.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if opts.Duration <= 0 {
		return &collect.Recording{Format: collect.RecordingFormat, Version: h.version(), Snapshot: snap}, nil
	}
	if opts.Interval <= 0 {
		opts.Interval = 5 * time.Second
	}
	return c.Record(ctx, snap, h.version(), collect.RecordOptions{
		Duration: opts.Duration, Interval: opts.Interval, OnSample: opts.OnSample,
	})
}

// Analysis is a recording with the rules run against it.
type Analysis struct {
	Recording *collect.Recording
	Metrics   *metrics.Set
	// Findings, most severe first.
	Findings []rules.Finding
}

// Analyze derives metrics from a recording and runs the rules on it.
func Analyze(rec *collect.Recording, opts rules.Options) *Analysis {
	m := metrics.Derive(rec)
	return &Analysis{Recording: rec, Metrics: m, Findings: rules.Analyze(rec.Snapshot, m, opts)}
}

// Trials returns the experiment trials the findings propose. With patterns (IDs or path.Match
// patterns), only those.
func (a *Analysis) Trials(patterns ...string) []rules.Trial {
	var out []rules.Trial
	for _, f := range a.Findings {
		for _, t := range f.Trials {
			if len(patterns) == 0 || Matches(t.ID, patterns) {
				out = append(out, t)
			}
		}
	}
	return out
}

// PlanOptions chooses which fixes a plan applies.
type PlanOptions struct {
	// Rules whose review-risk actions are applied too (IDs or patterns such as "dataset.*").
	// Safe actions are always applied; manual ones never are.
	Rules []string
	// Only limits the plan to the actions of these rules (IDs or patterns).
	Only []string
}

// Plan is the fixes to apply, and those left for a person to decide or carry out.
type Plan struct {
	Apply   []rules.Action
	Skipped []rules.Action
}

// Plan chooses the findings' fixes to apply. Each setting is changed at most once.
func (a *Analysis) Plan(opts PlanOptions) Plan {
	var p Plan
	seen := map[string]bool{}
	for _, f := range a.Findings {
		if len(opts.Only) > 0 && !Matches(f.RuleID, opts.Only) {
			continue
		}
		for _, act := range f.Actions {
			key := string(act.Kind) + "|" + act.Target + "|" + act.Property
			if act.Kind == rules.Manual {
				key = "manual|" + act.Description
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			if act.Kind != rules.Manual && (act.Risk == rules.Safe || Matches(f.RuleID, opts.Rules)) {
				p.Apply = append(p.Apply, act)
			} else {
				p.Skipped = append(p.Skipped, act)
			}
		}
	}
	return p
}

// Apply makes the changes, journaled first so they can be rolled back, and with persist also
// writes the settings that don't survive a reboot to zfs-tuner's files under /etc. The journal
// is returned even when applying stops partway, so what was applied can be rolled back.
func (h *Host) Apply(ctx context.Context, reason string, actions []rules.Action, persist bool) (*tuner.Journal, error) {
	tn := h.Tuner()
	j, err := tn.Begin(reason, actions)
	if err != nil {
		return nil, err
	}
	if err := tn.Apply(ctx, j); err != nil {
		return j, err
	}
	if persist {
		if err := tn.Persist(ctx, j); err != nil {
			return j, err
		}
	}
	return j, nil
}

// Experimenter returns a runner for experiments on the pools of snap.
func (h *Host) Experimenter(snap *collect.Snapshot) *experiment.Runner {
	return &experiment.Runner{
		Collector: h.Collector(snap.AllPoolNames()...), Tuner: h.Tuner(), Snapshot: snap, Version: h.version(),
	}
}

// NewResults starts a results file for experiments on this machine.
func (h *Host) NewResults() *experiment.Results {
	return experiment.NewResults(h.Tuner().HostName(), h.version(), time.Now())
}

// ChangeState is how a setting compares with a change to it.
type ChangeState string

// Change states.
const (
	// ToApply: the setting is still what it was when the change was decided on.
	ToApply ChangeState = "to-apply"
	// AlreadySet: the setting already has the change's value.
	AlreadySet ChangeState = "already-set"
	// Drifted: the setting is neither the value it had when the change was decided on, nor
	// the change's value. Something else has changed it since.
	Drifted ChangeState = "drifted"
)

// ChangeCheck is a change compared with the live setting.
type ChangeCheck struct {
	Action rules.Action
	// Now is the setting's current value.
	Now   string
	State ChangeState
}

// Check compares each change with its setting on the machine now. A change whose Current is
// empty (nothing recorded about what it replaces) is never Drifted.
func (h *Host) Check(ctx context.Context, actions []rules.Action) ([]ChangeCheck, error) {
	tn := h.Tuner()
	out := make([]ChangeCheck, 0, len(actions))
	for _, a := range actions {
		now, _, err := tn.Read(ctx, a)
		if err != nil {
			return nil, err
		}
		c := ChangeCheck{Action: a, Now: now, State: ToApply}
		switch {
		case tuner.SameValue(a, now, a.Value):
			c.State = AlreadySet
		case a.Current != "" && !tuner.SameValue(a, now, a.Current):
			c.State = Drifted
		}
		out = append(out, c)
	}
	return out, nil
}

// Matches reports whether id matches any of the patterns (IDs or path.Match patterns).
func Matches(id string, patterns []string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, id); ok || p == id {
			return true
		}
	}
	return false
}
