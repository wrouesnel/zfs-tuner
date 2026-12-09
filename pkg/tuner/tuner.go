// Package tuner applies actions to the system and undoes them.
//
// Every change is written to a journal before it's made, with the value it replaces, so it can
// be rolled back later (`zfs-tuner rollback`), and so an interrupted run leaves a record of what
// it had already changed. Settings that don't survive a reboot on their own (module parameters,
// sysctls, block queue settings) can be persisted to files under /etc, whose previous contents
// are kept in the journal too.
package tuner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/chigopher/pathlib"
	"github.com/pkg/errors"
	"github.com/spf13/afero"
	logutil "github.com/wrouesnel/go.logutil"
	"go.uber.org/zap"

	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/system"
	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

// Files that persist settings across reboots. zfs-tuner owns them entirely.
const (
	ModprobeFile = "/etc/modprobe.d/zfs-tuner.conf"
	SysctlFile   = "/etc/sysctl.d/90-zfs-tuner.conf"
	UdevFile     = "/etc/udev/rules.d/90-zfs-tuner.rules"
)

// Journal statuses.
const (
	StatusApplying   = "applying"
	StatusApplied    = "applied"
	StatusRolledBack = "rolled-back"
	StatusFailed     = "failed"
)

// Change is one action as applied.
type Change struct {
	Action rules.Action `json:"action"`
	// Previous and PreviousSource are what the setting was immediately before the change.
	Previous       string    `json:"previous"`
	PreviousSource string    `json:"previous_source,omitempty"`
	Applied        bool      `json:"applied"`
	AppliedAt      time.Time `json:"applied_at,omitempty"`
	RolledBack     bool      `json:"rolled_back,omitempty"`
}

// FileBackup is the content a persistence file had before zfs-tuner changed it.
type FileBackup struct {
	Path    string `json:"path"`
	Existed bool   `json:"existed"`
	Content string `json:"content,omitempty"`
}

// Journal records one run's changes.
type Journal struct {
	ID        string       `json:"id"`
	Host      string       `json:"host"`
	Reason    string       `json:"reason"`
	CreatedAt time.Time    `json:"created_at"`
	Status    string       `json:"status"`
	Changes   []*Change    `json:"changes"`
	Files     []FileBackup `json:"files,omitempty"`
	Notes     []string     `json:"notes,omitempty"`

	path *pathlib.Path
}

// Tuner applies and reverts actions.
type Tuner struct {
	Fs         afero.Fs
	Runner     system.Runner
	JournalDir string
	// Host names the machine in journals. Empty: read from the machine's own hostname.
	Host string
	Now  func() time.Time
}

// DefaultJournalDir is where journals are kept unless configured otherwise.
const DefaultJournalDir = "/var/lib/zfs-tuner"

// HostName is the name of the machine t changes.
func (t *Tuner) HostName() string {
	if t.Host != "" {
		return t.Host
	}
	if h, err := t.readFile("/proc/sys/kernel/hostname"); err == nil && h != "" {
		return h
	}
	h, _ := os.Hostname()
	return h
}

func (t *Tuner) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Tuner) path(p string) *pathlib.Path { return pathlib.NewPath(p, pathlib.PathWithAfero(t.Fs)) }

// Begin creates a journal for a set of actions, before any of them is applied. Manual actions
// are dropped: they're advice, not changes.
func (t *Tuner) Begin(reason string, actions []rules.Action) (*Journal, error) {
	host := t.HostName()
	now := t.now()
	j := &Journal{
		ID:   now.UTC().Format("20060102T150405.000Z"),
		Host: host, Reason: reason, CreatedAt: now, Status: StatusApplying,
	}
	for _, a := range actions {
		if a.Kind == rules.Manual {
			continue
		}
		j.Changes = append(j.Changes, &Change{Action: a})
	}
	jd := t.JournalDir
	if jd == "" {
		jd = DefaultJournalDir
	}
	dir := t.path(jd)
	if err := dir.MkdirAllMode(0o750); err != nil {
		return nil, errors.Wrapf(err, "creating journal directory %s", dir)
	}
	j.path = dir.Join("journal-" + strings.ReplaceAll(j.ID, ":", "") + ".json")
	return j, t.save(j)
}

func (t *Tuner) save(j *Journal) error {
	b, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	tmp := pathlib.NewPath(j.path.String()+".tmp", pathlib.PathWithAfero(t.Fs))
	if err := tmp.WriteFileMode(b, 0o640); err != nil {
		return errors.Wrapf(err, "writing journal %s", tmp)
	}
	return errors.Wrap(tmp.Rename(j.path), "saving journal")
}

// Path is where the journal is stored.
func (j *Journal) Path() string { return j.path.String() }

// Apply makes every change of the journal, saving the journal after each one. It stops at the
// first failure, leaving the changes made so far applied (and journaled) for the caller to keep
// or roll back.
func (t *Tuner) Apply(ctx context.Context, j *Journal) error {
	l := logutil.FromCtx(ctx)
	for _, ch := range j.Changes {
		if ch.Applied {
			continue
		}
		cur, src, err := t.Read(ctx, ch.Action)
		if err != nil {
			j.Status = StatusFailed
			_ = t.save(j)
			return errors.Wrapf(err, "reading current value for %s", ch.Action.Description)
		}
		ch.Previous, ch.PreviousSource = cur, src
		// Record the previous value before changing anything, so a crash mid-change is recoverable.
		if err := t.save(j); err != nil {
			return err
		}
		if err := t.write(ctx, ch.Action, ch.Action.Value); err != nil {
			j.Status = StatusFailed
			_ = t.save(j)
			return errors.Wrapf(err, "applying %s", ch.Action.Description)
		}
		ch.Applied, ch.AppliedAt = true, t.now()
		if err := t.save(j); err != nil {
			return err
		}
		l.Info("Applied", zap.String("change", ch.Action.Description), zap.String("previous", cur))
	}
	j.Status = StatusApplied
	return t.save(j)
}

// Rollback reverts the journal's applied changes, newest first, and restores the persistence
// files it changed.
func (t *Tuner) Rollback(ctx context.Context, j *Journal) error {
	l := logutil.FromCtx(ctx)
	var errs []string
	for i := len(j.Changes) - 1; i >= 0; i-- {
		ch := j.Changes[i]
		if !ch.Applied || ch.RolledBack {
			continue
		}
		if err := t.revert(ctx, ch); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		ch.RolledBack = true
		l.Info("Rolled back", zap.String("change", ch.Action.Description), zap.String("restored", ch.Previous))
	}
	for i := len(j.Files) - 1; i >= 0; i-- {
		f := j.Files[i]
		p := t.path(f.Path)
		var err error
		if f.Existed {
			err = p.WriteFileMode([]byte(f.Content), 0o644)
		} else if exists, _ := p.Exists(); exists {
			err = p.Remove()
		}
		if err != nil {
			errs = append(errs, errors.Wrapf(err, "restoring %s", f.Path).Error())
		}
	}
	if len(errs) > 0 {
		_ = t.save(j)
		return errors.New("rollback incomplete: " + strings.Join(errs, "; "))
	}
	j.Status = StatusRolledBack
	return t.save(j)
}

func (t *Tuner) revert(ctx context.Context, ch *Change) error {
	a := ch.Action
	if a.Kind == rules.ZFSSet && ch.PreviousSource != "local" && ch.PreviousSource != "received" {
		// The value was inherited or the default: inherit again rather than pinning it locally.
		_, err := t.Runner.Run(ctx, "zfs", "inherit", a.Property, a.Target)
		return err
	}
	return t.write(ctx, a, ch.Previous)
}

// SameValue reports whether two values of the setting a changes are the same: allowing for
// whitespace, case, and sizes written differently (zfs get -p prints 131072 for 128K).
func SameValue(a rules.Action, x, y string) bool {
	x, y = strings.Join(strings.Fields(x), " "), strings.Join(strings.Fields(y), " ")
	if strings.EqualFold(x, y) {
		return true
	}
	if a.Kind == rules.ZFSSet || a.Kind == rules.ZpoolSet {
		bx, errX := zfsparse.ParseHumanBytes(x)
		by, errY := zfsparse.ParseHumanBytes(y)
		return errX == nil && errY == nil && bx == by
	}
	return false
}

func sysctlPath(key string) string { return "/proc/sys/" + strings.ReplaceAll(key, ".", "/") }

func blockQueuePath(a rules.Action) string {
	if a.Property == "queue_depth" {
		return "/sys/block/" + a.Target + "/device/queue_depth"
	}
	return "/sys/block/" + a.Target + "/queue/" + a.Property
}

// Read returns the setting's current value (and, for ZFS properties, its source).
func (t *Tuner) Read(ctx context.Context, a rules.Action) (string, string, error) {
	switch a.Kind {
	case rules.ZFSSet:
		out, err := t.Runner.Run(ctx, "zfs", "get", "-Hp", "-o", "value,source", a.Property, a.Target)
		if err != nil {
			return "", "", err
		}
		f := strings.SplitN(strings.TrimRight(string(out), "\n"), "\t", 2)
		if len(f) != 2 {
			return "", "", errors.Errorf("unexpected zfs get output %q", out)
		}
		return f[0], f[1], nil
	case rules.ZpoolSet:
		out, err := t.Runner.Run(ctx, "zpool", "get", "-Hp", "-o", "value,source", a.Property, a.Target)
		if err != nil {
			return "", "", err
		}
		f := strings.SplitN(strings.TrimRight(string(out), "\n"), "\t", 2)
		if len(f) != 2 {
			return "", "", errors.Errorf("unexpected zpool get output %q", out)
		}
		return f[0], f[1], nil
	case rules.ModuleParam:
		v, err := t.readFile("/sys/module/zfs/parameters/" + a.Target)
		return v, "", err
	case rules.Sysctl:
		v, err := t.readFile(sysctlPath(a.Target))
		return v, "", err
	case rules.BlockQueue:
		v, err := t.readFile(blockQueuePath(a))
		if a.Property == "scheduler" {
			for _, f := range strings.Fields(v) {
				if strings.HasPrefix(f, "[") {
					v = strings.Trim(f, "[]")
				}
			}
		}
		return v, "", err
	}
	return "", "", errors.Errorf("can't read a %s action", a.Kind)
}

func (t *Tuner) readFile(p string) (string, error) {
	b, err := t.path(p).ReadFile()
	return strings.TrimSpace(string(b)), err
}

func (t *Tuner) write(ctx context.Context, a rules.Action, value string) error {
	switch a.Kind {
	case rules.ZFSSet:
		_, err := t.Runner.Run(ctx, "zfs", "set", a.Property+"="+value, a.Target)
		return err
	case rules.ZpoolSet:
		_, err := t.Runner.Run(ctx, "zpool", "set", a.Property+"="+value, a.Target)
		return err
	case rules.ModuleParam:
		return t.writeFile("/sys/module/zfs/parameters/"+a.Target, value)
	case rules.Sysctl:
		return t.writeFile(sysctlPath(a.Target), value)
	case rules.BlockQueue:
		return t.writeFile(blockQueuePath(a), value)
	}
	return errors.Errorf("can't apply a %s action", a.Kind)
}

// writeFile writes a value to an existing kernel file (sysfs, procfs) and checks it took.
func (t *Tuner) writeFile(p, value string) error {
	f, err := t.Fs.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return errors.Wrapf(err, "opening %s", p)
	}
	_, werr := f.Write([]byte(value + "\n"))
	cerr := f.Close()
	if werr != nil {
		return errors.Wrapf(werr, "writing %s", p)
	}
	return errors.Wrapf(cerr, "writing %s", p)
}

// Persist writes the journal's applied module parameter, sysctl and block queue changes to the
// files that set them at boot, recording the files' previous contents in the journal.
func (t *Tuner) Persist(_ context.Context, j *Journal) error {
	modprobe := map[string]string{}
	sysctls := map[string]string{}
	udev := map[string]string{}
	for _, ch := range j.Changes {
		if !ch.Applied || ch.RolledBack {
			continue
		}
		a := ch.Action
		switch a.Kind {
		case rules.ModuleParam:
			modprobe[a.Target] = a.Value
		case rules.Sysctl:
			sysctls[a.Target] = a.Value
		case rules.BlockQueue:
			udev[a.UdevMatch+"\x00"+a.Property] = a.Value
		}
	}
	type managed struct {
		path    string
		entries map[string]string
		parse   func(string) map[string]string
		render  func(map[string]string) string
	}
	files := []managed{
		{ModprobeFile, modprobe, parseModprobe, renderModprobe},
		{SysctlFile, sysctls, parseSysctl, renderSysctl},
		{UdevFile, udev, parseUdev, renderUdev},
	}
	for _, m := range files {
		if len(m.entries) == 0 {
			continue
		}
		p := t.path(m.path)
		backup := FileBackup{Path: m.path}
		existing := map[string]string{}
		if b, err := p.ReadFile(); err == nil {
			backup.Existed, backup.Content = true, string(b)
			existing = m.parse(string(b))
		}
		for k, v := range m.entries {
			existing[k] = v
		}
		j.Files = append(j.Files, backup)
		if err := t.save(j); err != nil {
			return err
		}
		if err := p.Parent().MkdirAllMode(0o755); err != nil {
			return err
		}
		if err := p.WriteFileMode([]byte(m.render(existing)), 0o644); err != nil {
			return errors.Wrapf(err, "writing %s", m.path)
		}
		if m.path == ModprobeFile {
			j.Notes = append(j.Notes, "If the root filesystem is on ZFS, the module loads from the initramfs: run update-initramfs -u (Debian/Ubuntu) or dracut -f (Fedora/RHEL) for "+ModprobeFile+" to take effect at boot.")
		}
	}
	return t.save(j)
}

const managedHeader = "# Managed by zfs-tuner: changes are recorded in its journal and undone by `zfs-tuner rollback`.\n"

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func parseModprobe(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[0] != "options" || f[1] != "zfs" {
			continue
		}
		for _, kv := range f[2:] {
			if k, v, ok := strings.Cut(kv, "="); ok {
				out[k] = v
			}
		}
	}
	return out
}

func renderModprobe(m map[string]string) string {
	var b strings.Builder
	b.WriteString(managedHeader)
	for _, k := range sortedKeys(m) {
		fmt.Fprintf(&b, "options zfs %s=%s\n", k, m[k])
	}
	return b.String()
}

func parseSysctl(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func renderSysctl(m map[string]string) string {
	var b strings.Builder
	b.WriteString(managedHeader)
	for _, k := range sortedKeys(m) {
		fmt.Fprintf(&b, "%s = %s\n", k, m[k])
	}
	return b.String()
}

const udevPrefix = `ACTION=="add|change", SUBSYSTEM=="block", `

func parseUdev(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(line, udevPrefix) {
			continue
		}
		rest := strings.TrimPrefix(line, udevPrefix)
		i := strings.LastIndex(rest, `, ATTR{`)
		if i < 0 {
			continue
		}
		match, attr := rest[:i], rest[i+len(`, ATTR{`):]
		prop, val, ok := strings.Cut(attr, `}="`)
		if !ok {
			continue
		}
		prop = strings.TrimPrefix(strings.TrimPrefix(prop, "queue/"), "device/")
		out[match+"\x00"+prop] = strings.TrimSuffix(val, `"`)
	}
	return out
}

func renderUdev(m map[string]string) string {
	var b strings.Builder
	b.WriteString(managedHeader)
	for _, k := range sortedKeys(m) {
		match, prop, _ := strings.Cut(k, "\x00")
		dir := "queue/"
		if prop == "queue_depth" {
			dir = "device/"
		}
		fmt.Fprintf(&b, "%s%s, ATTR{%s%s}=\"%s\"\n", udevPrefix, match, dir, prop, m[k])
	}
	return b.String()
}

// LoadJournal reads a journal file.
func (t *Tuner) LoadJournal(p string) (*Journal, error) {
	path := t.path(p)
	b, err := path.ReadFile()
	if err != nil {
		return nil, err
	}
	j := &Journal{}
	if err := json.Unmarshal(b, j); err != nil {
		return nil, errors.Wrapf(err, "parsing journal %s", p)
	}
	j.path = path
	return j, nil
}

// Journals lists the journals in JournalDir, oldest first.
func (t *Tuner) Journals() ([]*Journal, error) {
	jd := t.JournalDir
	if jd == "" {
		jd = DefaultJournalDir
	}
	dir := t.path(jd)
	if ok, _ := dir.Exists(); !ok {
		return nil, nil
	}
	entries, err := dir.ReadDir()
	if err != nil {
		return nil, err
	}
	var out []*Journal
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "journal-") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		j, err := t.LoadJournal(e.String())
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.Before(out[b].CreatedAt) })
	return out, nil
}
