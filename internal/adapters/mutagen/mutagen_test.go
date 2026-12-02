package mutagen

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/domain/relay"
)

// script plays one command: it reads in, writes out and errOut, and returns
// the command's result. It runs on its own goroutine, as a process would.
type script func(ctx context.Context, in io.Reader, out, errOut io.Writer) error

// fakeExec is a shell.Executor that records each command and plays the script
// answer gives for it, which is handed the command's own arguments.
type fakeExec struct {
	answer func(args []string) script

	mu   sync.Mutex
	ran  [][]string
	live int // commands started and not yet ended
}

// localPort is the part of a command line that names a port this process
// picked, which differs from run to run.
var localPort = regexp.MustCompile(`127\.0\.0\.1:\d+$`)

func (f *fakeExec) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	args := make([]string, len(cmd.Args))
	for i, a := range cmd.Args {
		args[i] = localPort.ReplaceAllString(a, "127.0.0.1:PORT")
	}
	f.mu.Lock()
	f.ran = append(f.ran, args)
	f.live++
	f.mu.Unlock()

	play := f.answer(cmd.Args)
	return shelltest.Func(func(ctx context.Context, ec *shelltest.ExecCtx) error {
		defer func() {
			f.mu.Lock()
			f.live--
			f.mu.Unlock()
		}()
		return play(ctx, ec.Stdin, ec.Stdout, ec.Stderr)
	}).Exec(ctx, cmd)
}

// commands is what f ran since the last call, and forgets it.
func (f *fakeExec) commands() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ran := f.ran
	f.ran = nil
	return ran
}

func (f *fakeExec) running() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live
}

// fakeSession is one Mutagen session as fakeMutagen keeps it.
type fakeSession struct {
	local, beta string
	paused      bool
	labels      []relay.Label
}

// fakeMutagen plays the mutagen commands an FS relay runs against sessions it
// keeps by name, "" for one made with no name, and records every command that changes a state; failing names a
// command whose every run fails.
type fakeMutagen struct {
	mu       sync.Mutex
	sessions map[string]*fakeSession
	failing  string
	exec     *fakeExec
	monitors Monitors
}

var errFake = errors.New("exit status 1")

func newFakeMutagen(sessions map[string]*fakeSession, failing string) *fakeMutagen {
	if sessions == nil {
		sessions = map[string]*fakeSession{}
	}
	m := &fakeMutagen{sessions: sessions, failing: failing}
	m.exec = &fakeExec{answer: m.answer}
	return m
}

// changes is what the relay ran since the last call that changes a state:
// every command but a listing and a watch.
func (m *fakeMutagen) changes() [][]string {
	var out [][]string
	for _, args := range m.exec.commands() {
		if len(args) > 2 && args[0] == "mutagen" && (args[2] == "list" || args[2] == "monitor") {
			continue
		}
		out = append(out, args)
	}
	return out
}

func (m *fakeMutagen) answer(args []string) script {
	return func(ctx context.Context, _ io.Reader, out, errOut io.Writer) error {
		if m.failing != "" && strings.HasPrefix(strings.Join(args, " "), m.failing) {
			_, _ = io.WriteString(errOut, "failed as asked\n")
			return errFake
		}
		if args[0] != "mutagen" {
			return nil
		}
		verb, rest := args[2], args[3:]
		if verb == "monitor" {
			exists := func(name string) bool { _, ok := m.sessions[name]; return ok }
			return m.monitors.Run(ctx, rest, &m.mu, exists, errOut, errFake)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		switch verb {
		case "list":
			return m.list(rest, out, errOut)
		case "create":
			s := &fakeSession{local: rest[len(rest)-2], beta: rest[len(rest)-1]}
			for i := 0; i+1 < len(rest); i++ {
				if rest[i] == "--label" {
					k, v, _ := strings.Cut(rest[i+1], "=")
					s.labels = append(s.labels, relay.Label{Key: k, Value: v})
				}
			}
			m.sessions[rest[1]] = s
		case "pause", "resume", "terminate":
			s, ok := m.sessions[rest[0]]
			if !ok {
				NotFound(errOut)
				return errFake
			}
			s.paused = verb == "pause"
			if verb == "terminate" {
				delete(m.sessions, rest[0])
				m.monitors.End(rest[0])
			}
		}
		return nil
	}
}

func (m *fakeMutagen) list(rest []string, out, errOut io.Writer) error {
	l, ok := ReadList(rest)
	if !ok {
		_, _ = fmt.Fprintf(errOut, "Error: unexpected listing %q\n", rest)
		return errFake
	}
	var kept []Session
	for key, s := range m.sessions {
		var labels map[string]string
		for _, label := range s.labels {
			if labels == nil {
				labels = map[string]string{}
			}
			labels[label.Key] = label.Value
		}
		kept = append(kept, Session{Name: key, Local: s.local, Beta: s.beta, Paused: s.paused, Labels: labels})
	}
	if err := Answer(l, kept, out, errOut); err != nil {
		return errFake
	}
	return nil
}

var (
	testRoots  = relay.Roots{Local: "/home/me/dev/api", Host: "prod-box", Remote: "/home/u/dev/api"}
	testName   = "hermod-prod-box-home-u-dev-api-1a2b3c4d"
	testLabels = []relay.Label{{Key: "hermod-remote", Value: "prod-box"}, {Key: "hermod-workspace", Value: testName}}
)

func TestFSConnect(t *testing.T) {
	cases := []struct {
		name     string
		sessions map[string]*fakeSession
		failing  string
		wantRan  [][]string
		wantErr  bool
		wantType any // the type of error the connect fails with, when it matters
	}{
		{
			name: "none: both roots made, then the session",
			wantRan: [][]string{
				{"ssh", "prod-box", "mkdir -p -- /home/u/dev/api"},
				{"mkdir", "-p", "--", "/home/me/dev/api"},
				{"mutagen", "sync", "create", "--name", testName,
					"--label", "hermod-remote=prod-box", "--label", "hermod-workspace=" + testName,
					"--mode", "two-way-safe", "/home/me/dev/api", "prod-box:/home/u/dev/api"},
			},
		},
		{
			name:     "paused: resumed and flushed",
			sessions: map[string]*fakeSession{testName: {local: "/home/me/dev/api", beta: "prod-box:/home/u/dev/api", paused: true}},
			wantRan:  [][]string{{"mutagen", "sync", "resume", testName}, {"mutagen", "sync", "flush", testName}},
		},
		{
			name:     "running: used as it is",
			sessions: map[string]*fakeSession{testName: {local: "/home/me/dev/api", beta: "prod-box:/home/u/dev/api"}},
		},
		{
			name:     "another remote end: neither resumed nor used",
			sessions: map[string]*fakeSession{testName: {local: "/home/me/dev/api", beta: "prod-box:/opt/api", paused: true}},
			wantErr:  true,
			wantType: &relay.EndpointMismatchError{},
		},
		{
			name:     "a remote end with no host: not used",
			sessions: map[string]*fakeSession{testName: {local: "/home/me/dev/api", beta: "/home/u/dev/api"}},
			wantErr:  true,
			wantType: &relay.EndpointMismatchError{},
		},
		{
			name:    "a listing that fails is no proof of absence",
			failing: "mutagen sync list",
			wantErr: true,
		},
		{
			name:    "a create that fails",
			failing: "mutagen sync create",
			wantRan: [][]string{
				{"ssh", "prod-box", "mkdir -p -- /home/u/dev/api"},
				{"mkdir", "-p", "--", "/home/me/dev/api"},
				{"mutagen", "sync", "create", "--name", testName,
					"--label", "hermod-remote=prod-box", "--label", "hermod-workspace=" + testName,
					"--mode", "two-way-safe", "/home/me/dev/api", "prod-box:/home/u/dev/api"},
			},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeMutagen(tc.sessions, tc.failing)
			locks := t.TempDir()
			l, err := relay.NewFS(New(m.exec, m.exec, nil), relay.Locks{Dir: locks}, testRoots, testName, testLabels...).Connect(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("Connect() error = %v, want an error: %v", err, tc.wantErr)
			}
			if tc.wantType != nil {
				target := reflect.New(reflect.TypeOf(tc.wantType)).Interface()
				if !errors.As(err, target) {
					t.Errorf("Connect() error = %v, want a %T", err, tc.wantType)
				}
			}
			if got := m.changes(); !reflect.DeepEqual(got, tc.wantRan) {
				t.Errorf("ran %q, want %q", got, tc.wantRan)
			}
			if l != nil {
				_ = l.Suspend(context.Background())
			}
		})
	}
}

// terminate removes the session name as a `mutagen sync terminate` run by
// another process would.
func (m *fakeMutagen) terminate(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, name)
	m.monitors.End(name)
}

// watches are the commands the relay ran that watch a session.
func (m *fakeMutagen) watches() [][]string {
	var out [][]string
	for _, args := range m.exec.commands() {
		if len(args) > 2 && args[0] == "mutagen" && args[2] == "monitor" {
			out = append(out, args)
		}
	}
	return out
}

func TestFSWatch(t *testing.T) {
	watch := [][]string{{"mutagen", "sync", "monitor", testName}}
	cases := []struct {
		name      string
		dryRun    bool   // the relay changes states on a dry-run executor and reads them on the fake
		failing   string // a command that fails
		elsewhere bool   // another process terminates the session
		giveUp    bool   // this process gives its lease up
		wantErr   error  // what Err is, through errors.Is; nil for an error wantMsg describes, or none
		wantMsg   string // what Err says; "" for no message to check
		wantWatch [][]string
	}{
		{name: "a session terminated elsewhere", elsewhere: true, wantMsg: "mutagen sync monitor " + testName + ": ", wantWatch: watch},
		{name: "a watch that fails, as with no daemon", failing: "mutagen sync monitor", wantMsg: "failed as asked", wantWatch: watch},
		{name: "a lease given up stops the watch", giveUp: true, wantWatch: watch},
		{name: "a dry run plans the watch of the session it did not make", dryRun: true, wantErr: relay.ErrEnded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeMutagen(map[string]*fakeSession{}, tc.failing)
			var exec shell.Executor = m.exec
			if tc.dryRun {
				exec = shell.NewDryRun(io.Discard)
			} else {
				m.sessions[testName] = &fakeSession{local: testRoots.Local, beta: endpointOf(testRoots)}
			}
			l, err := relay.NewFS(New(exec, m.exec, nil), relay.Locks{Dir: t.TempDir()}, testRoots, testName, testLabels...).Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			if tc.elsewhere {
				m.terminate(testName)
			}
			if tc.giveUp {
				if err := l.Suspend(context.Background()); err != nil {
					t.Fatalf("Suspend: %v", err)
				}
			}
			<-l.Done()
			err = l.Err()
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("Err() = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && ((err != nil) != (tc.wantMsg != "") || (err != nil && !strings.Contains(err.Error(), tc.wantMsg))) {
				t.Errorf("Err() = %v, want one saying %q", err, tc.wantMsg)
			}
			if got := m.watches(); !reflect.DeepEqual(got, tc.wantWatch) {
				t.Errorf("watched with %q, want %q", got, tc.wantWatch)
			}
			if !tc.giveUp {
				_ = l.Suspend(context.Background())
			}
			if n := m.exec.running(); n != 0 {
				t.Errorf("%d commands still running after the lease was given up", n)
			}
		})
	}
}

func TestFSFlush(t *testing.T) {
	cases := []struct {
		name    string
		failing string
		wantRan [][]string
		wantErr bool
	}{
		{"flushes by name", "", [][]string{{"mutagen", "sync", "flush", testName}}, false},
		{"a flush that fails", "mutagen sync flush", [][]string{{"mutagen", "sync", "flush", testName}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeMutagen(nil, tc.failing)
			err := relay.NewFS(New(m.exec, m.exec, nil), relay.Locks{Dir: t.TempDir()}, testRoots, testName).Flush(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("Flush() error = %v, want an error: %v", err, tc.wantErr)
			}
			if got := m.changes(); !reflect.DeepEqual(got, tc.wantRan) {
				t.Errorf("ran %q, want %q", got, tc.wantRan)
			}
		})
	}
}

func TestFSOutput(t *testing.T) {
	cases := []struct {
		name       string
		op         string // "connect" with no session, or "flush"
		noWriter   bool
		failing    bool // every Mutagen command that changes a state fails
		wantOutput string
		wantErrMsg string // a part of the error; "" for none
	}{
		{
			name:       "a create: only Mutagen's command reaches the writer",
			op:         "connect",
			wantOutput: "mutagen sync create: out\nmutagen sync create: err\n",
		},
		{
			name:       "a flush",
			op:         "flush",
			wantOutput: "mutagen sync flush: out\nmutagen sync flush: err\n",
		},
		{
			name:       "a failing flush: its message reaches the writer and the error",
			op:         "flush",
			failing:    true,
			wantOutput: "mutagen sync flush: out\nmutagen sync flush: err\n",
			wantErrMsg: "mutagen sync flush: err",
		},
		{
			name:       "no writer: the message still reaches the error",
			op:         "flush",
			noWriter:   true,
			failing:    true,
			wantErrMsg: "mutagen sync flush: err",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &fakeExec{answer: func(args []string) script {
				return func(_ context.Context, _ io.Reader, out, errOut io.Writer) error {
					if args[0] == "mutagen" && args[2] == "list" {
						NotFound(errOut)
						return errFake
					}
					say := strings.Join(args[:min(3, len(args))], " ")
					_, _ = fmt.Fprintf(out, "%s: out\n", say)
					_, _ = fmt.Fprintf(errOut, "%s: err\n", say)
					if tc.failing && args[0] == "mutagen" {
						return errFake
					}
					return nil
				}
			}}
			var output strings.Builder
			var w io.Writer = &output
			if tc.noWriter {
				w = nil
			}
			fs := relay.NewFS(New(exec, exec, w), relay.Locks{Dir: t.TempDir()}, testRoots, testName)
			var err error
			switch tc.op {
			case "connect":
				_, err = fs.Connect(context.Background())
			case "flush":
				err = fs.Flush(context.Background())
			}
			if got := output.String(); got != tc.wantOutput {
				t.Errorf("output %q, want %q", got, tc.wantOutput)
			}
			if (err != nil) != (tc.wantErrMsg != "") || err != nil && !strings.Contains(err.Error(), tc.wantErrMsg) {
				t.Errorf("error %v, want one holding %q", err, tc.wantErrMsg)
			}
		})
	}
}

func TestListReads(t *testing.T) {
	type read struct {
		Name   string
		Roots  relay.Roots
		Paused bool
		Labels map[string]string
	}
	cases := []struct {
		name    string
		out     string
		want    []read
		wantErr bool
	}{
		{name: "no session", out: "[]\n"},
		{name: "no session, as null", out: "null\n"},
		{
			name: "several, a paused one and labels",
			out: `[{"identifier":"sync_a","name":"a","alpha":{"protocol":"local","path":"/home/me/dev/api","connected":true},` +
				`"beta":{"protocol":"ssh","host":"prod-box","path":"/home/u/dev/api","connected":true},` +
				`"labels":{"hermod-remote":"prod-box"},"paused":false,"status":"watching","successfulCycles":3},` +
				`{"identifier":"sync_b","name":"b","alpha":{"protocol":"local","path":"/home/me/dev/web"},` +
				`"beta":{"protocol":"ssh","host":"prod-box","path":"/home/u/dev/web"},"paused":true,"status":"disconnected"}]`,
			want: []read{
				{Name: "a", Roots: relay.Roots{Local: "/home/me/dev/api", Host: "prod-box", Remote: "/home/u/dev/api"},
					Labels: map[string]string{"hermod-remote": "prod-box"}},
				{Name: "b", Roots: relay.Roots{Local: "/home/me/dev/web", Host: "prod-box", Remote: "/home/u/dev/web"}, Paused: true},
			},
		},
		{
			name: "an ssh end with a user and a port",
			out: `[{"name":"a","alpha":{"protocol":"local","path":"/l"},` +
				`"beta":{"protocol":"ssh","user":"u","host":"box","port":2222,"path":"/r"}}]`,
			want: []read{{Name: "a", Roots: relay.Roots{Local: "/l", Host: "u@box:2222", Remote: "/r"}}},
		},
		{
			name: "a local beta end has no host",
			out:  `[{"name":"a","alpha":{"protocol":"local","path":"/l"},"beta":{"protocol":"local","path":"/r"}}]`,
			want: []read{{Name: "a", Roots: relay.Roots{Local: "/l", Remote: "/r"}}},
		},
		{
			name: "ends of other protocols keep their host",
			out: `[{"name":"a","alpha":{"protocol":"ssh","host":"box","path":"/l"},` +
				`"beta":{"protocol":"docker","host":"c1","path":"/r"}}]`,
			want: []read{{Name: "a", Roots: relay.Roots{Local: "box:/l", Host: "docker://c1", Remote: "/r"}}},
		},
		{
			name: "a session with no name",
			out: `[{"identifier":"sync_x","alpha":{"protocol":"local","path":"/l"},` +
				`"beta":{"protocol":"ssh","host":"box","path":"/r"}}]`,
			want: []read{{Roots: relay.Roots{Local: "/l", Host: "box", Remote: "/r"}}},
		},
		{name: "Mutagen's text listing", out: "--------\nName: a\n", wantErr: true},
		{name: "a session that is not an object", out: `["a"]`, wantErr: true},
		{name: "nothing", out: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probe := &fakeExec{answer: func([]string) script {
				return func(_ context.Context, _ io.Reader, out, _ io.Writer) error {
					_, err := io.WriteString(out, tc.out)
					return err
				}
			}}
			sessions, _, err := list(context.Background(), probe)
			if (err != nil) != tc.wantErr {
				t.Fatalf("list() error = %v, want an error: %v", err, tc.wantErr)
			}
			var got []read
			for _, s := range sessions {
				got = append(got, read{Name: s.Name, Roots: s.roots(), Paused: s.Paused, Labels: s.Labels})
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("list() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestList checks that a listing by label reads every session that carries
// it, an unnamed one too, which the relay leaves out.
func TestList(t *testing.T) {
	sessions := func() map[string]*fakeSession {
		return map[string]*fakeSession{
			testName:  {local: "/home/me/dev/api", beta: "prod-box:/home/u/dev/api", labels: testLabels},
			"by-hand": {local: "/home/me/dev/api", beta: "prod-box:dev/api"},
			"": {local: "/home/me/dev/cli", beta: "prod-box:/home/u/dev/cli",
				labels: []relay.Label{{Key: "hermod-remote", Value: "prod-box"}}},
		}
	}
	cases := []struct {
		name    string
		label   relay.Label
		failing string
		want    []string
		wantErr bool
	}{
		{"every session of a remote", relay.Label{Key: "hermod-remote", Value: "prod-box"}, "", []string{"", testName}, false},
		{"a label nothing carries", relay.Label{Key: "hermod-remote", Value: "box-b"}, "", nil, false},
		{"a listing that fails", relay.Label{Key: "hermod-remote", Value: "prod-box"}, "mutagen sync list", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeMutagen(sessions(), tc.failing)
			found, err := New(m.exec, m.exec, nil).List(context.Background(), tc.label)
			if (err != nil) != tc.wantErr {
				t.Fatalf("List() error = %v, want an error: %v", err, tc.wantErr)
			}
			var got []string
			for _, s := range found {
				got = append(got, s.Name)
			}
			slices.Sort(got)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("listed %q, want %q", got, tc.want)
			}
		})
	}
}

// TestListReadsHealth checks what a listing reads of a session's own report:
// its status, whether both ends are reached, how many conflicts it holds,
// counted and excluded alike, and its last error.
func TestListReadsHealth(t *testing.T) {
	const ends = `"alpha":{"protocol":"local","path":"/l","connected":%t},"beta":{"protocol":"ssh","host":"box","path":"/r","connected":%t}`
	cases := []struct {
		name string
		out  string
		want relay.Health
	}{
		{
			name: "watching, both ends reached",
			out:  `[{"name":"a",` + fmt.Sprintf(ends, true, true) + `,"status":"watching"}]`,
			want: relay.Health{Status: "watching", Connected: true},
		},
		{
			name: "one end not reached",
			out:  `[{"name":"a",` + fmt.Sprintf(ends, true, false) + `,"status":"connecting-beta"}]`,
			want: relay.Health{Status: "connecting-beta"},
		},
		{
			name: "conflicts reported and excluded",
			out: `[{"name":"a",` + fmt.Sprintf(ends, true, true) + `,"status":"watching",` +
				`"conflicts":[{"root":".git/HEAD"},{"root":"main.go"}],"excludedConflicts":3}]`,
			want: relay.Health{Status: "watching", Connected: true, Conflicts: 5},
		},
		{
			name: "a last error",
			out:  `[{"name":"a",` + fmt.Sprintf(ends, false, false) + `,"status":"halted-on-root-deletion","lastError":"root deleted"}]`,
			want: relay.Health{Status: "halted-on-root-deletion", Error: "root deleted"},
		},
		{
			name: "a session that reports nothing of its work",
			out:  `[{"name":"a","alpha":{"protocol":"local","path":"/l"},"beta":{"protocol":"ssh","host":"box","path":"/r"}}]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probe := &fakeExec{answer: func([]string) script {
				return func(_ context.Context, _ io.Reader, out, _ io.Writer) error {
					_, err := io.WriteString(out, tc.out)
					return err
				}
			}}
			found, err := New(probe, probe, nil).List(context.Background(), relay.Label{Key: "hermod-remote", Value: "box"})
			if err != nil {
				t.Fatalf("List() error: %v", err)
			}
			if len(found) != 1 {
				t.Fatalf("List() found %d sessions, want one", len(found))
			}
			if got := found[0].Health; got != tc.want {
				t.Errorf("health = %+v, want %+v", got, tc.want)
			}
		})
	}
}
