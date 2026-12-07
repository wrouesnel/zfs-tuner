// Package rules matches a snapshot and its metrics against documented ZFS best practice and
// produces findings, each with the evidence behind it, the documentation it follows, and the
// changes (actions) that would fix it.
package rules

import (
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/metrics"
	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

// Severity orders findings by how much they matter.
type Severity int

// Severities.
const (
	Info Severity = iota
	Warning
	Critical
)

func (s Severity) String() string {
	return [...]string{"info", "warning", "critical"}[s]
}

// MarshalText implements encoding.TextMarshaler.
func (s Severity) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (s *Severity) UnmarshalText(b []byte) error {
	switch string(b) {
	case "info":
		*s = Info
	case "warning":
		*s = Warning
	case "critical":
		*s = Critical
	default:
		return fmt.Errorf("unknown severity %q", b)
	}
	return nil
}

// ActionKind says how an action is carried out.
type ActionKind string

// Action kinds.
const (
	// ZFSSet runs `zfs set Property=Value Target`.
	ZFSSet ActionKind = "zfs-set"
	// ZpoolSet runs `zpool set Property=Value Target`.
	ZpoolSet ActionKind = "zpool-set"
	// ModuleParam writes /sys/module/zfs/parameters/Target.
	ModuleParam ActionKind = "module-param"
	// Sysctl writes /proc/sys for the sysctl Target (e.g. vm.swappiness).
	Sysctl ActionKind = "sysctl"
	// BlockQueue writes /sys/block/Target/queue/Property (or device/Property for queue_depth).
	BlockQueue ActionKind = "block-queue"
	// Manual is advice zfs-tuner can't carry out: rebuilding a pool, adding hardware, a bootloader change.
	Manual ActionKind = "manual"
)

// Risk says whether an action is applied by default.
type Risk string

// Risks.
const (
	// Safe actions only improve performance and don't weaken data safety or change application
	// semantics. `tune --apply` applies them.
	Safe Risk = "safe"
	// Review actions trade something off (memory, durability, boot compatibility) or depend on
	// the workload. They're applied only when named with --rule.
	Review Risk = "review"
)

// Action is one change that addresses a finding.
type Action struct {
	Kind     ActionKind `json:"kind"`
	Target   string     `json:"target"`
	Property string     `json:"property,omitempty"`
	Value    string     `json:"value,omitempty"`
	Current  string     `json:"current,omitempty"`
	// CurrentSource is the property's source before the change (zfs-set), used for rollback.
	CurrentSource string `json:"current_source,omitempty"`
	Risk          Risk   `json:"risk"`
	// UdevMatch, for block-queue actions, is the udev match used to persist the setting.
	UdevMatch string `json:"udev_match,omitempty"`
	// Description is a human-readable form: the command, or the manual step.
	Description string `json:"description"`
}

// Finding is one way the system departs from best practice.
type Finding struct {
	RuleID   string   `json:"rule"`
	Severity Severity `json:"severity"`
	// Subject is what the finding is about: a pool, dataset, device or "system".
	Subject        string   `json:"subject"`
	Title          string   `json:"title"`
	Evidence       []string `json:"evidence"`
	Recommendation string   `json:"recommendation"`
	References     []string `json:"references"`
	Actions        []Action `json:"actions,omitempty"`
	// Trials are experiments that test whether a tuning helps on this system's workload. Unlike
	// actions, whose benefit is established practice, a trial's change is kept only if it
	// measurably improves its objective (see package experiment).
	Trials []Trial `json:"trials,omitempty"`
}

// Goal says which direction of a metric is better.
type Goal string

// Goals.
const (
	Lower  Goal = "lower"
	Higher Goal = "higher"
)

// Objective is a statistic of one metric series, and which way is better.
type Objective struct {
	Metric string            `json:"metric"`
	Labels map[string]string `json:"labels,omitempty"`
	// Stat is mean or p95.
	Stat string `json:"stat"`
	Goal Goal   `json:"goal"`
}

// Trial is a tuning experiment.
type Trial struct {
	ID         string    `json:"id"`
	Hypothesis string    `json:"hypothesis"`
	Changes    []Action  `json:"changes"`
	Objective  Objective `json:"objective"`
	// Guardrails must not get worse by more than the experiment's tolerance.
	Guardrails []Objective `json:"guardrails,omitempty"`
}

// Thresholds tune when rules fire. Zero values take the defaults (see DefaultThresholds).
type Thresholds struct {
	CapacityWarnPct        int     `yaml:"capacity_warn_pct"`
	CapacityCritPct        int     `yaml:"capacity_crit_pct"`
	FragmentationWarnPct   int     `yaml:"fragmentation_warn_pct"`
	ARCHitRatioWarnPct     float64 `yaml:"arc_hit_ratio_warn_pct"`
	SSDLatencyWarnMs       float64 `yaml:"ssd_latency_warn_ms"`
	HDDLatencyWarnMs       float64 `yaml:"hdd_latency_warn_ms"`
	SlowDeviceFactor       float64 `yaml:"slow_device_factor"`
	TxgSyncWarnSeconds     float64 `yaml:"txg_sync_warn_seconds"`
	SnapshotCountWarn      int     `yaml:"snapshot_count_warn"`
	ZILCommitsForSLOG      float64 `yaml:"zil_commits_for_slog_per_s"`
	VdevImbalanceWarnPct   int     `yaml:"vdev_imbalance_warn_pct"`
	SpecialVdevWarnPct     int     `yaml:"special_vdev_warn_pct"`
	DedupRatioWorthKeeping float64 `yaml:"dedup_ratio_worth_keeping"`
}

// DefaultThresholds are the thresholds used where the configuration gives none.
func DefaultThresholds() Thresholds {
	return Thresholds{
		CapacityWarnPct:        80,
		CapacityCritPct:        90,
		FragmentationWarnPct:   50,
		ARCHitRatioWarnPct:     80,
		SSDLatencyWarnMs:       20,
		HDDLatencyWarnMs:       100,
		SlowDeviceFactor:       3,
		TxgSyncWarnSeconds:     5,
		SnapshotCountWarn:      10000,
		ZILCommitsForSLOG:      20,
		VdevImbalanceWarnPct:   25,
		SpecialVdevWarnPct:     75,
		DedupRatioWorthKeeping: 1.2,
	}
}

func (t Thresholds) withDefaults() Thresholds {
	d := DefaultThresholds()
	pick := func(v *float64, def float64) {
		if *v == 0 {
			*v = def
		}
	}
	pickI := func(v *int, def int) {
		if *v == 0 {
			*v = def
		}
	}
	pickI(&t.CapacityWarnPct, d.CapacityWarnPct)
	pickI(&t.CapacityCritPct, d.CapacityCritPct)
	pickI(&t.FragmentationWarnPct, d.FragmentationWarnPct)
	pick(&t.ARCHitRatioWarnPct, d.ARCHitRatioWarnPct)
	pick(&t.SSDLatencyWarnMs, d.SSDLatencyWarnMs)
	pick(&t.HDDLatencyWarnMs, d.HDDLatencyWarnMs)
	pick(&t.SlowDeviceFactor, d.SlowDeviceFactor)
	pick(&t.TxgSyncWarnSeconds, d.TxgSyncWarnSeconds)
	pickI(&t.SnapshotCountWarn, d.SnapshotCountWarn)
	pick(&t.ZILCommitsForSLOG, d.ZILCommitsForSLOG)
	pickI(&t.VdevImbalanceWarnPct, d.VdevImbalanceWarnPct)
	pickI(&t.SpecialVdevWarnPct, d.SpecialVdevWarnPct)
	pick(&t.DedupRatioWorthKeeping, d.DedupRatioWorthKeeping)
	return t
}

// Options controls an analysis.
type Options struct {
	Thresholds Thresholds `yaml:"thresholds"`
	// ExcludeRules are rule IDs (or path.Match patterns of them, e.g. "os.*") not to run.
	ExcludeRules []string `yaml:"exclude_rules"`
	// ExcludeDatasets are path.Match patterns of datasets the dataset rules leave alone.
	ExcludeDatasets []string `yaml:"exclude_datasets"`
}

// Context is what a rule examines.
type Context struct {
	Snap    *collect.Snapshot
	Metrics *metrics.Set
	T       Thresholds
	opts    Options
}

// Rule is one best practice check.
type Rule struct {
	ID       string
	Category string
	// Summary says what best practice the rule checks, for `zfs-tuner rules`.
	Summary    string
	References []string
	Check      func(c *Context) []Finding
}

// Documentation the rules cite.
const (
	docWorkload  = "https://openzfs.github.io/openzfs-docs/Performance%20and%20Tuning/Workload%20Tuning.html#"
	docHardware  = "https://openzfs.github.io/openzfs-docs/Performance%20and%20Tuning/Hardware.html#"
	docModule    = "https://openzfs.github.io/openzfs-docs/Performance%20and%20Tuning/Module%20Parameters.html#"
	docProps     = "https://openzfs.github.io/openzfs-docs/man/master/7/zfsprops.7.html#"
	docPoolProp  = "https://openzfs.github.io/openzfs-docs/man/master/7/zpoolprops.7.html#"
	docMan8      = "https://openzfs.github.io/openzfs-docs/man/master/8/"
	docKernelVM  = "https://docs.kernel.org/admin-guide/sysctl/vm.html#"
	docQueue     = "https://docs.kernel.org/block/queue-sysfs.html"
	docKernelPar = "https://docs.kernel.org/admin-guide/kernel-parameters.html"
)

// All returns every rule, in report order.
func All() []Rule {
	var all []Rule
	all = append(all, poolRules()...)
	all = append(all, datasetRules()...)
	all = append(all, memoryRules()...)
	all = append(all, performanceRules()...)
	all = append(all, osRules()...)
	return all
}

// Analyze runs the rules against a snapshot and (optionally) the metrics of a recording made
// after it. Findings are ordered most severe first.
func Analyze(snap *collect.Snapshot, m *metrics.Set, opts Options) []Finding {
	if m == nil {
		m = &metrics.Set{Series: map[string]*metrics.Series{}}
	}
	ctx := &Context{Snap: snap, Metrics: m, T: opts.Thresholds.withDefaults(), opts: opts}
	var findings []Finding
	for _, r := range All() {
		if matchesAny(r.ID, opts.ExcludeRules) {
			continue
		}
		for _, f := range r.Check(ctx) {
			f.RuleID = r.ID
			if len(f.References) == 0 {
				f.References = r.References
			}
			findings = append(findings, f)
		}
	}
	sort.SliceStable(findings, func(i, j int) bool { return findings[i].Severity > findings[j].Severity })
	return findings
}

func matchesAny(s string, patterns []string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, s); ok || p == s {
			return true
		}
	}
	return false
}

// datasetExcluded reports whether the dataset rules should leave a dataset alone.
func (c *Context) datasetExcluded(name string) bool { return matchesAny(name, c.opts.ExcludeDatasets) }

// memTotal is the machine's RAM in bytes.
func (c *Context) memTotal() float64 { return float64(c.Snap.Host.MemTotalBytes) }

// coveringDatasets returns the datasets of a pool for which bad is true, reduced to those where
// setting a property fixes the dataset and everything that inherits from it: datasets whose
// value is set locally, or whose default value isn't shared by a bad parent.
func (c *Context) coveringDatasets(pool *collect.Pool, prop string, bad func(props map[string]zfsparse.Property) bool) []string {
	isBad := map[string]bool{}
	for name, props := range pool.Datasets {
		if _, ok := props[prop]; ok && bad(props) && !c.datasetExcluded(name) {
			isBad[name] = true
		}
	}
	var out []string
	for name := range isBad {
		p := pool.Datasets[name][prop]
		if p.IsInherited() {
			continue // fixing the dataset it inherits from fixes this one
		}
		// A default value shared with a bad parent is fixed by fixing the parent, since the
		// child then inherits the new value.
		if !p.IsLocal() && isBad[parentDataset(name)] {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func parentDataset(name string) string {
	i := strings.LastIndex(name, "/")
	if i < 0 {
		return ""
	}
	return name[:i]
}

// countAffected counts the datasets that would change if props were set on roots.
func countAffected(pool *collect.Pool, roots []string) int {
	n := 0
	for name := range pool.Datasets {
		for _, r := range roots {
			if name == r || strings.HasPrefix(name, r+"/") {
				n++
				break
			}
		}
	}
	return n
}

// param returns a ZFS module parameter as an integer.
func (c *Context) param(name string) (int64, bool) {
	v, ok := c.Snap.ModuleParams[name]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	return n, err == nil
}

// poolLabels are the labels of a pool's aggregate iostat row (zpool iostat names it after the pool).
func poolLabels(pool string) map[string]string { return map[string]string{"pool": pool, "vdev": pool} }

func zfsSet(target, prop, value string, cur zfsparse.Property, risk Risk) Action {
	return Action{
		Kind: ZFSSet, Target: target, Property: prop, Value: value, Current: cur.Value, CurrentSource: cur.Source,
		Risk: risk, Description: fmt.Sprintf("zfs set %s=%s %s", prop, value, target),
	}
}

func manual(desc string) Action {
	return Action{Kind: Manual, Risk: Review, Description: desc}
}

func moduleParam(name, value, current string, risk Risk) Action {
	return Action{
		Kind: ModuleParam, Target: name, Value: value, Current: current, Risk: risk,
		Description: fmt.Sprintf("echo %s > /sys/module/zfs/parameters/%s", value, name),
	}
}

func sysctl(key, value, current string, risk Risk) Action {
	return Action{
		Kind: Sysctl, Target: key, Value: value, Current: current, Risk: risk,
		Description: fmt.Sprintf("sysctl -w %s=%s", key, value),
	}
}
