// Package openssh reaches a remote with the OpenSSH client: the ssh and login
// wrappers every adapter that runs a command there builds on, the hosts the
// user's ssh configuration names, and a remote host as the relay.Forwards of
// its Net relays and the workspace.Runner of a run once.
package openssh

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// Host is a remote host reached over ssh.
type Host struct {
	exec shell.Executor
	host string
}

var (
	_ relay.Forwards   = Host{}
	_ workspace.Runner = Host{}
)

// New is host, its ssh run on exec: the dry-run leaf in a dry run.
func New(exec shell.Executor, host string) Host { return Host{exec: exec, host: host} }

// readyLine is what the remote command of a forward's connection prints once
// it runs, by which time the forward is bound: ssh requests its forwards before
// the session that runs the command and the server answers in order, so with
// ExitOnForwardFailure a refused forward ends ssh before the line can arrive.
const readyLine = "hermod-net-ready"

// Forward runs `ssh -R` on a connection of its own, which lasts until ctx ends.
func (h Host) Forward(ctx context.Context, remotePort, localPort int) (relay.Forwarding, error) {
	ssh := NewSSH(h.exec, h.host, WithoutSharedMaster(), WithExitOnForwardFailure(), WithReverseForward(remotePort, localPort))
	var stderr bytes.Buffer
	lines := make(chan string)
	ex := ssh.Exec(ctx, shell.NewCommand(
		// cat keeps the connection open until this process ends it, and never
		// reads anything: the input is a pipe nothing is written to.
		shell.WithArgs("sh", "-c", "echo "+readyLine+" && exec cat >/dev/null"),
		shell.WithStdinPipe(),
		shell.WithStdoutLines(serder.Strings, lines),
		shell.WithStderrWriter(&stderr),
	))
	ready := make(chan bool, 1)
	go func() {
		// A remote's rc files may print before the command runs, so the line is
		// looked for rather than expected first. The run waits for its lines,
		// so every one is received until the channel closes.
		ok := false
		for line := range lines {
			if !ok && line == readyLine {
				ok = true
				ready <- true
			}
		}
		if !ok {
			ready <- false
		}
	}()
	select {
	case ok := <-ready:
		if !ok {
			// Closing the input ends a command still running, so the wait cannot
			// outlast a connection whose output ended early.
			_ = ex.Stdin().Close()
			err := ex.Wait()
			if err == nil {
				err = relay.ErrEnded
			}
			return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
	case <-ctx.Done():
		// The connection ends with ctx; it is reaped here, since nobody waits
		// for it yet.
		_ = ex.Stdin().Close()
		_ = ex.Wait()
		return nil, ctx.Err()
	}
	return forwarding{ex: ex}, nil
}

type forwarding struct{ ex shell.Execution }

func (f forwarding) Wait() error {
	err := f.ex.Wait()
	_ = f.ex.Stdin().Close()
	return err
}

// inDir runs its arguments after the first in the directory the first names,
// or in the remote user's home when that directory does not exist, so a run
// sees the project's files wherever the project is.
const inDir = `cd -- "$1" 2>/dev/null || cd; shift; exec "$@"`

// Run runs args under the remote user's login shell over ssh. A program that
// ran and failed, ssh's own 255 among them, is its Exit.
func (h Host) Run(ctx context.Context, dir string, args []string, streams workspace.Streams) (workspace.Exit, error) {
	_, err := shell.Run(ctx, NewLogin(NewSSH(h.exec, h.host)),
		shell.WithArgs("sh", "-c", inDir, "sh", dir),
		shell.WithArgs(args...),
		shell.WithStdinReader(streams.In),
		shell.WithStdoutWriter(streams.Out),
		shell.WithStderrWriter(streams.Err),
	)
	// A negative code is a process a signal ended: there is no code to pass on.
	if code, ok := shell.ExitCode(err); ok && code > 0 {
		return workspace.Exit{Code: code}, nil
	}
	return workspace.Exit{}, err
}
