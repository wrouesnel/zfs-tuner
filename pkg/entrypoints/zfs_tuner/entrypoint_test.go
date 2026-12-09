package zfs_tuner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/wrouesnel/ctxstdio"

	"github.com/wrouesnel/zfs-tuner/pkg/entrypoints/zfs_tuner"
	"github.com/wrouesnel/zfs-tuner/pkg/experiment"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/system"
	"github.com/wrouesnel/zfs-tuner/pkg/zfstuner"
	"github.com/wrouesnel/zfs-tuner/version"
)

// runEntrypoint invokes the entrypoint as though from the command line and captures its output.
func runEntrypoint(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	stdOut, stdErr := new(bytes.Buffer), new(bytes.Buffer)
	ctx := ctxstdio.Set(context.Background(), stdOut, stdErr, os.Stdin)
	exitCode := zfs_tuner.Entrypoint(ctx, args)
	return exitCode, stdOut.String(), stdErr.String()
}

// writeConfig writes a config file to a temporary directory and returns its path.
func writeConfig(t *testing.T, content string) string {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath
}

// fakeSystem is one pool, tank, on one SSD, with compression off.
func fakeSystem(t *testing.T) (*system.FakeRunner, afero.Fs) {
	t.Helper()
	fs := afero.NewMemMapFs()
	files := map[string]string{
		"/sys/module/zfs/parameters/zfs_arc_max":   "0\n",
		"/sys/module/zfs/version":                  "2.2.2-0ubuntu9\n",
		"/proc/sys/kernel/hostname":                "testhost\n",
		"/proc/sys/vm/swappiness":                  "60\n",
		"/proc/meminfo":                            "MemTotal: 8000000 kB\nMemAvailable: 4000000 kB\n",
		"/proc/spl/kstat/zfs/arcstats":             "1 1 0x01 1 1 1 1\nname type data\nsize 4 100\nc_max 4 200\n",
		"/sys/class/block/vdb1/partition":          "1\n",
		"/sys/block/vdb/vdb1/dev":                  "252:17\n",
		"/sys/block/vdb/queue/rotational":          "0\n",
		"/sys/block/vdb/queue/scheduler":           "[none] mq-deadline\n",
		"/sys/block/vdb/queue/physical_block_size": "512\n",
		"/sys/block/vdb/queue/max_sectors_kb":      "1280\n",
		"/sys/block/vdb/queue/max_hw_sectors_kb":   "2147483647\n",
		"/sys/block/vdb/queue/discard_max_bytes":   "0\n",
	}
	for p, c := range files {
		if err := afero.WriteFile(fs, p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	compression := "off\tdefault"
	r := &system.FakeRunner{
		Outputs: map[string]string{
			"zpool list -H -o name":                   "tank\n",
			"zpool get -Hp all tank":                  "tank\tcapacity\t10\t-\ntank\tfragmentation\t1\t-\ntank\tautotrim\ton\tlocal\ntank\tdedupratio\t1.00\t-\n",
			"zpool status -P -p tank":                 "  pool: tank\n state: ONLINE\nconfig:\n\n\tNAME        STATE     READ WRITE CKSUM\n\ttank        ONLINE       0     0     0\n\t  /dev/vdb1 ONLINE       0     0     0\n\nerrors: No known data errors\n",
			"zfs list -H -t snapshot -o name -r tank": "",
			"zpool status -D tank":                    " dedup: no DDT entries\n",
			"zdb -C tank":                             "",
			"zpool list -v -Hp -P tank":               "",
		},
		Handler: func(cmd string) (string, error) {
			switch {
			case strings.HasPrefix(cmd, "zfs get -Hp -r -t filesystem,volume"):
				v, src, _ := strings.Cut(compression, "\t")
				return "tank\ttype\tfilesystem\t-\ntank\tcompression\t" + v + "\t" + src + "\n", nil
			case cmd == "zfs get -Hp -o value,source compression tank":
				return compression + "\n", nil
			case cmd == "zfs set compression=lz4 tank":
				compression = "lz4\tlocal"
				return "", nil
			case cmd == "zfs inherit compression tank":
				compression = "off\tdefault"
				return "", nil
			}
			return "", os.ErrNotExist
		},
	}
	old := zfs_tuner.LocalSystem
	zfs_tuner.LocalSystem = func() *zfstuner.Host {
		return &zfstuner.Host{Fs: fs, Runner: r, ResolveDevice: func(p string) (string, error) { return p, nil }}
	}
	t.Cleanup(func() { zfs_tuner.LocalSystem = old })
	return r, fs
}

func TestVersion(t *testing.T) {
	exitCode, stdOut, _ := runEntrypoint(t, "--version")
	if exitCode != 0 {
		t.Fatalf("exit code: got %d, want 0", exitCode)
	}
	if !strings.Contains(stdOut, version.Version) {
		t.Errorf("stdout %q does not contain version %q", stdOut, version.Version)
	}
}

func TestRulesWithConfig(t *testing.T) {
	configPath := writeConfig(t, "analysis:\n  thresholds:\n    capacity_warn_pct: 70\n")
	exitCode, stdOut, _ := runEntrypoint(t, "--config-file", configPath, "rules")
	if exitCode != 0 {
		t.Fatalf("exit code: got %d, want 0", exitCode)
	}
	if !strings.Contains(stdOut, "perf.bottleneck") || !strings.Contains(stdOut, "openzfs-docs") {
		t.Errorf("rules output: %s", stdOut)
	}
}

func TestMissingConfigFileFails(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "missing.yml")
	if exitCode, _, _ := runEntrypoint(t, "--config-file", configPath, "rules"); exitCode != 1 {
		t.Fatalf("exit code: got %d, want 1", exitCode)
	}
}

func TestInvalidFlagFails(t *testing.T) {
	exitCode, _, stdErr := runEntrypoint(t, "--no-such-flag")
	if exitCode == 0 {
		t.Fatal("exit code: got 0, want non-zero")
	}
	if !strings.Contains(stdErr, "no-such-flag") {
		t.Errorf("stderr %q does not mention the bad flag", stdErr)
	}
}

func TestReportJSON(t *testing.T) {
	fakeSystem(t)
	exitCode, stdOut, stdErr := runEntrypoint(t, "report", "--duration", "0s", "--format", "json")
	if exitCode != 0 {
		t.Fatalf("exit code %d: %s", exitCode, stdErr)
	}
	var rep struct {
		Pools    []string `json:"pools"`
		Findings []struct {
			Rule string `json:"rule"`
		} `json:"findings"`
	}
	if err := json.Unmarshal([]byte(stdOut), &rep); err != nil {
		t.Fatalf("%v: %s", err, stdOut)
	}
	found := false
	for _, f := range rep.Findings {
		found = found || f.Rule == "dataset.compression"
	}
	if len(rep.Pools) != 1 || !found {
		t.Errorf("report: %+v", rep)
	}
}

func TestTuneApplyAndRollback(t *testing.T) {
	r, _ := fakeSystem(t)
	journalDir := "/journal"

	// Dry run changes nothing.
	exitCode, stdOut, stdErr := runEntrypoint(t, "--journal-dir", journalDir, "tune", "--duration", "0s")
	if exitCode != 0 || !strings.Contains(stdOut, "zfs set compression=lz4 tank") || !strings.Contains(stdOut, "Dry run") {
		t.Fatalf("dry run (%d): %s %s", exitCode, stdOut, stdErr)
	}
	if r.Called("zfs set compression=lz4 tank") {
		t.Fatal("dry run made a change")
	}

	exitCode, stdOut, stdErr = runEntrypoint(t, "--journal-dir", journalDir, "tune", "--duration", "0s", "--apply")
	if exitCode != 0 || !r.Called("zfs set compression=lz4 tank") {
		t.Fatalf("apply (%d): %s %s", exitCode, stdOut, stdErr)
	}

	exitCode, stdOut, _ = runEntrypoint(t, "--journal-dir", journalDir, "history")
	if exitCode != 0 || !strings.Contains(stdOut, "applied") {
		t.Errorf("history: %s", stdOut)
	}

	exitCode, stdOut, stdErr = runEntrypoint(t, "--journal-dir", journalDir, "rollback")
	if exitCode != 0 || !r.Called("zfs inherit compression tank") || !strings.Contains(stdOut, "restored") {
		t.Fatalf("rollback (%d): %s %s", exitCode, stdOut, stdErr)
	}
	exitCode, stdOut, _ = runEntrypoint(t, "--journal-dir", journalDir, "rollback")
	if exitCode != 0 || !strings.Contains(stdOut, "Nothing to roll back") {
		t.Errorf("second rollback: %s", stdOut)
	}
}

// writeResults writes an experiment results file whose one winning trial sets compression=lz4
// on tank, having started from compression=from.
func writeResults(t *testing.T, fs afero.Fs, host, from string) string {
	t.Helper()
	r := experiment.NewResults(host, "test", time.Now())
	r.Results = []*experiment.Result{
		{Trial: rules.Trial{ID: "compress", Changes: []rules.Action{{
			Kind: rules.ZFSSet, Target: "tank", Property: "compression", Value: "lz4", Current: from,
			Description: "zfs set compression=lz4 tank",
		}}}, Verdict: experiment.VerdictKeep, Reason: "won"},
		{Trial: rules.Trial{ID: "lost", Changes: []rules.Action{{Kind: rules.ModuleParam, Target: "zfs_arc_max", Value: "1"}}},
			Verdict: experiment.VerdictReject, Reason: "lost"},
	}
	if err := r.Save(fs, "/results.json"); err != nil {
		t.Fatal(err)
	}
	return "/results.json"
}

func TestApplyResults(t *testing.T) {
	r, fs := fakeSystem(t)
	file := writeResults(t, fs, "testhost", "off")
	jd := []string{"--journal-dir", "/journal"}

	exitCode, stdOut, stdErr := runEntrypoint(t, append(jd, "apply", file, "--dry-run")...)
	if exitCode != 0 || !strings.Contains(stdOut, "[apply]") || r.Called("zfs set compression=lz4 tank") {
		t.Fatalf("dry run (%d): %s %s", exitCode, stdOut, stdErr)
	}
	exitCode, stdOut, stdErr = runEntrypoint(t, append(jd, "apply", file)...)
	if exitCode != 0 || !r.Called("zfs set compression=lz4 tank") {
		t.Fatalf("apply (%d): %s %s", exitCode, stdOut, stdErr)
	}
	if b, _ := afero.ReadFile(fs, "/sys/module/zfs/parameters/zfs_arc_max"); string(b) != "0\n" {
		t.Errorf("a trial that lost was applied: zfs_arc_max=%q", b)
	}
	exitCode, stdOut, _ = runEntrypoint(t, append(jd, "apply", file)...)
	if exitCode != 0 || !strings.Contains(stdOut, "[already set]") || !strings.Contains(stdOut, "Nothing to change") {
		t.Errorf("second apply (%d): %s", exitCode, stdOut)
	}
	exitCode, _, _ = runEntrypoint(t, append(jd, "rollback")...)
	if exitCode != 0 || !r.Called("zfs inherit compression tank") {
		t.Errorf("rollback of an applied results file (%d)", exitCode)
	}
}

func TestApplyResultsRefusesDriftAndOtherHosts(t *testing.T) {
	r, fs := fakeSystem(t)
	file := writeResults(t, fs, "testhost", "gzip") // compression is off now, not gzip
	exitCode, stdOut, stdErr := runEntrypoint(t, "--journal-dir", "/journal", "apply", file)
	if exitCode == 0 || !strings.Contains(stdOut, "[drifted]") || r.Called("zfs set compression=lz4 tank") {
		t.Fatalf("drifted setting applied (%d): %s %s", exitCode, stdOut, stdErr)
	}
	exitCode, _, _ = runEntrypoint(t, "--journal-dir", "/journal", "apply", file, "--force")
	if exitCode != 0 || !r.Called("zfs set compression=lz4 tank") {
		t.Fatalf("--force should apply (%d)", exitCode)
	}

	file = writeResults(t, fs, "elsewhere", "off")
	if exitCode, _, _ = runEntrypoint(t, "--journal-dir", "/journal", "apply", file); exitCode == 0 {
		t.Error("results from another host must need --force")
	}
}
