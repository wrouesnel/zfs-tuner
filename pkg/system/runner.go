// Package system abstracts running external commands so the collector and tuner can be tested
// against recorded output.
package system

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"strings"
	"sync"

	"github.com/pkg/errors"
	logutil "github.com/wrouesnel/go.logutil"
	"go.uber.org/zap"
)

// Runner runs external commands.
type Runner interface {
	// Run runs a command to completion and returns its standard output.
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	// Stream starts a long-running command and returns its standard output. Cancelling ctx kills
	// the command; closing the reader releases it.
	Stream(ctx context.Context, name string, args ...string) (io.ReadCloser, error)
}

// ExecRunner runs commands on the local machine.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	logutil.FromCtx(ctx).Debug("Running command", zap.String("cmd", name), zap.Strings("args", args))
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		// The first line of stderr says what went wrong; the rest (zdb's assertion backtraces,
		// for instance) is noise in a report.
		msg, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		return out, errors.Wrapf(err, "%s %s: %s", name, strings.Join(args, " "), msg)
	}
	return out, nil
}

// Stream implements Runner.
func (ExecRunner) Stream(ctx context.Context, name string, args ...string) (io.ReadCloser, error) {
	logutil.FromCtx(ctx).Debug("Streaming command", zap.String("cmd", name), zap.Strings("args", args))
	cmd := exec.CommandContext(ctx, name, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errors.Wrap(err, "stdout pipe")
	}
	if err := cmd.Start(); err != nil {
		return nil, errors.Wrapf(err, "starting %s", name)
	}
	return &streamReader{ReadCloser: stdout, cmd: cmd}, nil
}

type streamReader struct {
	io.ReadCloser
	cmd  *exec.Cmd
	once sync.Once
}

// Close stops the command. It is safe to call more than once, from several goroutines:
// exec.Cmd.Wait must only be called once.
func (s *streamReader) Close() error {
	s.once.Do(func() {
		_ = s.ReadCloser.Close()
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		_ = s.cmd.Wait()
	})
	return nil
}
