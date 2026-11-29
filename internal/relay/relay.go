// Package relay is one channel between the local and the remote workstation,
// and the leases that claim it. Three kinds share one set of states: an FS
// relay carries files between two directories over a Mutagen session, an IO
// relay copies between local streams and a remote process's stdio, and a Net
// relay carries calls from a remote port to a local address. A relay counts
// its leases and knows nothing about who holds them or why: whoever gives a
// lease up says whether the relay is suspended or released, and the relay acts
// on that only when it was the last lease.
package relay

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// State is a relay's state, decided by its leases. Reading it can fail, which
// is an error beside the State rather than a State of its own, so the zero
// value is no state at all.
type State int

const (
	// Absent is no relay: nothing is exchanged and nothing is buffered.
	Absent State = iota + 1
	// Disconnected is a relay that exists with no connect lease on it: each end
	// accepts what arrives there and buffers it.
	Disconnected
	// Connected is a relay with at least one connect lease: both ends exchange
	// continuously.
	Connected
)

func (s State) String() string {
	switch s {
	case Absent:
		return "absent"
	case Disconnected:
		return "disconnected"
	case Connected:
		return "connected"
	}
	return fmt.Sprintf("State(%d)", int(s))
}

// Relay is one channel between the workstations.
type Relay interface {
	// Connect takes a connect lease, makes the relay when it is Absent, takes it
	// to Connected and starts whatever serves it in this process. What serves it
	// is shared by the leases this process takes on the same Relay while it
	// serves, and runs until the last of them is given up, ctx of the Connect
	// that started it ends, or it stops on its own; a Connect after that starts
	// it anew.
	Connect(ctx context.Context) (Lease, error)
}

// Lease is a connect lease: a claim that the relay delivers.
type Lease interface {
	// Done is closed when the relay stops serving: on its own, for an FS relay
	// whose Mutagen session disappeared, an IO relay whose local side left or
	// whose process ended and a Net relay whose connection dropped, or when
	// this process gave up its last lease on it.
	Done() <-chan struct{}
	// Err is why Done was closed: ErrLeft, ErrEnded or the failure, and nil for
	// a relay this process stopped serving itself.
	Err() error
	// Suspend gives the lease up; the last one leaves the relay Disconnected,
	// or removes a Net relay, which cannot buffer.
	Suspend(ctx context.Context) error
	// Release gives the lease up; the last one removes the relay, flushing an
	// FS relay first.
	Release(ctx context.Context) error
}

var (
	// ErrLeft is why an IO relay stopped when its local input ended.
	ErrLeft = errors.New("relay: the local side left")
	// ErrEnded is why a relay stopped when its remote side ended cleanly.
	ErrEnded = errors.New("relay: the remote side ended")
	// ErrInUse refuses a second reader of a line stream.
	ErrInUse = errors.New("relay: a line stream has one reader, and its relay is leased")
	// errGivenUp refuses a lease given up twice.
	errGivenUp = errors.New("relay: the lease was already given up")
)

// driver is what one kind of relay does at each step of its leases.
type driver interface {
	// make makes the relay Connected across processes, after the lease's lock
	// is taken: creates or resumes an FS relay.
	make(ctx context.Context) error
	// serve starts what serves the relay in this process, for the first lease
	// this process takes on it.
	serve(ctx context.Context) (*serving, error)
	// suspend settles the relay when the last lease across processes is
	// suspended, while its holder still has the lock to itself: pauses an FS
	// relay.
	suspend(ctx context.Context) error
	// release settles the relay when the last lease across processes is
	// released, while its holder still has the lock to itself: flushes and
	// terminates an FS relay.
	release(ctx context.Context) error
}

// settle is how a holder gives its lease up: a driver's suspend or release.
type settle func(ctx context.Context) error

// leases is the part every kind shares: a lock file per relay for the leases
// across processes, and a count of this process's holders for what serves it
// here.
type leases struct {
	name      string
	locks     string // the directory of the lock files
	exclusive bool   // a lease is the only one: a line stream's single reader

	// making is one make at a time in this process: two leases taken at once
	// would otherwise both find no FS session and both create one under the
	// name. It holds a token while a make runs.
	//
	// TODO: two processes can still both create one; making the relay under
	// the exclusive lock would close that.
	making chan struct{}

	// serving is one change of srv at a time: it holds a token while a lease
	// starts or stops what serves the relay, so a new serving never starts
	// while the last one is stopping.
	serving chan struct{}
	srv     *serving // what serves leases taken now
}

func newLeases(name, locks string, exclusive bool) leases {
	return leases{name: name, locks: locks, exclusive: exclusive, making: make(chan struct{}, 1), serving: make(chan struct{}, 1)}
}

// turn takes turn's token, waiting for it until ctx ends; done gives it back.
// A free turn is taken even once ctx has ended, as a teardown's work runs
// under an ended context and must still get its turn.
func turn(ctx context.Context, turn chan struct{}) (done func(), err error) {
	done = func() { <-turn }
	select {
	case turn <- struct{}{}:
		return done, nil
	default:
	}
	select {
	case turn <- struct{}{}:
		return done, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (ls *leases) connect(ctx context.Context, d driver) (Lease, error) {
	lk, err := takeLock(ctx, ls.locks, ls.name, ls.exclusive)
	if err != nil {
		return nil, err
	}
	made, err := turn(ctx, ls.making)
	if err == nil {
		err = d.make(ctx)
		made()
	}
	if err != nil {
		return nil, errors.Join(err, lk.close())
	}
	served, err := turn(ctx, ls.serving)
	if err != nil {
		return nil, errors.Join(err, lk.close())
	}
	defer served()
	if ls.srv == nil || ls.srv.finished() {
		// A serving that stopped on its own serves no one, though leases on it
		// may still be held: a new lease gets a serving of its own, and those
		// leases keep the stopped one, whose Done stays closed.
		if ls.srv != nil {
			_ = ls.srv.stop(ctx)
			ls.srv = nil
		}
		srv, err := d.serve(ctx)
		if err != nil {
			// The lock was taken for this lease alone, so whether it was the last
			// one decides the relay as a Suspend would: one that cannot be served
			// stays for the next try.
			return nil, errors.Join(err, ls.settleLast(ctx, lk, d.suspend))
		}
		ls.srv = srv
	}
	ls.srv.holders++
	return &lease{owner: ls, lock: lk, srv: ls.srv, driver: d}, nil
}

// settleLast settles the relay when lk was its last lease, then drops lk.
func (ls *leases) settleLast(ctx context.Context, lk *lock, how settle) error {
	last, err := lk.last()
	if err == nil && last {
		err = how(ctx)
	}
	return errors.Join(err, lk.close())
}

// giveUp drops l, and stops what serves the relay when l was its last holder
// here. It waits for its turn past ctx's end, since the holder must be
// counted out; whoever holds the turn holds it no longer than its own context
// allows.
func (ls *leases) giveUp(ctx context.Context, l *lease, how settle) error {
	var stopped error
	ls.serving <- struct{}{}
	l.srv.holders--
	// A serving already replaced was stopped then.
	if l.srv.holders == 0 && l.srv == ls.srv {
		stopped = ls.srv.stop(ctx)
		ls.srv = nil
	}
	<-ls.serving
	return errors.Join(stopped, ls.settleLast(ctx, l.lock, how))
}

// lease is one holder's lease on a relay.
type lease struct {
	owner  *leases
	lock   *lock
	srv    *serving
	driver driver

	once sync.Once
}

func (l *lease) Done() <-chan struct{} { return l.srv.done }

func (l *lease) Err() error { return l.srv.result() }

func (l *lease) Suspend(ctx context.Context) error { return l.end(ctx, l.driver.suspend) }
func (l *lease) Release(ctx context.Context) error { return l.end(ctx, l.driver.release) }

func (l *lease) end(ctx context.Context, how settle) error {
	err := errGivenUp
	l.once.Do(func() { err = l.owner.giveUp(ctx, l, how) })
	return err
}

// serving is what serves a relay in this process: goroutines and commands
// that end together.
type serving struct {
	done   chan struct{}
	once   sync.Once
	err    error
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// shutdown, when set, ends what the serving's cancel does not end at
	// once, within the context stop is handed.
	shutdown func(ctx context.Context) error

	holders int // this process's leases on it, changed in the leases' serving turn
}

func newServing(ctx context.Context) (*serving, context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	return &serving{done: make(chan struct{}), cancel: cancel}, ctx
}

// finish ends the serving with why; the first reason given is kept.
func (s *serving) finish(why error) {
	s.once.Do(func() {
		s.err = why
		close(s.done)
		s.cancel()
	})
}

// run runs f as part of the serving, which stop waits for; its end, whatever
// it returns, ends the serving. Something that may block where cancelling
// cannot reach it, such as a read of a local stream, is not run here.
func (s *serving) run(f func() error) {
	s.wg.Go(func() { s.finish(f()) })
}

// stop ends the serving within ctx and waits for what it ran.
func (s *serving) stop(ctx context.Context) error {
	s.finish(nil)
	var err error
	if s.shutdown != nil {
		err = s.shutdown(ctx)
	}
	s.wg.Wait()
	return err
}

func (s *serving) finished() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *serving) result() error {
	select {
	case <-s.done:
		return s.err
	default:
		return nil
	}
}
