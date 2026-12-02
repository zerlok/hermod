package openssh_test

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/adapters/openssh"
	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
)

func TestSSHRewrite(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		opts    []openssh.SSHOption
		in      shell.Command
		want    []string
		wantErr bool
	}{
		{"probe no tty", "prod", nil, shell.Command{Args: []string{"tmux", "has-session", "-t", "api"}}, []string{"ssh", "prod", "tmux has-session -t api"}, false},
		{"interactive tty", "prod", []openssh.SSHOption{openssh.WithTty()}, shell.Command{Args: []string{"tmux", "new-session", "-A"}}, []string{"ssh", "-t", "prod", "tmux new-session -A"}, false},
		{"quotes remote arg with space", "box", nil, shell.Command{Args: []string{"tmux", "new-session", "claude --model opus"}}, []string{"ssh", "box", "tmux new-session 'claude --model opus'"}, false},
		{
			"reverse forward after tty before host",
			"prod", []openssh.SSHOption{openssh.WithTty(), openssh.WithReverseForward(45001, 38211)},
			shell.Command{Args: []string{"tmux", "attach"}},
			[]string{"ssh", "-t", "-R", "45001:127.0.0.1:38211", "prod", "tmux attach"},
			false,
		},
		{
			"own connection after tty before forwards",
			"prod", []openssh.SSHOption{openssh.WithReverseForward(45001, 38211), openssh.WithoutSharedMaster(), openssh.WithTty()},
			shell.Command{Args: []string{"tmux", "attach"}},
			[]string{"ssh", "-t", "-o", "ControlPath=none", "-R", "45001:127.0.0.1:38211", "prod", "tmux attach"},
			false,
		},
		{
			"forward connection that exits when its forward fails",
			"prod", []openssh.SSHOption{openssh.WithReverseForward(45001, 38211), openssh.WithExitOnForwardFailure(), openssh.WithoutSharedMaster()},
			shell.Command{Args: []string{"cat"}},
			[]string{"ssh", "-o", "ControlPath=none", "-o", "ExitOnForwardFailure=yes", "-R", "45001:127.0.0.1:38211", "prod", "cat"},
			false,
		},
		{"own connection probe", "prod", []openssh.SSHOption{openssh.WithoutSharedMaster()}, shell.Command{Args: []string{"true"}}, []string{"ssh", "-o", "ControlPath=none", "prod", "true"}, false},
		{
			"two reverse forwards accumulate",
			"prod", []openssh.SSHOption{openssh.WithTty(), openssh.WithReverseForward(45001, 1), openssh.WithReverseForward(45002, 2)},
			shell.Command{Args: []string{"tmux", "attach"}},
			[]string{"ssh", "-t", "-R", "45001:127.0.0.1:1", "-R", "45002:127.0.0.1:2", "prod", "tmux attach"},
			false,
		},
		{"remote dir folded into the remote line", "prod", nil, shell.Command{Args: []string{"ls"}, Dir: "/home/u/my api"}, []string{"ssh", "prod", "cd '/home/u/my api' && ls"}, false},
		{"remote env folded into the remote line", "prod", nil, shell.Command{Args: []string{"ls"}, Env: envs.New(envs.VarPlain("A", "1"), envs.VarPlain("B", "x y"))}, []string{"ssh", "prod", "A=1 B='x y' ls"}, false},
		{"remote dir and env together", "prod", nil, shell.Command{Args: []string{"ls"}, Dir: "/srv", Env: envs.New(envs.VarPlain("A", "1"))}, []string{"ssh", "prod", "cd /srv && A=1 ls"}, false},
		{"secret variable refused", "prod", nil, shell.Command{Args: []string{"claude"}, Env: envs.New(envs.VarSecret("ANTHROPIC_API_KEY", "sk-ant-secret"))}, nil, true},
		{"remote dir without a command", "prod", nil, shell.Command{Dir: "/srv"}, []string{"ssh", "prod", "cd /srv"}, false},
		{"remote env without a command", "prod", nil, shell.Command{Env: envs.New(envs.VarPlain("A", "1"))}, []string{"ssh", "prod", "A=1"}, false},
		{"key with a ';' refused", "prod", nil, shell.Command{Args: []string{"ls"}, Env: envs.New(envs.VarPlain("A; rm -rf ~ #", "1"))}, nil, true},
		{"key with a '.' refused", "prod", nil, shell.Command{Args: []string{"ls"}, Env: envs.New(envs.VarPlain("FOO.BAR", "1"))}, nil, true},
		{"key starting with a digit refused", "prod", nil, shell.Command{Args: []string{"ls"}, Env: envs.New(envs.VarPlain("1A", "1"))}, nil, true},
		{"key of letters, digits and '_' kept", "prod", nil, shell.Command{Args: []string{"ls"}, Env: envs.New(envs.VarPlain("_a1_B", "1"))}, []string{"ssh", "prod", "_a1_B=1 ls"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, calls, err := handIn(func(in shell.Executor) shell.Executor { return openssh.NewSSH(in, tc.host, tc.opts...) }, tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Wait() = %v, want an error: %v", err, tc.wantErr)
			}
			if tc.wantErr && calls != 0 {
				t.Fatalf("refused command handed in: %q", got.Args)
			}
			if !reflect.DeepEqual(got.Args, tc.want) {
				t.Errorf("args = %q, want %q", got.Args, tc.want)
			}
			if got.Dir != "" || got.Env.Len() != 0 {
				t.Errorf("remote intent leaked: dir=%q env=%v", got.Dir, got.Env)
			}
		})
	}
}

func TestLoginRewrite(t *testing.T) {
	cases := []struct {
		name    string
		in      shell.Command
		want    []string
		wantDir string
	}{
		{"empty command untouched", shell.Command{Dir: "/home/u/api"}, nil, "/home/u/api"},
		{"single word wrapped", shell.Command{Args: []string{"claude"}}, []string{"sh", "-c", `exec "$SHELL" -lc "$1"`, "sh", "claude"}, ""},
		{"flags preserved in one word", shell.Command{Args: []string{"claude", "--model", "opus"}}, []string{"sh", "-c", `exec "$SHELL" -lc "$1"`, "sh", "claude --model opus"}, ""},
		{"inner spaces stay quoted", shell.Command{Args: []string{"claude", "-p", "hi there"}}, []string{"sh", "-c", `exec "$SHELL" -lc "$1"`, "sh", "claude -p 'hi there'"}, ""},
		{"dir kept for the wrapper inside", shell.Command{Dir: "dev/api", Args: []string{"claude"}}, []string{"sh", "-c", `exec "$SHELL" -lc "$1"`, "sh", "claude"}, "dev/api"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := handIn(openssh.NewLogin, tc.in)
			if err != nil {
				t.Fatalf("Wait() = %v", err)
			}
			if !reflect.DeepEqual(got.Args, tc.want) {
				t.Errorf("args = %q, want %q", got.Args, tc.want)
			}
			if got.Dir != tc.wantDir {
				t.Errorf("dir = %q, want %q", got.Dir, tc.wantDir)
			}
		})
	}
}

// TestNesting asserts each stack of wrappers hands one command line to the
// leaf, and that a dry-run leaf under the same stack prints that line.
func TestNesting(t *testing.T) {
	cases := []struct {
		name    string
		stack   func(leaf shell.Executor) shell.Executor
		in      shell.Command
		want    []string
		plan    string
		wantErr bool
	}{
		{
			"login over ssh",
			func(leaf shell.Executor) shell.Executor { return openssh.NewLogin(openssh.NewSSH(leaf, "prod")) },
			shell.Command{Args: []string{"true"}},
			[]string{"ssh", "prod", `sh -c 'exec "$SHELL" -lc "$1"' sh true`},
			`ssh prod 'sh -c '\''exec "$SHELL" -lc "$1"'\'' sh true'` + "\n",
			false,
		},
		{
			"login over ssh keeps a planned name",
			func(leaf shell.Executor) shell.Executor { return openssh.NewLogin(openssh.NewSSH(leaf, "prod")) },
			shell.Command{Args: []string{"sh", "-c", "echo hi", "hi"}, Plan: []string{"hi.sh"}},
			[]string{"ssh", "prod", `sh -c 'exec "$SHELL" -lc "$1"' sh 'sh -c '\''echo hi'\'' hi'`},
			`ssh prod 'sh -c '\''exec "$SHELL" -lc "$1"'\'' sh hi.sh'` + "\n",
			false,
		},
		{
			"ssh with remote dir",
			func(leaf shell.Executor) shell.Executor { return openssh.NewSSH(leaf, "prod") },
			shell.Command{Dir: "/home/u/api", Args: []string{"ls"}},
			[]string{"ssh", "prod", "cd /home/u/api && ls"},
			"ssh prod 'cd /home/u/api && ls'\n",
			false,
		},
		{
			"login over ssh with dir and env",
			func(leaf shell.Executor) shell.Executor { return openssh.NewLogin(openssh.NewSSH(leaf, "prod")) },
			shell.Command{Dir: "/srv", Env: envs.New(envs.VarPlain("A", "1")), Args: []string{"true"}},
			[]string{"ssh", "prod", `cd /srv && A=1 sh -c 'exec "$SHELL" -lc "$1"' sh true`},
			`ssh prod 'cd /srv && A=1 sh -c '\''exec "$SHELL" -lc "$1"'\'' sh true'` + "\n",
			false,
		},
		{
			"login over ssh with dir, no command",
			func(leaf shell.Executor) shell.Executor { return openssh.NewLogin(openssh.NewSSH(leaf, "prod")) },
			shell.Command{Dir: "/srv"},
			[]string{"ssh", "prod", "cd /srv"},
			"ssh prod 'cd /srv'\n",
			false,
		},
		{
			"login over ssh refuses a bad key",
			func(leaf shell.Executor) shell.Executor { return openssh.NewLogin(openssh.NewSSH(leaf, "prod")) },
			shell.Command{Env: envs.New(envs.VarPlain("A;B", "1")), Args: []string{"ls"}},
			nil,
			"",
			true,
		},
		{
			"login over ssh refuses a secret",
			func(leaf shell.Executor) shell.Executor { return openssh.NewLogin(openssh.NewSSH(leaf, "prod")) },
			shell.Command{Env: envs.New(envs.VarSecret("ANTHROPIC_API_KEY", "sk-ant-secret")), Args: []string{"claude"}},
			nil,
			"",
			true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := handIn(tc.stack, tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Wait() = %v, want an error: %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got.Args, tc.want) {
				t.Errorf("args = %q, want %q", got.Args, tc.want)
			}
			var plan bytes.Buffer
			if err := tc.stack(shell.NewDryRun(&plan)).Exec(context.Background(), tc.in).Wait(); (err != nil) != tc.wantErr {
				t.Fatalf("dry run: %v, want an error: %v", err, tc.wantErr)
			}
			if plan.String() != tc.plan {
				t.Errorf("plan = %q, want %q", plan.String(), tc.plan)
			}
		})
	}
}

// TestWrappersCarryStreams asserts every wrapper hands the command's streams
// interrupt and wait timeout through to the leaf, so a stream given at the top of a stack
// is the one the child runs with.
func TestWrappersCarryStreams(t *testing.T) {
	cases := []struct {
		name  string
		stack func(inner shell.Executor) shell.Executor
	}{
		{"ssh", func(in shell.Executor) shell.Executor { return openssh.NewSSH(in, "prod") }},
		{"login", func(in shell.Executor) shell.Executor { return openssh.NewLogin(in) }},
		{"login over ssh", func(in shell.Executor) shell.Executor { return openssh.NewLogin(openssh.NewSSH(in, "prod")) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Comparable streams, so the test sees the very ones handed in.
			cmd := shell.Command{
				Args:  []string{"claude", "auth", "status"},
				Stdin: shell.Pipe, Stdout: shell.Pipe, Stderr: shell.ToStdout,
				Interrupt: syscall.SIGTERM, WaitTimeout: time.Second,
			}
			mock := shelltest.Func(func(context.Context, *shelltest.ExecCtx) error { return nil })
			ex := tc.stack(mock).Exec(context.Background(), cmd)
			// The caller closes a Pipe stdin, and reads its stdout to its end.
			_ = ex.Stdin().Close()
			_, _ = io.Copy(io.Discard, ex.Stdout())
			if err := ex.Wait(); err != nil {
				t.Fatalf("Wait() = %v", err)
			}
			got := mock.Snapshot().Commands()[0]
			if got.Stdin != cmd.Stdin || got.Stdout != cmd.Stdout || got.Stderr != cmd.Stderr {
				t.Errorf("streams = %v, %v, %v, want %v, %v, %v",
					got.Stdin, got.Stdout, got.Stderr, cmd.Stdin, cmd.Stdout, cmd.Stderr)
			}
			if got.Interrupt != cmd.Interrupt || got.WaitTimeout != cmd.WaitTimeout {
				t.Errorf("Interrupt, WaitTimeout = %v, %v, want %v, %v", got.Interrupt, got.WaitTimeout, cmd.Interrupt, cmd.WaitTimeout)
			}
		})
	}
}

// handIn runs cmd through the wrapper over a Mock whose every command
// succeeds, and returns the last command the wrapper handed in, how many it
// handed in, and the result.
func handIn(wrap func(shell.Executor) shell.Executor, cmd shell.Command) (shell.Command, int, error) {
	mock := shelltest.Func(func(context.Context, *shelltest.ExecCtx) error { return nil })
	err := wrap(mock).Exec(context.Background(), cmd).Wait()
	cmds := mock.Snapshot().Commands()
	if len(cmds) == 0 {
		return shell.Command{}, 0, err
	}
	return cmds[len(cmds)-1], len(cmds), err
}
