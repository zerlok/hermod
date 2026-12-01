package session

import (
	"context"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/zerlok/hermod/internal/core/domain/agent"
	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/relay/relaytest"
	"github.com/zerlok/hermod/internal/core/domain/worker/workertest"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
	"github.com/zerlok/hermod/internal/core/foundation/secret"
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

// sshFailed is ssh's own exit status, for a connection that dropped or a
// forward it could not bind.
const sshFailed = 255

// ending is how a joined terminal ends.
type ending int

const (
	waits   ending = iota // until the session stops it
	ends                  // at once, as for a process that ended
	drops                 // with ssh's failure, as for a dropped connection
	signals               // the process is signalled while it waits
	killed                // the process is signalled and its ssh fails as the signal kills it
)

// fake holds the FS relays' syncs and the remote's workers, and plays the
// remote's forwards and a run once. It records every change of a state as one
// line, naming an FS relay by its local end.
type fake struct {
	mu           sync.Mutex
	syncs        *relaytest.Syncs
	workers      *workertest.Remote
	attach       ending
	signal       context.CancelFunc   // stops the session when a joined terminal signals
	forwardFails bool                 // a forward's remote port is taken
	exitCode     int                  // a one-shot call's exit status
	convs        []agent.Conversation // the conversations the agent program has, by remote directory
	queryFails   bool                 // the agent program's listing and lookup fail
	queryGarbled bool                 // the agent program's listing and lookup answer what cannot be read
	hooked       [][]agent.Hook       // the hooks each start of the agent's rewrote, as the Launch's function left them
	placed       []string             // the paths the Launch's Place gave the agent's files, in order
	streamWaits  bool                 // a joined line stream serves until it is stopped, rather than ending at once
	adapterSays  string               // what a joined line stream's process wrote to its stderr
	joins        []string             // the form of each join, in order
	shown        []string             // the notices a joined terminal showed, in order
	ran          []string
	cut          []string // the changes run with their context already ended
}

func newFake() *fake {
	f := &fake{syncs: &relaytest.Syncs{}, workers: &workertest.Remote{}}
	f.syncs.Changed = func(c relaytest.Change) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.record(c.Op, c.Roots.Local)
		if c.Cut {
			f.cut = append(f.cut, c.Op+" "+c.Roots.Local)
		}
	}
	f.workers.Changed = f.changed
	f.workers.Joined = f.joinStdio
	return f
}

// changed records a worker's change. A start records the files it writes
// into the worker's directory, its variables first as the env file, then the
// start in its directory; the env file lists the variables as the process
// sources them.
func (f *fake) changed(c workertest.Change) {
	if c.Op == "start" {
		var env strings.Builder
		for v := range c.Spec.Process.Vars.Items() {
			env.WriteString("export " + v.Render(envs.Value.Reveal) + "\n")
		}
		w, _ := f.workers.Get(c.Key)
		w.Files["env"] = env.String()
		f.workers.Put(c.Key, w)
		names := []string{"write", "env"}
		for _, file := range c.Spec.Files {
			names = append(names, file.Name)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.record(names...)
		f.record("start in", c.Spec.Process.Dir, c.Key)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(c.Op, c.Key)
}

// put puts a worker under key in state, its directory holding files.
func (f *fake) put(key string, state workspace.WorkerState, files map[string]string) {
	f.workers.Put(key, workertest.Worker{State: state, Files: files})
}

// dir is the directory of the worker under key, nil when there is none.
func (f *fake) dir(key string) map[string]string {
	w, ok := f.workers.Get(key)
	if !ok {
		return nil
	}
	return w.Files
}

// has reports whether a worker is under key.
func (f *fake) has(key string) bool {
	_, ok := f.workers.Get(key)
	return ok
}

// unbounded is a teardown no deadline cuts.
func unbounded() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

func (f *fake) remote() workspace.Remote {
	return workspace.Remote{Host: testHost, Home: testRemoteHome, Workers: f.workers, Syncs: f.syncs, Forwards: f, Runner: f}
}

func testLocal(t *testing.T) workspace.Local {
	return workspace.Local{Home: testLocalHome, Locks: t.TempDir(), Origin: "laptop"}
}

// changes is what changed a state, in order.
func (f *fake) changes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ran...)
}

// resetChanges forgets what changed so far, for a test that reads only what
// follows.
func (f *fake) resetChanges() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = nil
}

func (f *fake) record(words ...string) {
	f.ran = append(f.ran, strings.Join(words, " "))
}

// Forward plays a Net relay's forward: it records the remote port, and is
// bound, unless the fake's forwards fail as for a port taken, until ctx ends.
func (f *fake) Forward(ctx context.Context, remotePort, _ int) (relay.Forwarding, error) {
	f.mu.Lock()
	f.record("forward", strconv.Itoa(remotePort))
	fails := f.forwardFails
	f.mu.Unlock()
	if fails {
		return nil, exitError(sshFailed)
	}
	fw := forwarding{done: make(chan struct{})}
	go func() {
		defer close(fw.done)
		<-ctx.Done()
	}()
	return fw, nil
}

type forwarding struct{ done chan struct{} }

func (f forwarding) Wait() error {
	<-f.done
	return nil
}

// Run plays a run once in the directory it is given, recording where, and
// ends with the fake's exit code.
func (f *fake) Run(_ context.Context, dir string, args []string, _ workspace.Streams) (workspace.Exit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(append([]string{"run in", dir}, args...)...)
	return workspace.Exit{Code: f.exitCode}, nil
}

// joinStdio plays one command of a joined stdio: a terminal ends as the fake
// was told, a line stream's feed marks the join, and its stderr log delivers
// what its process wrote there.
func (f *fake) joinStdio(ctx context.Context, j workertest.Join) error {
	switch j.Stream {
	case "attach":
		f.mu.Lock()
		f.joins = append(f.joins, workspace.Terminal.String())
		f.shown = append(f.shown, j.Notices...)
		f.mu.Unlock()
		return f.join(ctx)
	case "err":
		f.mu.Lock()
		says := f.adapterSays
		f.mu.Unlock()
		_, _ = io.WriteString(j.Out, says)
	}
	return f.stream(ctx, j.Stream)
}

// stream is one command of a joined line stream: the feed of its FIFO, which
// marks the join, or the read of one of its logs. Each ends at once, as for a
// process that ended, unless the fake serves the stream until it is stopped.
func (f *fake) stream(ctx context.Context, stream string) error {
	f.mu.Lock()
	if stream == "in" {
		f.joins = append(f.joins, workspace.LineStream.String())
	}
	waits := f.streamWaits
	f.mu.Unlock()
	if waits {
		<-ctx.Done()
	}
	return nil
}

// joined is the form of each join, in order.
func (f *fake) joined() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.joins...)
}

// notices are what the joined terminals showed, in order.
func (f *fake) notices() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.shown...)
}

// startedForm is the form the worker of key was started in, "" for none.
func (f *fake) startedForm(key string) string {
	spec, ok := f.workers.Started(key)
	if !ok {
		return ""
	}
	return spec.Form.String()
}

// join is a joined terminal, ending as the fake was told.
func (f *fake) join(ctx context.Context) error {
	f.mu.Lock()
	how, signal := f.attach, f.signal
	f.mu.Unlock()
	switch how {
	case ends:
		return nil
	case drops:
		return exitError(sshFailed)
	case signals:
		signal()
	case killed:
		signal()
		<-ctx.Done()
		return exitError(sshFailed)
	}
	<-ctx.Done()
	return nil
}

// fakeAgent answers from the conversations of its fake remote, and says a
// conversation's process is its arguments, mapped, with the variables named
// AGENT_*, after its hooks went through the Launch's function and its files
// were placed, by name, through the Launch's Place.
type fakeAgent struct {
	f          *fake
	stateRoot  string       // where it keeps every directory's conversations
	hooks      []agent.Hook // its settings' hooks
	files      []file       // the files a start places
	startFails error
	hooksFail  error // why its settings' hooks cannot be read
}

// conversations are the conversations the program has that keep accepts.
func (a fakeAgent) conversations(keep func(agent.Conversation) bool) ([]agent.Conversation, error) {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	switch {
	case a.f.queryFails:
		return nil, errors.New("claude: command not found")
	case a.f.queryGarbled:
		return nil, errors.New("unreadable answer")
	}
	var found []agent.Conversation
	for _, c := range a.f.convs {
		if keep(c) {
			found = append(found, c)
		}
	}
	return found, nil
}

func (a fakeAgent) List(_ context.Context, dir string) ([]agent.Conversation, error) {
	return a.conversations(func(c agent.Conversation) bool {
		_, under := pathmap.Under(c.Dir, dir)
		return under
	})
}

func (a fakeAgent) Lookup(_ context.Context, id string) (agent.Conversation, error) {
	found, err := a.conversations(func(c agent.Conversation) bool { return c.ID == id })
	if err != nil {
		return agent.Conversation{}, err
	}
	if len(found) == 0 {
		return agent.Conversation{}, agent.ErrUnknown
	}
	return found[0], nil
}

// stateDir is where the program keeps dir's conversations.
func (a fakeAgent) stateDir(dir string) string {
	return path.Join(a.stateRoot, strings.ReplaceAll(dir, "/", "-"))
}

func (a fakeAgent) Process(l agent.Launch) (agent.Process, error) {
	if a.startFails != nil {
		return agent.Process{}, a.startFails
	}
	var hooked []agent.Hook
	for _, h := range a.hooks {
		if l.Hook != nil {
			var keep bool
			if h, keep = l.Hook(h); !keep {
				continue
			}
		}
		hooked = append(hooked, h)
	}
	var args []string
	for _, word := range l.Args {
		args = append(args, l.Path(word))
	}
	var placed []string
	for _, f := range a.files {
		placed = append(placed, l.Place(f.name, secret.FromString(f.content)))
	}
	a.f.mu.Lock()
	a.f.hooked = append(a.f.hooked, hooked)
	a.f.placed = append(a.f.placed, placed...)
	a.f.mu.Unlock()
	return a.process(append(args, placed...), l), nil
}

type file struct{ name, content string }

func (a fakeAgent) Hooks(agent.Launch) ([]agent.Hook, error) {
	if a.hooksFail != nil {
		return nil, a.hooksFail
	}
	return a.hooks, nil
}

func (a fakeAgent) Adapter(l agent.Launch) (agent.Process, error) {
	return a.process([]string{"adapter"}, l), nil
}

func (a fakeAgent) process(args []string, l agent.Launch) agent.Process {
	return agent.Process{
		Args: args,
		Dir:  l.Dir,
		Env:  l.Env.SelectKeys(func(key string) bool { return strings.HasPrefix(key, "AGENT_") }),
	}
}
