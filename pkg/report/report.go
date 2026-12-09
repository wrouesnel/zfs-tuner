// Package report renders analyses for people (text) and programs (JSON).
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/experiment"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
)

// Report is a full analysis.
type Report struct {
	Host      collect.Host               `json:"host"`
	Pools     []string                   `json:"pools"`
	Collected time.Time                  `json:"collected_at"`
	Window    time.Duration              `json:"window_ns"`
	Samples   int                        `json:"samples"`
	Warnings  []string                   `json:"collection_warnings,omitempty"`
	Findings  []rules.Finding            `json:"findings"`
	Metrics   map[string]metrics.Summary `json:"metrics"`
}

// Build assembles a report.
func Build(snap *collect.Snapshot, m *metrics.Set, findings []rules.Finding) *Report {
	r := &Report{
		Host: snap.Host, Pools: snap.AllPoolNames(), Collected: snap.CollectedAt, Warnings: snap.Warnings,
		Findings: findings, Metrics: map[string]metrics.Summary{},
	}
	if m != nil {
		r.Window, r.Samples = m.Duration(), m.Samples
		for _, k := range m.Keys() {
			r.Metrics[k] = m.Series[k].Summarize()
		}
	}
	return r
}

// JSON writes the report as indented JSON.
func (r *Report) JSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// TextOptions controls the text rendering.
type TextOptions struct {
	MinSeverity rules.Severity
	// AllMetrics shows every series rather than the overview.
	AllMetrics bool
	// NoMetrics hides the metrics table.
	NoMetrics bool
}

var sevMark = map[rules.Severity]string{rules.Critical: "CRIT", rules.Warning: "WARN", rules.Info: "INFO"} //nolint:gochecknoglobals

// Text writes the report for a terminal.
func (r *Report) Text(w io.Writer, opts TextOptions) {
	fmt.Fprintf(w, "zfs-tuner report for %s (%s, ZFS %s, %s RAM, %d CPUs)\n", r.Host.Hostname, r.Host.KernelRelease,
		r.Host.ZFSVersion, metrics.HumanBytes(float64(r.Host.MemTotalBytes)), r.Host.CPUs)
	fmt.Fprintf(w, "Pools: %s. Collected %s", strings.Join(r.Pools, ", "), r.Collected.Format(time.RFC3339))
	if r.Samples > 0 {
		fmt.Fprintf(w, "; %d samples over %s", r.Samples, r.Window.Round(time.Second))
	} else {
		fmt.Fprint(w, "; no samples (snapshot only: rules needing metrics were skipped)")
	}
	fmt.Fprintln(w)
	for _, warn := range r.Warnings {
		fmt.Fprintf(w, "  note: %s\n", warn)
	}

	counts := map[rules.Severity]int{}
	shown := 0
	for _, f := range r.Findings {
		counts[f.Severity]++
		if f.Severity >= opts.MinSeverity {
			shown++
		}
	}
	fmt.Fprintf(w, "\n%d critical, %d warning, %d info\n", counts[rules.Critical], counts[rules.Warning], counts[rules.Info])

	for _, f := range r.Findings {
		if f.Severity < opts.MinSeverity {
			continue
		}
		fmt.Fprintf(w, "\n[%s] %s: %s  (%s)\n", sevMark[f.Severity], f.Subject, f.Title, f.RuleID)
		for _, e := range f.Evidence {
			fmt.Fprintf(w, "    - %s\n", e)
		}
		fmt.Fprintf(w, "  %s\n", wrap(f.Recommendation, 96, "  "))
		for _, a := range f.Actions {
			fmt.Fprintf(w, "  fix [%s] %s\n", a.Risk, a.Description)
		}
		for _, t := range f.Trials {
			fmt.Fprintf(w, "  trial %s: %s\n", t.ID, wrap(t.Hypothesis, 90, "      "))
			for _, c := range t.Changes {
				fmt.Fprintf(w, "      change: %s (now %s)\n", c.Description, c.Current)
			}
			fmt.Fprintf(w, "      objective: %s %s, %s is better\n", t.Objective.Stat, metrics.Key(t.Objective.Metric, t.Objective.Labels), t.Objective.Goal)
		}
		for _, ref := range f.References {
			fmt.Fprintf(w, "  see %s\n", ref)
		}
	}
	if shown == 0 {
		fmt.Fprintln(w, "\nNothing to report at this severity.")
	}
	if !opts.NoMetrics && len(r.Metrics) > 0 {
		fmt.Fprintln(w, "\nMetrics")
		r.metricsTable(w, opts.AllMetrics)
	}
}

// overview reports whether a series is shown without --all-metrics: everything that isn't
// per-vdev, plus the pool-wide row and the per-device latencies.
func overview(key string) bool {
	if !strings.HasPrefix(key, "vdev.") {
		return true
	}
	name, labels := splitKey(key)
	if labels["pool"] == labels["vdev"] {
		switch name {
		case metrics.VdevReadOps, metrics.VdevWriteOps, metrics.VdevReadBytesSec, metrics.VdevWriteBytesSec,
			metrics.VdevTotalReadMs, metrics.VdevTotalWriteMs, metrics.VdevDiskReadMs, metrics.VdevDiskWriteMs,
			metrics.VdevSyncReadMs, metrics.VdevSyncWriteMs, metrics.VdevAsyncWriteMs:
			return true
		}
		return false
	}
	return name == metrics.VdevDiskReadMs || name == metrics.VdevDiskWriteMs
}

func splitKey(key string) (string, map[string]string) {
	name, rest, ok := strings.Cut(key, "{")
	labels := map[string]string{}
	if !ok {
		return name, labels
	}
	for _, kv := range strings.Split(strings.TrimSuffix(rest, "}"), ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			labels[k] = v
		}
	}
	return name, labels
}

func (r *Report) metricsTable(w io.Writer, all bool) {
	keys := make([]string, 0, len(r.Metrics))
	for k := range r.Metrics {
		if all || overview(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  metric\tn\tmin\tmean\tp95\tmax")
	for _, k := range keys {
		s := r.Metrics[k]
		name, _ := splitKey(k)
		f := func(v float64) string { return metrics.Format(name, v) }
		fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\t%s\t%s\n", k, s.N, f(s.Min), f(s.Mean), f(s.P95), f(s.Max))
	}
	_ = tw.Flush()
}

// Plan writes the actions a tune run would take.
func Plan(w io.Writer, actions []rules.Action, skipped []rules.Action) {
	if len(actions) == 0 {
		fmt.Fprintln(w, "No changes to make.")
	} else {
		fmt.Fprintln(w, "Changes:")
		for _, a := range actions {
			fmt.Fprintf(w, "  [%s] %s   (currently %s)\n", a.Risk, a.Description, orDash(a.Current))
		}
	}
	if len(skipped) > 0 {
		fmt.Fprintln(w, "\nNot applied (review actions need --rule <id>; manual steps need you):")
		for _, a := range skipped {
			fmt.Fprintf(w, "  [%s] %s\n", a.Kind, a.Description)
		}
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// Experiment writes an experiment's result.
func Experiment(w io.Writer, res *experiment.Result) {
	t := res.Trial
	fmt.Fprintf(w, "Trial %s: %s\n", t.ID, t.Hypothesis)
	for _, c := range t.Changes {
		fmt.Fprintf(w, "  change: %s\n", c.Description)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  round\tmetric\tbaseline\ttrial\tbetter by\t")
	for i, r := range res.Rounds {
		row := func(m experiment.Measurement, label string) {
			if m.Missing {
				fmt.Fprintf(tw, "  %d\t%s %s\tno data\t\t\t\n", i+1, label, metrics.Key(m.Objective.Metric, m.Objective.Labels))
				return
			}
			fmt.Fprintf(tw, "  %d\t%s %s %s\t%s\t%s\t%+.1f%%\t\n", i+1, label, m.Objective.Stat, metrics.Key(m.Objective.Metric, m.Objective.Labels),
				metrics.Format(m.Objective.Metric, m.Baseline), metrics.Format(m.Objective.Metric, m.Trial), m.ImprovementPct)
		}
		row(r.Objective, "objective")
		for _, g := range r.Guardrails {
			row(g, "guardrail")
		}
	}
	_ = tw.Flush()
	fmt.Fprintf(w, "Verdict: %s - %s\n", strings.ToUpper(res.Verdict), res.Reason)
	switch {
	case res.Kept:
		fmt.Fprintf(w, "Kept: applied and journaled in %s (undo with zfs-tuner rollback)\n", res.KeptJournal)
	case res.Verdict == experiment.VerdictKeep:
		fmt.Fprintln(w, "Not applied yet: the system was left as it was. zfs-tuner apply applies it from the results file.")
	default:
		fmt.Fprintln(w, "System left as it was.")
	}
}

func wrap(s string, width int, indent string) string {
	words := strings.Fields(s)
	var b strings.Builder
	line := 0
	for i, word := range words {
		if i > 0 && line+1+len(word) > width {
			b.WriteString("\n" + indent)
			line = 0
		} else if i > 0 {
			b.WriteByte(' ')
			line++
		}
		b.WriteString(word)
		line += len(word)
	}
	return b.String()
}
