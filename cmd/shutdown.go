package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// defaultTeardownTimeout bounds a teardown when neither --teardown-timeout nor
// HERMOD_TEARDOWN_TIMEOUT is given.
const defaultTeardownTimeout = 10 * time.Second

// shutdown is the contexts a command runs and tears down under: the run ends
// at the first SIGINT, SIGTERM or SIGHUP, and every teardown at its deadline
// or at a second SIGINT or SIGTERM.
type shutdown struct {
	run    context.Context
	forced context.Context // ended by a second SIGINT or SIGTERM
	now    func() time.Time

	signal    chan struct{} // closed at the first signal
	signalled time.Time     // the first signal's time, set before signal is closed
}

// newShutdown watches signals until stop is called.
func newShutdown(signals <-chan os.Signal, now func() time.Time) (s *shutdown, stop func()) {
	run, endRun := context.WithCancel(context.Background())
	forced, force := context.WithCancel(context.Background())
	s = &shutdown{run: run, forced: forced, now: now, signal: make(chan struct{})}
	stopped := make(chan struct{})
	go func() {
		for first := true; ; {
			var sig os.Signal
			select {
			case sig = <-signals:
			case <-stopped:
				return
			}
			switch {
			case first:
				first = false
				s.signalled = now()
				close(s.signal)
				endRun()
			case forces(sig):
				force()
				return
			}
		}
	}()
	return s, func() {
		close(stopped)
		endRun()
		force()
	}
}

// forces reports whether sig, after the first signal, ends the teardown at
// once. A hangup never does: closing a terminal sends it more than once, as
// the shell passes it on to its jobs and the kernel sends it again once the
// shell exits, and nobody is left at the terminal to ask twice.
func forces(sig os.Signal) bool { return sig != syscall.SIGHUP }

// teardown starts a teardown context whose deadline is timeout after the
// start or after the first signal, whichever came first: a teardown that
// follows a signal has had its time counted since the user asked to stop.
func (s *shutdown) teardown(timeout time.Duration) workspace.Teardown {
	return func() (context.Context, context.CancelFunc) {
		start := s.now()
		select {
		case <-s.signal:
			if s.signalled.Before(start) {
				start = s.signalled
			}
		default:
		}
		return context.WithDeadline(s.forced, start.Add(timeout))
	}
}

// teardownTimeout is the teardown's deadline as cmd's flag gives it, else
// the environment.
func teardownTimeout(cmd *cobra.Command, lookupEnv func(string) (string, bool)) (time.Duration, error) {
	if !cmd.Flags().Changed(teardownTimeoutFlag) {
		return resolveTeardownTimeout(nil, lookupEnv)
	}
	flag, err := cmd.Flags().GetDuration(teardownTimeoutFlag)
	if err != nil {
		return 0, err
	}
	return resolveTeardownTimeout(&flag, lookupEnv)
}

// resolveTeardownTimeout is the teardown's deadline: the flag when it was
// given, else the environment's, else the default. A blank variable counts as
// unset. The stand-in passes no flag, since all its arguments are Claude's.
func resolveTeardownTimeout(flag *time.Duration, lookupEnv func(string) (string, bool)) (time.Duration, error) {
	timeout, source := defaultTeardownTimeout, ""
	switch v, _ := lookupEnv(envTeardownTimeout); {
	case flag != nil:
		timeout, source = *flag, "--"+teardownTimeoutFlag
	case strings.TrimSpace(v) != "":
		d, err := time.ParseDuration(v)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", envTeardownTimeout, err)
		}
		timeout, source = d, envTeardownTimeout
	}
	if timeout <= 0 {
		return 0, fmt.Errorf("%s: %s is no time to tear down in", source, timeout)
	}
	return timeout, nil
}
