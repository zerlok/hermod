// Package shelltest is a shell.Executor for tests: a Mock records every command
// it is asked to run and answers each one with the side effect it was built
// with, so a package that runs commands tests itself without a fake shell of
// its own. A Mock opens a command's streams as a real executor does, so its
// caller gets the pipes and channels it asked for, and the side effect plays
// the process on the other ends.
package shelltest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zerlok/hermod/internal/adapters/shell"
)

// Option configures a Mock at construction.
type Option interface {
	apply(*Mock)
}

type optionFunc func(*Mock)

func (fn optionFunc) apply(m *Mock) { fn(m) }

// ExecCtx is one command as its side effect plays the process: its number,
// counted from 0, the command as given, and the process's ends of its
// streams, never nil: an empty stdin and discarded outputs where the command
// gave none.
type ExecCtx struct {
	Id     int
	Cmd    shell.Command
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Effect plays one command's process: what it returns is the command's result.
type Effect func(ctx context.Context, ec *ExecCtx) error

// WithEffect answers each command with effect. The options that set a side
// effect are alternatives: the last one given is used.
func WithEffect(effect Effect) Option {
	return optionFunc(func(m *Mock) { m.effect = effect })
}

// Result is what a command with Args writes, each line ended, and the error
// it ends with.
type Result struct {
	Args   []string
	Stdout []string
	Stderr []string
	Err    error
}

// WithResults answers each command by its arguments: once its stdin ends, it
// writes the matching entry's output and ends with its error. A command no
// entry matches ends with an error and writes nothing.
func WithResults(results ...Result) Option {
	table := map[string]Result{}
	for _, r := range results {
		table[shell.JoinArgs(r.Args)] = r
	}
	return WithEffect(func(ctx context.Context, ec *ExecCtx) error {
		r, ok := table[shell.JoinArgs(ec.Cmd.Args)]
		if !ok {
			return fmt.Errorf("shelltest: no result for %d, %q", ec.Id, ec.Cmd.Args)
		}
		return Plan{
			StepFunc(func(_ context.Context, ec *ExecCtx) error {
				_, err := io.Copy(io.Discard, ec.Stdin)
				return err
			}),
			WithStepWriteStdoutTextLines(r.Stdout...),
			WithStepWriteStderrTextLines(r.Stderr...),
			StepFunc(func(context.Context, *ExecCtx) error { return r.Err }),
		}.run(ctx, ec)
	})
}

// WithPlans runs the i-th command as the i-th Plan. A command past the last
// ends with an error.
func WithPlans(plans ...Plan) Option {
	return WithEffect(func(ctx context.Context, ec *ExecCtx) error {
		if ec.Id >= len(plans) {
			return fmt.Errorf("shelltest: no plan for command %d, %q", ec.Id, ec.Cmd.Args)
		}
		return plans[ec.Id].run(ctx, ec)
	})
}

// StepRunner is one step of a command's run.
type StepRunner interface {
	RunStep(ctx context.Context, ec *ExecCtx) error
}

// StepFunc is a StepRunner of a function.
type StepFunc func(ctx context.Context, ec *ExecCtx) error

func (fn StepFunc) RunStep(ctx context.Context, ec *ExecCtx) error { return fn(ctx, ec) }

// Plan is one command's run: its steps in order, up to the first that fails,
// whose error the command ends with.
type Plan []StepRunner

func (p Plan) run(ctx context.Context, ec *ExecCtx) error {
	for _, step := range p {
		if err := step.RunStep(ctx, ec); err != nil {
			return err
		}
	}
	return nil
}

// WithStepWait waits d, or until the context is done.
func WithStepWait(d time.Duration) StepRunner {
	return StepFunc(func(ctx context.Context, _ *ExecCtx) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	})
}

// WithStepReadAllStdinText reads stdin to its end and sends what it read on
// content, then closes content.
func WithStepReadAllStdinText(content chan<- string) StepRunner {
	return StepFunc(func(ctx context.Context, ec *ExecCtx) error {
		defer close(content)
		buf, err := io.ReadAll(ec.Stdin)
		if sendErr := sendVal(ctx, content, string(buf)); sendErr != nil {
			return sendErr
		}
		return err
	})
}

// WithStepReadStdinTextLines reads up to n lines from stdin and sends each on
// lines without its line end, then closes lines. A last line stdin ends
// without a line end is sent too.
func WithStepReadStdinTextLines(lines chan<- string, n int) StepRunner {
	return StepFunc(func(ctx context.Context, ec *ExecCtx) error {
		defer close(lines)
		reader := bufio.NewReader(ec.Stdin)
		for range n {
			line, err := reader.ReadString('\n')
			if line != "" {
				if sendErr := sendVal(ctx, lines, strings.TrimSuffix(line, "\n")); sendErr != nil {
					return sendErr
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// WithStepWriteStdoutTextLines writes the lines to stdout, each ended.
func WithStepWriteStdoutTextLines(line ...string) StepRunner {
	return StepFunc(func(_ context.Context, ec *ExecCtx) error { return writeLines(ec.Stdout, line) })
}

// WithStepWriteStderrTextLines writes the lines to stderr, each ended.
func WithStepWriteStderrTextLines(line ...string) StepRunner {
	return StepFunc(func(_ context.Context, ec *ExecCtx) error { return writeLines(ec.Stderr, line) })
}

func writeLines(w io.Writer, lines []string) error {
	if len(lines) == 0 {
		return nil
	}
	_, err := io.WriteString(w, strings.Join(lines, "\n")+"\n")
	return err
}

// sendVal hands v to a test that may have stopped reading: a step must not
// outlive its command's context.
func sendVal(ctx context.Context, ch chan<- string, v string) error {
	select {
	case ch <- v:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// New is a Mock answering with the side effect its options set. Without one,
// every command ends with an error.
func New(opts ...Option) *Mock {
	m := &Mock{}
	for _, opt := range opts {
		opt.apply(m)
	}
	if m.effect == nil {
		m.effect = func(_ context.Context, ec *ExecCtx) error {
			return fmt.Errorf("shelltest: no side effect for %q", ec.Cmd.Args)
		}
	}
	return m
}

// Func is a Mock answering every command with fn.
func Func(fn Effect) *Mock { return New(WithEffect(fn)) }

// Mock is a shell.Executor that records each command and answers it with its
// side effect. It is safe for concurrent use.
type Mock struct {
	effect Effect

	mux   sync.Mutex
	state Snapshot
}

var _ shell.Executor = (*Mock)(nil)

// Exec records cmd and runs its side effect on the process's ends of the
// command's streams. The side effect's result is recorded before the
// execution is done, so a Snapshot taken after Wait shows it.
func (m *Mock) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	m.mux.Lock()
	id := len(m.state)
	m.state = append(m.state, ExecState{Id: id, Cmd: cmd})
	m.mux.Unlock()

	stdio, err := shell.OpenStdio(ctx, cmd)
	if err != nil {
		m.record(id, err)
		return shell.NewExecError(ctx, cmd, err)
	}
	ec := &ExecCtx{Id: id, Cmd: cmd, Stdin: stdio.Stdin, Stdout: stdio.Stdout, Stderr: stdio.Stderr}
	if ec.Stdin == nil {
		ec.Stdin = strings.NewReader("")
	}
	if ec.Stdout == nil {
		ec.Stdout = io.Discard
	}
	if ec.Stderr == nil {
		ec.Stderr = io.Discard
	}
	return shell.NewExec(stdio, func() error {
		err := m.effect(ctx, ec)
		m.record(id, err)
		return err
	})
}

func (m *Mock) record(id int, err error) {
	m.mux.Lock()
	defer m.mux.Unlock()
	m.state[id].Err = err
	m.state[id].IsDone = true
}

// Snapshot is the state of every command the Mock was asked to run, as of now.
func (m *Mock) Snapshot() Snapshot {
	m.mux.Lock()
	defer m.mux.Unlock()
	return slices.Clone(m.state)
}

// Snapshot is the state of a Mock's commands, in the order they were run.
type Snapshot []ExecState

// ExecState is one command's state: the side effect's result once it is done.
type ExecState struct {
	Id     int
	Cmd    shell.Command
	Err    error
	IsDone bool
}

func (s Snapshot) Len() int { return len(s) }

func (s Snapshot) CountLive() int { return len(s) - s.CountDone() }

func (s Snapshot) CountDone() (n int) {
	for _, es := range s {
		if es.IsDone {
			n++
		}
	}
	return n
}

func (s Snapshot) SelectLive() Snapshot {
	return slices.DeleteFunc(slices.Clone(s), func(es ExecState) bool { return es.IsDone })
}

func (s Snapshot) SelectDone() Snapshot {
	return slices.DeleteFunc(slices.Clone(s), func(es ExecState) bool { return !es.IsDone })
}

// Commands are the commands, in order; nil for none.
func (s Snapshot) Commands() []shell.Command {
	if len(s) == 0 {
		return nil
	}
	cmds := make([]shell.Command, len(s))
	for i, es := range s {
		cmds[i] = es.Cmd
	}
	return cmds
}

// Args are the arguments of each command, in order; nil for none.
func (s Snapshot) Args() [][]string {
	if len(s) == 0 {
		return nil
	}
	args := make([][]string, len(s))
	for i, es := range s {
		args[i] = slices.Clone(es.Cmd.Args)
	}
	return args
}

// HasArgs reports whether a command with exactly args was run.
func (s Snapshot) HasArgs(args ...string) bool {
	return slices.ContainsFunc(s, func(es ExecState) bool { return slices.Equal(es.Cmd.Args, args) })
}

// HasCommand reports whether a command equal to cmd in every field, its
// streams included, was run.
func (s Snapshot) HasCommand(cmd shell.Command) bool {
	return slices.ContainsFunc(s, func(es ExecState) bool { return reflect.DeepEqual(es.Cmd, cmd) })
}
