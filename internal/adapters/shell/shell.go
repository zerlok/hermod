// Package shell runs local processes, the library the adapters build on. An
// Executor executes one Command and returns its Execution. The local leaf
// runs it on this machine and the dry-run leaf prints it; a wrapper of another
// package, such as openssh's ssh or tmux's session, rewrites the command and
// hands it inward. A caller nests the ones it needs, and the choice between
// local and dry-run is made once, at the innermost one, so nothing above it
// knows about dry-run and every wrapper is tested by the command it hands in.
package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/zerlok/hermod/internal/core/foundation/envs"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// Command is one command to execute, built once.
type Command struct {
	Args []string  // the program and its arguments, run with no intermediate shell
	Dir  string    // working directory; "" is the current one
	Env  envs.Vars // variables added to the process environment

	// Plan is Args as a dry run prints them, nil when it prints Args. It names
	// a program that Args carry as text, such as a script handed to `sh -c`,
	// so a plan shows which script runs, with its arguments quoted once,
	// rather than the script itself quoted as deep as it is nested.
	Plan []string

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

func (cmd Command) String() string { return cmd.plan() }

// Inline renders a Command as one shell line, its directory and variables
// included so the line runs on its own. Every value is revealed: it is for a
// wrapper that has refused secret variables, since the line is readable in the
// process list. The caller has refused a key that is not a shell name, since a
// key is written unquoted.
func (cmd Command) Inline() string {
	return cmd.render(func(v envs.Value) string { return QuoteWord(v.Reveal()) })
}

// plan is the Command's line as a dry run prints it: a secret prints as its
// mask, so a plan shows that a credential is passed and never the credential.
func (cmd Command) plan() string {
	return cmd.planned().render(func(v envs.Value) string { return QuoteWord(v.String()) })
}

// planned is the Command as a dry run prints it: its Plan in place of its
// Args.
func (cmd Command) planned() Command {
	if cmd.Plan != nil {
		cmd.Args, cmd.Plan = cmd.Plan, nil
	}
	return cmd
}

// appendArgs adds args to the arguments and plan to the plan, the plan
// written out once it differs from the arguments.
func (cmd *Command) appendArgs(args, plan []string) {
	if cmd.Plan == nil && slices.Equal(args, plan) {
		cmd.Args = append(cmd.Args, args...)
		return
	}
	if cmd.Plan == nil {
		cmd.Plan = slices.Clone(cmd.Args)
	}
	cmd.Args = append(cmd.Args, args...)
	cmd.Plan = append(cmd.Plan, plan...)
}

func (cmd Command) render(render func(envs.Value) string) string {
	words := cmd.Env.ToSlice(render)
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

// apply makes a Command an option: the command built so far is replaced by it.
func (cmd Command) apply(command *Command) { *command = cmd }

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

// WithRewrapped is cmd with a wrapper's arguments in place of its own. Dir and Env
// are dropped, since the wrapper folded them into the arguments; the streams,
// the interrupt and the wait timeout carry through to the leaf that runs it.
func WithRewrapped(orig Command) CommandOption {
	return commandOptionFunc(func(cmd *Command) {
		orig.apply(cmd)
		cmd.Args = nil
		cmd.Plan = nil
		cmd.Dir = ""
		cmd.Env = envs.Vars{}
	})
}

func WithDefaults(opts ...CommandOption) CommandOption {
	command := NewCommand(opts...)
	return commandOptionFunc(func(cmd *Command) {
		if cmd.Args == nil {
			cmd.Args = command.Args
			cmd.Plan = command.Plan
		}
		if cmd.Dir == "" {
			cmd.Dir = command.Dir
		}
		if cmd.Env.Len() == 0 {
			cmd.Env = command.Env
		}
		if cmd.Stdin == nil {
			cmd.Stdin = command.Stdin
		}
		if cmd.Stdout == nil {
			cmd.Stdout = command.Stdout
		}
		if cmd.Stderr == nil {
			cmd.Stderr = command.Stderr
		}
		if cmd.Interrupt == nil {
			cmd.Interrupt = command.Interrupt
		}
		if cmd.WaitTimeout == 0 {
			cmd.WaitTimeout = command.WaitTimeout
		}
	})
}

func WithArgs(args ...string) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.appendArgs(args, args) })
}

// WithWrappedArgs adds wrap of orig to the arguments, and wrap of orig as a
// dry run prints it to the plan, for a wrapper that folds orig into its own
// arguments: a program orig's plan names stays named inside the wrapper's.
func WithWrappedArgs(orig Command, wrap func(Command) []string) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.appendArgs(wrap(orig), wrap(orig.planned())) })
}

// WithArgsOf adds the arguments of other, and its plan to the plan.
func WithArgsOf(other Command) CommandOption {
	return WithWrappedArgs(other, func(c Command) []string { return c.Args })
}

// WithPlan prints the arguments so far as plan in a dry run; the arguments
// added after it are printed as they are.
func WithPlan(plan ...string) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Plan = slices.Clone(plan) })
}

func WithArgsReset(args ...string) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Args, cmd.Plan = args, nil })
}

func WithDir(dir string) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Dir = dir })
}

func WithEnv(env envs.Vars) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Env = cmd.Env.Merge(env) })
}

func WithEnvReset(env envs.Vars) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Env = env })
}

func WithEnvVars(vars ...envs.Var) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Env = cmd.Env.Extend(vars...) })
}

func WithStdin(in Input) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Stdin = in })
}

func WithStdinPipe() CommandOption { return WithStdin(Pipe) }

func WithStdinReader(r io.Reader) CommandOption {
	return WithStdin(InputFunc(func(ctx context.Context, s *Stdio) error {
		s.Stdin = r
		return nil
	}))
}

func WithStdinBytes(lines ...[]byte) CommandOption {
	return WithStdinSlice(serder.Bytes, lines...)
}

// WithStdinStrings gives the lines as the whole input, each ended.
func WithStdinStrings(lines ...string) CommandOption {
	return WithStdinSlice(serder.Strings, lines...)
}

func WithStdinSlice[T any](e serder.Encoder[T], vs ...T) CommandOption {
	return WithStdinEncoder(serder.NewSliceEncoder(e, []byte{'\n'}), vs)
}

func WithStdinEncoder[T any](e serder.Encoder[T], v T) CommandOption {
	return WithStdin(EncodeInput(e, v))
}

func WithStdinLines[T any](ch <-chan T, e serder.Encoder[T]) CommandOption {
	return WithStdin(InputLines(ch, e))
}

func WithStdout(out Output) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Stdout = out })
}

func WithStdoutPipe() CommandOption { return WithStdout(Pipe) }

func WithStdoutWriter(ws ...io.Writer) CommandOption { return WithStdout(Tee(ws...)) }

func WithStdoutBytes(vs *[][]byte) CommandOption {
	return WithStdoutSlice(serder.Bytes, vs)
}

func WithStdoutStrings(vs *[]string) CommandOption {
	return WithStdoutSlice(serder.Strings, vs)
}

func WithStdoutSlice[T any](d serder.Decoder[T], vs *[]T) CommandOption {
	return WithStdoutDecode(serder.NewSliceDecoder(d, []byte{'\n'}), vs)
}

func WithStdoutDecode[T any](d serder.Decoder[T], v *T) CommandOption {
	return WithStdout(DecodeOutput(d, v))
}

func WithStdoutLines[T any](d serder.Decoder[T], ch chan<- T) CommandOption {
	return WithStdout(OutputLines(d, ch))
}

func WithStderr(out Output) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Stderr = out })
}

func WithStderrPipe() CommandOption { return WithStderr(Pipe) }

func WithStderrWriter(ws ...io.Writer) CommandOption { return WithStderr(Tee(ws...)) }

func WithStderrBytes(vs *[][]byte) CommandOption {
	return WithStderrSlice(serder.Bytes, vs)
}

func WithStderrStrings(vs *[]string) CommandOption {
	return WithStderrSlice(serder.Strings, vs)
}

func WithStderrSlice[T any](d serder.Decoder[T], vs *[]T) CommandOption {
	return WithStderrDecode(serder.NewSliceDecoder(d, []byte{'\n'}), vs)
}

func WithStderrDecode[T any](d serder.Decoder[T], v *T) CommandOption {
	return WithStderr(DecodeOutput(d, v))
}

func WithStderrLines[T any](d serder.Decoder[T], ch chan<- T) CommandOption {
	return WithStderr(OutputLines(d, ch))
}

func WithStderrToStdout() CommandOption { return WithStderr(ToStdout) }

func WithInterrupt(sig os.Signal) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.Interrupt = sig })
}

func WithWaitTimeout(timeout time.Duration) CommandOption {
	return commandOptionFunc(func(cmd *Command) { cmd.WaitTimeout = timeout })
}

// RefuseSecrets is the error of a wrapper that would fold a secret variable of
// cmd into a command line, nil when cmd has none. A command line is readable
// in the process list of both machines, so a credential must reach a remote
// program through a file or its stdin instead.
func RefuseSecrets(wrapper string, cmd Command) error {
	for v := range cmd.Env.Items() {
		if v.IsSecret() {
			return fmt.Errorf("shell: %s cannot put the secret variable %s on a command line", wrapper, v)
		}
	}
	return nil
}

// RefuseBadKeys is the error of a wrapper that would write a variable of cmd
// whose key is not a shell name, nil when every key is one. The key is written
// unquoted on a line a shell parses, so any other key runs as something else:
// `A;B=1 ls` runs A, and `FOO.BAR=1 ls` runs a program of that name.
func RefuseBadKeys(wrapper string, cmd Command) error {
	for v := range cmd.Env.Items() {
		if !IsName(v.Key) {
			return fmt.Errorf("shell: %s cannot put the variable %q on a command line: %w", wrapper, v, errNotAName)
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
func Run(ctx context.Context, ex Executor, opts ...CommandOption) (Command, error) {
	cmd := NewCommand(opts...)
	return cmd, ex.Exec(ctx, cmd).Wait()
}

// Text is what a command wrote, as RunText collects it.
type Text struct {
	Cmd    Command
	Stdout string
	Stderr string
}

// RunText executes the command to its end and collects what it wrote. The
// command leaves its outputs nil: RunText owns them.
func RunText(ctx context.Context, ex Executor, opts ...CommandOption) (txt Text, err error) {
	txt.Cmd = NewCommand(opts...)

	if txt.Cmd.Stdout != nil {
		err = fmt.Errorf("shell can't run and return text with custom stdout at the same time: %v", txt.Cmd)
		return
	}
	if txt.Cmd.Stderr != nil {
		err = fmt.Errorf("shell can't run and return text with custom stderr at the same time: %v", txt.Cmd)
		return
	}

	var stdout, stderr bytes.Buffer
	txt.Cmd, err = Run(ctx, ex, txt.Cmd, WithStdoutWriter(&stdout), WithStderrWriter(&stderr))
	txt.Stdout, txt.Stderr = stdout.String(), stderr.String()
	return
}
