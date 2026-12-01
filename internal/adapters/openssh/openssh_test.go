package openssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// exitError is a command's failure with its exit status.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitError) ExitCode() int { return int(e) }

var errNoCode = errors.New("no such program")

// TestForward checks the check of the remote's sockets before the forward,
// the forward's connection, and how it tells a bound forward from one that is
// not.
func TestForward(t *testing.T) {
	check := []string{"ssh", "prod-box", shell.JoinArgs(append([]string{"sh", "-c", listening, "sh", strconv.Itoa(takenStatus), "45001"}, socketTables...))}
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
		name        string
		checked     error // what the check of the remote's sockets ends with
		play        shelltest.Effect
		timeout     bool   // the caller's context ends while it waits
		wantMsg     string // a part of the error; "" for a forward bound
		wantErr     error  // what the error is, when it matters
		wantForward [][]string
	}{
		{name: "bound once the ready line arrives", play: bound(readyLine + "\n"), wantForward: [][]string{forward}},
		{
			name: "a remote that prints before the command runs", play: bound("Welcome to prod-box\n" + readyLine + "\n"),
			wantForward: [][]string{forward},
		},
		{
			name:    "another process listens on the remote port",
			checked: exitError(takenStatus),
			wantErr: errPortTaken,
		},
		{
			name:    "the remote's sockets cannot be read",
			checked: exitError(255),
			wantMsg: "read the remote's sockets",
		},
		{
			name: "the remote port is taken after the check",
			play: func(_ context.Context, ec *shelltest.ExecCtx) error {
				_, _ = io.WriteString(ec.Stderr, "Error: remote port forwarding failed for listen port 45001\n")
				return exitError(255)
			},
			wantMsg:     "remote port forwarding failed",
			wantForward: [][]string{forward},
		},
		{
			name: "a command that ends without the ready line",
			play: func(_ context.Context, ec *shelltest.ExecCtx) error {
				_, _ = io.WriteString(ec.Stdout, "Welcome to prod-box\n")
				return nil
			},
			wantErr:     relay.ErrEnded,
			wantForward: [][]string{forward},
		},
		{
			name: "the caller gives up waiting for the ready line",
			play: func(ctx context.Context, _ *shelltest.ExecCtx) error {
				<-ctx.Done()
				return ctx.Err()
			},
			timeout:     true,
			wantErr:     context.DeadlineExceeded,
			wantForward: [][]string{forward},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			read := shelltest.Func(func(context.Context, *shelltest.ExecCtx) error { return tc.checked })
			ex := shelltest.Func(tc.play)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.timeout {
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			}
			f, err := New(ex, read, "prod-box").Forward(ctx, 45001, 7001)
			switch {
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Errorf("Forward() error = %v, want %v", err, tc.wantErr)
			case tc.wantErr == nil && (err != nil) != (tc.wantMsg != ""):
				t.Fatalf("Forward() error = %v, want one saying %q", err, tc.wantMsg)
			case err != nil && !strings.Contains(err.Error(), tc.wantMsg):
				t.Errorf("Forward() error = %v, want it to say %q", err, tc.wantMsg)
			}
			if got := read.Snapshot().Args(); !reflect.DeepEqual(got, [][]string{check}) {
				t.Errorf("read %q, want %q", got, [][]string{check})
			}
			if got := ex.Snapshot().Args(); !reflect.DeepEqual(got, tc.wantForward) {
				t.Errorf("ran %q, want %q", got, tc.wantForward)
			}
			if err != nil {
				return
			}
			cancel()
			_ = f.Wait()
		})
	}
}

// TestListeningScript runs the listening script under a local sh against
// socket tables in a temporary directory, since the fakes above only replay
// its answer and the host's own sockets must not decide a case.
func TestListeningScript(t *testing.T) {
	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	cases := []struct {
		name       string
		port       string
		tables     map[string]string // the socket tables by name
		wantStatus int
	}{
		{"IPv4's wildcard alone", "8080",
			map[string]string{"tcp": header + "   0: 00000000:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1\n", "tcp6": header},
			takenStatus},
		{"IPv6's loopback alone", "8080",
			map[string]string{"tcp": header, "tcp6": header + "   0: 00000000000000000000000001000000:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1\n"},
			takenStatus},
		{"a listener on another port", "8080",
			map[string]string{"tcp": header + "   0: 0100007F:1F91 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1\n"},
			0},
		{"a port that only ends another's", "8080",
			map[string]string{"tcp": header + "   0: 0100007F:11F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1\n"},
			0},
		{"a connection from the port", "8080",
			map[string]string{"tcp": header + "   0: 0100007F:1F90 0100007F:9C40 01 00000000:00000000 00:00000000 00000000  1000        0 1\n"},
			0},
		{"a connection to the port", "8080",
			map[string]string{"tcp": header + "   0: 0100007F:9C40 0100007F:1F90 01 00000000:00000000 00:00000000 00000000  1000        0 1\n"},
			0},
		{"no socket listens", "8080", map[string]string{"tcp": header, "tcp6": header}, 0},
		{"no tables, as on a remote that is no Linux", "8080", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.tables {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "-c", listening, "sh", strconv.Itoa(takenStatus), tc.port, filepath.Join(dir, "tcp"), filepath.Join(dir, "tcp6"))
			status := 0
			var exitErr *exec.ExitError
			if err := cmd.Run(); errors.As(err, &exitErr) {
				status = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if status != tc.wantStatus {
				t.Errorf("listening exited %d, want %d", status, tc.wantStatus)
			}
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
			got, err := New(ex, ex, "prod-box").Run(context.Background(), tc.dir, tc.args, workspace.Streams{})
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
