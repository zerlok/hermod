package workspace

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/relay/relaytest"
	"github.com/zerlok/hermod/internal/core/domain/worker"
	"github.com/zerlok/hermod/internal/core/domain/worker/workertest"
)

const (
	testHost       = "prod"
	testLocalHome  = "/home/me"
	testRemoteHome = "/home/u"
)

// exitError is a command's failure with its exit status.
type exitError int

func (e exitError) Error() string { return "exit status " + strconv.Itoa(int(e)) }
func (e exitError) ExitCode() int { return int(e) }

// mutagenSession is one Mutagen session the fake keeps.
type mutagenSession struct {
	local, beta string // beta as host:path
	paused      bool
	labels      map[string]string
}

// tmuxSession is one worker on the fake remote.
type tmuxSession struct {
	state       worker.State
	tags        map[string]string
	diesOnClose bool // its process fails just before a close reaches it
}

// fake plays the local workstation's Mutagen and, over ssh, the remote's
// forwards, and holds the remote's workers. It records every change of a
// state as one line.
type fake struct {
	mu       sync.Mutex
	syncs    map[string]*mutagenSession
	workers  *workertest.Remote
	ioEnds   bool // a joined stdio ends at once, as for a process that ended
	ran      []string
	monitors relaytest.Monitors
}

func newFake(syncs map[string]*mutagenSession, sessions map[string]*tmuxSession) *fake {
	if syncs == nil {
		syncs = map[string]*mutagenSession{}
	}
	f := &fake{syncs: syncs, workers: &workertest.Remote{}}
	for name, s := range sessions {
		f.workers.Put(name, workertest.Worker{State: s.state, Tags: s.tags, DiesOnClose: s.diesOnClose})
	}
	f.workers.Changed = func(c workertest.Change) { f.record(c.Op, c.Key) }
	f.workers.Joined = f.join
	return f
}

// join plays a joined stdio: a terminal or a log runs until the relay stops
// it, unless the fake ends it at once, and a line stream's input is read to
// its end.
func (f *fake) join(ctx context.Context, j workertest.Join) error {
	if j.Stream == "in" {
		_, err := io.Copy(io.Discard, j.In)
		return err
	}
	f.mu.Lock()
	ends := f.ioEnds
	f.mu.Unlock()
	if !ends {
		<-ctx.Done()
	}
	return nil
}

// unbounded is a teardown no deadline cuts.
func unbounded() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

// remote is the fake as a workspace's Remote.
func (f *fake) remote() Remote {
	return Remote{Host: testHost, Home: testRemoteHome, Exec: f, Read: f, Workers: f.workers}
}

func testLocal(t *testing.T) Local {
	return Local{Home: testLocalHome, Locks: t.TempDir(), Origin: "laptop"}
}

// changes is what changed a state since the last call, and forgets it.
func (f *fake) changes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ran := f.ran
	f.ran = nil
	return ran
}

// syncNames is the names of the Mutagen sessions, sorted, with the paused ones
// marked.
func (f *fake) syncNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for name, s := range f.syncs {
		if s.paused {
			name += " (paused)"
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type play func(ctx context.Context, in io.Reader, out, errOut io.Writer) error

func (f *fake) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	args := cmd.Args
	remote := false
	if len(args) > 0 && args[0] == "ssh" {
		args, remote = shelltest.Words(args[len(args)-1]), true
	}
	var p play
	if remote {
		p = f.onRemote(args)
	} else {
		p = f.onLocal(args)
	}

	return shelltest.Func(func(ctx context.Context, ec *shelltest.ExecCtx) error {
		return p(ctx, ec.Stdin, ec.Stdout, ec.Stderr)
	}).Exec(ctx, cmd)
}

func ok(context.Context, io.Reader, io.Writer, io.Writer) error { return nil }

func (f *fake) record(words ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = append(f.ran, strings.Join(words, " "))
}

func (f *fake) onLocal(args []string) play {
	if len(args) < 3 || args[0] != "mutagen" {
		return ok
	}
	verb, rest := args[2], args[3:]
	if verb == "monitor" {
		return f.monitor(rest)
	}
	var said string // what the command prints on success, as Mutagen does
	switch verb {
	case "list":
	case "create":
		said = verb + " " + rest[1]
		f.record(verb, rest[1])
	default:
		said = verb + " " + rest[0]
		f.record(verb, rest[0])
	}
	return func(_ context.Context, _ io.Reader, out, errOut io.Writer) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, exists := f.syncs[rest[0]]; verb != "list" && verb != "create" && !exists {
			relaytest.NotFound(errOut)
			return exitError(1)
		}
		switch verb {
		case "list":
			return f.list(rest, out, errOut)
		case "create":
			s := &mutagenSession{local: rest[len(rest)-2], beta: rest[len(rest)-1], labels: map[string]string{}}
			for i := 0; i+1 < len(rest); i++ {
				if rest[i] == "--label" {
					k, v, _ := strings.Cut(rest[i+1], "=")
					s.labels[k] = v
				}
			}
			f.syncs[rest[1]] = s
		case "pause":
			f.syncs[rest[0]].paused = true
		case "resume":
			f.syncs[rest[0]].paused = false
		case "terminate":
			f.terminate(rest[0])
		}
		_, _ = fmt.Fprintln(out, said)
		return nil
	}
}

// monitor watches a session until its context ends or the session is
// terminated; it changes no state, so it is not recorded.
func (f *fake) monitor(rest []string) play {
	return func(ctx context.Context, _ io.Reader, _, errOut io.Writer) error {
		exists := func(name string) bool { _, ok := f.syncs[name]; return ok }
		return f.monitors.Run(ctx, rest, &f.mu, exists, errOut, exitError(1))
	}
}

// terminate removes the session name and ends its watches; f.mu is held.
func (f *fake) terminate(name string) {
	delete(f.syncs, name)
	f.monitors.End(name)
}

func (f *fake) list(rest []string, out, errOut io.Writer) error {
	l, ok := relaytest.ReadList(rest)
	if !ok {
		_, _ = fmt.Fprintf(errOut, "Error: unexpected listing %q\n", rest)
		return exitError(1)
	}
	var kept []relaytest.Session
	for name, s := range f.syncs {
		kept = append(kept, relaytest.Session{Name: name, Local: s.local, Beta: s.beta, Paused: s.paused, Labels: s.labels})
	}
	if err := relaytest.Answer(l, kept, out, errOut); err != nil {
		return exitError(1)
	}
	return nil
}

func (f *fake) onRemote(words []string) play {
	if len(words) == 3 && words[0] == "sh" && words[1] == "-c" && strings.HasPrefix(words[2], "echo hermod-net-ready") {
		return f.forward
	}
	return func(_ context.Context, in io.Reader, _, _ io.Writer) error {
		_, err := io.Copy(io.Discard, in)
		return err
	}
}

// forward carries a Net relay's forward until the relay stops it.
func (f *fake) forward(ctx context.Context, _ io.Reader, out, _ io.Writer) error {
	_, _ = fmt.Fprintln(out, "hermod-net-ready")
	<-ctx.Done()
	f.record("net ends")
	return nil
}

// lines is the line stream of the worker under k, as another reader's IO
// relay reads it.
func (f *fake) lines(t *testing.T, k Key) relay.Lines {
	t.Helper()
	stdio, err := f.workers.Of(k).Stdio(worker.LineStream)
	if err != nil {
		t.Fatal(err)
	}
	l := stdio.(worker.Lines)
	return relay.Lines{In: stdioCommand{l.In}, Out: stdioCommand{l.Out}, Err: stdioCommand{l.Err}}
}
