package relay

import (
	"context"
	"io"
	"os"
	"regexp"
	"sync"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
)

// script plays one command: it reads in, writes out and errOut, and returns
// the command's result. It runs on its own goroutine, as a process would.
type script func(ctx context.Context, in io.Reader, out, errOut io.Writer) error

// fakeExec is a shell.Executor that records each command and plays the script
// answer gives for it, which is handed the command's own arguments.
type fakeExec struct {
	answer func(args []string) script

	mu   sync.Mutex
	ran  [][]string
	live int // commands started and not yet ended
}

// localPort is the part of a command line that names a port this process
// picked, which differs from run to run.
var localPort = regexp.MustCompile(`127\.0\.0\.1:\d+$`)

func (f *fakeExec) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	args := make([]string, len(cmd.Args))
	for i, a := range cmd.Args {
		args[i] = localPort.ReplaceAllString(a, "127.0.0.1:PORT")
	}
	f.mu.Lock()
	f.ran = append(f.ran, args)
	f.live++
	f.mu.Unlock()

	play := f.answer(cmd.Args)
	return shelltest.Func(func(ctx context.Context, ec *shelltest.ExecCtx) error {
		defer func() {
			f.mu.Lock()
			f.live--
			f.mu.Unlock()
		}()
		return play(ctx, ec.Stdin, ec.Stdout, ec.Stderr)
	}).Exec(ctx, cmd)
}

// command is a remote command of a stdio that f plays, as it plays what it
// executes.
func (f *fakeExec) command(args ...string) Command { return fakeCommand{f: f, args: args} }

type fakeCommand struct {
	f    *fakeExec
	args []string
}

func (c fakeCommand) Start(ctx context.Context, tty *os.File, out, errOut io.Writer) Started {
	f := c.f
	f.mu.Lock()
	f.ran = append(f.ran, c.args)
	f.live++
	f.mu.Unlock()
	s := &fakeStarted{done: make(chan struct{})}
	var in io.Reader = tty
	var pr *os.File
	if tty == nil {
		// An operating system pipe, as a process's stdin is, so a write after
		// the command ended fails as it would there.
		var err error
		if pr, s.stdin, err = os.Pipe(); err != nil {
			panic(err)
		}
		in = pr
	}
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	play := f.answer(c.args)
	go func() {
		defer close(s.done)
		s.err = play(ctx, in, out, errOut)
		if pr != nil {
			_ = pr.Close()
		}
		f.mu.Lock()
		f.live--
		f.mu.Unlock()
	}()
	return s
}

type fakeStarted struct {
	stdin *os.File
	done  chan struct{}
	err   error
}

func (s *fakeStarted) Stdin() io.WriteCloser {
	if s.stdin == nil {
		return nil
	}
	return s.stdin
}

func (s *fakeStarted) Done() <-chan struct{} { return s.done }

func (s *fakeStarted) Wait() error {
	<-s.done
	return s.err
}

// commands is what f ran since the last call, and forgets it.
func (f *fakeExec) commands() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ran := f.ran
	f.ran = nil
	return ran
}

func (f *fakeExec) running() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live
}

// untilDone is a long-running process: it runs until its context ends.
func untilDone(ctx context.Context, _ io.Reader, _, _ io.Writer) error {
	<-ctx.Done()
	return ctx.Err()
}

// writes is a process that writes text to its stdout and then runs on until
// its context ends.
func writes(text string) script {
	return func(ctx context.Context, _ io.Reader, out, _ io.Writer) error {
		if _, err := io.WriteString(out, text); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
}
