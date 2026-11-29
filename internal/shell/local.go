package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// local runs a command on this machine.
type local struct{}

// NewLocal is the leaf Executor that runs each command on this machine.
func NewLocal() Executor { return local{} }

// Exec starts the command as a child process with no intermediate shell.
func (local) Exec(ctx context.Context, cmd Command) Execution {
	stdio, err := OpenStdio(ctx, cmd)
	if err != nil {
		return finished(nil, err)
	}
	if len(cmd.Args) == 0 {
		return finished(stdio, errors.New("shell: a command needs a program"))
	}
	c := exec.CommandContext(ctx, cmd.Args[0], cmd.Args[1:]...)
	c.Dir = cmd.Dir
	c.Stdin, c.Stdout, c.Stderr = stdio.Stdin, stdio.Stdout, stdio.Stderr
	c.WaitDelay = cmd.waitTimeout()
	if cmd.Interrupt != nil {
		c.Cancel = func() error { return c.Process.Signal(cmd.Interrupt) }
	}
	// Without variables of its own the child inherits this process's
	// environment, which local tools (git, ssh, mutagen, tmux) need for PATH
	// and ssh-agent; its own are added to it.
	if cmd.Env.Len() > 0 {
		c.Env = append(os.Environ(), cmd.Env.Reveal()...)
	}
	if err := c.Start(); err != nil {
		return finished(stdio, err)
	}
	stdio.notifyStarted()
	return NewExec(stdio, func() error { return exited(c.Wait()) })
}

// exited is a finished command's error. A command that succeeded while a child
// it left behind still held its output open succeeded: what it wrote had
// arrived by the time the wait timeout stopped waiting for the rest.
func exited(err error) error {
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}

// dryRun prints each command and runs nothing.
type dryRun struct {
	plan io.Writer
}

// NewDryRun is the leaf Executor for a dry run: it prints each command to plan
// as a line that can be pasted into a shell, and runs nothing. A command that
// only reads a state is given a NewLocal leaf instead, so it stays real.
func NewDryRun(plan io.Writer) Executor { return dryRun{plan: plan} }

// Exec prints the command; the execution ran nothing and succeeded unless the
// plan could not be written.
func (d dryRun) Exec(ctx context.Context, cmd Command) Execution {
	// A plan line that a shell would parse differently is refused rather than
	// printed as one that can be pasted.
	if err := refuseBadKeys("dry-run", cmd); err != nil {
		return NewExecError(ctx, cmd, err)
	}
	if _, err := fmt.Fprintln(d.plan, cmd.plan()); err != nil {
		return NewExecError(ctx, cmd, err)
	}
	return NewExecError(ctx, cmd, nil)
}
