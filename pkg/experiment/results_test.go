package experiment_test

import (
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"

	"github.com/wrouesnel/zfs-tuner/pkg/experiment"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
)

func result(id, verdict string, changes ...rules.Action) *experiment.Result {
	return &experiment.Result{Trial: rules.Trial{ID: id, Changes: changes}, Verdict: verdict}
}

func module(name, value string) rules.Action {
	return rules.Action{Kind: rules.ModuleParam, Target: name, Value: value}
}

func TestResultsRoundTrip(t *testing.T) {
	fs := afero.NewMemMapFs()
	r := experiment.NewResults("host", "v1", time.Unix(0, 0))
	r.Results = append(r.Results, result("a", experiment.VerdictKeep, module("x", "1")))
	if err := r.Save(fs, "/out.json"); err != nil {
		t.Fatal(err)
	}
	got, err := experiment.LoadResults(fs, "/out.json")
	if err != nil {
		t.Fatal(err)
	}
	if got.Host != "host" || len(got.Results) != 1 || got.Results[0].Trial.Changes[0].Value != "1" {
		t.Errorf("%+v", got)
	}
	_ = afero.WriteFile(fs, "/rec.json", []byte(`{"format":"zfs-tuner-recording/v1"}`), 0o644)
	if _, err := experiment.LoadResults(fs, "/rec.json"); err == nil {
		t.Error("a recording is not a results file")
	}
}

func TestResultsChanges(t *testing.T) {
	r := &experiment.Results{Results: []*experiment.Result{
		result("queue.a", experiment.VerdictKeep, module("x", "4")),
		result("queue.b", experiment.VerdictReject, module("y", "1")),
		result("dirty.c", experiment.VerdictKeep, module("z", "2"), module("x", "4")),
	}}
	changes, err := r.Changes()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, c := range changes {
		keys = append(keys, c.Target+"="+c.Value)
	}
	if strings.Join(keys, ",") != "x=4,z=2" {
		t.Errorf("winning changes, each setting once: %v", keys)
	}
	if w := r.Winners("queue.*"); len(w) != 1 || w[0].Trial.ID != "queue.a" {
		t.Errorf("winners matching queue.*: %+v", w)
	}

	r.Results = append(r.Results, result("other", experiment.VerdictKeep, module("x", "8")))
	if _, err := r.Changes(); err == nil || !strings.Contains(err.Error(), "differently") {
		t.Errorf("conflicting winners must be refused: %v", err)
	}
	if changes, err := r.Changes("other"); err != nil || len(changes) != 1 {
		t.Errorf("choosing one trial resolves it: %v %v", changes, err)
	}
}
