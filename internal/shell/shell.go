// Package shell answers where and how a command runs. An Executor executes one
// Command and returns its Execution. The local leaf runs it on this machine
// and the dry-run leaf prints it; ssh, login and tmux rewrite the command and
// hand it inward. A caller nests the ones it needs, and the choice between
// local and dry-run is made once, at the innermost one, so nothing above it
// knows about dry-run and every wrapper is tested by the command it hands in.
package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/zerlok/hermod/internal/env"
)

// Command is one command to execute, built once.
type Command struct {
	Args []string // the program and its arguments, run with no intermediate shell
	Dir  string   // working directory; "" is the current one
	Env  env.Vars // variables added to the process environment

	// The streams, each nil for the null device. A wrapper hands them to the
	// leaf as they are, and only the leaf opens them.
	Stdin  Input
	Stdout Output
	Stderr Output

	// Interrupt, when set, is sent to the process once the context is done, in
	// place of killing it at once, so a program that has children of its own
	// can pass the signal on to them.
	Interrupt os.Signal

	// WaitTimeout bounds how long the process is waited on once it exited or
	// its context is done: one sent its Interrupt is then killed, and a child
	// it left behind that holds its output open is no longer waited for. Zero
	// is the default for the command: interruptGrace with an Interrupt, else
	// waitDelay.
	WaitTimeout time.Duration
}

// The default WaitTimeouts. waitDelay is short, as nothing the command wrote
// is lost by it: a child left behind (an ssh control master, a shell's
// background job) holds the output open after the command exited.
// interruptGrace is the time a program has to act on its Interrupt.
const (
	waitDelay      = 500 * time.Millisecond
	interruptGrace = 2 * time.Second
)

func (cmd Command) waitTimeout() time.Duration {
	switch {
	case cmd.WaitTimeout > 0:
		return cmd.WaitTimeout
	case cmd.Interrupt != nil:
		return interruptGrace
	default:
		return waitDelay
	}
}

// Inline renders a Command as one shell line, its directory and variables
// included so the line runs on its own. Every value is revealed: it is for a
// wrapper that has refused secret variables, since the line is readable in the
// process list. The caller has refused a key that is not a shell name, since a
// key is written unquoted.
func (cmd Command) Inline() string {
	return cmd.inline(func(v env.Value) string { return QuoteWord(v.Reveal()) })
}

// plan is the Command's line as a dry run prints it: a secret prints as its
// mask, so a plan shows that a credential is passed and never the credential.
func (cmd Command) plan() string {
	return cmd.inline(func(v env.Value) string { return QuoteWord(v.String()) })
}

func (cmd Command) inline(render func(env.Value) string) string {
	words := cmd.Env.Entries(render)
	if len(cmd.Args) > 0 {
		words = append(words, JoinArgs(cmd.Args))
	}
	run := strings.Join(words, " ")
	if cmd.Dir == "" {
		return run
	}
	cd := "cd " + QuoteWord(cmd.Dir)
	// "&&" needs a command after it: a line ending in it is a syntax error.
	if run == "" {
		return cd
	}
	return cd + " && " + run
}

// rewrapped is cmd with a wrapper's arguments in place of its own. Dir and Env
// are dropped, since the wrapper folded them into the arguments; the streams,
// the interrupt and the wait timeout carry through to the leaf that runs it.
func (cmd Command) rewrapped(args []string) Command {
	return Command{
		Args:        args,
		Stdin:       cmd.Stdin,
		Stdout:      cmd.Stdout,
		Stderr:      cmd.Stderr,
		Interrupt:   cmd.Interrupt,
		WaitTimeout: cmd.WaitTimeout,
	}
}

// apply makes a Command an option: the command built so far is replaced by it.
func (cmd Command) apply(command *Command) { *command = cmd }

// CommandOption builds a Command.
type CommandOption interface {
	apply(*Command)
}

type commandOptionFunc func(*Command)

func (fn commandOptionFunc) apply(cmd *Command) { fn(cmd) }

// NewCommand is the Command its options build, in order.
func NewCommand(opts ...CommandOption) Command {
	cmd := Command{}
	for _, opt := range opts {
		opt.apply(&cmd)
	}
	return cmd
}

func WithArgs(args ...string) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Args = args })
}

func WithArgsMore(more ...string) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Args = append(cmd.Args, more...) })
}

func WithDir(dir string) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Dir = dir })
}

func WithEnv(env env.Vars) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Env = env })
}

func WithStdin(in Input) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Stdin = in })
}

func WithStdinPipe() CommandOption { return WithStdin(Pipe) }

// WithStdinStrings gives the lines as the whole input, each ended.
func WithStdinStrings(lines ...string) CommandOption {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return WithStdin(InputFrom(strings.NewReader(b.String())))
}

func WithStdinLines(ch <-chan string) CommandOption { return WithStdin(InputLines(ch, Strings)) }

func WithStdout(out Output) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Stdout = out })
}

func WithStdoutPipe() CommandOption { return WithStdout(Pipe) }

func WithStdoutLines(ch chan<- string) CommandOption { return WithStdout(OutputLines(ch, Strings)) }

func WithStderr(out Output) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Stderr = out })
}

func WithStderrPipe() CommandOption { return WithStderr(Pipe) }

func WithStderrLines(ch chan<- string) CommandOption { return WithStderr(OutputLines(ch, Strings)) }

func WithStderrToStdout() CommandOption { return WithStderr(ToStdout) }

func WithInterrupt(sig os.Signal) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Interrupt = sig })
}

func WithWaitTimeout(timeout time.Duration) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.WaitTimeout = timeout })
}

// refuseSecrets is the error of a wrapper that would fold a secret variable of
// cmd into a command line, nil when cmd has none. A command line is readable
// in the process list of both machines, so a credential must reach a remote
// program through a file or its stdin instead.
func refuseSecrets(wrapper string, cmd Command) error {
	for _, p := range cmd.Env.Pairs() {
		if p.Value.IsSecret() {
			return fmt.Errorf("shell: %s cannot put the secret variable %s on a command line", wrapper, p.Key)
		}
	}
	return nil
}

// refuseBadKeys is the error of a wrapper that would write a variable of cmd
// whose key is not a shell name, nil when every key is one. The key is written
// unquoted on a line a shell parses, so any other key runs as something else:
// `A;B=1 ls` runs A, and `FOO.BAR=1 ls` runs a program of that name.
func refuseBadKeys(wrapper string, cmd Command) error {
	for _, key := range cmd.Env.Keys() {
		if !IsName(key) {
			return fmt.Errorf("shell: %s cannot put the variable %q on a command line: %w", wrapper, key, errNotAName)
		}
	}
	return nil
}

var errNotAName = errors.New("not a shell name")

// IsName reports whether key is a shell variable name, [A-Za-z_][A-Za-z0-9_]*:
// the only key a POSIX shell can set, on a command line or in a file it
// sources.
func IsName(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		letter := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !letter && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// Executor executes a command on a workstation.
type Executor interface {
	Exec(ctx context.Context, cmd Command) Execution
}

// Run executes cmd to its end.
func Run(ctx context.Context, ex Executor, cmd Command) error {
	return ex.Exec(ctx, cmd).Wait()
}

// RunCommand executes the command its options build to its end.
func RunCommand(ctx context.Context, ex Executor, opts ...CommandOption) error {
	return Run(ctx, ex, NewCommand(opts...))
}

// Text is what a command wrote, as RunText collects it.
type Text struct {
	Stdout string
	Stderr string
}

// RunText executes cmd to its end and collects what it wrote to the outputs
// it left nil.
func RunText(ctx context.Context, ex Executor, cmd Command) (Text, error) {
	var stdout, stderr bytes.Buffer
	if cmd.Stdout == nil {
		cmd.Stdout = OutputTo(&stdout)
	}
	if cmd.Stderr == nil {
		cmd.Stderr = OutputTo(&stderr)
	}
	err := Run(ctx, ex, cmd)
	return Text{Stdout: stdout.String(), Stderr: stderr.String()}, err
}
