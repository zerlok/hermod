package session

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/loglines"
)

// TestProjectLog checks that a session logs to its project's log, asked for by
// its workspace's name, once it has opened the workspace, and that nothing it
// logs from then on reaches the log it started with.
func TestProjectLog(t *testing.T) {
	const project = "hermod-prod-x"
	cases := []struct {
		name string
		call func(ctx context.Context, f *fake, req AttachRequest) error
		// wantAsked are the workspaces whose logs were asked for.
		wantAsked []string
		// wantProject is a text the project's log holds; "" for none.
		wantProject string
	}{
		{
			name: "an attach",
			call: func(ctx context.Context, f *fake, req AttachRequest) error {
				f.put("edit", workspace.WorkerRunning, nil)
				req.Args, req.Name = []string{"vim"}, "edit"
				req.Streams = workspace.Streams{In: strings.NewReader("")}
				return Attach(ctx, req)
			},
			wantAsked: []string{project}, wantProject: "worker edit: attach",
		},
		{
			name: "a server",
			call: func(ctx context.Context, f *fake, req AttachRequest) error {
				req.Streams = workspace.Streams{In: strings.NewReader(""), Out: io.Discard}
				return Serve(ctx, Server{Process: fakeAgent{f: f}.Adapter}, req)
			},
			wantAsked: []string{project}, wantProject: "server hermod-acp-prod-x: start",
		},
		{
			name: "a run once",
			call: func(ctx context.Context, f *fake, req AttachRequest) error {
				req.Args = []string{"claude", "--version"}
				return Run(ctx, req)
			},
			wantAsked: []string{project},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.syncs.Put(relay.Sync{Name: project, Roots: relay.Roots{Local: api, Host: testHost, Remote: apiR},
				Labels: map[string]string{"hermod-remote": testHost, "hermod-workspace": project}})
			var general, projects bytes.Buffer
			var asked []string
			err := tc.call(context.Background(), f, AttachRequest{
				Remote: f.remote(), Local: testLocal(t), Dir: api, Teardown: unbounded,
				Log: slog.New(loglines.Plain(&general, slog.LevelDebug)),
				ProjectLog: func(ws string) *slog.Logger {
					asked = append(asked, ws)
					return slog.New(loglines.Plain(&projects, slog.LevelDebug))
				},
			})
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			if !reflect.DeepEqual(asked, tc.wantAsked) {
				t.Errorf("asked for the logs of %q, want %q", asked, tc.wantAsked)
			}
			if !strings.Contains(projects.String(), tc.wantProject) {
				t.Errorf("project's log %q, want it to hold %q", projects.String(), tc.wantProject)
			}
			if general.Len() != 0 {
				t.Errorf("first log %q, want nothing once the project is known", general.String())
			}
		})
	}
}
