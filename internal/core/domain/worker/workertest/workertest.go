// Package workertest is a fake worker.Remote for tests: it keeps its workers
// in memory and answers each operation from them as the contract says, so a
// test drives the workers of the code under test and reads back what it
// started, without a remote or its commands.
package workertest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/zerlok/hermod/internal/core/domain/worker"
)

// ErrUnreadable is the failure of a remote that cannot tell which workers
// exist.
var ErrUnreadable = errors.New("workertest: the remote cannot tell which workers exist")

// Worker is one worker the fake holds.
type Worker struct {
	State worker.State
	// Tags are the worker's tags by name. A worker put with none carries every
	// tag a listing asks for, as a worker of whatever workspace reads it.
	Tags map[string]string
	// Files are its directory's files by name.
	Files map[string]string
	// DiesOnClose has its process fail just before a close reaches it.
	DiesOnClose bool
}

// Change is one change the fake made: a start, a close or a remove.
type Change struct {
	Op   string // "start", "close" or "remove"
	Key  string
	Spec worker.Spec // what a start was given
}

// Join is one command of a worker's stdio being played: Stream is "attach"
// for a terminal, and "in", "out" or "err" for a line stream. In is what the
// joiner writes to the command, Out its stdout, and Notices what a terminal's
// shows on its screen.
type Join struct {
	Key     string
	Stream  string
	In      io.Reader
	Out     io.Writer
	Notices []string
}

// Remote is a fake worker.Remote. Set its fields before use; it is safe for
// concurrent use after that.
type Remote struct {
	// Fails makes every read and change fail with ErrUnreadable.
	Fails bool
	// Changed, when set, is told of each change once it is made.
	Changed func(Change)
	// Joined, when set, plays each stdio command until it ends, with its
	// result; unset, an "in" command reads its input to the end and any other
	// ends at once.
	Joined func(ctx context.Context, j Join) error

	mu      sync.Mutex
	workers map[string]*Worker
	started map[string]worker.Spec
}

var _ worker.Remote = (*Remote)(nil)

// Put puts a worker under key, as one started before the test.
func (r *Remote) Put(key string, w Worker) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workers == nil {
		r.workers = map[string]*Worker{}
	}
	r.workers[key] = &w
}

// Drop takes the worker under key away, as for a process that exited
// cleanly: no change is told of.
func (r *Remote) Drop(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.workers, key)
}

// Get is the worker under key, ok false when there is none.
func (r *Remote) Get(key string) (w Worker, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.workers[key]
	if !ok {
		return Worker{}, false
	}
	return *p, true
}

// Keys are the keys of the workers the fake holds, sorted.
func (r *Remote) Keys() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var keys []string
	for k := range r.workers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Started is the spec of the last start under key, ok false when none was
// started.
func (r *Remote) Started(key string) (spec worker.Spec, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	spec, ok = r.started[key]
	return spec, ok
}

func (r *Remote) changed(c Change) {
	if r.Changed != nil {
		r.Changed(c)
	}
}

// Start starts a Running worker of spec, with its tags and files.
func (r *Remote) Start(_ context.Context, spec worker.Spec) (worker.Worker, error) {
	if err := spec.Check(); err != nil {
		return nil, err
	}
	key := spec.Key.String()
	r.mu.Lock()
	if r.Fails {
		r.mu.Unlock()
		return nil, ErrUnreadable
	}
	if _, ok := r.workers[key]; ok {
		r.mu.Unlock()
		return nil, fmt.Errorf("start %s: %w", key, worker.ErrPresent)
	}
	w := &Worker{State: worker.Running, Tags: map[string]string{}, Files: map[string]string{}}
	for _, t := range spec.Tags {
		w.Tags[t.Name()] = t.Value()
	}
	for _, f := range spec.Files {
		w.Files[f.Name] = string(f.Content)
	}
	if r.workers == nil {
		r.workers = map[string]*Worker{}
	}
	if r.started == nil {
		r.started = map[string]worker.Spec{}
	}
	r.workers[key] = w
	r.started[key] = spec
	r.mu.Unlock()
	r.changed(Change{Op: "start", Key: key, Spec: spec})
	return r.Of(spec.Key), nil
}

// List is the workers that carry tag, by key.
func (r *Remote) List(_ context.Context, tag worker.Tag) ([]worker.Listed, error) {
	if tag.IsZero() {
		return nil, errors.New("workertest: list needs a tag")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Fails {
		return nil, ErrUnreadable
	}
	var keys []string
	for k := range r.workers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var found []worker.Listed
	for _, k := range keys {
		w := r.workers[k]
		if len(w.Tags) > 0 && w.Tags[tag.Name()] != tag.Value() {
			continue
		}
		key, err := worker.NewKey(k)
		if err != nil {
			continue
		}
		found = append(found, worker.Listed{Worker: r.Of(key), State: w.State})
	}
	return found, nil
}

// Of is the worker under key.
func (r *Remote) Of(key worker.Key) worker.Worker { return fakeWorker{r: r, key: key} }

// FreePort picks the first candidate.
func (r *Remote) FreePort(_ context.Context, record string, candidates []int) (int, error) {
	if err := worker.CheckFileName(record); err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, worker.ErrNoPort
	}
	return candidates[0], nil
}

type fakeWorker struct {
	r   *Remote
	key worker.Key
}

func (w fakeWorker) Key() worker.Key { return w.key }

func (w fakeWorker) Look(_ context.Context, files ...string) (worker.Look, error) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	if w.r.Fails {
		return worker.Look{}, ErrUnreadable
	}
	p, ok := w.r.workers[w.key.String()]
	if !ok {
		return worker.Look{State: worker.Absent}, nil
	}
	look := worker.Look{State: p.State}
	for _, name := range files {
		if content, ok := p.Files[name]; ok {
			look.Files = append(look.Files, worker.File{Name: name, Content: []byte(content)})
		}
	}
	return look, nil
}

func (w fakeWorker) Close(context.Context) error {
	key := w.key.String()
	w.r.mu.Lock()
	if w.r.Fails {
		w.r.mu.Unlock()
		return ErrUnreadable
	}
	p, ok := w.r.workers[key]
	if ok && p.DiesOnClose {
		p.State = worker.Exited
	}
	switch {
	case !ok:
		w.r.mu.Unlock()
		return nil
	case p.State == worker.Exited:
		w.r.mu.Unlock()
		return fmt.Errorf("close %s: %w", key, worker.ErrExited)
	}
	delete(w.r.workers, key)
	w.r.mu.Unlock()
	w.r.changed(Change{Op: "close", Key: key})
	return nil
}

func (w fakeWorker) Remove(context.Context) error {
	key := w.key.String()
	w.r.mu.Lock()
	if w.r.Fails {
		w.r.mu.Unlock()
		return ErrUnreadable
	}
	p, ok := w.r.workers[key]
	switch {
	case !ok:
		w.r.mu.Unlock()
		return nil
	case p.State == worker.Running:
		w.r.mu.Unlock()
		return fmt.Errorf("remove %s: %w", key, worker.ErrRunning)
	}
	delete(w.r.workers, key)
	w.r.mu.Unlock()
	w.r.changed(Change{Op: "remove", Key: key})
	return nil
}

func (w fakeWorker) Stdio(form worker.Form, notices ...string) (worker.Stdio, error) {
	cmd := func(stream string) command { return command{r: w.r, key: w.key.String(), stream: stream} }
	switch form {
	case worker.Terminal:
		attach := cmd("attach")
		attach.notices = notices
		return worker.Attach{Command: attachCommand{attach}}, nil
	case worker.LineStream:
		if len(notices) > 0 {
			return nil, worker.NoScreen(form)
		}
		return worker.Lines{In: cmd("in"), Out: cmd("out"), Err: cmd("err")}, nil
	}
	return nil, worker.UnknownForm(form)
}

// command is one stdio command, played by the Remote's Joined.
type command struct {
	r       *Remote
	key     string
	stream  string
	notices []string
}

func (c command) Start(ctx context.Context, tty *os.File, out, _ io.Writer) worker.Started {
	s := &started{done: make(chan struct{})}
	var in io.Reader = tty
	var pr *io.PipeReader
	if tty == nil {
		pr, s.stdin = io.Pipe()
		in = pr
	}
	if out == nil {
		out = io.Discard
	}
	go func() {
		defer close(s.done)
		j := Join{Key: c.key, Stream: c.stream, In: in, Out: out, Notices: c.notices}
		switch {
		case c.r.Joined != nil:
			s.err = c.r.Joined(ctx, j)
		case c.stream == "in":
			_, s.err = io.Copy(io.Discard, in)
		}
		if pr != nil {
			_ = pr.Close()
		}
	}()
	return s
}

// attachCommand is a terminal's join, played as its command is: leaving it
// ends the Remote's Joined as the end of its context would.
type attachCommand struct{ c command }

func (c attachCommand) Start(ctx context.Context, tty *os.File, out, errOut io.Writer) worker.Attached {
	ctx, cut := context.WithCancel(ctx)
	return attached{Started: c.c.Start(ctx, tty, out, errOut), cut: cut}
}

type attached struct {
	worker.Started
	cut context.CancelFunc
}

func (a attached) Leave(context.Context) {
	a.cut()
	<-a.Done()
}

type started struct {
	stdin *io.PipeWriter
	done  chan struct{}
	err   error
}

func (s *started) Stdin() io.WriteCloser {
	if s.stdin == nil {
		return nil
	}
	return s.stdin
}

func (s *started) Done() <-chan struct{} { return s.done }

func (s *started) Wait() error {
	<-s.done
	return s.err
}
