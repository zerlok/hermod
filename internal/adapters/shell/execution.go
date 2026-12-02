package shell

import (
	"context"
	"errors"
	"io"
)

// Execution is a running command: the caller's ends of the streams its
// Command gave as a Pipe, each nil otherwise, and its result.
type Execution interface {
	Stdin() io.WriteCloser
	Stdout() io.Reader
	Stderr() io.Reader
	// Done is closed once the command ended and its streams with it.
	Done() <-chan struct{}
	// Wait waits for Done and returns the result: nil when the command
	// succeeded, else an error that ExitCode reads when the process ran.
	Wait() error
}

// NewExec is the execution over stdio whose result wait returns; wait runs
// once, at once, and stdio is closed after it.
func NewExec(stdio *Stdio, wait func() error) Execution {
	e := &execution{stdio: stdio, done: make(chan struct{})}
	go func() {
		err := wait()
		e.err = errors.Join(err, stdio.Close())
		close(e.done)
	}()
	return e
}

// NewExecError is the execution of cmd that ran nothing and ended with err:
// its pipes take no input and give no output, and its channels close. ctx
// bounds what its channel streams wait for, as OpenStdio's does.
func NewExecError(ctx context.Context, cmd Command, err error) Execution {
	stdio, openErr := OpenStdio(ctx, cmd)
	return finished(stdio, errors.Join(err, openErr))
}

// finished is the execution that ended with err before any process ran.
func finished(stdio *Stdio, err error) Execution {
	e := &execution{stdio: stdio, done: make(chan struct{})}
	e.err = errors.Join(err, stdio.Close())
	close(e.done)
	return e
}

type execution struct {
	stdio *Stdio
	done  chan struct{}
	err   error
}

func (e *execution) Stdin() io.WriteCloser {
	if e.stdio == nil {
		return nil
	}
	return e.stdio.in
}

func (e *execution) Stdout() io.Reader {
	if e.stdio == nil || e.stdio.out == nil {
		return nil
	}
	return e.stdio.out
}

func (e *execution) Stderr() io.Reader {
	if e.stdio == nil || e.stdio.err == nil {
		return nil
	}
	return e.stdio.err
}

func (e *execution) Done() <-chan struct{} { return e.done }

func (e *execution) Wait() error {
	<-e.done
	return e.err
}
