package relay

import (
	"context"
	"io"
	"os"
	"sync"
)

// script plays one command: it reads in, writes out and errOut, and returns
// the command's result. It runs on its own goroutine, as a process would.
type script func(ctx context.Context, in io.Reader, out, errOut io.Writer) error

// fakeExec plays remote commands: it records each command and plays the
// script answer gives for it, which is handed the command's own arguments.
type fakeExec struct {
	answer func(args []string) script

	mu   sync.Mutex
	ran  [][]string
	live int // commands started and not yet ended
	left int // joins left

	joinCtx context.Context // the context the last join was started with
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

// attach is a terminal's join that f plays as it plays a command; leaving it
// ends its script as the end of its context would, and is recorded.
func (f *fakeExec) attach(args ...string) AttachCommand {
	return fakeAttach{fakeCommand{f: f, args: args}}
}

type fakeAttach struct{ c fakeCommand }

func (c fakeAttach) Start(ctx context.Context, tty *os.File, out, errOut io.Writer) Attached {
	c.c.f.mu.Lock()
	c.c.f.joinCtx = ctx
	c.c.f.mu.Unlock()
	ctx, cut := context.WithCancel(ctx)
	return fakeAttached{Started: c.c.Start(ctx, tty, out, errOut), f: c.c.f, cut: cut}
}

type fakeAttached struct {
	Started
	f   *fakeExec
	cut context.CancelFunc
}

func (a fakeAttached) Leave(context.Context) {
	a.f.mu.Lock()
	a.f.left++
	a.f.mu.Unlock()
	a.cut()
	<-a.Done()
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

func (f *fakeExec) leaves() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.left
}

func (f *fakeExec) lastJoin() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.joinCtx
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
