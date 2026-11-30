package shell

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/core/foundation/envs"
)

func TestCheckSessionOption(t *testing.T) {
	cases := []struct {
		name    string
		option  SessionOption
		wantErr bool
	}{
		{"a user option", SessionOption{"@hermod-workspace", "hermod-box-api-1f2e"}, false},
		{"upper case and '_' in the name", SessionOption{"@Hermod_x", "v"}, false},
		{"a value with a space and ';'", SessionOption{"@w", "a b;"}, false},
		{"an empty value", SessionOption{"@w", ""}, false},
		{"no '@'", SessionOption{"hermod-origin", "x"}, true},
		{"a bare '@'", SessionOption{"@", "x"}, true},
		{"format syntax in the name", SessionOption{"@a}#{b", "x"}, true},
		{"a tab in the value", SessionOption{"@w", "a\tb"}, true},
		{"a newline in the value", SessionOption{"@w", "a\nb"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckSessionOption(tc.option); (err != nil) != tc.wantErr {
				t.Errorf("CheckSessionOption(%q) = %v, want an error: %v", tc.option, err, tc.wantErr)
			}
		})
	}
}

func TestTmuxSessionCommands(t *testing.T) {
	cases := []struct {
		name    string
		session string
		command func(TmuxSession) []string
		want    []string
	}{
		{"has", "hermod-k", TmuxSession.Has, []string{"sh", "-c", classifyScript, "tmux", "1", "2", "tmux", "has-session", "-t", "=hermod-k:"}},
		{"pane dead", "hermod-k", TmuxSession.PaneDead, []string{"sh", "-c", classifyScript, "tmux", "1", "2", "tmux", "has-session", "-t", "=hermod-k:", ";", "display-message", "-p", "-t", "=hermod-k:", "#{pane_dead}"}},
		{"kill", "hermod-k", TmuxSession.Kill, []string{"tmux", "kill-session", "-t", "=hermod-k:"}},
		{"attach", "hermod-k", TmuxSession.Attach, []string{"tmux", "attach-session", "-t", "=hermod-k:"}},
		{"keep a failed pane", "hermod-k", TmuxSession.KeepFailedPane, []string{"tmux", "set-option", "-w", "-t", "=hermod-k:", "remain-on-exit", "failed"}},
		{"the name tmux stores", "dev.api:2", TmuxSession.Kill, []string{"tmux", "kill-session", "-t", "=dev_api_2:"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.command(NewTmuxSession(tc.session)); !reflect.DeepEqual(got, tc.want) {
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
			listing, err := NewTmuxListing(tc.options...)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want an error: %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if got := listing.Command(); !reflect.DeepEqual(got, tc.want) {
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
		{"success passes stdout through", TmuxAbsent, "1\n", "", 0, 0, "1\n", ""},
		{"a missing session", TmuxAbsent, "", "can't find session: hermod-k", 1, TmuxAbsent, "", ""},
		{"no server", TmuxAbsent, "", "no server running on /tmp/tmux-1000/default", 1, TmuxAbsent, "", ""},
		{"no socket directory", TmuxAbsent, "", "error connecting to /tmp/tmux-1000/default (No such file or directory)", 1, TmuxAbsent, "", ""},
		{"a listing with no server", 0, "", "no server running on /tmp/tmux-1000/default", 1, 0, "", ""},
		{"a socket it may not open", TmuxAbsent, "", "error connecting to /tmp/tmux-1000/default (Permission denied)", 1, TmuxUnreadable, "", "error connecting to /tmp/tmux-1000/default (Permission denied)\n"},
		{"any other failure", 0, "", "server exited unexpectedly", 1, TmuxUnreadable, "", "server exited unexpectedly\n"},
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
		want    []TmuxListed
		wantErr bool
	}{
		{"none", []string{"@w"}, "", nil, false},
		{
			"a running and a dead session",
			[]string{"@w"},
			"0\tws\thermod-a\n1\t\thermod-b\n",
			[]TmuxListed{
				{Name: "hermod-a", Options: map[string]string{"@w": "ws"}},
				{Name: "hermod-b", Dead: true, Options: map[string]string{"@w": ""}},
			},
			false,
		},
		{
			"a name holding the separator, and no final newline",
			nil,
			"0\tmy\tsession",
			[]TmuxListed{{Name: "my\tsession", Options: map[string]string{}}},
			false,
		},
		{
			"two options in their order",
			[]string{"@w", "@o"},
			"0\tws\tbox\thermod-a\n",
			[]TmuxListed{{Name: "hermod-a", Options: map[string]string{"@w": "ws", "@o": "box"}}},
			false,
		},
		{"a line short of a field", []string{"@w"}, "0\thermod-a\n", nil, true},
		{"an unreadable pane state", nil, "x\thermod-a\n", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listing, err := NewTmuxListing(tc.options...)
			if err != nil {
				t.Fatal(err)
			}
			got, err := listing.Parse(tc.out)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want an error: %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("sessions = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestLine runs each line through sh, which must read back the words it was
// made from.
func TestLine(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"safe words", []string{"tmux", "has-session", "-t", "=hermod-k:"}, "tmux has-session -t =hermod-k:"},
		{"a format", []string{"tmux", "display-message", "-p", "#{pane_dead}"}, "tmux display-message -p '#{pane_dead}'"},
		{"a quote and a space", []string{"echo", "it's here"}, `echo 'it'\''s here'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			line := JoinArgs(tc.args)
			if line != tc.want {
				t.Errorf("Line = %q, want %q", line, tc.want)
			}
			out, err := exec.Command("sh", "-c", `eval "set -- $1"; printf '%s\n' "$@"`, "sh", line).Output()
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"); !reflect.DeepEqual(got, tc.args) {
				t.Errorf("sh read %q, want %q", got, tc.args)
			}
		})
	}
}

func TestIsName(t *testing.T) {
	cases := []struct {
		key  string
		want bool
	}{
		{"PATH", true},
		{"_private", true},
		{"a1_B2", true},
		{"", false},
		{"1A", false},
		{"FOO.BAR", false},
		{"A;B", false},
		{"A-B", false},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			if got := IsName(tc.key); got != tc.want {
				t.Errorf("IsName(%q) = %v, want %v", tc.key, got, tc.want)
			}
		})
	}
}

func TestPlan(t *testing.T) {
	cases := []struct {
		name string
		cmd  Command
		want string
	}{
		{"plain args", Command{Args: []string{"mutagen", "sync", "list"}}, "mutagen sync list"},
		{"quotes arg with space", Command{Args: []string{"echo", "hello world"}}, "echo 'hello world'"},
		{"env prefix quoted value", Command{Args: []string{"git", "commit"}, Env: envs.New(envs.VarPlain("GIT_AUTHOR_NAME", "Jane Doe"))}, "GIT_AUTHOR_NAME='Jane Doe' git commit"},
		{"safe path unquoted", Command{Args: []string{"ls"}, Dir: "/home/u/api"}, "cd /home/u/api && ls"},
		{"dir env and args", Command{Args: []string{"git", "commit"}, Dir: "/home/u/api", Env: envs.New(envs.VarPlain("K", "v"))}, "cd /home/u/api && K=v git commit"},
		{"single quote in value", Command{Args: []string{"echo", "it's"}}, `echo 'it'\''s'`},
		{
			"secret masked",
			Command{Args: []string{"claude"}, Env: envs.New(envs.VarSecret("ANTHROPIC_API_KEY", "sk-ant-secret"))},
			"ANTHROPIC_API_KEY='secret.Token(redacted)' claude",
		},
		{"dir without a command", Command{Dir: "/srv"}, "cd /srv"},
		{"env without a command", Command{Env: envs.New(envs.VarPlain("A", "1"))}, "A=1"},
		{"dir and env without a command", Command{Dir: "/srv", Env: envs.New(envs.VarPlain("A", "1"))}, "cd /srv && A=1"},
		{"empty", Command{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cmd.plan(); got != tc.want {
				t.Errorf("plan() = %q, want %q", got, tc.want)
			}
		})
	}
}

// failingWriter fails every write.
type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestDryRunPrintsAndRunsNothing(t *testing.T) {
	errPlan := errors.New("plan closed")
	cases := []struct {
		name    string
		plan    io.Writer
		cmd     Command
		want    string
		wantErr error
	}{
		{"side effect printed", &bytes.Buffer{}, Command{Args: []string{"mutagen", "sync", "terminate", "api"}}, "mutagen sync terminate api\n", nil},
		{"attach printed not run", &bytes.Buffer{}, Command{Args: []string{"ssh", "-t", "prod", "tmux", "attach"}}, "ssh -t prod tmux attach\n", nil},
		{"plan that fails is the result", failingWriter{errPlan}, Command{Args: []string{"true"}}, "", errPlan},
		{"key that is no shell name refused, nothing printed", &bytes.Buffer{}, Command{Args: []string{"ls"}, Env: envs.New(envs.VarPlain("A;B", "1"))}, "", errNotAName},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := tc.cmd
			cmd.Stdin, cmd.Stdout = Pipe, Pipe
			ex := NewDryRun(tc.plan).Exec(context.Background(), cmd)
			if _, err := ex.Stdin().Write([]byte("ignored")); err == nil {
				t.Errorf("stdin write accepted, want it refused (nothing executed)")
			}
			if out, _ := io.ReadAll(ex.Stdout()); len(out) != 0 {
				t.Errorf("stdout = %q, want empty (nothing executed)", out)
			}
			if err := ex.Wait(); !errors.Is(err, tc.wantErr) {
				t.Errorf("Wait() = %v, want %v", err, tc.wantErr)
			}
			if buf, ok := tc.plan.(*bytes.Buffer); ok && buf.String() != tc.want {
				t.Errorf("printed %q, want %q", buf.String(), tc.want)
			}
		})
	}
}

func TestRunCollects(t *testing.T) {
	cases := []struct {
		name       string
		cmd        []CommandOption
		wantStdout string
		wantStderr string
		wantCode   int // -1: no exit code, the command succeeded
	}{
		{"printf no newline", []CommandOption{WithArgs("printf", "hello")}, "hello", "", -1},
		{"echo with newline", []CommandOption{WithArgs("echo", "sync-ok")}, "sync-ok\n", "", -1},
		{"stderr collected separately", []CommandOption{WithArgs("sh", "-c", "echo out; echo err >&2")}, "out\n", "err\n", -1},
		{"variables added", []CommandOption{WithArgs("sh", "-c", "echo $HERMOD_TEST"), WithEnvVars(envs.VarPlain("HERMOD_TEST", "carried"))}, "carried\n", "", -1},
		{"secret variable revealed to the process", []CommandOption{WithArgs("sh", "-c", "echo $HERMOD_TEST"), WithEnvVars(envs.VarSecret("HERMOD_TEST", "hidden"))}, "hidden\n", "", -1},
		{"directory", []CommandOption{WithArgs("pwd"), WithDir("/")}, "/\n", "", -1},
		{"no stdin reads empty", []CommandOption{WithArgs("cat")}, "", "", -1},
		{"given stdin read", []CommandOption{WithArgs("cat"), WithStdinReader(strings.NewReader("given"))}, "given", "", -1},
		{"exit code", []CommandOption{WithArgs("sh", "-c", "echo bad >&2; exit 7")}, "", "bad\n", 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := RunText(context.Background(), NewLocal(), tc.cmd...)
			code, ok := ExitCode(err)
			if !ok {
				code = -1
			}
			if code != tc.wantCode || (code == -1 && err != nil) {
				t.Errorf("err = %v (code %d), want code %d", err, code, tc.wantCode)
			}
			if out.Stdout != tc.wantStdout || out.Stderr != tc.wantStderr {
				t.Errorf("Text = %+v, want stdout %q, stderr %q", out, tc.wantStdout, tc.wantStderr)
			}
		})
	}
}

// TestExecutionPipes asserts the streams a Command gives as a Pipe are pipes on
// its Execution, and the streams it gives a writer for are used as they are.
func TestExecutionPipes(t *testing.T) {
	cases := []struct {
		name       string
		script     string
		input      string
		giveStdout bool
		sequential bool // stdout read to its end before stderr is read
		wantStdout string
		wantStderr string
	}{
		{"stdin pipe to stdout pipe", "cat", "hello\n", false, false, "hello\n", ""},
		{"stdin pipe to stderr pipe", "cat >&2", "line\n", false, false, "", "line\n"},
		{"stdout given, stderr piped", "echo out; echo err >&2", "", true, false, "out\n", "err\n"},
		{"each pipe ends on its own", "echo out; echo err >&2", "", false, true, "out\n", "err\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var given bytes.Buffer
			cmd := Command{Args: []string{"sh", "-c", tc.script}, Stdin: Pipe, Stdout: Pipe, Stderr: Pipe}
			if tc.giveStdout {
				cmd.Stdout = Tee(&given)
			}
			ex := NewLocal().Exec(context.Background(), cmd)
			if (ex.Stdout() == nil) != tc.giveStdout {
				t.Fatalf("Stdout pipe = %v, want one only for a Pipe", ex.Stdout())
			}
			if _, err := io.WriteString(ex.Stdin(), tc.input); err != nil {
				t.Fatalf("write stdin: %v", err)
			}
			if err := ex.Stdin().Close(); err != nil {
				t.Fatalf("close stdin: %v", err)
			}
			var stdout, stderr []byte
			readStdout := func() {
				if ex.Stdout() != nil {
					stdout, _ = io.ReadAll(ex.Stdout())
				}
			}
			readStderr := func() { stderr, _ = io.ReadAll(ex.Stderr()) }
			var wg sync.WaitGroup
			if tc.sequential {
				wg.Go(func() { readStdout(); readStderr() })
			} else {
				wg.Go(readStdout)
				wg.Go(readStderr)
			}
			if !waitWithin(&wg, 2*time.Second) {
				t.Fatal("pipes did not end")
			}
			if err := ex.Wait(); err != nil {
				t.Fatalf("Wait() = %v", err)
			}
			if tc.giveStdout {
				stdout = given.Bytes()
			}
			if string(stdout) != tc.wantStdout || string(stderr) != tc.wantStderr {
				t.Errorf("stdout, stderr = %q, %q, want %q, %q", stdout, stderr, tc.wantStdout, tc.wantStderr)
			}
		})
	}
}

// TestExecutionThatNeverRan asserts a command that cannot start reports an
// error, and its pipes end at once.
func TestExecutionThatNeverRan(t *testing.T) {
	cases := []struct {
		name string
		ex   func() Execution
	}{
		{"no program", func() Execution {
			return NewLocal().Exec(context.Background(), Command{Stdout: Pipe, Stderr: Pipe})
		}},
		{"program not found", func() Execution {
			return NewLocal().Exec(context.Background(), Command{Args: []string{"/nonexistent/hermod-test-program"}, Stdout: Pipe, Stderr: Pipe})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := tc.ex()
			for _, r := range []io.Reader{ex.Stdout(), ex.Stderr()} {
				if r == nil {
					continue
				}
				if out, err := io.ReadAll(r); len(out) != 0 || err != nil {
					t.Errorf("pipe = %q, %v, want empty", out, err)
				}
			}
			if err := ex.Wait(); err == nil {
				t.Error("Wait() = nil, want an error")
			}
		})
	}
}

func TestExitCode(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode int
		wantOK   bool
	}{
		{"no error", nil, 0, false},
		{"not a process error", errors.New("plain"), 0, false},
		{"process exit", exitError(3), 3, true},
		{"wrapped process exit", errors.Join(errors.New("context"), exitError(5)), 5, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, ok := ExitCode(tc.err)
			if code != tc.wantCode || ok != tc.wantOK {
				t.Errorf("ExitCode() = %d, %v, want %d, %v", code, ok, tc.wantCode, tc.wantOK)
			}
		})
	}
}

// exitError carries an exit code, as a Mock Executor's result may.
type exitError int

func (e exitError) Error() string { return "exit" }
func (e exitError) ExitCode() int { return int(e) }

// TestInterrupt asserts a cancelled command given an Interrupt gets that
// signal and the time to act on it, and one without is killed at once.
func TestInterrupt(t *testing.T) {
	cases := []struct {
		name       string
		script     string
		interrupt  os.Signal
		wantStdout string
		wantCode   int // -1: killed by a signal
	}{
		{"interrupted", `trap 'echo interrupted; exit 3' TERM; echo ready; while :; do sleep 0.05; done`, syscall.SIGTERM, "ready\ninterrupted\n", 3},
		{"killed", `trap 'echo interrupted; exit 3' TERM; echo ready; while :; do sleep 0.05; done`, nil, "ready\n", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			out := &signalOnWrite{ready: make(chan struct{})}
			go func() {
				<-out.ready
				cancel()
			}()
			err := NewLocal().Exec(ctx, Command{Args: []string{"sh", "-c", tc.script}, Stdout: Tee(out), Interrupt: tc.interrupt}).Wait()
			code, ok := ExitCode(err)
			if !ok || code != tc.wantCode {
				t.Errorf("exit = %v (%d), want code %d", err, code, tc.wantCode)
			}
			if got := out.String(); got != tc.wantStdout {
				t.Errorf("stdout = %q, want %q", got, tc.wantStdout)
			}
		})
	}
}

// signalOnWrite is a buffer that closes ready on its first write.
type signalOnWrite struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	ready chan struct{}
	once  sync.Once
}

func (w *signalOnWrite) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.once.Do(func() { close(w.ready) })
	return w.buf.Write(p)
}

func (w *signalOnWrite) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// TestReturnsDespiteALeftChild asserts a command returns soon after it ends or
// is cancelled even while a child it left behind holds its output open, and
// that a command which succeeded still reports success.
func TestReturnsDespiteALeftChild(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		piped   bool
		timeout time.Duration // 0: never cancelled
		within  time.Duration // well under the left child's life
		wantErr bool
	}{
		{"cancelled, collected", []string{"sh", "-c", "sleep 3 & sleep 3"}, false, 100 * time.Millisecond, 2 * time.Second, true},
		{"cancelled, piped", []string{"sh", "-c", "sleep 3 & sleep 3"}, true, 100 * time.Millisecond, 2 * time.Second, true},
		{"succeeded, collected", []string{"sh", "-c", "sleep 3 & echo done"}, false, 0, 2 * time.Second, false},
		{"succeeded, piped", []string{"sh", "-c", "sleep 3 & echo done"}, true, 0, 2 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}
			cmd := Command{Args: tc.args}
			start := time.Now()
			var err error
			if tc.piped {
				cmd.Stdout, cmd.Stderr = Pipe, Pipe
				ex := NewLocal().Exec(ctx, cmd)
				var wg sync.WaitGroup
				wg.Go(func() { _, _ = io.Copy(io.Discard, ex.Stdout()) })
				wg.Go(func() { _, _ = io.Copy(io.Discard, ex.Stderr()) })
				wg.Wait()
				err = ex.Wait()
			} else {
				_, err = RunText(ctx, NewLocal(), cmd)
			}
			if took := time.Since(start); took > tc.within {
				t.Errorf("returned after %v, want within %v", took, tc.within)
			}
			if (err != nil) != tc.wantErr {
				t.Errorf("error = %v, want one: %v", err, tc.wantErr)
			}
		})
	}
}

// waitWithin reports whether wg is done before d passes.
func waitWithin(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// TestCancelledWithUnreadPipes asserts a cancelled command returns, and its
// pipes end, even though the caller stopped reading one of them while the
// command was still writing to it.
func TestCancelledWithUnreadPipes(t *testing.T) {
	cases := []struct {
		name       string
		script     string // writes more to stderr than a pipe holds
		readStdout bool
		within     time.Duration // well under the command's own life
	}{
		{"neither pipe read", "head -c 1000000 /dev/zero >&2; sleep 5", false, 2 * time.Second},
		{"only stdout read", "echo out; head -c 1000000 /dev/zero >&2; sleep 5", true, 2 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			start := time.Now()
			ex := NewLocal().Exec(ctx, Command{Args: []string{"sh", "-c", tc.script}, Stdout: Pipe, Stderr: Pipe})
			var wg sync.WaitGroup
			wg.Go(func() {
				if tc.readStdout {
					_, _ = io.Copy(io.Discard, ex.Stdout())
				}
				_ = ex.Wait()
			})
			if !waitWithin(&wg, tc.within) {
				t.Fatalf("Wait did not return within %v", tc.within)
			}
			wg.Go(func() { _, _ = io.Copy(io.Discard, ex.Stderr()) })
			if !waitWithin(&wg, tc.within-time.Since(start)) {
				t.Errorf("the unread pipe did not end within %v", tc.within)
			}
		})
	}
}
