package workspace

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"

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

// fake holds the FS relays' syncs and the remote's workers, and plays the Net
// relays' forwards. It records every change of a state as one line.
type fake struct {
	mu      sync.Mutex
	syncs   *relaytest.Syncs
	workers *workertest.Remote
	ioEnds  bool // a joined stdio ends at once, as for a process that ended
	ran     []string
}

func newFake(syncs map[string]*mutagenSession, sessions map[string]*tmuxSession) *fake {
	f := &fake{syncs: &relaytest.Syncs{}, workers: &workertest.Remote{}}
	for name, s := range syncs {
		host, remote, _ := strings.Cut(s.beta, ":")
		f.syncs.Put(relay.Sync{Name: name, Roots: relay.Roots{Local: s.local, Host: host, Remote: remote}, Paused: s.paused, Labels: s.labels})
	}
	f.syncs.Changed = func(c relaytest.Change) { f.record(c.Op, c.Name) }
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
	return Remote{Host: testHost, Home: testRemoteHome, Workers: f.workers, Syncs: f.syncs, Forwards: f}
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

// syncNames is the names of the syncs, sorted, with the paused ones marked.
func (f *fake) syncNames() []string {
	var names []string
	for _, name := range f.syncs.Names() {
		if s, _ := f.syncs.Get(name); s.Paused {
			name += " (paused)"
		}
		names = append(names, name)
	}
	return names
}

// sync is the sync under name as the test made it, nil when there is none.
func (f *fake) sync(name string) *mutagenSession {
	s, ok := f.syncs.Get(name)
	if !ok {
		return nil
	}
	return &mutagenSession{local: s.Roots.Local, beta: s.Roots.Host + ":" + s.Roots.Remote, paused: s.Paused, labels: s.Labels}
}

// terminate terminates the sync name from outside.
func (f *fake) terminate(name string) { f.syncs.End(name) }

func (f *fake) record(words ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = append(f.ran, strings.Join(words, " "))
}

// Forward is bound at once and runs until ctx ends, which ends the relay.
func (f *fake) Forward(ctx context.Context, _, _ int) (relay.Forwarding, error) {
	fw := forwarding{done: make(chan struct{})}
	go func() {
		defer close(fw.done)
		<-ctx.Done()
		f.record("net ends")
	}()
	return fw, nil
}

type forwarding struct{ done chan struct{} }

func (f forwarding) Wait() error {
	<-f.done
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
