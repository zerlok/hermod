// Package openssh reaches a remote with the OpenSSH client: the ssh and login
// wrappers every adapter that runs a command there builds on, the hosts the
// user's ssh configuration names, and a remote host as the relay.Forwards of
// its Net relays and the workspace.Runner of a run once.
package openssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// Host is a remote host reached over ssh.
type Host struct {
	exec shell.Executor
	read shell.Executor
	host string
}

var (
	_ relay.Forwards   = Host{}
	_ workspace.Runner = Host{}
)

// New is host: exec runs what changes the remote, the dry-run leaf in a dry
// run, and read what only reads a state, which always runs.
func New(exec, read shell.Executor, host string) Host {
	return Host{exec: exec, read: read, host: host}
}

// readyLine is what the remote command of a forward's connection prints once
// it runs, by which time the forward is bound: ssh requests its forwards before
// the session that runs the command and the server answers in order, so with
// ExitOnForwardFailure a refused forward ends ssh before the line can arrive.
const readyLine = "hermod-net-ready"

// errPortTaken is a remote port another process listens on.
var errPortTaken = errors.New("another process listens on it on the remote")

// takenStatus is what the listening script exits with for a port taken.
const takenStatus = 3

// socketTables are where Linux lists its TCP sockets, IPv4's and IPv6's.
var socketTables = []string{"/proc/net/tcp", "/proc/net/tcp6"}

// listening exits with its first argument when a socket in the tables after
// the second argument listens on the port the second names, and with 0
// otherwise. A socket listening on the port on any address counts: one on an
// address other than the loopback leaves the forward free to bind, but telling
// them apart means decoding each table's addresses in the remote's byte order,
// and such a port is in use on the remote all the same. A table that is
// missing, as on a remote that is no Linux, lists nothing, so ssh's own report
// is all there is there.
const listening = `taken=$1 port=$(printf '%04X' "$2")
shift 2
for t; do
  [ -r "$t" ] || continue
  awk -v p=":$port" -v taken="$taken" 'FNR > 1 && $4 == "0A" && substr($2, length($2) - 4) == p { exit taken }' "$t" || exit
done
exit 0`

// Forward checks that no process listens on remotePort, then runs `ssh -R` on
// a connection of its own, which lasts until ctx ends.
func (h Host) Forward(ctx context.Context, remotePort, localPort int) (relay.Forwarding, error) {
	if err := h.free(ctx, remotePort); err != nil {
		return nil, err
	}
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

// free fails when another process listens on port on the remote. ssh asks
// sshd to listen on localhost, both 127.0.0.1 and ::1, and sshd counts the
// forward set up once either address binds, so a port taken on one family
// alone passes ExitOnForwardFailure, and the forward reaches only the callers
// that pick the other. A bind address per family would not help: sshd ignores
// the address a client asks for unless its GatewayPorts lets the client choose,
// and it does not by default. A process can still take the port between the
// check and the bind; the forward's own failure covers that once it takes
// both families.
func (h Host) free(ctx context.Context, port int) error {
	var stderr bytes.Buffer
	_, err := shell.Run(ctx, NewSSH(h.read, h.host),
		shell.WithArgs("sh", "-c", listening, "sh", strconv.Itoa(takenStatus), strconv.Itoa(port)),
		shell.WithArgs(socketTables...),
		shell.WithStderrWriter(&stderr),
	)
	if code, ok := shell.ExitCode(err); ok && code == takenStatus {
		return errPortTaken
	}
	if err != nil {
		return fmt.Errorf("read the remote's sockets: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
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
