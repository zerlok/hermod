package relay

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// fakeSyncs keeps syncs by name, "" for one made with no name, and records
// every change as its operation and name. failing names an operation whose
// every run fails. relaytest has the fake the packages above use; this one is
// the relay's own, which relaytest cannot be without importing the relay.
type fakeSyncs struct {
	mu      sync.Mutex
	syncs   map[string]*Sync
	failing string
	ran     [][]string
	watches map[string][]chan struct{}
}

var errFake = errors.New("exit status 1")

func newFakeSyncs(syncs map[string]*Sync, failing string) *fakeSyncs {
	if syncs == nil {
		syncs = map[string]*Sync{}
	}
	return &fakeSyncs{syncs: syncs, failing: failing, watches: map[string][]chan struct{}{}}
}

// changes is what changed since the last call.
func (f *fakeSyncs) changes() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ran := f.ran
	f.ran = nil
	return ran
}

func (f *fakeSyncs) Find(_ context.Context, name string) (Sync, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failing == "find" {
		return Sync{}, false, errFake
	}
	s, ok := f.syncs[name]
	if !ok {
		return Sync{}, false, nil
	}
	return *s, true, nil
}

func (f *fakeSyncs) List(_ context.Context, label Label) ([]Sync, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failing == "list" {
		return nil, errFake
	}
	var found []Sync
	for _, s := range f.syncs {
		if s.Labels[label.Key] == label.Value {
			found = append(found, *s)
		}
	}
	return found, nil
}

func (f *fakeSyncs) Create(_ context.Context, name string, roots Roots, labels []Label) error {
	return f.change("create", name, func() {
		s := &Sync{Name: name, Roots: roots, Labels: map[string]string{}}
		for _, l := range labels {
			s.Labels[l.Key] = l.Value
		}
		f.syncs[name] = s
	})
}

func (f *fakeSyncs) Resume(_ context.Context, name string) error {
	return f.change("resume", name, func() { f.syncs[name].Paused = false })
}

func (f *fakeSyncs) Pause(_ context.Context, name string) error {
	return f.change("pause", name, func() { f.syncs[name].Paused = true })
}

func (f *fakeSyncs) Flush(_ context.Context, name string) error {
	return f.change("flush", name, func() {})
}

func (f *fakeSyncs) Terminate(_ context.Context, name string) error {
	return f.change("terminate", name, func() { f.end(name) })
}

// end removes the sync name and ends its watches; f.mu is held.
func (f *fakeSyncs) end(name string) {
	delete(f.syncs, name)
	for _, w := range f.watches[name] {
		close(w)
	}
	delete(f.watches, name)
}

// terminate removes the sync name as another process would.
func (f *fakeSyncs) terminate(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.end(name)
}

func (f *fakeSyncs) change(op, name string, do func()) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = append(f.ran, []string{op, name})
	if f.failing == op {
		return errFake
	}
	if _, ok := f.syncs[name]; !ok && op != "create" {
		return fmt.Errorf("%s %s: no such sync", op, name)
	}
	do()
	return nil
}

func (f *fakeSyncs) Watch(ctx context.Context, name string) error {
	f.mu.Lock()
	if f.failing == "watch" {
		f.mu.Unlock()
		return errFake
	}
	if _, ok := f.syncs[name]; !ok {
		f.mu.Unlock()
		return fmt.Errorf("watch %s: no such sync", name)
	}
	gone := make(chan struct{})
	f.watches[name] = append(f.watches[name], gone)
	f.mu.Unlock()
	select {
	case <-gone:
		return fmt.Errorf("watch %s: the sync ended", name)
	case <-ctx.Done():
		return ctx.Err()
	}
}

var (
	testRoots  = Roots{Local: "/home/me/dev/api", Host: "prod-box", Remote: "/home/u/dev/api"}
	testName   = "hermod-prod-box-home-u-dev-api-1a2b3c4d"
	testLabels = []Label{{"hermod-remote", "prod-box"}, {"hermod-workspace", testName}}
)

func TestFSConnect(t *testing.T) {
	cases := []struct {
		name     string
		syncs    map[string]*Sync
		failing  string
		wantRan  [][]string
		wantErr  bool
		wantType any // the type of error the connect fails with, when it matters
	}{
		{name: "none: made", wantRan: [][]string{{"create", testName}}},
		{
			name:    "paused: resumed and flushed",
			syncs:   map[string]*Sync{testName: {Name: testName, Roots: testRoots, Paused: true}},
			wantRan: [][]string{{"resume", testName}, {"flush", testName}},
		},
		{
			name:  "running: used as it is",
			syncs: map[string]*Sync{testName: {Name: testName, Roots: testRoots}},
		},
		{
			name: "another remote end: neither resumed nor used",
			syncs: map[string]*Sync{testName: {Name: testName, Paused: true,
				Roots: Roots{Local: testRoots.Local, Host: testRoots.Host, Remote: "/opt/api"}}},
			wantErr:  true,
			wantType: &EndpointMismatchError{},
		},
		{
			name:     "a remote end with no host: not used",
			syncs:    map[string]*Sync{testName: {Name: testName, Roots: Roots{Local: testRoots.Local, Remote: testRoots.Remote}}},
			wantErr:  true,
			wantType: &EndpointMismatchError{},
		},
		{name: "a find that fails is no proof of absence", failing: "find", wantErr: true},
		{name: "a create that fails", failing: "create", wantRan: [][]string{{"create", testName}}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSyncs(tc.syncs, tc.failing)
			locks := t.TempDir()
			l, err := NewFS(f, Locks{Dir: locks}, testRoots, testName, testLabels...).Connect(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("Connect() error = %v, want an error: %v", err, tc.wantErr)
			}
			if tc.wantType != nil {
				target := reflect.New(reflect.TypeOf(tc.wantType)).Interface()
				if !errors.As(err, target) {
					t.Errorf("Connect() error = %v, want a %T", err, tc.wantType)
				}
			}
			if got := f.changes(); !reflect.DeepEqual(got, tc.wantRan) {
				t.Errorf("ran %q, want %q", got, tc.wantRan)
			}
			held, lerr := leased(locks, testName)
			if lerr != nil {
				t.Fatal(lerr)
			}
			if held != !tc.wantErr {
				t.Errorf("leased after Connect = %v, want %v", held, !tc.wantErr)
			}
			if l != nil {
				_ = l.Suspend(context.Background())
			}
		})
	}
}

func TestFSWatch(t *testing.T) {
	cases := []struct {
		name      string
		failing   string // an operation that fails
		elsewhere bool   // another process terminates the sync
		giveUp    bool   // this process gives its lease up
		wantMsg   string // what Err says; "" for none
		wantErr   error  // what Err is; nil for one wantMsg describes, or none
	}{
		{name: "a sync terminated elsewhere", elsewhere: true, wantMsg: "watch " + testName + ": "},
		{name: "a watch that fails", failing: "watch", wantErr: errFake},
		{name: "a lease given up stops the watch", giveUp: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSyncs(map[string]*Sync{testName: {Name: testName, Roots: testRoots}}, tc.failing)
			l, err := NewFS(f, Locks{Dir: t.TempDir()}, testRoots, testName, testLabels...).Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			if tc.elsewhere {
				f.terminate(testName)
			}
			if tc.giveUp {
				if err := l.Suspend(context.Background()); err != nil {
					t.Fatalf("Suspend: %v", err)
				}
			}
			<-l.Done()
			err = l.Err()
			switch {
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Errorf("Err() = %v, want %v", err, tc.wantErr)
			case tc.wantErr == nil && ((err != nil) != (tc.wantMsg != "") || (err != nil && !strings.Contains(err.Error(), tc.wantMsg))):
				t.Errorf("Err() = %v, want one saying %q", err, tc.wantMsg)
			}
			if !tc.giveUp {
				_ = l.Suspend(context.Background())
			}
		})
	}
}

func TestFSWatchEnded(t *testing.T) {
	cases := []struct {
		name string
		want error
	}{
		{"a watch that ends with no failure is the sync ended", ErrEnded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, err := NewFS(endingWatch{newFakeSyncs(nil, "")}, Locks{Dir: t.TempDir()}, testRoots, testName).Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			<-l.Done()
			if err := l.Err(); !errors.Is(err, tc.want) {
				t.Errorf("Err() = %v, want %v", err, tc.want)
			}
			_ = l.Suspend(context.Background())
		})
	}
}

// endingWatch is syncs whose watch ends at once with no failure, as a dry
// run's planned watch does.
type endingWatch struct{ *fakeSyncs }

func (endingWatch) Watch(context.Context, string) error { return nil }

func TestFSConcurrentConnect(t *testing.T) {
	cases := []struct {
		name        string
		holders     int
		wantCreates int
	}{
		{"leases taken at once in one process create one sync", 4, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSyncs(nil, "")
			relay := NewFS(f, Locks{Dir: t.TempDir()}, testRoots, testName, testLabels...)
			leases := make([]Lease, tc.holders)
			errs := make([]error, tc.holders)
			var wg sync.WaitGroup
			for i := range leases {
				wg.Go(func() { leases[i], errs[i] = relay.Connect(context.Background()) })
			}
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("Connect() %d error: %v", i, err)
				}
			}
			creates := 0
			for _, c := range f.changes() {
				if c[0] == "create" {
					creates++
				}
			}
			if creates != tc.wantCreates {
				t.Errorf("ran %d creates, want %d", creates, tc.wantCreates)
			}
			for _, l := range leases {
				_ = l.Release(context.Background())
			}
		})
	}
}

func TestList(t *testing.T) {
	other := "hermod-prod-box-home-u-dev-web-5e6f7a8b"
	syncs := func() map[string]*Sync {
		return map[string]*Sync{
			testName: {Name: testName, Roots: testRoots,
				Labels: map[string]string{"hermod-remote": "prod-box", "hermod-workspace": testName}},
			other: {Name: other, Roots: Roots{Local: "/home/me/dev/web", Host: "prod-box", Remote: "/home/u/dev/web"}, Paused: true,
				Labels: map[string]string{"hermod-remote": "prod-box", "hermod-workspace": other}},
			"": {Roots: Roots{Local: "/home/me/dev/cli", Host: "box-u", Remote: "/home/u/dev/cli"},
				Labels: map[string]string{"hermod-remote": "box-u"}},
		}
	}
	cases := []struct {
		name    string
		label   Label
		leased  []string // the relays a lease is held on
		failing string
		want    []Listed
		wantErr bool
	}{
		{
			name:   "every relay of a remote, by state, in name order",
			label:  Label{"hermod-remote", "prod-box"},
			leased: []string{testName},
			want: []Listed{
				{Name: testName, Roots: testRoots, State: Connected,
					Labels: map[string]string{"hermod-remote": "prod-box", "hermod-workspace": testName}},
				{Name: other, Roots: Roots{Local: "/home/me/dev/web", Host: "prod-box", Remote: "/home/u/dev/web"}, State: Disconnected, Paused: true,
					Labels: map[string]string{"hermod-remote": "prod-box", "hermod-workspace": other}},
			},
		},
		{
			name:  "a running sync with no lease is Disconnected",
			label: Label{"hermod-workspace", testName},
			want: []Listed{
				{Name: testName, Roots: testRoots, State: Disconnected,
					Labels: map[string]string{"hermod-remote": "prod-box", "hermod-workspace": testName}},
			},
		},
		{name: "a label nothing carries", label: Label{"hermod-remote", "box-b"}},
		{name: "a sync with no name is no relay, whatever its labels", label: Label{"hermod-remote", "box-u"}},
		{name: "a listing that fails", label: Label{"hermod-remote", "prod-box"}, failing: "list", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSyncs(syncs(), tc.failing)
			locks := t.TempDir()
			for _, name := range tc.leased {
				lk, err := takeLock(context.Background(), Locks{Dir: locks}, name, false)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lk.close() })
			}
			got, err := List(context.Background(), f, locks, tc.label)
			if (err != nil) != tc.wantErr {
				t.Fatalf("List() error = %v, want an error: %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("List() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestNames checks the words of a relay's name and the label values a sync
// accepts.
func TestNames(t *testing.T) {
	long := strings.Repeat("a", MaxLabel) + "-b"
	cases := []struct {
		name string
		got  func() string
		want string
	}{
		{"a name word keeps letters, digits and dashes", func() string { return NameWord("box-1.a_b c") }, "box-1-a-b-c"},
		{"a name word of another script", func() string { return NameWord("проект") }, "------"},
		{"a label value trimmed of dashes", func() string { return NewLabel("k", "-box.a-").Value }, "box-a"},
		{"a label value cut to the longest", func() string { return NewLabel("k", long).Value }, strings.Repeat("a", MaxLabel)},
		{"a label value that reduces to nothing", func() string { return NewLabel("k", ".-.").Value }, ""},
		{"a label's key kept", func() string { return NewLabel("hermod-remote", "box").String() }, "hermod-remote=box"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.got(); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
