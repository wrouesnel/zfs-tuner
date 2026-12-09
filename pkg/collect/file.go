package collect

import (
	"encoding/json"

	"github.com/chigopher/pathlib"
	"github.com/pkg/errors"
	"github.com/spf13/afero"
)

// LoadRecording reads a recording written by Save (or `zfs-tuner collect`).
func LoadRecording(fs afero.Fs, p string) (*Recording, error) {
	b, err := pathlib.NewPath(p, pathlib.PathWithAfero(fs)).ReadFile()
	if err != nil {
		return nil, err
	}
	rec := &Recording{}
	if err := json.Unmarshal(b, rec); err != nil {
		return nil, errors.Wrapf(err, "parsing recording %s", p)
	}
	if rec.Format != RecordingFormat || rec.Snapshot == nil {
		return nil, errors.Errorf("%s is not a zfs-tuner recording (format %q)", p, rec.Format)
	}
	return rec, nil
}

// Save writes the recording to p as JSON.
func (r *Recording) Save(fs afero.Fs, p string) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return errors.Wrapf(pathlib.NewPath(p, pathlib.PathWithAfero(fs)).WriteFileMode(b, 0o640), "writing %s", p)
}
