package tmux

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/adapters/openssh"
	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
)

func TestCheckSessionOption(t *testing.T) {
	cases := []struct {
		name    string
		option  sessionOption
		wantErr bool
	}{
		{"a user option", sessionOption{"@hermod-workspace", "hermod-box-api-1f2e"}, false},
		{"upper case and '_' in the name", sessionOption{"@Hermod_x", "v"}, false},
		{"a value with a space and ';'", sessionOption{"@w", "a b;"}, false},
		{"an empty value", sessionOption{"@w", ""}, false},
		{"no '@'", sessionOption{"hermod-origin", "x"}, true},
		{"a bare '@'", sessionOption{"@", "x"}, true},
		{"format syntax in the name", sessionOption{"@a}#{b", "x"}, true},
		{"a tab in the value", sessionOption{"@w", "a\tb"}, true},
		{"a newline in the value", sessionOption{"@w", "a\nb"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkSessionOption(tc.option); (err != nil) != tc.wantErr {
				t.Errorf("checkSessionOption(%q) = %v, want an error: %v", tc.option, err, tc.wantErr)
			}
		})
	}
}

func TestTmuxSessionCommands(t *testing.T) {
	cases := []struct {
		name    string
		session string
		command func(session) []string
		want    []string
	}{
		{"has", "hermod-k", session.has, []string{"sh", "-c", classifyScript, "tmux", "1", "2", "tmux", "has-session", "-t", "=hermod-k:"}},
		{"pane dead", "hermod-k", session.paneDead, []string{"sh", "-c", classifyScript, "tmux", "1", "2", "tmux", "has-session", "-t", "=hermod-k:", ";", "display-message", "-p", "-t", "=hermod-k:", "#{pane_dead}"}},
		{"kill", "hermod-k", session.kill, []string{"tmux", "kill-session", "-t", "=hermod-k:"}},
		{"attach", "hermod-k", func(s session) []string { return s.attach() }, []string{"tmux", "attach-session", "-t", "=hermod-k:"}},
		{"keep a failed pane", "hermod-k", session.keepFailedPane, []string{"tmux", "set-option", "-w", "-t", "=hermod-k:", "remain-on-exit", "failed"}},
		{"the name tmux stores", "dev.api:2", session.kill, []string{"tmux", "kill-session", "-t", "=dev_api_2:"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.command(newSession(tc.session)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("command = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTmuxAttachNotices checks the notices an attach shows once joined: one
// line on the status line, labelled, kept until a key, and read literally by
// tmux, whose formats expand '#' and whose argument parsing ends a command at
// a trailing ';'.
func TestTmuxAttachNotices(t *testing.T) {
	attach := []string{"tmux", "attach-session", "-t", "=hermod-k:"}
	cases := []struct {
		name    string
		notices []string
		want    []string
	}{
		{"none", nil, attach},
		{"one", []string{"no relay from remote port 8080"},
			append(slices.Clone(attach), ";", "display-message", "-d", "0", "hermod: no relay from remote port 8080")},
		{"two, on one line", []string{"no hooks: remote port 10000", "no relay from remote port 8080"},
			append(slices.Clone(attach), ";", "display-message", "-d", "0", "hermod: no hooks: remote port 10000; no relay from remote port 8080")},
		{"a line break", []string{"forward failed:\nport taken"},
			append(slices.Clone(attach), ";", "display-message", "-d", "0", "hermod: forward failed: port taken")},
		{"a format's '#'", []string{"#{session_name} #(id)"},
			append(slices.Clone(attach), ";", "display-message", "-d", "0", "hermod: ##{session_name} ##(id)")},
		{"a trailing ';'", []string{"port taken;"},
			append(slices.Clone(attach), ";", "display-message", "-d", "0", `hermod: port taken\;`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := newSession("hermod-k").attach(tc.notices...); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("command = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTmuxListingCommand(t *testing.T) {
	cases := []struct {
		name    string
		options []string
		want    []string
		wantErr bool
	}{
		{"no option", nil, []string{"sh", "-c", classifyScript, "tmux", "0", "2", "tmux", "list-sessions", "-F", "#{pane_dead}\t#{session_name}"}, false},
		{"two options", []string{"@hermod-workspace", "@hermod_origin"}, []string{"sh", "-c", classifyScript, "tmux", "0", "2", "tmux", "list-sessions", "-F", "#{pane_dead}\t#{@hermod-workspace}\t#{@hermod_origin}\t#{session_name}"}, false},
		{"no user option", []string{"status"}, nil, true},
		{"format syntax in a name", []string{"@a}#{b"}, nil, true},
		{"a bare '@'", []string{"@"}, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listing, err := newListing(tc.options...)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want an error: %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if got := listing.command(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("command = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestClassify runs the classifying script under sh over a stand-in for tmux
// that prints and exits as each case says.
func TestClassify(t *testing.T) {
	cases := []struct {
		name       string
		absent     int
		out, says  string
		status     int
		wantStatus int
		wantOut    string
		wantErr    string
	}{
		{"success passes stdout through", absentStatus, "1\n", "", 0, 0, "1\n", ""},
		{"a missing session", absentStatus, "", "can't find session: hermod-k", 1, absentStatus, "", ""},
		{"no server", absentStatus, "", "no server running on /tmp/tmux-1000/default", 1, absentStatus, "", ""},
		{"no socket directory", absentStatus, "", "error connecting to /tmp/tmux-1000/default (No such file or directory)", 1, absentStatus, "", ""},
		{"a listing with no server", 0, "", "no server running on /tmp/tmux-1000/default", 1, 0, "", ""},
		{"a socket it may not open", absentStatus, "", "error connecting to /tmp/tmux-1000/default (Permission denied)", 1, unreadableStatus, "", "error connecting to /tmp/tmux-1000/default (Permission denied)\n"},
		{"any other failure", 0, "", "server exited unexpectedly", 1, unreadableStatus, "", "server exited unexpectedly\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stand := []string{"sh", "-c", `printf '%s' "$1"; printf '%s' "$2" >&2; exit "$3"`, "tmux", tc.out, tc.says, strconv.Itoa(tc.status)}
			args := classified(tc.absent, stand...)
			var out, errOut bytes.Buffer
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Stdout, cmd.Stderr = &out, &errOut
			err := cmd.Run()
			status := 0
			if exit, ok := err.(*exec.ExitError); ok {
				status = exit.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if status != tc.wantStatus || out.String() != tc.wantOut || errOut.String() != tc.wantErr {
				t.Errorf("status %d, out %q, err %q; want %d, %q, %q", status, out.String(), errOut.String(), tc.wantStatus, tc.wantOut, tc.wantErr)
			}
		})
	}
}

func TestTmuxListingParse(t *testing.T) {
	cases := []struct {
		name    string
		options []string
		out     string
		want    []listed
		wantErr bool
	}{
		{"none", []string{"@w"}, "", nil, false},
		{
			"a running and a dead session",
			[]string{"@w"},
			"0\tws\thermod-a\n1\t\thermod-b\n",
			[]listed{
				{Name: "hermod-a", Options: map[string]string{"@w": "ws"}},
				{Name: "hermod-b", Dead: true, Options: map[string]string{"@w": ""}},
			},
			false,
		},
		{
			"a name holding the separator, and no final newline",
			nil,
			"0\tmy\tsession",
			[]listed{{Name: "my\tsession", Options: map[string]string{}}},
			false,
		},
		{
			"two options in their order",
			[]string{"@w", "@o"},
			"0\tws\tbox\thermod-a\n",
			[]listed{{Name: "hermod-a", Options: map[string]string{"@w": "ws", "@o": "box"}}},
			false,
		},
		{"a line short of a field", []string{"@w"}, "0\thermod-a\n", nil, true},
		{"an unreadable pane state", nil, "x\thermod-a\n", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listing, err := newListing(tc.options...)
			if err != nil {
				t.Fatal(err)
			}
			got, err := listing.parse(tc.out)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want an error: %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("sessions = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestTmuxRewrite(t *testing.T) {
	tags := []sessionOption{{"@hermod-mode", "attach"}, {"@hermod-dir", "dev/my api"}}
	cases := []struct {
		name    string
		sess    string
		opts    []wrapOption
		in      shell.Command
		want    []string
		wantErr bool
	}{
		{"default shell no command", "api", nil, shell.Command{}, []string{"tmux", "new-session", "-A", "-s", "api"}, false},
		{"with dir", "api", nil, shell.Command{Dir: "/home/u/api"}, []string{"tmux", "new-session", "-A", "-s", "api", "-c", "/home/u/api"}, false},
		{"a dir ending in ';' stays in its word", "api", nil, shell.Command{Dir: "dev/a;"}, []string{"tmux", "new-session", "-A", "-s", "api", "-c", `dev/a\;`}, false},
		{"a '#' in the dir is no format", "api", nil, shell.Command{Dir: "dev/p#(id>T)C#"}, []string{"tmux", "new-session", "-A", "-s", "api", "-c", "dev/p##(id>T)C##"}, false},
		{"with env", "api", nil, shell.Command{Env: envs.New(envs.VarPlain("GIT_AUTHOR_NAME", "Jane Doe"), envs.VarPlain("A", "1"))}, []string{"tmux", "new-session", "-A", "-s", "api", "-e", "GIT_AUTHOR_NAME=Jane Doe", "-e", "A=1"}, false},
		{"a value ending in ';' stays in its word", "api", nil, shell.Command{Env: envs.New(envs.VarPlain("A", "x;"))}, []string{"tmux", "new-session", "-A", "-s", "api", "-e", `A=x\;`}, false},
		{"command words after --", "api", nil, shell.Command{Dir: "/home/u/api", Args: []string{"claude", "--model", "opus"}}, []string{"tmux", "new-session", "-A", "-s", "api", "-c", "/home/u/api", "--", "claude", "--model", "opus"}, false},
		{"words ending in ';' stay words", "api", nil, shell.Command{Args: []string{"sh", "-c", "a;", ";"}}, []string{"tmux", "new-session", "-A", "-s", "api", "--", "sh", "-c", `a\;`, `\;`}, false},
		{"a lone word quoted for tmux's shell", "api", nil, shell.Command{Args: []string{"my prog;"}}, []string{"tmux", "new-session", "-A", "-s", "api", "--", "'my prog;'"}, false},
		{"secret variable refused", "api", nil, shell.Command{Env: envs.New(envs.VarPlain("A", "1"), envs.VarSecret("ANTHROPIC_API_KEY", "sk-ant-secret"))}, nil, true},
		{"key with a space refused", "api", nil, shell.Command{Env: envs.New(envs.VarPlain("A B", "1"))}, nil, true},
		{"key with a '=' refused", "api", nil, shell.Command{Env: envs.New(envs.VarPlain("A=B", "1"))}, nil, true},
		{
			"session options follow the command",
			"api", []wrapOption{withSessionOptions(tags...)},
			shell.Command{Dir: "dev/api", Args: []string{"htop"}},
			[]string{"tmux", "new-session", "-A", "-s", "api", "-c", "dev/api", "--", "htop", ";", "set-option", "-t", "=api:", "-qo", "@hermod-mode", "attach", ";", "set-option", "-t", "=api:", "-qo", "@hermod-dir", "dev/my api"},
			false,
		},
		{
			"detached start",
			"hermod-x", []wrapOption{detached(), withSessionOptions(tags[0])},
			shell.Command{Args: []string{"claude"}},
			[]string{"tmux", "new-session", "-d", "-s", "hermod-x", "--", "claude", ";", "set-option", "-t", "=hermod-x:", "-qo", "@hermod-mode", "attach"},
			false,
		},
		{
			"an option value ending in ';' stays in its word",
			"api", []wrapOption{withSessionOptions(sessionOption{"@hermod-x", "v;"})},
			shell.Command{},
			[]string{"tmux", "new-session", "-A", "-s", "api", ";", "set-option", "-t", "=api:", "-qo", "@hermod-x", `v\;`},
			false,
		},
		{
			"an option value holding a tab refused",
			"api", []wrapOption{withSessionOptions(sessionOption{"@hermod-x", "a\tb"})},
			shell.Command{},
			nil,
			true,
		},
		{
			"an option value holding a newline refused",
			"api", []wrapOption{withSessionOptions(sessionOption{"@hermod-x", "a\nb"})},
			shell.Command{},
			nil,
			true,
		},
		{
			"an option that is no user option refused",
			"api", []wrapOption{withSessionOptions(sessionOption{"status", "off"})},
			shell.Command{},
			nil,
			true,
		},
		{
			"options target the name tmux stores",
			"dev.api:2", []wrapOption{withSessionOptions(tags[0])},
			shell.Command{},
			[]string{"tmux", "new-session", "-A", "-s", "dev.api:2", ";", "set-option", "-t", "=dev_api_2:", "-qo", "@hermod-mode", "attach"},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, calls, err := handIn(func(in shell.Executor) shell.Executor { return newWrapper(in, tc.sess, tc.opts...) }, tc.in)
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

// TestNesting asserts each stack of wrappers hands one command line to the
// leaf, and that a dry-run leaf under the same stack prints that line.
func TestNestingWithTmux(t *testing.T) {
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
				return newWrapper(openssh.NewSSH(leaf, "prod", openssh.WithTty()), "api")
			},
			shell.Command{Dir: "/home/u/api"},
			[]string{"ssh", "-t", "prod", "tmux new-session -A -s api -c /home/u/api"},
			"ssh -t prod 'tmux new-session -A -s api -c /home/u/api'\n",
			false,
		},
		{
			"tmux over ssh with identity",
			func(leaf shell.Executor) shell.Executor {
				return newWrapper(openssh.NewSSH(leaf, "prod", openssh.WithTty()), "api")
			},
			shell.Command{Dir: "/home/u/api", Env: envs.New(envs.VarPlain("GIT_AUTHOR_NAME", "Jane Doe")), Args: []string{"claude", "--model", "opus"}},
			[]string{"ssh", "-t", "prod", "tmux new-session -A -s api -c /home/u/api -e 'GIT_AUTHOR_NAME=Jane Doe' -- claude --model opus"},
			`ssh -t prod 'tmux new-session -A -s api -c /home/u/api -e '\''GIT_AUTHOR_NAME=Jane Doe'\'' -- claude --model opus'` + "\n",
			false,
		},
		{
			"login over tmux over ssh",
			func(leaf shell.Executor) shell.Executor {
				return openssh.NewLogin(newWrapper(openssh.NewSSH(leaf, "prod"), "api", detached()))
			},
			shell.Command{Args: []string{"claude"}},
			[]string{"ssh", "prod", `tmux new-session -d -s api -- sh -c 'exec "$SHELL" -lc "$1"' sh claude`},
			`ssh prod 'tmux new-session -d -s api -- sh -c '\''exec "$SHELL" -lc "$1"'\'' sh claude'` + "\n",
			false,
		},
		{
			"tmux over ssh refuses a secret",
			func(leaf shell.Executor) shell.Executor {
				return newWrapper(openssh.NewSSH(leaf, "prod", openssh.WithTty()), "api")
			},
			shell.Command{Env: envs.New(envs.VarSecret("ANTHROPIC_API_KEY", "sk-ant-secret")), Args: []string{"claude"}},
			nil,
			"",
			true,
		},
		{
			"tmux over ssh refuses a bad key",
			func(leaf shell.Executor) shell.Executor { return newWrapper(openssh.NewSSH(leaf, "prod"), "api") },
			shell.Command{Env: envs.New(envs.VarPlain("A B", "1"))},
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
func TestTmuxCarriesStreams(t *testing.T) {
	cases := []struct {
		name  string
		stack func(inner shell.Executor) shell.Executor
	}{
		{"tmux", func(in shell.Executor) shell.Executor { return newWrapper(in, "api") }},
		{"full attach stack", func(in shell.Executor) shell.Executor {
			return openssh.NewLogin(newWrapper(openssh.NewSSH(in, "prod", openssh.WithTty()), "api"))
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
