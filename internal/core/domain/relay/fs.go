package relay

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// Label is a label an FS relay's sync carries, so the relays of a remote or a
// workspace are listed by label rather than recorded in a file.
type Label struct {
	Key   string
	Value string
}

// NewLabel is the label key with value made one every sync accepts: name-safe,
// neither starting nor ending with a dash, and at most MaxLabel long.
func NewLabel(key, value string) Label {
	v := strings.Trim(NameWord(value), "-")
	if len(v) > MaxLabel {
		v = strings.TrimRight(v[:MaxLabel], "-")
	}
	return Label{Key: key, Value: v}
}

func (l Label) String() string { return l.Key + "=" + l.Value }

// MaxLabel is the longest label value a sync accepts, Mutagen's bound. A name
// that is also a label value is kept within it.
const MaxLabel = 63

// NameWord is s as a part of a relay's name: every character a sync refuses
// in a name is a dash. A relay's name is also its lock's, so every kind of
// relay is named by the same rule.
func NameWord(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		default:
			return '-'
		}
	}, s)
}

// Roots are an FS relay's two ends: a root on this workstation and a root on a
// remote, the remote named by its ssh alias.
type Roots struct {
	Local  string
	Host   string
	Remote string
}

// remoteEnd is the remote end as `host:path`.
func (r Roots) remoteEnd() string { return r.Host + ":" + r.Remote }

// Syncs are the syncs that carry FS relays between this workstation and the
// remotes: each keeps two roots alike, both ways, and a file changed on both
// sides is left as a conflict. A sync is found by its name or its labels.
type Syncs interface {
	// Find is the sync under name; ok is false when there is none. A failure
	// to tell is an error, never an absence, so a sync is not made twice.
	Find(ctx context.Context, name string) (s Sync, ok bool, err error)
	// List is the syncs that carry label.
	List(ctx context.Context, label Label) ([]Sync, error)
	// Create makes both roots, and the sync under name between them carrying
	// labels.
	Create(ctx context.Context, name string, roots Roots, labels []Label) error
	// Resume, Pause and Flush resume a paused sync, pause one so each side
	// buffers its changes, and wait until both sides are alike.
	Resume(ctx context.Context, name string) error
	Pause(ctx context.Context, name string) error
	Flush(ctx context.Context, name string) error
	// Terminate removes the sync.
	Terminate(ctx context.Context, name string) error
	// Watch returns when the sync stops on its own, such as when it is
	// terminated elsewhere, with why, or once ctx ends.
	Watch(ctx context.Context, name string) error
}

// Sync is one sync as Syncs report it.
type Sync struct {
	Name   string // "" for a sync made with no name
	Roots  Roots
	Labels map[string]string
	Paused bool
	Health Health
}

// Health is what a sync reports of its own work. Nothing decides from it: it
// is read for the developer to see.
type Health struct {
	Status    string // the sync's own word for what it does, such as "watching"; "" when it gives none
	Connected bool   // both ends are reached
	Conflicts int    // files changed on both sides, left for the developer to settle
	Error     string // the last error the sync met; "" for none
}

// FS is an FS relay: a sync between its two ends.
type FS struct {
	syncs  Syncs
	roots  Roots
	name   string
	labels []Label
	leases leases
}

// NewFS is the FS relay named name between roots, carrying labels, kept by
// syncs. Its leases are kept in locks.
func NewFS(syncs Syncs, locks Locks, roots Roots, name string, labels ...Label) *FS {
	f := &FS{syncs: syncs, roots: roots, name: name, labels: labels}
	f.leases = newLeases(name, locks, false)
	return f
}

// Connect leases the relay: it creates the sync when there is none, resumes
// and flushes a paused one so what each side buffered is delivered before the
// caller works on the files, and uses a running one as it is. A sync found
// under the name with another remote end is neither resumed nor used. Its
// lease's Done is closed with the sync's failure when the sync disappears.
func (f *FS) Connect(ctx context.Context) (Lease, error) { return f.leases.connect(ctx, f) }

// Flush waits until both ends are consistent.
func (f *FS) Flush(ctx context.Context) error { return f.syncs.Flush(ctx, f.name) }

// EndpointMismatchError reports a sync found under the relay's name that
// syncs to another remote end. Using it would send the files somewhere other
// than where the caller works, so the connect stops instead. It may be another
// relay's working sync, since two aliases or two paths can reduce to one name
// (`box.a` and `box-a`), so the error does not suggest removing it.
type EndpointMismatchError struct {
	Name string
	Want string // the remote end this relay joins
	Got  string // the remote end the found sync syncs to
}

func (e *EndpointMismatchError) Error() string {
	return fmt.Sprintf("relay %s syncs to %s, not %s: another relay already has this name, and Hermod leaves it alone",
		e.Name, e.Got, e.Want)
}

func (f *FS) make(ctx context.Context) error {
	found, ok, err := f.syncs.Find(ctx, f.name)
	if err != nil {
		return err
	}
	if !ok {
		return f.syncs.Create(ctx, f.name, f.roots, f.labels)
	}
	if found.Roots.remoteEnd() != f.roots.remoteEnd() {
		return &EndpointMismatchError{Name: f.name, Want: f.roots.remoteEnd(), Got: found.Roots.remoteEnd()}
	}
	if !found.Paused {
		return nil
	}
	if err := f.syncs.Resume(ctx, f.name); err != nil {
		return err
	}
	return f.Flush(ctx)
}

// serve watches the sync while the lease is held. A watch that ends with no
// failure is the sync ended.
func (f *FS) serve(ctx context.Context) (*serving, error) {
	srv, ctx := newServing(ctx)
	srv.run(func() error {
		if err := f.syncs.Watch(ctx, f.name); err != nil {
			return err
		}
		return ErrEnded
	})
	return srv, nil
}

func (f *FS) suspend(ctx context.Context) error { return f.syncs.Pause(ctx, f.name) }

func (f *FS) release(ctx context.Context) error {
	if err := f.Flush(ctx); err != nil {
		return err
	}
	return f.syncs.Terminate(ctx, f.name)
}

// Listed is one FS relay as its sync is listed.
type Listed struct {
	Name   string
	Roots  Roots
	Labels map[string]string
	State  State  // Disconnected or Connected: a listed relay exists
	Paused bool   // its sync is paused, as a relay left Disconnected is
	Health Health // what its sync reports of its work
}

// List reads the FS relays that carry label, with their roots and states,
// from syncs and the lock files in locks.
func List(ctx context.Context, syncs Syncs, locks string, label Label) ([]Listed, error) {
	found, err := syncs.List(ctx, label)
	if err != nil {
		return nil, err
	}
	var relays []Listed
	for _, s := range found {
		if s.Name == "" {
			// Hermod names every sync it makes, so an unnamed one is no
			// relay of its own, whatever labels it was given by hand.
			continue
		}
		held, err := leased(locks, s.Name)
		if err != nil {
			return nil, err
		}
		state := Disconnected
		if held {
			state = Connected
		}
		relays = append(relays, Listed{Name: s.Name, Roots: s.Roots, Labels: s.Labels, State: state, Paused: s.Paused, Health: s.Health})
	}
	sort.Slice(relays, func(i, j int) bool { return relays[i].Name < relays[j].Name })
	return relays, nil
}
