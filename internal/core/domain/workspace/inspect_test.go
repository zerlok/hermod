package workspace

import (
	"context"
	"reflect"
	"testing"

	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/worker"
)

// inspected is what a test compares of an Inspection.
type inspected struct {
	State   State
	FS      []inspectedFS
	Nets    []NetRelay
	Workers []inspectedWorker
}

type inspectedFS struct {
	Name    string
	Project bool
	State   relay.State
	Holders []Holder
}

type inspectedWorker struct {
	Key     string
	State   worker.State
	Origin  string
	Holders []Holder
}

func viewInspection(in Inspection) inspected {
	v := inspected{State: in.State, Nets: in.Nets}
	for _, f := range in.FS {
		v.FS = append(v.FS, inspectedFS{Name: f.Name, Project: f.Project, State: f.State, Holders: f.Holders})
	}
	for _, w := range in.Workers {
		v.Workers = append(v.Workers, inspectedWorker{Key: w.Key.String(), State: w.State, Origin: w.Origin, Holders: w.Holders})
	}
	return v
}

// TestInspect checks what an inspection reads of a workspace: its FS relays
// and their holders, the Net relays of the processes that hold them, and its
// workers with their origins and the processes joined to them, while it
// changes nothing.
func TestInspect(t *testing.T) {
	ws := n(api, apiR)
	tr := n("/home/me/.claude", "/home/u/.claude")
	attach := Holder{PID: 11, Command: []string{"hermod", "attach", "prod"}}
	other := Holder{PID: 22, Command: []string{"hermod", "attach", "prod", "-C", web}}
	type held struct {
		holder Holder
		fs     []string // FS relays it leases
		nets   []int    // Net relays it leases
		joins  []string // workers whose IO relays it leases
	}
	cases := []struct {
		name string
		held []held
		want inspected
	}{
		{
			name: "detached: no lease on anything",
			want: inspected{
				State: Detached,
				FS:    []inspectedFS{{Name: ws, Project: true, State: relay.Disconnected}, {Name: tr, State: relay.Disconnected}},
				Workers: []inspectedWorker{
					{Key: "dev-api", State: worker.Running, Origin: "laptop"},
					{Key: "hermod-x", State: worker.Exited},
				},
			},
		},
		{
			name: "attached, with the Net relays of its holder alone",
			held: []held{
				{holder: attach, fs: []string{ws}, nets: []int{9000}, joins: []string{"dev-api"}},
				{holder: other, nets: []int{9100}},
			},
			want: inspected{
				State: Attached,
				FS: []inspectedFS{
					{Name: ws, Project: true, State: relay.Connected, Holders: []Holder{attach}},
					{Name: tr, State: relay.Disconnected},
				},
				Nets: []NetRelay{{Port: 9000, Holders: []Holder{attach}}},
				Workers: []inspectedWorker{
					{Key: "dev-api", State: worker.Running, Origin: "laptop", Holders: []Holder{attach}},
					{Key: "hermod-x", State: worker.Exited},
				},
			},
		},
		{
			name: "two holders of one relay",
			held: []held{{holder: attach, fs: []string{ws, tr}}, {holder: other, fs: []string{ws}, nets: []int{9100}}},
			want: inspected{
				State: Attached,
				FS: []inspectedFS{
					{Name: ws, Project: true, State: relay.Connected, Holders: []Holder{attach, other}},
					{Name: tr, State: relay.Connected, Holders: []Holder{attach}},
				},
				Nets: []NetRelay{{Port: 9100, Holders: []Holder{other}}},
				Workers: []inspectedWorker{
					{Key: "dev-api", State: worker.Running, Origin: "laptop"},
					{Key: "hermod-x", State: worker.Exited},
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			syncs := syncsOf(rel{local: api, remote: apiR}, rel{local: "/home/me/.claude", remote: "/home/u/.claude", workspace: ws})
			f := newFake(syncs, map[string]*tmuxSession{
				"dev-api":  {state: worker.Running, tags: map[string]string{tagWorkspace: ws, tagOrigin: "laptop"}},
				"hermod-x": {state: worker.Exited, tags: map[string]string{tagWorkspace: ws}},
				"web":      {state: worker.Running, tags: map[string]string{tagWorkspace: n(web, webR), tagOrigin: "laptop"}},
			})
			local := testLocal(t)
			for _, h := range tc.held {
				locks := relay.Locks{Dir: local.Locks, Holder: h.holder}
				var leases []relay.Lease
				for _, name := range h.fs {
					s := syncs[name]
					l, err := relay.NewFS(f.syncs, locks, relay.Roots{Local: s.local, Host: testHost, Remote: s.beta[len(testHost)+1:]}, name).Connect(ctx)
					if err != nil {
						t.Fatal(err)
					}
					leases = append(leases, l)
				}
				for _, port := range h.nets {
					l, err := relay.NewNet(f, locks, netName(testHost, port), port, "127.0.0.1:1", nil).Connect(ctx)
					if err != nil {
						t.Fatal(err)
					}
					leases = append(leases, l)
				}
				for _, k := range h.joins {
					r := relay.NewIO(locks, ioName(testHost, key(t, k)), f.lines(t, key(t, k)), relay.Streams{})
					l, err := r.Connect(ctx)
					if err != nil {
						t.Fatal(err)
					}
					leases = append(leases, l)
				}
				t.Cleanup(func() {
					for _, l := range leases {
						_ = l.Suspend(ctx)
					}
				})
			}
			w, err := Open(ctx, f.remote(), local, api, Worktree{}, unbounded, WithoutRelays(func(err error) { t.Fatal(err) }))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			f.changes()
			in, err := w.Inspect(ctx)
			if err != nil {
				t.Fatalf("Inspect: %v", err)
			}
			if got := viewInspection(in); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Inspect() =\n%+v\nwant\n%+v", got, tc.want)
			}
			if got := f.changes(); len(got) != 0 {
				t.Errorf("changes %q, want none", got)
			}
		})
	}
}

// TestInspectFails checks that a workspace whose members cannot be read is
// an error, not an empty inspection.
func TestInspectFails(t *testing.T) {
	cases := []struct {
		name        string
		workersFail bool
		syncsFail   bool
	}{
		{name: "the workers cannot be read", workersFail: true},
		{name: "the relays cannot be read", syncsFail: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFake(syncsOf(rel{local: api, remote: apiR}), nil)
			w, err := Open(ctx, f.remote(), testLocal(t), api, Worktree{}, unbounded, WithoutRelays(func(err error) { t.Fatal(err) }))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			f.workers.Fails = tc.workersFail
			f.syncs.ListFails = tc.syncsFail
			if _, err := w.Inspect(ctx); err == nil {
				t.Error("Inspect() succeeded, want an error")
			}
		})
	}
}

func TestConversationOf(t *testing.T) {
	cases := []struct {
		key    string
		wantID string
		wantOK bool
	}{
		{"hermod-0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e", "0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e", true},
		{"hermod-0B7E5F3C-2A41-4C8E-9D6F-1E2A3B4C5D6E", "0B7E5F3C-2A41-4C8E-9D6F-1E2A3B4C5D6E", true},
		{"hermod-acp-api-1a2b3c4d", "", false},
		{"hermod-tools", "", false},
		{"0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e", "", false},
		{"hermod-0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6", "", false},
		{"hermod-0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6g", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			id, ok := ConversationOf(key(t, tc.key))
			if id != tc.wantID || ok != tc.wantOK {
				t.Errorf("ConversationOf(%s) = %q, %v; want %q, %v", tc.key, id, ok, tc.wantID, tc.wantOK)
			}
		})
	}
}

func TestNetPort(t *testing.T) {
	cases := []struct {
		name     string
		relay    string
		wantPort int
		wantOK   bool
	}{
		{"a Net relay of the host", netName(testHost, 9000), 9000, true},
		{"a Net relay of another host", netName("other", 9000), 0, false},
		{"an IO relay", ioName(testHost, worker.Key{}), 0, false},
		{"a port with a leading zero", netPrefix(testHost) + "09000", 0, false},
		{"no port", netPrefix(testHost), 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			port, ok := netPort(testHost, tc.relay)
			if port != tc.wantPort || ok != tc.wantOK {
				t.Errorf("netPort(%s) = %d, %v; want %d, %v", tc.relay, port, ok, tc.wantPort, tc.wantOK)
			}
		})
	}
}
