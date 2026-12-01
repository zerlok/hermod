package openssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// exitError is a command's failure with its exit status.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitError) ExitCode() int { return int(e) }

var errNoCode = errors.New("no such program")

// TestForward checks the forward's connection and how it tells a bound
// forward from one that is not.
func TestForward(t *testing.T) {
	forward := []string{"ssh", "-o", "ControlPath=none", "-o", "ExitOnForwardFailure=yes",
		"-R", "45001:127.0.0.1:7001", "prod-box", "sh -c 'echo " + readyLine + " && exec cat >/dev/null'"}
	// bound prints out and then runs until its context ends, as ssh is killed
	// then.
	bound := func(out string) shelltest.Effect {
		return func(ctx context.Context, ec *shelltest.ExecCtx) error {
			_, _ = io.WriteString(ec.Stdout, out)
			<-ctx.Done()
			return ctx.Err()
		}
	}
	cases := []struct {
		name    string
		play    shelltest.Effect
		timeout bool   // the caller's context ends while it waits
		wantMsg string // a part of the error; "" for a forward bound
		wantErr error  // what the error is, when it matters
	}{
		{name: "bound once the ready line arrives", play: bound(readyLine + "\n")},
		{name: "a remote that prints before the command runs", play: bound("Welcome to prod-box\n" + readyLine + "\n")},
		{
			name: "the remote port is taken",
			play: func(_ context.Context, ec *shelltest.ExecCtx) error {
				_, _ = io.WriteString(ec.Stderr, "Error: remote port forwarding failed for listen port 45001\n")
				return exitError(255)
			},
			wantMsg: "remote port forwarding failed",
		},
		{
			name: "a command that ends without the ready line",
			play: func(_ context.Context, ec *shelltest.ExecCtx) error {
				_, _ = io.WriteString(ec.Stdout, "Welcome to prod-box\n")
				return nil
			},
			wantErr: relay.ErrEnded,
		},
		{
			name: "the caller gives up waiting for the ready line",
			play: func(ctx context.Context, _ *shelltest.ExecCtx) error {
				<-ctx.Done()
				return ctx.Err()
			},
			timeout: true,
			wantErr: context.DeadlineExceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := shelltest.Func(tc.play)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.timeout {
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			}
			f, err := New(ex, "prod-box").Forward(ctx, 45001, 7001)
			switch {
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Errorf("Forward() error = %v, want %v", err, tc.wantErr)
			case tc.wantErr == nil && (err != nil) != (tc.wantMsg != ""):
				t.Fatalf("Forward() error = %v, want one saying %q", err, tc.wantMsg)
			case err != nil && !strings.Contains(err.Error(), tc.wantMsg):
				t.Errorf("Forward() error = %v, want it to say %q", err, tc.wantMsg)
			}
			if got := ex.Snapshot().Args(); !reflect.DeepEqual(got, [][]string{forward}) {
				t.Errorf("ran %q, want %q", got, [][]string{forward})
			}
			if err != nil {
				return
			}
			cancel()
			_ = f.Wait()
		})
	}
}

// TestRun checks the command a run once sends and how its end is read.
func TestRun(t *testing.T) {
	cases := []struct {
		name     string
		dir      string
		args     []string
		fails    error
		want     workspace.Exit
		wantErr  bool
		wantLine []string // the words the login shell runs
	}{
		{
			name: "in its directory, with its arguments", dir: "/home/u/api", args: []string{"claude", "-p", "hi there"},
			wantLine: []string{"sh", "-c", inDir, "sh", "/home/u/api", "claude", "-p", "hi there"},
		},
		{
			name: "a program that failed is its exit code", dir: "/home/u/api", args: []string{"false"}, fails: exitError(3),
			want: workspace.Exit{Code: 3}, wantLine: []string{"sh", "-c", inDir, "sh", "/home/u/api", "false"},
		},
		{
			name: "ssh's own failure is its exit code too", dir: "/home/u/api", args: []string{"true"}, fails: exitError(255),
			want: workspace.Exit{Code: 255}, wantLine: []string{"sh", "-c", inDir, "sh", "/home/u/api", "true"},
		},
		{
			name: "a signal is no exit code", dir: "/home/u/api", args: []string{"true"}, fails: exitError(-1),
			wantErr: true, wantLine: []string{"sh", "-c", inDir, "sh", "/home/u/api", "true"},
		},
		{
			name: "a failure with no exit code", dir: "/home/u/api", args: []string{"true"}, fails: errNoCode,
			wantErr: true, wantLine: []string{"sh", "-c", inDir, "sh", "/home/u/api", "true"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := shelltest.Func(func(context.Context, *shelltest.ExecCtx) error { return tc.fails })
			got, err := New(ex, "prod-box").Run(context.Background(), tc.dir, tc.args, workspace.Streams{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Run() error = %v, want an error: %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("Run() = %+v, want %+v", got, tc.want)
			}
			args := ex.Snapshot().Args()
			if len(args) != 1 || len(args[0]) != 3 || args[0][0] != "ssh" || args[0][1] != "prod-box" {
				t.Fatalf("ran %q, want one ssh to prod-box", args)
			}
			login := shelltest.Words(args[0][2])
			if len(login) != 5 || login[2] != `exec "$SHELL" -lc "$1"` {
				t.Fatalf("remote line %q, want the login shell's", login)
			}
			if line := shelltest.Words(login[4]); !reflect.DeepEqual(line, tc.wantLine) {
				t.Errorf("login shell runs %q, want %q", line, tc.wantLine)
			}
		})
	}
}
