package system

import (
	"context"
	"io"
	"strings"
	"sync"

	"github.com/pkg/errors"
)

// FakeRunner is a Runner for tests. It answers each command line (the command and its
// arguments joined by spaces) from Outputs, or from Handler if set, and records every call.
type FakeRunner struct {
	mu      sync.Mutex
	Outputs map[string]string
	// Handler, if set, answers commands not in Outputs.
	Handler func(cmdline string) (string, error)
	Calls   []string
}

// Run implements Runner.
func (f *FakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	cmdline := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.Calls = append(f.Calls, cmdline)
	out, ok := f.Outputs[cmdline]
	handler := f.Handler
	f.mu.Unlock()
	if ok {
		return []byte(out), nil
	}
	if handler != nil {
		s, err := handler(cmdline)
		return []byte(s), err
	}
	return nil, errors.Errorf("fake runner: no output for %q", cmdline)
}

// Stream implements Runner: the output of a streamed command is returned at once, then EOF
// once ctx is cancelled (as a real long-running command would be).
func (f *FakeRunner) Stream(ctx context.Context, name string, args ...string) (io.ReadCloser, error) {
	out, err := f.Run(ctx, name, args...)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(out)
		<-ctx.Done()
		_ = pw.Close()
	}()
	return pr, nil
}

// Called reports whether a command line was run.
func (f *FakeRunner) Called(cmdline string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.Calls {
		if c == cmdline {
			return true
		}
	}
	return false
}
