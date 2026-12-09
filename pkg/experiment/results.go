package experiment

import (
	"encoding/json"
	"fmt"
	"path"
	"time"

	"github.com/chigopher/pathlib"
	"github.com/pkg/errors"
	"github.com/spf13/afero"

	"github.com/wrouesnel/zfs-tuner/pkg/rules"
)

// ResultsFormat identifies a results file.
const ResultsFormat = "zfs-tuner-experiment/v1"

// Results is what a run of experiments writes: every trial's outcome, and so the changes that
// won, ready to be applied later (`zfs-tuner apply`) without running the experiments again.
type Results struct {
	Format    string    `json:"format"`
	Version   string    `json:"version"`
	Host      string    `json:"host"`
	CreatedAt time.Time `json:"created_at"`
	Results   []*Result `json:"results"`
}

// NewResults starts an empty results file for a host.
func NewResults(host, version string, now time.Time) *Results {
	return &Results{Format: ResultsFormat, Version: version, Host: host, CreatedAt: now}
}

// Save writes the results to p, replacing the file whole so a reader never sees half of it.
func (r *Results) Save(fs afero.Fs, p string) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp := pathlib.NewPath(p+".tmp", pathlib.PathWithAfero(fs))
	if err := tmp.WriteFileMode(b, 0o640); err != nil {
		return errors.Wrapf(err, "writing %s", tmp)
	}
	return errors.Wrapf(tmp.Rename(pathlib.NewPath(p, pathlib.PathWithAfero(fs))), "saving %s", p)
}

// LoadResults reads a results file.
func LoadResults(fs afero.Fs, p string) (*Results, error) {
	b, err := pathlib.NewPath(p, pathlib.PathWithAfero(fs)).ReadFile()
	if err != nil {
		return nil, err
	}
	r := &Results{}
	if err := json.Unmarshal(b, r); err != nil || r.Format != ResultsFormat {
		return nil, errors.Errorf("%s is not a zfs-tuner experiment results file", p)
	}
	return r, nil
}

// Winners returns the results whose trial was judged worth keeping. With patterns (trial IDs or
// path.Match patterns), only those trials are considered.
func (r *Results) Winners(patterns ...string) []*Result {
	var out []*Result
	for _, res := range r.Results {
		if res == nil || res.Verdict != VerdictKeep {
			continue
		}
		if len(patterns) > 0 && !matchAny(res.Trial.ID, patterns) {
			continue
		}
		out = append(out, res)
	}
	return out
}

// Changes returns the changes of the winning trials (see Winners), in order. Each change's
// Current is the value the setting had when the experiment started. It fails if two winning
// trials set the same setting to different values: they were tested alone, so which is better
// together is unknown, and the caller has to choose.
func (r *Results) Changes(patterns ...string) ([]rules.Action, error) {
	var out []rules.Action
	by := map[string]string{} // setting -> trial that set it
	for _, res := range r.Winners(patterns...) {
		for _, a := range res.Trial.Changes {
			key := SettingKey(a)
			if prev, ok := by[key]; ok {
				for _, o := range out {
					if SettingKey(o) == key && o.Value != a.Value {
						return nil, errors.Errorf("trials %s and %s both won but set %s differently (%s, %s): choose one with --trial",
							prev, res.Trial.ID, key, o.Value, a.Value)
					}
				}
				continue
			}
			by[key] = res.Trial.ID
			out = append(out, a)
		}
	}
	return out, nil
}

// SettingKey names the setting an action changes, e.g. module-param zfs_txg_timeout.
func SettingKey(a rules.Action) string {
	if a.Property == "" {
		return fmt.Sprintf("%s %s", a.Kind, a.Target)
	}
	return fmt.Sprintf("%s %s/%s", a.Kind, a.Target, a.Property)
}

func matchAny(s string, patterns []string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, s); ok || p == s {
			return true
		}
	}
	return false
}
