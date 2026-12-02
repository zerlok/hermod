package openssh

import (
	"context"
	"strconv"

	"github.com/zerlok/hermod/internal/adapters/shell"
)

// ssh runs the inner command on host over ssh. The command is collapsed into a
// single shell-quoted argument because ssh joins its trailing arguments with
// spaces and the remote's shell parses them again; a quoted single string
// survives that round trip intact.
type ssh struct {
	inner    shell.Executor
	host     string
	tty      bool
	noMaster bool
	failFast bool
	reverse  []string // extra flags for -R reverse forwards; empty for plain ssh
}

// SSHOption configures an ssh wrapper at construction.
type SSHOption func(*ssh)

// WithTty requests a pty on the remote (-t), for a command a terminal attaches
// to.
func WithTty() SSHOption {
	return func(s *ssh) {
		s.tty = true
	}
}

// WithoutSharedMaster makes the connection its own, never multiplexed over a
// ControlMaster the user's ssh config may set up. A connection that carries its
// own forward needs this: a forward requested through a shared master belongs to
// the master and outlives the connection that asked for it.
func WithoutSharedMaster() SSHOption {
	return func(s *ssh) {
		s.noMaster = true
	}
}

// WithExitOnForwardFailure makes ssh exit when a forward cannot be set up,
// for a connection that exists only to carry its forwards: without it ssh warns
// and goes on, and the connection would carry nothing.
func WithExitOnForwardFailure() SSHOption {
	return func(s *ssh) {
		s.failFast = true
	}
}

// WithReverseForward forwards remotePort on the remote's loopback to localPort
// on this machine's loopback (`-R <remotePort>:127.0.0.1:<localPort>`); repeated
// options accumulate. A forward that cannot be bound costs only what it carries:
// ssh warns on its stderr and goes on, unless WithExitOnForwardFailure is given.
func WithReverseForward(remotePort, localPort int) SSHOption {
	return func(s *ssh) {
		s.reverse = append(s.reverse, "-R", strconv.Itoa(remotePort)+":127.0.0.1:"+strconv.Itoa(localPort))
	}
}

// NewSSH wraps inner so its command runs on host over ssh.
func NewSSH(inner shell.Executor, host string, opts ...SSHOption) shell.Executor {
	s := ssh{inner: inner, host: host}
	for _, opt := range opts {
		opt(&s)
	}
	return s
}

// Exec hands the command inward as an ssh command line. Its directory and
// variables are the remote's, so they go into the remote line rather than to
// the local ssh process.
func (s ssh) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	if err := shell.RefuseSecrets("ssh", cmd); err != nil {
		return shell.NewExecError(ctx, cmd, err)
	}
	if err := shell.RefuseBadKeys("ssh", cmd); err != nil {
		return shell.NewExecError(ctx, cmd, err)
	}
	opts := []shell.CommandOption{shell.WithRewrapped(cmd), shell.WithArgs("ssh")}
	if s.tty {
		opts = append(opts, shell.WithArgs("-t"))
	}
	if s.noMaster {
		opts = append(opts, shell.WithArgs("-o", "ControlPath=none"))
	}
	if s.failFast {
		opts = append(opts, shell.WithArgs("-o", "ExitOnForwardFailure=yes"))
	}
	opts = append(opts, shell.WithArgs(s.reverse...), shell.WithArgs(s.host),
		shell.WithWrappedArgs(cmd, func(c shell.Command) []string { return []string{c.Inline()} }))
	return s.inner.Exec(ctx, shell.NewCommand(opts...))
}
