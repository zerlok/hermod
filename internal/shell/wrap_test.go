package shell_test

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/env"
	"github.com/zerlok/hermod/internal/shell"
	"github.com/zerlok/hermod/internal/shell/shelltest"
)

func TestSSHRewrite(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		opts    []shell.SSHOption
		in      shell.Command
		want    []string
		wantErr bool
	}{
		{"probe no tty", "prod", nil, shell.Command{Args: []string{"tmux", "has-session", "-t", "api"}}, []string{"ssh", "prod", "tmux has-session -t api"}, false},
		{"interactive tty", "prod", []shell.SSHOption{shell.WithTty()}, shell.Command{Args: []string{"tmux", "new-session", "-A"}}, []string{"ssh", "-t", "prod", "tmux new-session -A"}, false},
		{"quotes remote arg with space", "box", nil, shell.Command{Args: []string{"tmux", "new-session", "claude --model opus"}}, []string{"ssh", "box", "tmux new-session 'claude --model opus'"}, false},
		{
			"reverse forward after tty before host",
			"prod", []shell.SSHOption{shell.WithTty(), shell.WithReverseForward(45001, 38211)},
			shell.Command{Args: []string{"tmux", "attach"}},
			[]string{"ssh", "-t", "-R", "45001:127.0.0.1:38211", "prod", "tmux attach"},
			false,
		},
		{
			"own connection after tty before forwards",
			"prod", []shell.SSHOption{shell.WithReverseForward(45001, 38211), shell.WithoutSharedMaster(), shell.WithTty()},
			shell.Command{Args: []string{"tmux", "attach"}},
			[]string{"ssh", "-t", "-o", "ControlPath=none", "-R", "45001:127.0.0.1:38211", "prod", "tmux attach"},
			false,
		},
		{
			"forward connection that exits when its forward fails",
			"prod", []shell.SSHOption{shell.WithReverseForward(45001, 38211), shell.WithExitOnForwardFailure(), shell.WithoutSharedMaster()},
			shell.Command{Args: []string{"cat"}},
			[]string{"ssh", "-o", "ControlPath=none", "-o", "ExitOnForwardFailure=yes", "-R", "45001:127.0.0.1:38211", "prod", "cat"},
			false,
		},
		{"own connection probe", "prod", []shell.SSHOption{shell.WithoutSharedMaster()}, shell.Command{Args: []string{"true"}}, []string{"ssh", "-o", "ControlPath=none", "prod", "true"}, false},
		{
			"two reverse forwards accumulate",
			"prod", []shell.SSHOption{shell.WithTty(), shell.WithReverseForward(45001, 1), shell.WithReverseForward(45002, 2)},
			shell.Command{Args: []string{"tmux", "attach"}},
			[]string{"ssh", "-t", "-R", "45001:127.0.0.1:1", "-R", "45002:127.0.0.1:2", "prod", "tmux attach"},
			false,
		},
		{"remote dir folded into the remote line", "prod", nil, shell.Command{Args: []string{"ls"}, Dir: "/home/u/my api"}, []string{"ssh", "prod", "cd '/home/u/my api' && ls"}, false},
		{"remote env folded into the remote line", "prod", nil, shell.Command{Args: []string{"ls"}, Env: env.New(env.NewPlain("A", "1"), env.NewPlain("B", "x y"))}, []string{"ssh", "prod", "A=1 B='x y' ls"}, false},
		{"remote dir and env together", "prod", nil, shell.Command{Args: []string{"ls"}, Dir: "/srv", Env: env.New(env.NewPlain("A", "1"))}, []string{"ssh", "prod", "cd /srv && A=1 ls"}, false},
		{"secret variable refused", "prod", nil, shell.Command{Args: []string{"claude"}, Env: env.New(env.NewSecret("ANTHROPIC_API_KEY", "sk-ant-secret"))}, nil, true},
		{"remote dir without a command", "prod", nil, shell.Command{Dir: "/srv"}, []string{"ssh", "prod", "cd /srv"}, false},
		{"remote env without a command", "prod", nil, shell.Command{Env: env.New(env.NewPlain("A", "1"))}, []string{"ssh", "prod", "A=1"}, false},
		{"key with a ';' refused", "prod", nil, shell.Command{Args: []string{"ls"}, Env: env.New(env.NewPlain("A; rm -rf ~ #", "1"))}, nil, true},
		{"key with a '.' refused", "prod", nil, shell.Command{Args: []string{"ls"}, Env: env.New(env.NewPlain("FOO.BAR", "1"))}, nil, true},
		{"empty key refused", "prod", nil, shell.Command{Args: []string{"ls"}, Env: env.New(env.NewPlain("", "1"))}, nil, true},
		{"key starting with a digit refused", "prod", nil, shell.Command{Args: []string{"ls"}, Env: env.New(env.NewPlain("1A", "1"))}, nil, true},
		{"key of letters, digits and '_' kept", "prod", nil, shell.Command{Args: []string{"ls"}, Env: env.New(env.NewPlain("_a1_B", "1"))}, []string{"ssh", "prod", "_a1_B=1 ls"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, calls, err := handIn(func(in shell.Executor) shell.Executor { return shell.NewSSH(in, tc.host, tc.opts...) }, tc.in)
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

func TestTmuxRewrite(t *testing.T) {
	tags := []shell.SessionOption{{"@hermod-mode", "attach"}, {"@hermod-dir", "dev/my api"}}
	cases := []struct {
		name    string
		sess    string
		opts    []shell.TmuxOption
		in      shell.Command
		want    []string
		wantErr bool
	}{
		{"default shell no command", "api", nil, shell.Command{}, []string{"tmux", "new-session", "-A", "-s", "api"}, false},
		{"with dir", "api", nil, shell.Command{Dir: "/home/u/api"}, []string{"tmux", "new-session", "-A", "-s", "api", "-c", "/home/u/api"}, false},
		{"a dir ending in ';' stays in its word", "api", nil, shell.Command{Dir: "dev/a;"}, []string{"tmux", "new-session", "-A", "-s", "api", "-c", `dev/a\;`}, false},
		{"a '#' in the dir is no format", "api", nil, shell.Command{Dir: "dev/p#(id>T)C#"}, []string{"tmux", "new-session", "-A", "-s", "api", "-c", "dev/p##(id>T)C##"}, false},
		{"with env", "api", nil, shell.Command{Env: env.New(env.NewPlain("GIT_AUTHOR_NAME", "Jane Doe"), env.NewPlain("A", "1"))}, []string{"tmux", "new-session", "-A", "-s", "api", "-e", "GIT_AUTHOR_NAME=Jane Doe", "-e", "A=1"}, false},
		{"a value ending in ';' stays in its word", "api", nil, shell.Command{Env: env.New(env.NewPlain("A", "x;"))}, []string{"tmux", "new-session", "-A", "-s", "api", "-e", `A=x\;`}, false},
		{"command words after --", "api", nil, shell.Command{Dir: "/home/u/api", Args: []string{"claude", "--model", "opus"}}, []string{"tmux", "new-session", "-A", "-s", "api", "-c", "/home/u/api", "--", "claude", "--model", "opus"}, false},
		{"words ending in ';' stay words", "api", nil, shell.Command{Args: []string{"sh", "-c", "a;", ";"}}, []string{"tmux", "new-session", "-A", "-s", "api", "--", "sh", "-c", `a\;`, `\;`}, false},
		{"a lone word quoted for tmux's shell", "api", nil, shell.Command{Args: []string{"my prog;"}}, []string{"tmux", "new-session", "-A", "-s", "api", "--", "'my prog;'"}, false},
		{"secret variable refused", "api", nil, shell.Command{Env: env.New(env.NewPlain("A", "1"), env.NewSecret("ANTHROPIC_API_KEY", "sk-ant-secret"))}, nil, true},
		{"key with a space refused", "api", nil, shell.Command{Env: env.New(env.NewPlain("A B", "1"))}, nil, true},
		{"key with a '=' refused", "api", nil, shell.Command{Env: env.New(env.NewPlain("A=B", "1"))}, nil, true},
		{
			"session options follow the command",
			"api", []shell.TmuxOption{shell.WithSessionOptions(tags...)},
			shell.Command{Dir: "dev/api", Args: []string{"htop"}},
			[]string{"tmux", "new-session", "-A", "-s", "api", "-c", "dev/api", "--", "htop", ";", "set-option", "-t", "=api:", "-qo", "@hermod-mode", "attach", ";", "set-option", "-t", "=api:", "-qo", "@hermod-dir", "dev/my api"},
			false,
		},
		{
			"detached start",
			"hermod-x", []shell.TmuxOption{shell.Detached(), shell.WithSessionOptions(tags[0])},
			shell.Command{Args: []string{"claude"}},
			[]string{"tmux", "new-session", "-d", "-s", "hermod-x", "--", "claude", ";", "set-option", "-t", "=hermod-x:", "-qo", "@hermod-mode", "attach"},
			false,
		},
		{
			"an option value ending in ';' stays in its word",
			"api", []shell.TmuxOption{shell.WithSessionOptions(shell.SessionOption{"@hermod-x", "v;"})},
			shell.Command{},
			[]string{"tmux", "new-session", "-A", "-s", "api", ";", "set-option", "-t", "=api:", "-qo", "@hermod-x", `v\;`},
			false,
		},
		{
			"an option value holding a tab refused",
			"api", []shell.TmuxOption{shell.WithSessionOptions(shell.SessionOption{"@hermod-x", "a\tb"})},
			shell.Command{},
			nil,
			true,
		},
		{
			"an option value holding a newline refused",
			"api", []shell.TmuxOption{shell.WithSessionOptions(shell.SessionOption{"@hermod-x", "a\nb"})},
			shell.Command{},
			nil,
			true,
		},
		{
			"an option that is no user option refused",
			"api", []shell.TmuxOption{shell.WithSessionOptions(shell.SessionOption{"status", "off"})},
			shell.Command{},
			nil,
			true,
		},
		{
			"options target the name tmux stores",
			"dev.api:2", []shell.TmuxOption{shell.WithSessionOptions(tags[0])},
			shell.Command{},
			[]string{"tmux", "new-session", "-A", "-s", "dev.api:2", ";", "set-option", "-t", "=dev_api_2:", "-qo", "@hermod-mode", "attach"},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, calls, err := handIn(func(in shell.Executor) shell.Executor { return shell.NewTmux(in, tc.sess, tc.opts...) }, tc.in)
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
				t.Errorf("dir and env handed in as well: dir=%q env=%v", got.Dir, got.Env)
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
			got, _, err := handIn(shell.NewLogin, tc.in)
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
			"tmux over ssh, no command",
			func(leaf shell.Executor) shell.Executor {
				return shell.NewTmux(shell.NewSSH(leaf, "prod", shell.WithTty()), "api")
			},
			shell.Command{Dir: "/home/u/api"},
			[]string{"ssh", "-t", "prod", "tmux new-session -A -s api -c /home/u/api"},
			"ssh -t prod 'tmux new-session -A -s api -c /home/u/api'\n",
			false,
		},
		{
			"tmux over ssh with identity",
			func(leaf shell.Executor) shell.Executor {
				return shell.NewTmux(shell.NewSSH(leaf, "prod", shell.WithTty()), "api")
			},
			shell.Command{Dir: "/home/u/api", Env: env.New(env.NewPlain("GIT_AUTHOR_NAME", "Jane Doe")), Args: []string{"claude", "--model", "opus"}},
			[]string{"ssh", "-t", "prod", "tmux new-session -A -s api -c /home/u/api -e 'GIT_AUTHOR_NAME=Jane Doe' -- claude --model opus"},
			`ssh -t prod 'tmux new-session -A -s api -c /home/u/api -e '\''GIT_AUTHOR_NAME=Jane Doe'\'' -- claude --model opus'` + "\n",
			false,
		},
		{
			"login over tmux over ssh",
			func(leaf shell.Executor) shell.Executor {
				return shell.NewLogin(shell.NewTmux(shell.NewSSH(leaf, "prod"), "api", shell.Detached()))
			},
			shell.Command{Args: []string{"claude"}},
			[]string{"ssh", "prod", `tmux new-session -d -s api -- sh -c 'exec "$SHELL" -lc "$1"' sh claude`},
			`ssh prod 'tmux new-session -d -s api -- sh -c '\''exec "$SHELL" -lc "$1"'\'' sh claude'` + "\n",
			false,
		},
		{
			"login over ssh",
			func(leaf shell.Executor) shell.Executor { return shell.NewLogin(shell.NewSSH(leaf, "prod")) },
			shell.Command{Args: []string{"true"}},
			[]string{"ssh", "prod", `sh -c 'exec "$SHELL" -lc "$1"' sh true`},
			`ssh prod 'sh -c '\''exec "$SHELL" -lc "$1"'\'' sh true'` + "\n",
			false,
		},
		{
			"ssh with remote dir",
			func(leaf shell.Executor) shell.Executor { return shell.NewSSH(leaf, "prod") },
			shell.Command{Dir: "/home/u/api", Args: []string{"ls"}},
			[]string{"ssh", "prod", "cd /home/u/api && ls"},
			"ssh prod 'cd /home/u/api && ls'\n",
			false,
		},
		{
			"login over ssh with dir and env",
			func(leaf shell.Executor) shell.Executor { return shell.NewLogin(shell.NewSSH(leaf, "prod")) },
			shell.Command{Dir: "/srv", Env: env.New(env.NewPlain("A", "1")), Args: []string{"true"}},
			[]string{"ssh", "prod", `cd /srv && A=1 sh -c 'exec "$SHELL" -lc "$1"' sh true`},
			`ssh prod 'cd /srv && A=1 sh -c '\''exec "$SHELL" -lc "$1"'\'' sh true'` + "\n",
			false,
		},
		{
			"tmux over ssh refuses a secret",
			func(leaf shell.Executor) shell.Executor {
				return shell.NewTmux(shell.NewSSH(leaf, "prod", shell.WithTty()), "api")
			},
			shell.Command{Env: env.New(env.NewSecret("ANTHROPIC_API_KEY", "sk-ant-secret")), Args: []string{"claude"}},
			nil,
			"",
			true,
		},
		{
			"login over ssh with dir, no command",
			func(leaf shell.Executor) shell.Executor { return shell.NewLogin(shell.NewSSH(leaf, "prod")) },
			shell.Command{Dir: "/srv"},
			[]string{"ssh", "prod", "cd /srv"},
			"ssh prod 'cd /srv'\n",
			false,
		},
		{
			"login over ssh refuses a bad key",
			func(leaf shell.Executor) shell.Executor { return shell.NewLogin(shell.NewSSH(leaf, "prod")) },
			shell.Command{Env: env.New(env.NewPlain("A;B", "1")), Args: []string{"ls"}},
			nil,
			"",
			true,
		},
		{
			"tmux over ssh refuses a bad key",
			func(leaf shell.Executor) shell.Executor { return shell.NewTmux(shell.NewSSH(leaf, "prod"), "api") },
			shell.Command{Env: env.New(env.NewPlain("A B", "1"))},
			nil,
			"",
			true,
		},
		{
			"login over ssh refuses a secret",
			func(leaf shell.Executor) shell.Executor { return shell.NewLogin(shell.NewSSH(leaf, "prod")) },
			shell.Command{Env: env.New(env.NewSecret("ANTHROPIC_API_KEY", "sk-ant-secret")), Args: []string{"claude"}},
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
		{"ssh", func(in shell.Executor) shell.Executor { return shell.NewSSH(in, "prod") }},
		{"tmux", func(in shell.Executor) shell.Executor { return shell.NewTmux(in, "api") }},
		{"login", func(in shell.Executor) shell.Executor { return shell.NewLogin(in) }},
		{"login over ssh", func(in shell.Executor) shell.Executor { return shell.NewLogin(shell.NewSSH(in, "prod")) }},
		{"full attach stack", func(in shell.Executor) shell.Executor {
			return shell.NewLogin(shell.NewTmux(shell.NewSSH(in, "prod", shell.WithTty()), "api"))
		}},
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
