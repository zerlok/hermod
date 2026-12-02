package cmd

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/zerlok/hermod/internal/adapters/logfile"
)

// TestResolveLogConfig checks where Hermod's own logs go, how large they grow
// and what they record, from the defaults and each variable, and that a value
// that cannot be read fails.
func TestResolveLogConfig(t *testing.T) {
	cases := []struct {
		name    string
		home    string
		env     vars
		want    logConfig
		wantErr string // "" for none
	}{
		{"defaults", testHome, nil,
			logConfig{dir: testHome + "/.cache/hermod/log", limits: logfile.Limits{MaxSize: 10 << 20, Keep: 3}, level: slog.LevelInfo}, ""},
		{"a cache home", testHome, vars{envCacheHome: "/xdg/cache"},
			logConfig{dir: "/xdg/cache/hermod/log", limits: logfile.Limits{MaxSize: 10 << 20, Keep: 3}, level: slog.LevelInfo}, ""},
		{"every variable", testHome, vars{envLogDir: "/var/log/hermod/", envLogMaxSize: "512KiB", envLogKeep: "0", envLogLevel: "debug"},
			logConfig{dir: "/var/log/hermod", limits: logfile.Limits{MaxSize: 512 << 10, Keep: 0}, level: slog.LevelDebug}, ""},
		{"a size in bytes", testHome, vars{envLogMaxSize: "4096"},
			logConfig{dir: testHome + "/.cache/hermod/log", limits: logfile.Limits{MaxSize: 4096, Keep: 3}, level: slog.LevelInfo}, ""},
		{"a size in GiB, a level in capitals", testHome, vars{envLogMaxSize: "1GiB", envLogLevel: "WARN"},
			logConfig{dir: testHome + "/.cache/hermod/log", limits: logfile.Limits{MaxSize: 1 << 30, Keep: 3}, level: slog.LevelWarn}, ""},
		{"blank variables", testHome, vars{envLogDir: " ", envLogMaxSize: "", envLogKeep: " ", envLogLevel: ""},
			logConfig{dir: testHome + "/.cache/hermod/log", limits: logfile.Limits{MaxSize: 10 << 20, Keep: 3}, level: slog.LevelInfo}, ""},
		{"no home", "", nil,
			logConfig{limits: logfile.Limits{MaxSize: 10 << 20, Keep: 3}, level: slog.LevelInfo}, ""},
		{"no home, a directory", "", vars{envLogDir: "/var/log/hermod"},
			logConfig{dir: "/var/log/hermod", limits: logfile.Limits{MaxSize: 10 << 20, Keep: 3}, level: slog.LevelInfo}, ""},
		{"a relative directory", testHome, vars{envLogDir: "logs"}, logConfig{}, envLogDir},
		{"no size", testHome, vars{envLogMaxSize: "0"}, logConfig{}, envLogMaxSize},
		{"a size in an unknown unit", testHome, vars{envLogMaxSize: "10MB"}, logConfig{}, envLogMaxSize},
		{"a negative count", testHome, vars{envLogKeep: "-1"}, logConfig{}, envLogKeep},
		{"an unknown level", testHome, vars{envLogLevel: "loud"}, logConfig{}, envLogLevel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveLogConfig(tc.home, tc.env.lookup)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("resolveLogConfig = %+v, %v, want an error naming %s", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("resolveLogConfig = %+v, %v, want %+v", got, err, tc.want)
			}
		})
	}
}

// TestProcessLogs checks what each command writes to Hermod's own logs: its
// start and end in the general log, what concerns a project in that
// project's log, every line naming the process, and nothing below the level
// asked for. A log that cannot be opened costs only itself, and a variable
// that cannot be read fails the command before it runs.
func TestProcessLogs(t *testing.T) {
	const say = "worker api: attach"
	dir := testHome + "/.cache/hermod/log/"
	general, project := dir+"hermod.log", dir+testWorkspace+".log"
	cases := []struct {
		name string
		argv string
		env  vars
		fail bool // Hermod's own logs cannot be opened
		// want are the texts each log holds, by path; wantNot those it does
		// not. A log named in neither is not opened.
		want    map[string][]string
		wantNot map[string][]string
		// wantStderr is a text stderr holds.
		wantStderr string
		wantErr    bool
		wantCalled int
	}{
		{
			name: "attach", argv: "hermod attach prod-box", env: nil,
			want: map[string][]string{
				general: {"msg=started", "msg=ended", "pid=4242", "command=attach"},
				project: {`msg="` + say + `"`, "pid=4242", "command=attach", "project=" + testWorkspace},
			},
			wantNot:    map[string][]string{general: {say}},
			wantStderr: say, wantCalled: 1,
		},
		{
			name: "the stand-in", argv: "claude --version", env: vars{envRemote: "prod-box"},
			want: map[string][]string{
				general: {"msg=started", "command=stand-in"},
				project: {`msg="` + say + `"`, "command=stand-in", "project=" + testWorkspace},
			},
			wantStderr: say, wantCalled: 1,
		},
		{
			name: "air acp", argv: "hermod air acp claude prod-box",
			want: map[string][]string{general: {"msg=started", `command="air acp"`, "msg=ended"}},
			// The fake proxy hands the core no chat, so no project is logged.
			wantCalled: 1,
		},
		{
			name: "air configure", argv: "hermod air configure claude prod-box",
			want:       map[string][]string{general: {"msg=started", `command="air configure"`, "wrote the Air agent", "msg=ended"}},
			wantCalled: 1,
		},
		{
			name: "a directory of its own", argv: "hermod attach prod-box", env: vars{envLogDir: "/var/log/hermod"},
			want: map[string][]string{
				"/var/log/hermod/hermod.log":                {"msg=started"},
				"/var/log/hermod/" + testWorkspace + ".log": {say},
			},
			wantStderr: say, wantCalled: 1,
		},
		{
			name: "warnings only", argv: "hermod attach prod-box", env: vars{envLogLevel: "warn"},
			want:       map[string][]string{general: nil, project: nil},
			wantNot:    map[string][]string{general: {"msg=started", "msg=ended"}, project: {say}},
			wantStderr: say, wantCalled: 1,
		},
		{
			name: "an error ends the command", argv: "hermod attach", env: nil,
			want:    map[string][]string{general: {"msg=started", "level=ERROR", "a remote host alias is required"}},
			wantErr: true,
		},
		{
			name: "logs that cannot be opened", argv: "hermod attach prod-box", fail: true,
			want: map[string][]string{}, wantStderr: "read-only file system", wantCalled: 1,
		},
		{
			name: "a variable that cannot be read", argv: "hermod attach prod-box", env: vars{envLogKeep: "many"},
			want: map[string][]string{}, wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: tc.env, terminal: true, projectSay: say, ownLogFails: tc.fail})
			err := execute(context.Background(), a, strings.Fields(tc.argv))
			if (err != nil) != tc.wantErr {
				t.Fatalf("execute: %v, want an error %v", err, tc.wantErr)
			}
			if r.called() != tc.wantCalled {
				t.Errorf("handed the core %d requests, want %d", r.called(), tc.wantCalled)
			}
			if len(r.rotating) != len(tc.want) {
				t.Errorf("opened logs %v, want %d", keys(r.rotating), len(tc.want))
			}
			for path, texts := range tc.want {
				l, ok := r.rotating[path]
				if !ok {
					t.Errorf("no log %s, opened %v", path, keys(r.rotating))
					continue
				}
				if !l.closed {
					t.Errorf("log %s left open", path)
				}
				for _, text := range texts {
					if !strings.Contains(l.String(), text) {
						t.Errorf("log %s %q, want it to hold %q", path, l.String(), text)
					}
				}
				for _, text := range tc.wantNot[path] {
					if strings.Contains(l.String(), text) {
						t.Errorf("log %s %q, want it without %q", path, l.String(), text)
					}
				}
			}
			if !strings.Contains(r.stderr.String(), tc.wantStderr) {
				t.Errorf("stderr %q, want it to hold %q", r.stderr.String(), tc.wantStderr)
			}
		})
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
