package cmd

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/domain/agent"
	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
)

// statusView is what a status's request resolved.
type statusView struct {
	remote, remoteHome string
	dir                string
	tree               workspace.Worktree
	origin, locks      string
	holder             int
	plan               string // the stream a dry run's plan goes to; "" when commands run
}

var statusBase = statusView{
	remote: "prod-box", remoteHome: testRemoteHome, dir: testCwd,
	origin: testHostname, locks: testHome + "/.cache/hermod/lease", holder: testPID,
}

func statusWith(change func(v *statusView)) statusView {
	v := statusBase
	change(&v)
	return v
}

// TestStatusResolves checks the request `status` hands the core: the remote
// and the directory as an attach takes them, the linked worktree the
// directory lies in, and the plan of a dry run on stderr, since stdout is the
// report.
func TestStatusResolves(t *testing.T) {
	cases := []struct {
		name string
		argv string
		env  vars
		git  map[string]string
		want statusView
	}{
		{name: "the remote as an argument", argv: "hermod status prod-box", want: statusBase},
		{name: "the remote from the environment", argv: "hermod status", env: vars{envRemote: "prod-box"}, want: statusBase},
		{name: "an argument wins over the environment", argv: "hermod status prod-box", env: vars{envRemote: "other"}, want: statusBase},
		{name: "a directory", argv: "hermod status prod-box -C ~/work", want: statusWith(func(v *statusView) { v.dir = "/home/me/work" })},
		{name: "a relative directory", argv: "hermod status prod-box -C ../web", want: statusWith(func(v *statusView) { v.dir = "/home/me/dev/web" })},
		{name: "as JSON", argv: "hermod status prod-box --json", want: statusBase},
		{name: "a dry run", argv: "hermod status prod-box -n", want: statusWith(func(v *statusView) { v.plan = "stderr" })},
		{
			name: "a linked worktree",
			argv: "hermod status prod-box",
			git: map[string]string{
				gitRevParse:  "/home/me/src/api/.git/worktrees/api\n/home/me/src/api/.git\n/home/me/dev/api\n",
				gitWorktrees: "worktree /home/me/src/api\nHEAD abc\nbranch refs/heads/main\n\nworktree /home/me/dev/api\n",
			},
			want: statusWith(func(v *statusView) { v.tree = workspace.Worktree{Main: "/home/me/src/api", Root: "/home/me/dev/api"} }),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: tc.env, answers: tc.git})
			if err := execute(context.Background(), a, strings.Fields(tc.argv)); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if len(r.statuses) != 1 || r.called() != 1 {
				t.Fatalf("handed %d statuses and %d requests in all, want one status", len(r.statuses), r.called())
			}
			req := r.statuses[0]
			got := statusView{
				remote: req.Remote.Host, remoteHome: req.Remote.Home, dir: req.Dir, tree: req.Tree,
				origin: req.Local.Origin, locks: req.Local.Locks, holder: req.Local.Holder.PID,
			}
			if plan, dry := r.planOf(req.Remote); dry {
				got.plan = r.streamName(plan)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("request\n%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}

// sampleReport is a workspace attached from a terminal, with a chat adapter.
func sampleReport() session.Report {
	attach := workspace.Holder{PID: 4242, Command: []string{"hermod", "attach", "prod-box"}}
	acp := workspace.Holder{PID: 5151, Command: []string{"hermod", "air", "acp", "claude", "prod-box"}}
	mustKey := func(s string) workspace.Key {
		k, err := workspace.NewKey(s)
		if err != nil {
			panic(err)
		}
		return k
	}
	return session.Report{
		Remote: "prod-box",
		Dir:    "/home/me/dev/api",
		Workspace: workspace.Inspection{
			Name:  "hermod-api-1a2b3c4d",
			Root:  pathmap.Place{Local: "/home/me/dev/api", Remote: "/home/u/dev/api"},
			State: workspace.Attached,
			FS: []workspace.FSRelay{
				{
					Listed: relay.Listed{
						Name: "hermod-api-1a2b3c4d", State: relay.Connected,
						Roots:  relay.Roots{Local: "/home/me/dev/api", Host: "prod-box", Remote: "/home/u/dev/api"},
						Health: relay.Health{Status: "watching", Connected: true, Conflicts: 2},
					},
					Project: true, Holders: []workspace.Holder{attach, acp},
				},
				{
					Listed: relay.Listed{
						Name: "hermod-claude-9f8e7d6c", State: relay.Disconnected, Paused: true,
						Roots:  relay.Roots{Local: "/home/me/.claude", Host: "prod-box", Remote: "/home/u/.claude"},
						Health: relay.Health{Status: "disconnected", Error: "connection lost"},
					},
				},
			},
			Nets: []workspace.NetRelay{{Port: 20001, Holders: []workspace.Holder{attach}}, {Port: 9000, Holders: []workspace.Holder{attach}}},
		},
		Workers: []session.WorkerReport{
			{
				InspectedWorker: workspace.InspectedWorker{
					Key: mustKey("hermod-0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e"), State: workspace.WorkerRunning,
					Origin: "laptop", Holders: []workspace.Holder{attach},
				},
				Kind:         session.KindConversation,
				Conversation: &agent.Conversation{ID: "0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e", State: agent.Running, Title: "fix the build"},
				HookPort:     20001,
			},
			{
				InspectedWorker: workspace.InspectedWorker{Key: mustKey("hermod-acp-api-1a2b3c4d"), State: workspace.WorkerRunning},
				Kind:            session.KindAdapter,
				Chats: []agent.Conversation{{
					ID: "1c8f6a4d-3b52-4d9f-8e7a-2f3b4c5d6e7f", State: agent.Running,
					Updated: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
				}},
			},
			{
				InspectedWorker: workspace.InspectedWorker{Key: mustKey("dev-api"), State: workspace.WorkerExited, Origin: "desk"},
				Kind:            session.KindCommand,
			},
		},
		Agent: errors.New("claude: command not found"),
	}
}

const sampleText = `Workspace hermod-api-1a2b3c4d on prod-box: attached
  /home/me/dev/api -> prod-box:/home/u/dev/api

FS relays (2)
  hermod-api-1a2b3c4d  project  connected (watching, 2 conflicts)
    /home/me/dev/api -> /home/u/dev/api
    leased by 4242: hermod attach prod-box
    leased by 5151: hermod air acp claude prod-box
  hermod-claude-9f8e7d6c  directory  disconnected (paused, last error: connection lost)
    /home/me/.claude -> /home/u/.claude
    leased by no process

Net relays (2)
  port 20001  hooks of hermod-0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e
    leased by 4242: hermod attach prod-box
  port 9000  -R
    leased by 4242: hermod attach prod-box

Workers (3)
  hermod-0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e  conversation  running  from laptop
    conversation 0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e  running  "fix the build"
    joined by 4242: hermod attach prod-box
  hermod-acp-api-1a2b3c4d  adapter  running  from an unnamed machine
    chat 1c8f6a4d-3b52-4d9f-8e7a-2f3b4c5d6e7f  running
    joined by no process
  dev-api  command  exited  from desk
    joined by no process

The agent could not say which conversations run: claude: command not found
`

const sampleJSON = `{
  "remote": "prod-box",
  "directory": "/home/me/dev/api",
  "workspace": "hermod-api-1a2b3c4d",
  "state": "attached",
  "root": {
    "local": "/home/me/dev/api",
    "remote": "/home/u/dev/api"
  },
  "fsRelays": [
    {
      "name": "hermod-api-1a2b3c4d",
      "project": true,
      "ends": {
        "local": "/home/me/dev/api",
        "remote": "/home/u/dev/api"
      },
      "state": "connected",
      "paused": false,
      "status": "watching",
      "connected": true,
      "conflicts": 2,
      "holders": [
        {
          "pid": 4242,
          "command": [
            "hermod",
            "attach",
            "prod-box"
          ]
        },
        {
          "pid": 5151,
          "command": [
            "hermod",
            "air",
            "acp",
            "claude",
            "prod-box"
          ]
        }
      ]
    },
    {
      "name": "hermod-claude-9f8e7d6c",
      "project": false,
      "ends": {
        "local": "/home/me/.claude",
        "remote": "/home/u/.claude"
      },
      "state": "disconnected",
      "paused": true,
      "status": "disconnected",
      "connected": false,
      "conflicts": 0,
      "lastError": "connection lost",
      "holders": []
    }
  ],
  "netRelays": [
    {
      "port": 20001,
      "hooksOf": "hermod-0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e",
      "holders": [
        {
          "pid": 4242,
          "command": [
            "hermod",
            "attach",
            "prod-box"
          ]
        }
      ]
    },
    {
      "port": 9000,
      "holders": [
        {
          "pid": 4242,
          "command": [
            "hermod",
            "attach",
            "prod-box"
          ]
        }
      ]
    }
  ],
  "workers": [
    {
      "key": "hermod-0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e",
      "kind": "conversation",
      "state": "running",
      "origin": "laptop",
      "conversation": {
        "id": "0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e",
        "state": "running",
        "title": "fix the build"
      },
      "hookPort": 20001,
      "holders": [
        {
          "pid": 4242,
          "command": [
            "hermod",
            "attach",
            "prod-box"
          ]
        }
      ]
    },
    {
      "key": "hermod-acp-api-1a2b3c4d",
      "kind": "adapter",
      "state": "running",
      "chats": [
        {
          "id": "1c8f6a4d-3b52-4d9f-8e7a-2f3b4c5d6e7f",
          "state": "running",
          "updated": "2026-12-01T10:00:00Z"
        }
      ],
      "holders": []
    },
    {
      "key": "dev-api",
      "kind": "command",
      "state": "exited",
      "origin": "desk",
      "holders": []
    }
  ],
  "agentError": "claude: command not found"
}
`

const emptyText = `Workspace hermod-web-5e6f7a8b on prod-box: empty
  /home/me/dev/web -> prod-box:/home/u/dev/web

FS relays (0)

Net relays (0)

Workers (0)
`

const emptyJSON = `{
  "remote": "prod-box",
  "directory": "/home/me/dev/web",
  "workspace": "hermod-web-5e6f7a8b",
  "state": "empty",
  "root": {
    "local": "/home/me/dev/web",
    "remote": "/home/u/dev/web"
  },
  "fsRelays": [],
  "netRelays": [],
  "workers": []
}
`

func emptyReport() session.Report {
	return session.Report{
		Remote: "prod-box", Dir: "/home/me/dev/web",
		Workspace: workspace.Inspection{
			Name: "hermod-web-5e6f7a8b", State: workspace.Empty,
			Root: pathmap.Place{Local: "/home/me/dev/web", Remote: "/home/u/dev/web"},
		},
	}
}

// TestStatusOutput checks what `status` prints of a report, for a person
// and as JSON, on stdout alone.
func TestStatusOutput(t *testing.T) {
	cases := []struct {
		name   string
		argv   string
		report session.Report
		want   string
	}{
		{"every component, for a person", "hermod status prod-box", sampleReport(), sampleText},
		{"every component, as JSON", "hermod status prod-box --json", sampleReport(), sampleJSON},
		{"an empty workspace, for a person", "hermod status prod-box", emptyReport(), emptyText},
		{"an empty workspace, as JSON", "hermod status prod-box --json", emptyReport(), emptyJSON},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{report: tc.report})
			if err := execute(context.Background(), a, strings.Fields(tc.argv)); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if got := r.stdout.String(); got != tc.want {
				t.Errorf("stdout\n%s\nwant\n%s", got, tc.want)
			}
			if r.stderr.Len() != 0 {
				t.Errorf("stderr %q, want nothing", r.stderr.String())
			}
		})
	}
}
