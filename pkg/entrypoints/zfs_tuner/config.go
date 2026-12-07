package zfs_tuner

import (
	"github.com/chigopher/pathlib"
	"go.yaml.in/yaml/v4"

	"github.com/wrouesnel/zfs-tuner/pkg/experiment"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
)

// DefaultConfigPaths are tried in order when --config-file isn't given. None of them needs to
// exist: the defaults apply without a configuration file.
//
//nolint:gochecknoglobals
var DefaultConfigPaths = []string{"zfs-tuner.yml", "/etc/zfs-tuner/zfs-tuner.yml"}

// UnmarshalConfig wraps the yaml.Unmarshaling process for entrypoint configuration files.
func UnmarshalConfig(path *pathlib.Path, config *EntrypointConfig) error {
	configFile, err := path.Open()
	if err != nil {
		return err
	}
	defer configFile.Close()

	loader, err := yaml.NewLoader(configFile, YamlOption())
	if err != nil {
		return err
	}
	return loader.Load(config)
}

// YamlOption returns the correct YAML options for decoding entrypoint configuration.
func YamlOption() yaml.Option {
	return yaml.Options()
}

// EntrypointConfig unmarshals to configure the application.
type EntrypointConfig struct {
	// JournalDir holds the journals of applied changes, used by rollback.
	JournalDir string `yaml:"journal_dir"`
	// Analysis sets rule thresholds and exclusions.
	Analysis rules.Options `yaml:"analysis"`
	// Experiment sets the defaults of the experiment command.
	Experiment experiment.Options `yaml:"experiment"`
}

// DefaultConfig is the configuration used when no file is found.
func DefaultConfig() EntrypointConfig {
	return EntrypointConfig{
		JournalDir: "/var/lib/zfs-tuner",
		Analysis:   rules.Options{Thresholds: rules.DefaultThresholds()},
		Experiment: experiment.DefaultOptions(),
	}
}
