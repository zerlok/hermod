package shell

import (
	"context"

	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// Host is the workstation exec runs on as the workspace.Runner of a run once.
type Host struct{ exec Executor }

var _ workspace.Runner = Host{}

// NewHost is the workstation exec runs on.
func NewHost(exec Executor) Host { return Host{exec: exec} }

// Run runs args in dir, or where exec runs a command by default when dir is
// "". A program that ran and failed is its Exit.
func (h Host) Run(ctx context.Context, dir string, args []string, streams workspace.Streams) (workspace.Exit, error) {
	_, err := Run(ctx, h.exec,
		WithDir(dir),
		WithArgs(args...),
		WithStdinReader(streams.In),
		WithStdoutWriter(streams.Out),
		WithStderrWriter(streams.Err),
	)
	// A negative code is a process a signal ended: there is no code to pass on.
	if code, ok := ExitCode(err); ok && code > 0 {
		return workspace.Exit{Code: code}, nil
	}
	return workspace.Exit{}, err
}
