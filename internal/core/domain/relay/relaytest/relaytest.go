// Package relaytest is a fake relay.Syncs for tests: it keeps its syncs in
// memory and answers each operation from them as the contract says, so a test
// drives the FS relays of the code under test and reads back what changed,
// without Mutagen or its commands.
package relaytest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/zerlok/hermod/internal/core/domain/relay"
)

// ErrGone ends the watch of a sync terminated from outside, and is the
// failure of an operation on a sync that does not exist.
var ErrGone = errors.New("relaytest: no such sync")

// ErrFailed is the failure a test asks an operation to fail with.
var ErrFailed = errors.New("relaytest: failed as asked")

// Change is one change the fake made.
type Change struct {
	Op    string // "create", "resume", "pause", "flush" or "terminate"
	Name  string
	Roots relay.Roots // the sync's roots, as it was made
	Cut   bool        // it was asked for with its context already ended
}

// Syncs is a fake relay.Syncs. Set its fields before use; it is safe for
// concurrent use after that.
type Syncs struct {
	// ListFails makes every Find and List fail with ErrFailed.
	ListFails bool
	// Changed, when set, is told of each change once it is made, a failed
	// one too.
	Changed func(Change)

	mu       sync.Mutex
	syncs    map[string]*relay.Sync
	failNext map[string]bool // the next run of each operation fails
	watches  map[string][]chan struct{}
}

var _ relay.Syncs = (*Syncs)(nil)

// Put puts a sync, as one made before the test.
func (f *Syncs) Put(s relay.Sync) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.syncs == nil {
		f.syncs = map[string]*relay.Sync{}
	}
	f.syncs[s.Name] = &s
}

// Get is the sync under name, ok false when there is none.
func (f *Syncs) Get(name string) (relay.Sync, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.syncs[name]
	if !ok {
		return relay.Sync{}, false
	}
	return *s, true
}

// Names are the names of the syncs, sorted.
func (f *Syncs) Names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for n := range f.syncs {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// FailNext makes the next run of op fail with ErrFailed.
func (f *Syncs) FailNext(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext == nil {
		f.failNext = map[string]bool{}
	}
	f.failNext[op] = true
}

// End terminates the sync under name from outside: its watches end with
// ErrGone, and no change is told of.
func (f *Syncs) End(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.syncs, name)
	for _, w := range f.watches[name] {
		close(w)
	}
	delete(f.watches, name)
}

func (f *Syncs) Find(_ context.Context, name string) (relay.Sync, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ListFails {
		return relay.Sync{}, false, ErrFailed
	}
	s, ok := f.syncs[name]
	if !ok {
		return relay.Sync{}, false, nil
	}
	return *s, true, nil
}

func (f *Syncs) List(_ context.Context, label relay.Label) ([]relay.Sync, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ListFails {
		return nil, ErrFailed
	}
	var names []string
	for n, s := range f.syncs {
		if s.Labels[label.Key] == label.Value {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	found := make([]relay.Sync, len(names))
	for i, n := range names {
		found[i] = *f.syncs[n]
	}
	return found, nil
}

func (f *Syncs) Create(ctx context.Context, name string, roots relay.Roots, labels []relay.Label) error {
	return f.change(ctx, "create", name, func() error {
		if _, ok := f.syncs[name]; ok {
			return fmt.Errorf("relaytest: sync %s exists", name)
		}
		s := &relay.Sync{Name: name, Roots: roots}
		for _, l := range labels {
			if s.Labels == nil {
				s.Labels = map[string]string{}
			}
			s.Labels[l.Key] = l.Value
		}
		if f.syncs == nil {
			f.syncs = map[string]*relay.Sync{}
		}
		f.syncs[name] = s
		return nil
	}, roots)
}

func (f *Syncs) Resume(ctx context.Context, name string) error {
	return f.change(ctx, "resume", name, func() error { f.syncs[name].Paused = false; return nil }, relay.Roots{})
}

func (f *Syncs) Pause(ctx context.Context, name string) error {
	return f.change(ctx, "pause", name, func() error { f.syncs[name].Paused = true; return nil }, relay.Roots{})
}

func (f *Syncs) Flush(ctx context.Context, name string) error {
	return f.change(ctx, "flush", name, func() error { return nil }, relay.Roots{})
}

func (f *Syncs) Terminate(ctx context.Context, name string) error {
	return f.change(ctx, "terminate", name, func() error {
		delete(f.syncs, name)
		for _, w := range f.watches[name] {
			close(w)
		}
		delete(f.watches, name)
		return nil
	}, relay.Roots{})
}

// change makes one change under the lock: a sync other than one being made
// must exist, and an operation asked to fail fails first. It tells of the
// change, the sync's roots in it, once the lock is let go.
func (f *Syncs) change(ctx context.Context, op, name string, do func() error, roots relay.Roots) error {
	f.mu.Lock()
	if s, ok := f.syncs[name]; ok {
		roots = s.Roots
	}
	err := func() error {
		if f.failNext[op] {
			delete(f.failNext, op)
			return ErrFailed
		}
		if _, ok := f.syncs[name]; !ok && op != "create" {
			return fmt.Errorf("%s %s: %w", op, name, ErrGone)
		}
		return do()
	}()
	f.mu.Unlock()
	if f.Changed != nil {
		f.Changed(Change{Op: op, Name: name, Roots: roots, Cut: ctx.Err() != nil})
	}
	return err
}

// Watch waits until the sync is terminated, which ends it with ErrGone, or
// ctx ends. A sync that does not exist ends it at once.
func (f *Syncs) Watch(ctx context.Context, name string) error {
	f.mu.Lock()
	if _, ok := f.syncs[name]; !ok {
		f.mu.Unlock()
		return fmt.Errorf("watch %s: %w", name, ErrGone)
	}
	gone := make(chan struct{})
	if f.watches == nil {
		f.watches = map[string][]chan struct{}{}
	}
	f.watches[name] = append(f.watches[name], gone)
	f.mu.Unlock()
	select {
	case <-gone:
		return fmt.Errorf("watch %s: %w", name, ErrGone)
	case <-ctx.Done():
		return ctx.Err()
	}
}
