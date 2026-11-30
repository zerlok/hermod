package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/domain/agent"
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

// mutagenSession is one Mutagen session the fake keeps.
type mutagenSession struct {
	local, beta string // beta as host:path
	paused      bool
	labels      map[string]string
}

// ending is how a joined terminal ends.
type ending int

const (
	waits   ending = iota // until the session stops it
	ends                  // at once, as for a process that ended
	drops                 // with ssh's failure, as for a dropped connection
	signals               // the process is signalled while it waits
	killed                // the process is signalled and its ssh fails as the signal kills it
)

// fake plays the local workstation's Mutagen and, over ssh, the remote's
// forwards and a one-shot call, and holds the remote's workers. It records
// every change of a state as one line, naming an FS relay by its local end.
type fake struct {
	mu           sync.Mutex
	syncs        map[string]*mutagenSession
	workers      *workertest.Remote
	listFails    bool // Mutagen cannot list its sessions
	flushFails   bool // Mutagen fails the next flush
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
	ran          []string
	cut          []string // the changes run with their context already ended
	monitors     relaytest.Monitors
}

func newFake() *fake {
	f := &fake{syncs: map[string]*mutagenSession{}, workers: &workertest.Remote{}}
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
	return workspace.Remote{Host: testHost, Home: testRemoteHome, Exec: f, Read: f, Workers: f.workers}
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

type play func(ctx context.Context, in io.Reader, out, errOut io.Writer) error

func (f *fake) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	var p play
	if args := cmd.Args; len(args) > 0 && args[0] == "ssh" {
		p = f.onRemote(shelltest.Words(args[len(args)-1]), forwarded(args))
	} else {
		p = f.onLocal(args)
	}
	return shelltest.Func(func(ctx context.Context, ec *shelltest.ExecCtx) error {
		return p(ctx, ec.Stdin, ec.Stdout, ec.Stderr)
	}).Exec(ctx, cmd)
}

// forwarded is the remote port an ssh command line forwards, "" for none.
func forwarded(args []string) string {
	for i, a := range args {
		if a == "-R" && i+1 < len(args) {
			port, _, _ := strings.Cut(args[i+1], ":")
			return port
		}
	}
	return ""
}

func outPipe(given io.Writer) (io.Writer, io.ReadCloser, func()) {
	if given != nil {
		return given, nil, func() {}
	}
	r, w := io.Pipe()
	return w, r, func() { _ = w.Close() }
}

func (f *fake) onLocal(args []string) play {
	if len(args) < 3 || args[0] != "mutagen" {
		return func(context.Context, io.Reader, io.Writer, io.Writer) error { return nil }
	}
	verb, rest := args[2], args[3:]
	if verb == "monitor" {
		return f.monitor(rest)
	}
	return func(ctx context.Context, _ io.Reader, out, errOut io.Writer) error {
		f.mu.Lock()
		defer f.mu.Unlock()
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
			f.record(verb, s.local)
			return nil
		}
		s, ok := f.syncs[rest[0]]
		if !ok {
			relaytest.NotFound(errOut)
			return exitError(1)
		}
		f.record(verb, s.local)
		if ctx.Err() != nil {
			f.cut = append(f.cut, verb+" "+s.local)
		}
		switch verb {
		case "flush":
			if f.flushFails {
				f.flushFails = false
				_, _ = fmt.Fprintln(errOut, "Error: unable to flush")
				return exitError(1)
			}
		case "pause":
			s.paused = true
		case "resume":
			s.paused = false
		case "terminate":
			delete(f.syncs, rest[0])
			f.monitors.End(rest[0])
		}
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

func (f *fake) list(rest []string, out, errOut io.Writer) error {
	if f.listFails {
		_, _ = fmt.Fprintln(errOut, "Error: unable to connect to daemon")
		return exitError(1)
	}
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

func (f *fake) onRemote(words []string, port string) play {
	switch {
	case len(words) == 5 && words[0] == "sh" && words[2] == `exec "$SHELL" -lc "$1"`:
		return f.oneShot(shelltest.Words(words[4]))
	}
	switch {
	case len(words) == 3 && words[0] == "sh" && strings.HasPrefix(words[2], "echo hermod-net-ready"):
		return f.forward(port)
	}
	return func(_ context.Context, in io.Reader, _, _ io.Writer) error {
		_, err := io.Copy(io.Discard, in)
		return err
	}
}

// oneShot runs a call in the directory it is given, recording where.
func (f *fake) oneShot(words []string) play {
	return func(context.Context, io.Reader, io.Writer, io.Writer) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.record(append([]string{"run in", words[4]}, words[5:]...)...)
		if f.exitCode != 0 {
			return exitError(f.exitCode)
		}
		return nil
	}
}

// forward carries a Net relay's forward until the relay stops it.
func (f *fake) forward(port string) play {
	return func(ctx context.Context, _ io.Reader, out, _ io.Writer) error {
		f.mu.Lock()
		f.record("forward", port)
		fails := f.forwardFails
		f.mu.Unlock()
		if fails {
			return exitError(sshFailed)
		}
		_, _ = fmt.Fprintln(out, "hermod-net-ready")
		<-ctx.Done()
		return nil
	}
}

// joinStdio plays one command of a joined stdio: a terminal ends as the fake
// was told, a line stream's feed marks the join, and its stderr log delivers
// what its process wrote there.
func (f *fake) joinStdio(ctx context.Context, j workertest.Join) error {
	switch j.Stream {
	case "attach":
		f.mu.Lock()
		f.joins = append(f.joins, workspace.Terminal.String())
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
