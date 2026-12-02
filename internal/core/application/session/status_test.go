package session

import (
	"context"
	"reflect"
	"testing"

	"github.com/zerlok/hermod/internal/core/domain/agent"
	"github.com/zerlok/hermod/internal/core/domain/worker/workertest"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// workerView is what a test compares of a WorkerReport.
type workerView struct {
	Key          string
	Kind         WorkerKind
	Origin       string
	Conversation string   // its conversation's ID; "" for none
	Chats        []string // the IDs of its chats
	HookPort     int
}

const (
	convA = "0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e" // has a terminal worker of its own
	convB = "1c8f6a4d-3b52-4d9f-8e7a-2f3b4c5d6e7f" // runs in no worker of its own
	convC = "2d9a7b5e-4c63-4eaf-9f8b-3a4c5d6e7f80" // stopped
	convD = "3eab8c6f-5d74-4fb0-a09c-4b5d6e7f8091" // runs in another project
)

// TestStatus checks what a status tells of each worker of the workspace: its
// kind by its key, the conversation the agent says it runs, the chats an
// adapter runs, and the port its hooks call, while it changes nothing.
func TestStatus(t *testing.T) {
	const project = "/home/me/dev/api"
	const remoteProject = "/home/u/dev/api"
	hooked := map[string]string{portFile: "20001\n", tokenFile: "tok", routesFile: "/hooks"}
	convs := []agent.Conversation{
		{ID: convA, Dir: remoteProject, State: agent.Running},
		{ID: convB, Dir: remoteProject + "/sub", State: agent.Running},
		{ID: convC, Dir: remoteProject, State: agent.Stopped},
		{ID: convD, Dir: "/home/u/dev/web", State: agent.Running},
	}
	type put struct {
		key    string // "ADAPTER" for the workspace's adapter's
		state  workspace.WorkerState
		origin string
		files  map[string]string
	}
	cases := []struct {
		name       string
		workers    []put
		queryFails bool
		want       []workerView
		wantAgent  bool // the agent could not be asked
	}{
		{name: "no worker: the agent is not asked", queryFails: true},
		{
			name:    "a command whose hooks call a port",
			workers: []put{{key: "dev-api", state: workspace.WorkerRunning, origin: "laptop", files: hooked}},
			want:    []workerView{{Key: "dev-api", Kind: KindCommand, Origin: "laptop", HookPort: 20001}},
		},
		{
			name: "a conversation and an adapter with its chats",
			workers: []put{
				{key: "hermod-" + convA, state: workspace.WorkerRunning, origin: "laptop"},
				{key: "ADAPTER", state: workspace.WorkerRunning, origin: "desk"},
			},
			want: []workerView{
				{Key: "hermod-" + convA, Kind: KindConversation, Origin: "laptop", Conversation: convA},
				{Key: "ADAPTER", Kind: KindAdapter, Origin: "desk", Chats: []string{convB}},
			},
		},
		{
			name: "an agent that cannot be asked still tells the kinds",
			workers: []put{
				{key: "hermod-" + convA, state: workspace.WorkerExited},
				{key: "ADAPTER", state: workspace.WorkerRunning},
			},
			queryFails: true,
			want: []workerView{
				{Key: "hermod-" + convA, Kind: KindConversation},
				{Key: "ADAPTER", Kind: KindAdapter},
			},
			wantAgent: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFake()
			f.convs, f.queryFails = convs, tc.queryFails
			local := testLocal(t)
			ws, err := workspace.Open(ctx, f.remote(), local, project, workspace.Worktree{}, unbounded,
				workspace.WithoutRelays(func(err error) { t.Fatal(err) }))
			if err != nil {
				t.Fatal(err)
			}
			adapter, err := ws.AdapterKey()
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range tc.workers {
				key := p.key
				if key == "ADAPTER" {
					key = adapter.String()
				}
				tags := map[string]string{"hermod-workspace": ws.Name()}
				if p.origin != "" {
					tags["hermod-origin"] = p.origin
				}
				f.workers.Put(key, workertest.Worker{State: p.state, Tags: tags, Files: p.files})
			}
			r, err := Status(ctx, fakeAgent{f: f},
				WithRemote(f.remote()), WithLocal(local), WithDir(project, workspace.Worktree{}))
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			var got []workerView
			for _, w := range r.Workers {
				v := workerView{Key: w.Key.String(), Kind: w.Kind, Origin: w.Origin, HookPort: w.HookPort}
				if v.Key == adapter.String() {
					v.Key = "ADAPTER"
				}
				if w.Conversation != nil {
					v.Conversation = w.Conversation.ID
				}
				for _, c := range w.Chats {
					v.Chats = append(v.Chats, c.ID)
				}
				got = append(got, v)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("workers\n%+v\nwant\n%+v", got, tc.want)
			}
			if (r.Agent != nil) != tc.wantAgent {
				t.Errorf("agent error %v, want one: %v", r.Agent, tc.wantAgent)
			}
			if got := f.changes(); len(got) != 0 {
				t.Errorf("changes %q, want none", got)
			}
		})
	}
}

// TestStatusFails checks that relays or workers that cannot be read fail the
// status rather than show an empty workspace.
func TestStatusFails(t *testing.T) {
	cases := []struct {
		name        string
		syncsFail   bool
		workersFail bool
	}{
		{name: "the relays cannot be read", syncsFail: true},
		{name: "the workers cannot be read", workersFail: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.syncs.ListFails, f.workers.Fails = tc.syncsFail, tc.workersFail
			_, err := Status(context.Background(), fakeAgent{f: f},
				WithRemote(f.remote()), WithLocal(testLocal(t)), WithDir("/home/me/dev/api", workspace.Worktree{}))
			if err == nil {
				t.Error("Status succeeded, want an error")
			}
		})
	}
}
