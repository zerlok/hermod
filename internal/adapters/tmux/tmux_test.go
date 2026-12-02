package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/domain/worker"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
)

// exitError is a remote command's failure with its exit status.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitError) ExitCode() int { return int(e) }

// fakeSession is one tmux session the fake remote holds.
type fakeSession struct {
	state worker.State
	tags  map[string]string
}

// call is one command the fake remote was handed, with its stdin read whole.
type call struct {
	args  []string
	stdin string
}

// fakeRemote is a fake remote: it holds tmux sessions and the directories under
// the remote user's home, and answers each command a worker sends by what the
// command's script does there, so a test drives a worker through its states.
// Every call is recorded.
type fakeRemote struct {
	sessions map[string]fakeSession
	dirs     map[string]map[string]string // each directory's files by name, under the home
	appears  string                       // a session another start makes right after the first listing
	lingers  bool                         // a closed process outlives the hang-up
	failsAs  worker.State                 // what a started process becomes: worker.Running, or worker.Exited for one that fails
	listOut  string                       // when set, the listing's output in place of the sessions
	listErr  error                        // when set, the listing fails
	tmuxErr  bool                         // tmux cannot tell whether a session exists
	calls    []call
}

func (r *fakeRemote) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	return shelltest.Func(r.play).Exec(ctx, cmd)
}

// play answers one command as the remote's process: it reads stdin whole,
// then writes what the command's script prints there.
func (r *fakeRemote) play(_ context.Context, ec *shelltest.ExecCtx) error {
	b, _ := io.ReadAll(ec.Stdin)
	r.calls = append(r.calls, call{args: ec.Cmd.Args, stdin: string(b)})
	out, err := r.answer(ec.Cmd.Args, string(b))
	_, _ = io.WriteString(ec.Stdout, out)
	return err
}

func (r *fakeRemote) answer(args []string, stdin string) (string, error) {
	c, ok := readSent(args)
	switch {
	case !ok:
	case c.Script == "keep":
		return "", r.start(c)
	case c.Script == "stream":
		return "", r.stream(c.Args)
	case c.Script == "write":
		return "", r.write(c.Args[0], c.Args[1:], stdin)
	case c.Op == "list":
		return r.list(c)
	case c.Op == "close":
		return "", r.close(c.Session)
	case c.Op == "remove":
		return "", r.remove(c.Session)
	}
	return "", fmt.Errorf("unexpected command %q", args)
}

// write makes a staging directory and splits stdin into the files named.
func (r *fakeRemote) write(staging string, pairs []string, stdin string) error {
	if r.dirs == nil {
		r.dirs = map[string]map[string]string{}
	}
	if _, ok := r.dirs[staging]; ok {
		return exitError(1)
	}
	files := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		n, err := strconv.Atoi(pairs[i+1])
		if err != nil || n > len(stdin) {
			return exitError(1)
		}
		files[pairs[i]], stdin = stdin[:n], stdin[n:]
	}
	r.dirs[staging] = files
	return nil
}

// stream gives a staging directory its FIFO and empty logs.
func (r *fakeRemote) stream(args []string) error {
	files, ok := r.dirs[args[0]]
	if !ok {
		return exitError(1)
	}
	files[args[1]] = "fifo"
	files[args[2]], files[args[3]] = "", ""
	return nil
}

// start makes the session keep makes, with its tags, then puts the staging
// directory in place of the worker's; a session taken already only drops the
// staging directory.
func (r *fakeRemote) start(c sent) error {
	if _, ok := r.sessions[c.Session]; ok {
		delete(r.dirs, c.Start.Staging)
		return exitError(c.Refused)
	}
	state := r.failsAs
	if state == worker.Absent {
		state = worker.Running
	}
	r.sessions[c.Session] = fakeSession{state: state, tags: c.Start.Tags}
	r.dirs[c.Start.WorkerDir] = r.dirs[c.Start.Staging]
	delete(r.dirs, c.Start.Staging)
	return nil
}

// list prints the sessions as the listing's command formats them.
func (r *fakeRemote) list(c sent) (string, error) {
	if r.listErr != nil {
		return "", r.listErr
	}
	if r.listOut != "" {
		return r.listOut, nil
	}
	if r.appears != "" {
		defer func() { r.sessions[r.appears], r.appears = fakeSession{state: worker.Running}, "" }()
	}
	var listed []sentListed
	for name, s := range r.sessions {
		listed = append(listed, sentListed{Name: name, Dead: s.state == worker.Exited, Tags: s.tags})
	}
	return c.List(listed), nil
}

func (r *fakeRemote) close(name string) error {
	s, ok := r.sessions[name]
	switch {
	case r.tmuxErr:
		return exitError(readFailed)
	case !ok:
		return nil
	case s.state == worker.Exited:
		return exitError(refusedStatus)
	}
	delete(r.sessions, name)
	if r.lingers {
		return exitError(lingersStatus)
	}
	return nil
}

func (r *fakeRemote) remove(name string) error {
	s, ok := r.sessions[name]
	switch {
	case r.tmuxErr:
		return exitError(readFailed)
	case !ok:
		return nil
	case s.state == worker.Running:
		return exitError(refusedStatus)
	}
	delete(r.sessions, name)
	return nil
}

func mustKey(t *testing.T, name string) worker.Key {
	t.Helper()
	k, err := worker.NewKey(name)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func mustTag(t *testing.T, name, value string) worker.Tag {
	t.Helper()
	tag, err := worker.NewTag(name, value)
	if err != nil {
		t.Fatal(err)
	}
	return tag
}

// op is one thing a test does to a worker, as the diagram names it.
type op int

const (
	opStart op = iota
	opClose
	opRemove
	opCleanExit  // the process exits with status 0: tmux ends the session
	opFailedExit // the process fails: tmux keeps the pane
)

func (o op) apply(ctx context.Context, r *fakeRemote, w tmuxWorker) error {
	switch o {
	case opStart:
		_, err := testRemote(r, r).Start(ctx, worker.Spec{Key: w.Key(), Process: worker.Process{Dir: "proj"}})
		return err
	case opClose:
		return w.Close(ctx)
	case opRemove:
		return w.Remove(ctx)
	case opCleanExit:
		delete(r.sessions, w.Key().String())
	case opFailedExit:
		r.sessions[w.Key().String()] = fakeSession{state: worker.Exited}
	}
	return nil
}

// errTmux stands, in a table, for the failure of a tmux that cannot tell
// which sessions exist.
var errTmux = errors.New("tmux cannot tell")

// matches reports whether err is want, where errTmux matches the exit status
// a script ends with when tmux cannot tell.
func matches(err, want error) bool {
	if want == errTmux {
		code, ok := shell.ExitCode(err)
		return ok && code == readFailed
	}
	return errors.Is(err, want)
}

// TestStates drives a worker along every transition of the diagram, and tries
// every operation the diagram does not have from each state.
func TestStates(t *testing.T) {
	cases := []struct {
		name    string
		from    worker.State
		lingers bool
		tmuxErr bool
		op      op
		wantErr error
		want    worker.State
	}{
		{"start", worker.Absent, false, false, opStart, nil, worker.Running},
		{"clean exit", worker.Running, false, false, opCleanExit, nil, worker.Absent},
		{"close", worker.Running, false, false, opClose, nil, worker.Absent},
		{"failed exit", worker.Running, false, false, opFailedExit, nil, worker.Exited},
		{"remove", worker.Exited, false, false, opRemove, nil, worker.Absent},
		{"start when running is refused", worker.Running, false, false, opStart, worker.ErrPresent, worker.Running},
		{"start when exited is refused", worker.Exited, false, false, opStart, worker.ErrPresent, worker.Exited},
		{"remove when running is refused", worker.Running, false, false, opRemove, worker.ErrRunning, worker.Running},
		{"close when exited is refused", worker.Exited, false, false, opClose, worker.ErrExited, worker.Exited},
		{"close when absent does nothing", worker.Absent, false, false, opClose, nil, worker.Absent},
		{"remove when absent does nothing", worker.Absent, false, false, opRemove, nil, worker.Absent},
		{"close whose process lingers", worker.Running, true, false, opClose, worker.ErrLingers, worker.Absent},
		{"close when tmux cannot tell fails", worker.Running, false, true, opClose, errTmux, worker.Running},
		{"remove when tmux cannot tell fails", worker.Exited, false, true, opRemove, errTmux, worker.Exited},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			key := mustKey(t, "hermod-k")
			r := &fakeRemote{sessions: map[string]fakeSession{}, lingers: tc.lingers, tmuxErr: tc.tmuxErr}
			if tc.from != worker.Absent {
				r.sessions[key.String()] = fakeSession{state: tc.from}
			}
			w := testRemote(r, r).of(key)
			if err := tc.op.apply(ctx, r, w); !matches(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			got, err := w.state(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("state = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestStartRefusedWritesNothing checks that a start under a key tmux holds
// leaves the worker's directory and its line stream as they are.
func TestStartRefusedWritesNothing(t *testing.T) {
	cases := []struct {
		name      string
		state     worker.State
		form      worker.Form
		wantCalls int
	}{
		{"running terminal", worker.Running, worker.Terminal, 1},
		{"exited line stream", worker.Exited, worker.LineStream, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := mustKey(t, "hermod-k")
			r := &fakeRemote{sessions: map[string]fakeSession{key.String(): {state: tc.state}}}
			_, err := testRemote(r, r).Start(context.Background(), worker.Spec{Key: key, Form: tc.form})
			if !errors.Is(err, worker.ErrPresent) {
				t.Fatalf("error = %v, want %v", err, worker.ErrPresent)
			}
			if len(r.calls) != tc.wantCalls {
				t.Errorf("calls = %q, want %d", r.calls, tc.wantCalls)
			}
		})
	}
}

func TestReadState(t *testing.T) {
	cases := []struct {
		name    string
		out     string
		err     error
		want    worker.State
		wantErr bool
	}{
		{"absent", "0\tother\nend\n", nil, worker.Absent, false},
		{"running", "1\tother\n0\thermod-k\nend\n", nil, worker.Running, false},
		{"exited", "1\thermod-k\nend\n", nil, worker.Exited, false},
		{"no server", "end\n", nil, worker.Absent, false},
		{"a name with spaces", "0\tmy session\n0\thermod-k\nend\n", nil, worker.Running, false},
		{"incomplete output", "0\thermod-k\n", nil, worker.Absent, true},
		{"cut short after a name ending in the marker", "0\thermod-k\n0\tbackend\n", nil, worker.Absent, true},
		{"cut short inside a line", "0\thermod-k\n0\tback", nil, worker.Absent, true},
		{"unreadable state", "x\thermod-k\nend\n", nil, worker.Absent, true},
		{"unreadable line", "0\nend\n", nil, worker.Absent, true},
		{"tmux failed", "", exitError(readFailed), worker.Absent, true},
		{"connection failed", "", exitError(255), worker.Absent, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRemote{listOut: tc.out, listErr: tc.err}
			got, err := testRemote(r, r).of(mustKey(t, "hermod-k")).state(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("state = %s, want %s", got, tc.want)
			}
		})
	}
}

// actArgs are the arguments of an act.sh operation, the exit statuses first.
func actArgs(op string, args ...string) []string {
	return append([]string{"sh", "-c", string(actScript), "act", "3", "4", "5", "1", op}, args...)
}

// The tmux command lines the scripts are handed for the session hermod-k, as
// the session's own commands, whose tests check them, make them.
var (
	hasK  = shell.JoinArgs(newSession("hermod-k").has())
	deadK = shell.JoinArgs(newSession("hermod-k").paneDead())
	killK = "tmux kill-session -t =hermod-k:"
)

// listOf is the act.sh list operation for the tags named.
func listOf(tags ...string) []string {
	l, err := newListing(tags...)
	if err != nil {
		panic(err)
	}
	return actArgs("list", shell.JoinArgs(l.command()))
}

// keepArgs are keep.sh's arguments for a start under key: its own, then the
// tmux command that makes the session detached, its process pane.sh with pane
// as its arguments under the login shell, and then sets options, each a
// name and a value.
func keepArgs(key string, pane []string, options ...string) []string {
	args := []string{"sh", "-s", "--", ".hermod/s/" + key, staged, "3", shell.JoinArgs(newSession(key).has()),
		"tmux", "new-session", "-d", "-s", key, "--",
		"sh", "-c", `exec "$SHELL" -lc "$1"`, "sh", shell.JoinArgs(append([]string{"sh", "-c", string(paneScript), "pane"}, pane...)),
	}
	for i := 0; i+1 < len(options); i += 2 {
		args = append(args, ";", "set-option", "-t", "="+key+":", "-qo", options[i], options[i+1])
	}
	return args
}

// stagingName matches a staging directory's name, whose random part a table
// cannot know; staged stands for it in a table.
var stagingName = regexp.MustCompile(`\.hermod/s/\.[^/ ']+\.[0-9a-f]{16}`)

const staged = "STAGING"

func withoutStaging(calls []call) []call {
	out := make([]call, len(calls))
	for i, c := range calls {
		args := make([]string, len(c.args))
		for j, a := range c.args {
			args[j] = stagingName.ReplaceAllString(a, staged)
		}
		out[i] = call{args: args, stdin: c.stdin}
	}
	return out
}

func TestStartCommands(t *testing.T) {
	cases := []struct {
		name string
		spec func(t *testing.T) worker.Spec
		want []call
	}{
		{
			"terminal, a tag value tmux would split at",
			func(t *testing.T) worker.Spec {
				return worker.Spec{
					Key:     mustKey(t, "hermod-k"),
					Process: worker.Process{Dir: "/srv/api", Args: []string{"claude", "--resume", "id"}, Vars: envs.New(envs.VarPlain("GIT_AUTHOR_NAME", "Jane O'Neil"))},
					Tags:    []worker.Tag{mustTag(t, "hermod-workspace", "ws"), mustTag(t, "hermod-origin", "my box;")},
					Form:    worker.Terminal,
				}
			},
			[]call{
				{args: listOf()},
				{
					args:  []string{"sh", "-c", string(writeScript), "write", staged, "env", "40"},
					stdin: "export GIT_AUTHOR_NAME='Jane O'\\''Neil'\n",
				},
				{
					args: keepArgs("hermod-k",
						[]string{".hermod/s/hermod-k", staged, "/srv/api", "HERMOD_WORKER_DIR", "pid", "env",
							"terminal", "in.fifo", "out.log", "err.log", "tmux set-option -w -t =hermod-k: remain-on-exit failed",
							"claude", "--resume", "id"},
						"@hermod-workspace", "ws", "@hermod-origin", `my box\;`),
					stdin: string(keepScript),
				},
			},
		},
		{
			"line stream with files and a word tmux would split at",
			func(t *testing.T) worker.Spec {
				return worker.Spec{
					Key:     mustKey(t, "hermod-acp-ws"),
					Process: worker.Process{Dir: "proj", Args: []string{"sh", "-c", "a;", ";"}},
					Files:   []worker.File{{Name: "settings.json", Content: []byte("{}")}, {Name: "mcp.json", Content: []byte("[1]")}},
					Form:    worker.LineStream,
				}
			},
			[]call{
				{args: listOf()},
				{
					args:  []string{"sh", "-c", string(writeScript), "write", staged, "env", "0", "settings.json", "2", "mcp.json", "3"},
					stdin: "{}[1]",
				},
				{
					args:  []string{"sh", "-s", "--", staged, "in.fifo", "out.log", "err.log"},
					stdin: string(streamScript),
				},
				{
					args: keepArgs("hermod-acp-ws",
						[]string{".hermod/s/hermod-acp-ws", staged, "proj", "HERMOD_WORKER_DIR", "pid", "env",
							"stream", "in.fifo", "out.log", "err.log", "tmux set-option -w -t =hermod-acp-ws: remain-on-exit failed",
							"sh", "-c", "a;", ";"}),
					stdin: string(keepScript),
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRemote{sessions: map[string]fakeSession{}}
			if _, err := testRemote(r, r).Start(context.Background(), tc.spec(t)); err != nil {
				t.Fatal(err)
			}
			if got := withoutStaging(r.calls); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("calls =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

// TestNoSecretInArgs checks that a secret in a variable or a file reaches the
// remote on stdin only.
func TestNoSecretInArgs(t *testing.T) {
	cases := []struct {
		name   string
		secret string
		spec   func(t *testing.T, value string) worker.Spec
	}{
		{
			"variable",
			"sk-ant-variable",
			func(t *testing.T, value string) worker.Spec {
				return worker.Spec{
					Key:     mustKey(t, "hermod-k"),
					Process: worker.Process{Vars: envs.New(envs.VarSecret("ANTHROPIC_API_KEY", value))},
				}
			},
		},
		{
			"file",
			"tok-file",
			func(t *testing.T, value string) worker.Spec {
				return worker.Spec{
					Key:   mustKey(t, "hermod-k"),
					Files: []worker.File{{Name: "token", Content: []byte(value)}},
					Form:  worker.LineStream,
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRemote{sessions: map[string]fakeSession{}}
			if _, err := testRemote(r, r).Start(context.Background(), tc.spec(t, tc.secret)); err != nil {
				t.Fatal(err)
			}
			var delivered bool
			for _, c := range r.calls {
				for _, a := range c.args {
					if strings.Contains(a, tc.secret) {
						t.Errorf("secret in argument %q", a)
					}
				}
				delivered = delivered || strings.Contains(c.stdin, tc.secret)
			}
			if !delivered {
				t.Error("secret never reached the remote")
			}
		})
	}
}

func TestList(t *testing.T) {
	cases := []struct {
		name      string
		sessions  map[string]fakeSession
		tag       func(t *testing.T) worker.Tag
		want      map[string]worker.State
		wantCalls [][]string
		wantErr   bool
	}{
		{
			"by workspace",
			map[string]fakeSession{
				"hermod-a":     {state: worker.Running, tags: map[string]string{"@hermod-workspace": "ws"}},
				"hermod-b":     {state: worker.Exited, tags: map[string]string{"@hermod-workspace": "ws"}},
				"hermod-c":     {state: worker.Running, tags: map[string]string{"@hermod-workspace": "other"}},
				"untagged":     {state: worker.Running},
				"not.a.worker": {state: worker.Running, tags: map[string]string{"@hermod-workspace": "ws"}},
			},
			func(t *testing.T) worker.Tag { return mustTag(t, "hermod-workspace", "ws") },
			map[string]worker.State{"hermod-a": worker.Running, "hermod-b": worker.Exited},
			[][]string{listOf("@hermod-workspace")},
			false,
		},
		{
			"none",
			map[string]fakeSession{},
			func(t *testing.T) worker.Tag { return mustTag(t, "hermod-origin", "box") },
			map[string]worker.State{},
			[][]string{listOf("@hermod-origin")},
			false,
		},
		{
			"the zero tag, which every untagged session carries, is refused",
			map[string]fakeSession{"users-own": {state: worker.Running}},
			func(*testing.T) worker.Tag { return worker.Tag{} },
			map[string]worker.State{},
			nil,
			true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRemote{sessions: tc.sessions}
			found, err := testRemote(r, r).List(context.Background(), tc.tag(t))
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
			got := map[string]worker.State{}
			for _, l := range found {
				got[l.Worker.Key().String()] = l.State
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("found %v, want %v", got, tc.want)
			}
			var calls [][]string
			for _, c := range r.calls {
				calls = append(calls, c.args)
			}
			if !reflect.DeepEqual(calls, tc.wantCalls) {
				t.Errorf("calls = %q, want %q", calls, tc.wantCalls)
			}
		})
	}
}

func TestCloseAndRemoveCommands(t *testing.T) {
	cases := []struct {
		name string
		op   op
		want []string
	}{
		{"close", opClose, actArgs("close", deadK, killK, ".hermod/s/hermod-k", "pid", "HERMOD_WORKER_DIR")},
		{"remove", opRemove, actArgs("remove", deadK, killK)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRemote{sessions: map[string]fakeSession{}}
			key := mustKey(t, "hermod-k")
			if err := tc.op.apply(context.Background(), r, testRemote(r, r).of(key)); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(r.calls[0].args, tc.want) {
				t.Errorf("args = %q, want %q", r.calls[0].args, tc.want)
			}
		})
	}
}

// TestReadsAndChangesGoApart checks that a read runs on the Read executor and
// a change on the Exec one, so a dry run still reads the remote.
func TestReadsAndChangesGoApart(t *testing.T) {
	cases := []struct {
		name      string
		op        op
		wantExec  int
		wantReads int
	}{
		{"start", opStart, 2, 1},
		{"close", opClose, 1, 0},
		{"remove", opRemove, 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessions := map[string]fakeSession{}
			exec, read := &fakeRemote{sessions: sessions}, &fakeRemote{sessions: sessions}
			key := mustKey(t, "hermod-k")
			w := testRemote(exec, read).of(key)
			var err error
			if tc.op == opStart {
				_, err = testRemote(exec, read).Start(context.Background(), worker.Spec{Key: key})
			} else {
				err = tc.op.apply(context.Background(), exec, w)
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(exec.calls) != tc.wantExec || len(read.calls) != tc.wantReads {
				t.Errorf("exec calls %d, reads %d; want %d, %d", len(exec.calls), len(read.calls), tc.wantExec, tc.wantReads)
			}
		})
	}
}

// TestStdio checks the commands that join a worker's stdio, that only a
// terminal's joins on a tty, and that only a terminal shows notices.
func TestStdio(t *testing.T) {
	cases := []struct {
		name    string
		form    worker.Form
		notices []string
		want    map[string][]string // each command's arguments, by its stream
		wantTTY bool
		wantErr bool
	}{
		{"terminal", worker.Terminal, nil, map[string][]string{
			"attach": {"tmux", "attach-session", "-t", "=hermod-k:"},
		}, true, false},
		{"terminal with a notice", worker.Terminal, []string{"no relay"}, map[string][]string{
			"attach": {"tmux", "attach-session", "-t", "=hermod-k:", ";", "display-message", "-d", "0", "hermod: no relay"},
		}, true, false},
		{"line stream with a notice", worker.LineStream, []string{"no relay"}, map[string][]string{}, false, true},
		{"line stream", worker.LineStream, nil, map[string][]string{
			"in":  actArgs("feed", ".hermod/s/hermod-k/in.fifo"),
			"out": actArgs("log", deadK, ".hermod/s/hermod-k/out.log", ".hermod/s/hermod-k/out.log.pos"),
			"err": actArgs("log", deadK, ".hermod/s/hermod-k/err.log", ".hermod/s/hermod-k/err.log.pos"),
		}, false, false},
		{"unknown form", worker.Form(7), nil, map[string][]string{}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRemote{}
			var ttys []bool
			rem := testRemote(r, r)
			rem.join = func(tty bool) shell.Executor { ttys = append(ttys, tty); return r }
			got, err := rem.of(mustKey(t, "hermod-k")).Stdio(tc.form, tc.notices...)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
			args := map[string][]string{}
			switch s := got.(type) {
			case worker.Attach:
				// The join's command lines carry a mark of each start's own,
				// which TestAttachLeave checks; here only its attach.
				args["attach"] = s.Command.(attachCommand).attach
			case worker.Lines:
				args["in"], args["out"], args["err"] = s.In.(command).cmd.Args, s.Out.(command).cmd.Args, s.Err.(command).cmd.Args
			}
			if !reflect.DeepEqual(args, tc.want) {
				t.Errorf("commands = %q, want %q", args, tc.want)
			}
			for _, tty := range ttys {
				if tty != tc.wantTTY {
					t.Errorf("joined on a tty: %v, want %v", tty, tc.wantTTY)
				}
			}
			if len(r.calls) != 0 {
				t.Errorf("calls = %q, want none", r.calls)
			}
		})
	}
}

// TestAttachLeave checks how a terminal's join is left: its client is detached
// by the mark the join carries, so tmux resets the terminal and the join ends
// on its own, and a join the detach did not end is cut once the leave's
// context ends, with SIGTERM, which ssh handles by restoring the tty.
func TestAttachLeave(t *testing.T) {
	const leaveBound = 50 * time.Millisecond
	cases := []struct {
		name          string
		endsAtOnce    bool // the join ended before the leave
		clientFound   bool // the detach finds the join's client
		bounded       bool // the leave's context ends after leaveBound
		wantDetaches  int
		wantCut       bool
		wantInterrupt os.Signal
	}{
		{"the detach ends the join", false, true, false, 1, false, syscall.SIGTERM},
		{"a join the detach does not end is cut", false, false, true, 1, true, syscall.SIGTERM},
		{"a join already ended has nothing to leave", true, false, false, 0, false, syscall.SIGTERM},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			detached := make(chan struct{})
			var cut bool
			join := shelltest.Func(func(ctx context.Context, _ *shelltest.ExecCtx) error {
				if tc.endsAtOnce {
					return nil
				}
				select {
				case <-detached:
					return nil
				case <-ctx.Done():
					cut = true
					return ctx.Err()
				}
			})
			exec := shelltest.Func(func(context.Context, *shelltest.ExecCtx) error {
				if tc.clientFound {
					close(detached)
				}
				return nil
			})
			rem := remote{exec: exec, read: exec, join: func(bool) shell.Executor { return join }}
			s, err := rem.of(mustKey(t, "hermod-k")).Stdio(worker.Terminal)
			if err != nil {
				t.Fatal(err)
			}
			a := s.(worker.Attach).Command.Start(context.Background(), nil, nil, nil)
			if tc.endsAtOnce {
				<-a.Done()
			}
			ctx := context.Background()
			if tc.bounded {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, leaveBound)
				defer cancel()
			}
			a.Leave(ctx)

			joined := join.Snapshot()[0].Cmd
			mark := joined.Args[len(joined.Args)-1]
			if !strings.HasPrefix(mark, joinMark+"=") {
				t.Fatalf("join's last argument %q is no mark", mark)
			}
			if want := actArgs("attach", hasK, "tmux attach-session -t =hermod-k:", mark); !reflect.DeepEqual(joined.Args, want) {
				t.Errorf("join args = %q, want %q", joined.Args, want)
			}
			if joined.Interrupt != tc.wantInterrupt {
				t.Errorf("join interrupt = %v, want %v", joined.Interrupt, tc.wantInterrupt)
			}
			detaches := exec.Snapshot()
			if detaches.Len() != tc.wantDetaches {
				t.Fatalf("detaches = %d, want %d", detaches.Len(), tc.wantDetaches)
			}
			wantDetach := actArgs("detach", "tmux list-clients -t =hermod-k: -F '#{client_pid} #{client_tty}'", "tmux detach-client -t", mark)
			for _, d := range detaches {
				if !reflect.DeepEqual(d.Cmd.Args, wantDetach) {
					t.Errorf("detach args = %q, want %q", d.Cmd.Args, wantDetach)
				}
			}
			if cut != tc.wantCut {
				t.Errorf("join cut = %v, want %v", cut, tc.wantCut)
			}
		})
	}
}

// TestStartDirectory checks what a start leaves under the remote user's home:
// only its own files in the worker's directory, and nothing of a start that
// lost the session to another.
func TestStartDirectory(t *testing.T) {
	cases := []struct {
		name    string
		before  map[string]map[string]string
		appears bool // another start makes the session between this start's read and its own
		spec    worker.Spec
		wantErr error
		want    map[string]map[string]string
	}{
		{
			"a line stream gets its FIFO and empty logs",
			map[string]map[string]string{},
			false,
			worker.Spec{Form: worker.LineStream},
			nil,
			map[string]map[string]string{".hermod/s/hermod-k": {"env": "", "in.fifo": "fifo", "out.log": "", "err.log": ""}},
		},
		{
			"a restart leaves no file of an earlier start",
			map[string]map[string]string{".hermod/s/hermod-k": {"env": "", "mcp.json": "tok-old", "pid": "41", "out.log.pos": "7"}},
			false,
			worker.Spec{Files: []worker.File{{Name: "settings.json", Content: []byte("{}")}}},
			nil,
			map[string]map[string]string{".hermod/s/hermod-k": {"env": "", "settings.json": "{}"}},
		},
		{
			"a start that loses the session to another touches none of its files",
			map[string]map[string]string{".hermod/s/hermod-k": {"env": "", "in.fifo": "fifo", "out.log": "first answer\n", "err.log": "", "out.log.pos": "0"}},
			true,
			worker.Spec{Form: worker.LineStream, Files: []worker.File{{Name: "settings.json", Content: []byte("{}")}}},
			worker.ErrPresent,
			map[string]map[string]string{".hermod/s/hermod-k": {"env": "", "in.fifo": "fifo", "out.log": "first answer\n", "err.log": "", "out.log.pos": "0"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := mustKey(t, "hermod-k")
			r := &fakeRemote{sessions: map[string]fakeSession{}, dirs: tc.before}
			if tc.appears {
				r.appears = key.String()
			}
			spec := tc.spec
			spec.Key = key
			if _, err := testRemote(r, r).Start(context.Background(), spec); !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(r.dirs, tc.want) {
				t.Errorf("directories = %q, want %q", r.dirs, tc.want)
			}
		})
	}
}

// canned is a remote that answers every command with one output, and records
// the commands.
type canned struct {
	out   string
	err   error
	calls []call
}

func (c *canned) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	return shelltest.Func(func(_ context.Context, ec *shelltest.ExecCtx) error {
		c.calls = append(c.calls, call{args: ec.Cmd.Args})
		_, _ = io.WriteString(ec.Stdout, c.out)
		return c.err
	}).Exec(ctx, cmd)
}

func TestLook(t *testing.T) {
	cases := []struct {
		name      string
		files     []string
		out       string
		err       error
		wantArgs  []string
		want      worker.Look
		wantErr   bool
		wantCalls int
	}{
		{
			"a running worker with its files",
			[]string{"port", "token"},
			"state 0\nfile port 6\n20001\nfile token 3\nabcend\n", nil,
			actArgs("look", deadK, ".hermod/s/hermod-k", "port", "token"),
			worker.Look{State: worker.Running, Files: []worker.File{{Name: "port", Content: []byte("20001\n")}, {Name: "token", Content: []byte("abc")}}},
			false, 1,
		},
		{
			"an exited worker and no file",
			[]string{"port"},
			"state 1\nend\n", nil,
			actArgs("look", deadK, ".hermod/s/hermod-k", "port"),
			worker.Look{State: worker.Exited},
			false, 1,
		},
		{
			"an absent worker",
			nil,
			"state absent\nend\n", nil,
			actArgs("look", deadK, ".hermod/s/hermod-k"),
			worker.Look{State: worker.Absent},
			false, 1,
		},
		{"an unreadable state", nil, "state x\nend\n", nil, nil, worker.Look{}, true, 1},
		{"a file longer than the output", []string{"port"}, "state 0\nfile port 9\n1\nend\n", nil, nil, worker.Look{}, true, 1},
		{"an output cut short", nil, "state 0\n", nil, nil, worker.Look{}, true, 1},
		{"output after the end", nil, "state 0\nend\nmore\n", nil, nil, worker.Look{}, true, 1},
		{"a look that fails", nil, "state 0\nend\n", exitError(1), nil, worker.Look{}, true, 1},
		{"a reserved file name", []string{"pid"}, "", nil, nil, worker.Look{}, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec, read := &canned{}, &canned{out: tc.out, err: tc.err}
			got, err := testRemote(exec, read).of(mustKey(t, "hermod-k")).Look(context.Background(), tc.files...)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Look = %+v, want %+v", got, tc.want)
			}
			if len(read.calls) != tc.wantCalls || len(exec.calls) != 0 {
				t.Fatalf("reads %d, changes %d; want %d reads and no change", len(read.calls), len(exec.calls), tc.wantCalls)
			}
			if tc.wantArgs != nil && !reflect.DeepEqual(read.calls[0].args, tc.wantArgs) {
				t.Errorf("args = %q, want %q", read.calls[0].args, tc.wantArgs)
			}
		})
	}
}

func TestFreePort(t *testing.T) {
	cases := []struct {
		name       string
		record     string
		candidates []int
		out        string
		err        error
		wantArgs   []string
		want       int
		wantErr    error
	}{
		{"the first free candidate", "port", []int{20001, 20002}, "20002\n", nil,
			actArgs("port", ".hermod/s", "port", "/proc/net", "20001", "20002"), 20002, nil},
		{"every candidate taken", "port", []int{20001}, "", exitError(refusedStatus),
			actArgs("port", ".hermod/s", "port", "/proc/net", "20001"), 0, worker.ErrNoPort},
		{"an answer that is no candidate", "port", []int{20001}, "22\n", nil,
			actArgs("port", ".hermod/s", "port", "/proc/net", "20001"), 0, errUnreadable},
		{"a connection that fails", "port", []int{20001}, "", exitError(255),
			actArgs("port", ".hermod/s", "port", "/proc/net", "20001"), 0, errUnreadable},
		{"a record outside the worker's directory", "../port", []int{20001}, "", nil, nil, 0, errUnreadable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec, read := &canned{}, &canned{out: tc.out, err: tc.err}
			got, err := testRemote(exec, read).FreePort(context.Background(), tc.record, tc.candidates)
			switch {
			case tc.wantErr == errUnreadable && err == nil, tc.wantErr != errUnreadable && !errors.Is(err, tc.wantErr):
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("port = %d, want %d", got, tc.want)
			}
			if len(exec.calls) != 0 {
				t.Errorf("changes = %q, want none", exec.calls)
			}
			if tc.wantArgs != nil && (len(read.calls) != 1 || !reflect.DeepEqual(read.calls[0].args, tc.wantArgs)) {
				t.Errorf("reads = %q, want %q", read.calls, tc.wantArgs)
			}
		})
	}
}

// errUnreadable stands, in a table, for any error that is not one of the
// package's own.
var errUnreadable = errors.New("any error")

// TestPortScript runs act.sh's port operation under a local sh against records
// in a temporary home and socket tables in a temporary directory, since the
// fakes above only replay its answer and the host's own sockets must not
// decide a case.
func TestPortScript(t *testing.T) {
	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	cases := []struct {
		name       string
		records    map[string]string
		sockets    map[string]string // the socket tables by name
		candidates []string
		wantOut    string
		wantStatus int
	}{
		{"records without a final newline", map[string]string{"a": "20001", "b": "20002"}, nil, []string{"20001", "20002"}, "", refusedStatus},
		{"records with a final newline", map[string]string{"a": "20001\n", "b": "20002\n"}, nil, []string{"20001", "20002"}, "", refusedStatus},
		{"a candidate that only prefixes a record", map[string]string{"a": "200011"}, nil, []string{"20001"}, "20001\n", 0},
		{"no worker records a port", nil, nil, []string{"20001"}, "20001\n", 0},
		{"a socket listening on a candidate", nil,
			map[string]string{"tcp": header + "   0: 0100007F:4E21 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1\n"},
			[]string{"20001", "20002"}, "20002\n", 0},
		{"a socket connected to a candidate", nil,
			map[string]string{"tcp6": header + "   0: 00000000000000000000000001000000:9C40 00000000000000000000000001000000:4E21 01 00000000:00000000 00:00000000 00000000  1000        0 1\n"},
			[]string{"20001", "20002"}, "20002\n", 0},
		{"every candidate in use", nil,
			map[string]string{"tcp": header + "   0: 0100007F:4E21 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1\n"},
			[]string{"20001"}, "", refusedStatus},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			for dir, content := range tc.records {
				path := filepath.Join(home, ".hermod", "s", dir)
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "port"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			net := t.TempDir()
			for name, content := range tc.sockets {
				if err := os.WriteFile(filepath.Join(net, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", actArgs("port", append([]string{".hermod/s", "port", net}, tc.candidates...)...)[1:]...)
			cmd.Env = envs.New(envs.VarPlain("HOME", home), envs.GetPlain("PATH")).ToSlice(envs.Value.Reveal)
			out, err := cmd.Output()
			status := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				status = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if string(out) != tc.wantOut || status != tc.wantStatus {
				t.Errorf("port = %q status %d, want %q status %d", out, status, tc.wantOut, tc.wantStatus)
			}
		})
	}
}

// runScript runs a script under a local sh with home as $HOME, the way the
// remote runs it, and returns what it wrote to stdout and its exit status.
func runScript(t *testing.T, home string, args []string, stdin io.Reader) (string, int) {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = envs.New(envs.VarPlain("HOME", home), envs.VarPlain("PATH", os.Getenv("PATH")), envs.VarPlain("SHELL", "/bin/sh")).ToSlice(envs.Value.Reveal)
	cmd.Stdin = stdin
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		return string(out), exitErr.ExitCode()
	case err != nil:
		t.Fatal(err)
	}
	return string(out), 0
}

// TestActScript runs act.sh's operations that take tmux command lines under a
// local sh, each line a stand-in for what tmux would answer, since the fakes
// above only replay the script's answers.
func TestActScript(t *testing.T) {
	const (
		absent     = "(exit 1)" // what shell's HAS and DEAD exit with for a missing session
		unreadable = `echo "lost server" >&2; (exit 2)`
		running    = "echo 0"
		dead       = "echo 1"
		present    = "true"
		killed     = "echo killed"
		wdir       = ".hermod/s/hermod-k"
		listed     = `printf '0\thermod-k\n'`
		joined     = "echo joined"
	)
	cases := []struct {
		name       string
		args       []string
		wantOut    string
		wantStatus int
	}{
		{"list", []string{"list", listed}, "0\thermod-k\nend\n", 0},
		{"list with no session", []string{"list", "true"}, "end\n", 0},
		{"list tmux cannot answer", []string{"list", unreadable}, "", readFailed},
		{"remove an exited worker", []string{"remove", dead, killed}, "killed\n", 0},
		{"remove a running worker", []string{"remove", running, killed}, "", refusedStatus},
		{"remove an absent worker", []string{"remove", absent, killed}, "", 0},
		{"remove when tmux cannot tell", []string{"remove", unreadable, killed}, "", readFailed},
		{"close a running worker", []string{"close", running, killed, wdir, "pid", "HERMOD_WORKER_DIR"}, "killed\n", 0},
		{"close an exited worker", []string{"close", dead, killed, wdir, "pid", "HERMOD_WORKER_DIR"}, "", refusedStatus},
		{"close an absent worker", []string{"close", absent, killed, wdir, "pid", "HERMOD_WORKER_DIR"}, "", 0},
		{"close when tmux cannot tell", []string{"close", unreadable, killed, wdir, "pid", "HERMOD_WORKER_DIR"}, "", readFailed},
		{"attach", []string{"attach", present, joined, "HERMOD_JOIN=j1"}, "joined\n", 0},
		{"attach as a client that carries the mark", []string{"attach", present, `printenv HERMOD_JOIN`, "HERMOD_JOIN=j1"}, "j1\n", 0},
		{"attach to nothing", []string{"attach", absent, joined, "HERMOD_JOIN=j1"}, "", refusedStatus},
		{"look at a running worker", []string{"look", running, wdir}, "state 0\nend\n", 0},
		{"look at an exited worker", []string{"look", dead, wdir}, "state 1\nend\n", 0},
		{"look at an absent worker", []string{"look", absent, wdir}, "state absent\nend\n", 0},
		{"look when tmux cannot tell", []string{"look", unreadable, wdir}, "", readFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, status := runScript(t, t.TempDir(), actArgs(tc.args[0], tc.args[1:]...), nil)
			if out != tc.wantOut || status != tc.wantStatus {
				t.Errorf("out = %q status %d, want %q status %d", out, status, tc.wantOut, tc.wantStatus)
			}
		})
	}
}

// TestActDetach runs act.sh's detach under a local sh against real processes
// as the session's clients: one started with the join's mark, and this test's
// own, which carries none. It reads their environments as the remote's
// Linux lists them.
func TestActDetach(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("no /proc to read a client's environment from")
	}
	const mark = "HERMOD_JOIN=j1"
	marked := exec.Command("sleep", "60")
	marked.Env = []string{mark}
	if err := marked.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = marked.Process.Kill()
		_ = marked.Wait()
	})
	clients := func(lines ...string) string { return "printf '" + strings.Join(lines, `\n`) + `\n'` }
	markedClient := strconv.Itoa(marked.Process.Pid) + " /dev/pts/9"
	otherClient := strconv.Itoa(os.Getpid()) + " /dev/pts/8"
	cases := []struct {
		name       string
		clients    string
		wantOut    string
		wantStatus int
	}{
		{"the marked client among others", clients(otherClient, markedClient), "detach /dev/pts/9\n", 0},
		{"no marked client", clients(otherClient), "", 0},
		{"no client", "true", "", 0},
		{"tmux cannot list", `echo "lost server" >&2; (exit 1)`, "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, status := runScript(t, t.TempDir(), actArgs("detach", tc.clients, "echo detach", mark), nil)
			if out != tc.wantOut || status != tc.wantStatus {
				t.Errorf("out = %q status %d, want %q status %d", out, status, tc.wantOut, tc.wantStatus)
			}
		})
	}
}

// TestKeepScript runs keep.sh under a local sh, with stand-ins for tmux's
// answer to HAS and for the command that makes the session, against a
// temporary home that holds the worker's directory and its staging one.
func TestKeepScript(t *testing.T) {
	const (
		made  = "made" // the file the stand-in for making the session leaves under the home
		taken = `[ -e "$HOME/made" ]`
	)
	cases := []struct {
		name       string
		has        string
		make       string
		wantStatus int
		want       map[string]string // the files under the home, by path
	}{
		{"a free key", "false", `touch "$HOME/made"`, 0,
			map[string]string{".hermod/s/hermod-k/env": "new", made: ""}},
		{"a key a session holds", "true", `touch "$HOME/made"`, refusedStatus,
			map[string]string{".hermod/s/hermod-k/env": "old"}},
		{"a key another start takes meanwhile", taken, `touch "$HOME/made"; false`, refusedStatus,
			map[string]string{".hermod/s/hermod-k/env": "old", made: ""}},
		{"tmux fails to make the session", "false", "false", 1,
			map[string]string{".hermod/s/hermod-k/env": "old"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			for dir, content := range map[string]string{".hermod/s/hermod-k": "old", ".hermod/s/.hermod-k.0": "new"} {
				if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, dir, "env"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"sh", "-s", "--", ".hermod/s/hermod-k", ".hermod/s/.hermod-k.0", strconv.Itoa(refusedStatus), tc.has, "sh", "-c", tc.make}
			_, status := runScript(t, home, args, strings.NewReader(string(keepScript)))
			if status != tc.wantStatus {
				t.Errorf("status %d, want %d", status, tc.wantStatus)
			}
			if got := filesUnder(t, home); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("files = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPaneScript runs pane.sh under a local sh against a temporary home, its
// worker's directory already in place, with a command that reports where it
// runs and the variables it was given. "~" in a table stands for the home.
func TestPaneScript(t *testing.T) {
	const report = `printf '%s %s %s\n' "$PWD" "$A" "$HERMOD_WORKER_DIR"`
	cases := []struct {
		name       string
		dir        string
		form       string
		wantOut    string
		wantStatus int
		want       map[string]string // the files under the home, by path
	}{
		{"a terminal under the home", "proj", "terminal", "~/proj 1 ~/.hermod/s/hermod-k\n", 0,
			map[string]string{".hermod/s/hermod-k/env": "export A=1 HERMOD_WORKER_DIR=wrong\n", "kept": ""}},
		{"a line stream at an absolute directory", "~/proj", "stream", "", 0,
			map[string]string{
				".hermod/s/hermod-k/env":     "export A=1 HERMOD_WORKER_DIR=wrong\n",
				".hermod/s/hermod-k/in.fifo": "",
				".hermod/s/hermod-k/out.log": "~/proj 1 ~/.hermod/s/hermod-k\n",
				".hermod/s/hermod-k/err.log": "",
				".hermod/s/hermod-k/pid":     "<pid>",
				"kept":                       "",
			}},
		{"a directory that is not there", "gone", "terminal", "", 1,
			map[string]string{".hermod/s/hermod-k/env": "export A=1 HERMOD_WORKER_DIR=wrong\n", "kept": ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			wd := filepath.Join(home, ".hermod", "s", "hermod-k")
			if err := os.MkdirAll(wd, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(home, "proj"), 0o700); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{"env": "export A=1 HERMOD_WORKER_DIR=wrong\n", "in.fifo": "", "out.log": "", "err.log": ""}
			if tc.form != "stream" {
				files = map[string]string{"env": files["env"]}
			}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(wd, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"sh", "-c", string(paneScript), "pane",
				".hermod/s/hermod-k", ".hermod/s/.hermod-k.0", strings.ReplaceAll(tc.dir, "~", home), "HERMOD_WORKER_DIR", "pid", "env",
				tc.form, "in.fifo", "out.log", "err.log", `touch "$HOME/kept"`, "sh", "-c", report}
			out, status := runScript(t, home, args, nil)
			if want := strings.ReplaceAll(tc.wantOut, "~", home); out != want || status != tc.wantStatus {
				t.Errorf("out = %q status %d, want %q status %d", out, status, want, tc.wantStatus)
			}
			got := filesUnder(t, home)
			if _, ok := got[".hermod/s/hermod-k/pid"]; ok {
				got[".hermod/s/hermod-k/pid"] = "<pid>"
			}
			want := map[string]string{}
			for name, content := range tc.want {
				want[name] = strings.ReplaceAll(content, "~", home)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("files = %q, want %q", got, want)
			}
		})
	}
}

// filesUnder is every regular file under root, by its path from root.
func filesUnder(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		files[rel] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestActLog runs act.sh's log under a local sh in a process group of its
// own, as sshd gives it one: the follower delivers the log, and ends once the
// process is gone or once its stdin, the reader's connection, ends while the
// process writes nothing more.
func TestActLog(t *testing.T) {
	const (
		running = "echo 0"
		dead    = "echo 1"
		wdir    = ".hermod/s/hermod-k"
	)
	cases := []struct {
		name       string
		pane       string
		log        string
		readerGoes bool // stdin ends once the log is delivered
		wantOut    string
	}{
		{name: "the process gone: the log is delivered and the follower ends", pane: dead, log: "a\nb\n", wantOut: "a\nb\n"},
		{name: "the reader gone while the process runs: the follower ends", pane: running, log: "a\n", readerGoes: true, wantOut: "a\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, wdir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "out.log"), []byte(tc.log), 0o600); err != nil {
				t.Fatal(err)
			}
			args := actArgs("log", tc.pane, wdir+"/out.log", wdir+"/out.log.pos")
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Env = envs.New(envs.VarPlain("HOME", home), envs.VarPlain("PATH", os.Getenv("PATH")), envs.VarPlain("SHELL", "/bin/sh")).ToSlice(envs.Value.Reveal)
			// NOTE: the script ends its own process group, which must not be
			// the test's.
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			var out bytes.Buffer
			cmd.Stdout = &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			if tc.readerGoes {
				delivered := strconv.Itoa(len(tc.log))
				for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					if b, _ := os.ReadFile(filepath.Join(dir, "out.log.pos")); strings.TrimSpace(string(b)) == delivered {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("the log was not delivered")
					}
				}
				_ = stdin.Close()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-done
				t.Fatal("the follower did not end")
			}
			if got := out.String(); got != tc.wantOut {
				t.Errorf("delivered %q, want %q", got, tc.wantOut)
			}
		})
	}
}

// testRemote is a remote whose commands run on exec and read, and whose joins
// run on exec.
func testRemote(exec, read shell.Executor) remote {
	return remote{exec: exec, read: read, join: func(bool) shell.Executor { return exec }}
}

// TestStartRefusedRunsNothing checks that a spec the model refuses reaches
// no command on the remote.
func TestStartRefusedRunsNothing(t *testing.T) {
	cases := []struct {
		name string
		spec func(t *testing.T) worker.Spec
	}{
		{"no key", func(*testing.T) worker.Spec { return worker.Spec{} }},
		{"a reserved file", func(t *testing.T) worker.Spec {
			return worker.Spec{Key: mustKey(t, "k"), Files: []worker.File{{Name: envFile}}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRemote{sessions: map[string]fakeSession{}}
			if _, err := testRemote(r, r).Start(context.Background(), tc.spec(t)); err == nil {
				t.Fatal("Start succeeded")
			}
			if len(r.calls) != 0 {
				t.Errorf("calls = %q, want none", r.calls)
			}
		})
	}
}

// TestOwnFilesReserved checks that every file the adapter keeps in a worker's
// directory is one the model keeps a caller's file from.
func TestOwnFilesReserved(t *testing.T) {
	cases := []string{envFile, pidFile, fifo, outLog, errLog, outLog + posSuffix, errLog + posSuffix}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			if !worker.Reserved[name] {
				t.Errorf("%s is not reserved", name)
			}
		})
	}
}
