package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
)

// attachView is what an attach's request resolved, comparable in a table.
// A stream or the plan is named by the process's stream it is, "" for none.
type attachView struct {
	remote, remoteHome string
	dir, name          string
	args               []string
	forwards           []session.Forward
	origin, locks      string
	in, out, err       string
	plan               string
	strict             bool   // stops on a warning before joining the worker
	once               bool   // runs once, with no worker and no relay
	conversation       string // the conversation's ID, "" for none
}

// viewAttach is the n-th request the core was handed.
func viewAttach(n int, r *recorder) attachView {
	req := r.attached[n]
	v := attachView{
		remote: req.Remote.Host, remoteHome: req.Remote.Home,
		dir: req.Dir, name: req.Name, args: req.Args, forwards: req.Forwards, strict: req.Strict, once: r.once[n],
		origin: req.Local.Origin, locks: req.Local.Locks,
		in: r.streamName(req.Streams.In), out: r.streamName(req.Streams.Out), err: r.streamName(req.Streams.Err),
	}
	if plan, dry := r.planOf(req.Remote); dry {
		v.plan = r.streamName(plan)
	}
	if req.Conversation != nil {
		v.conversation = req.Conversation.ID
	}
	return v
}

var attachBase = attachView{
	remote: "prod-box", remoteHome: testRemoteHome,
	dir: testCwd, name: "dev-api",
	origin: testHostname, locks: testHome + "/.cache/hermod/lease",
	in: "stdin", out: "stdout", err: "stderr",
}

func attachWith(change func(v *attachView)) attachView {
	v := attachBase
	change(&v)
	return v
}

// TestAttachResolves runs every argument and variable of `attach`, and of the
// stand-in, which is `attach -- claude ARGS…` under another name, and checks
// the request each one hands the core.
func TestAttachResolves(t *testing.T) {
	cases := []struct {
		name     string
		argv     string // split on spaces; the first word is the program name
		env      vars
		terminal bool
		want     attachView
	}{
		{"the remote as an argument", "hermod attach prod-box", vars{}, true, attachBase},
		{"the remote from the environment", "hermod attach", vars{envRemote: "prod-box"}, true, attachBase},
		{"an argument wins over the environment", "hermod attach prod-box", vars{envRemote: "other"}, true, attachBase},
		{"a blank variable is unset", "hermod attach prod-box", vars{envRemote: " "}, true, attachBase},
		{"a worker's name", "hermod attach prod-box -s my-session", vars{}, true,
			attachWith(func(v *attachView) { v.name = "my-session" })},
		{"a directory", "hermod attach prod-box -C /home/me/work/web.v2", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/home/me/work/web.v2", "work-web-v2-7422e219" })},
		{"a directory whose dash is its own", "hermod attach prod-box -C /home/me/work/web-v2", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/home/me/work/web-v2", "work-web-v2" })},
		{"a directory of a key's characters", "hermod attach prod-box -C ~/a@b+c_d", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/home/me/a@b+c_d", "a@b+c_d" })},
		{"a directory starting with a dash", "hermod attach prod-box -C ~/-foo", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/home/me/-foo", "foo-9e796486" })},
		{"a directory under the home", "hermod attach prod-box -C ~/work", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/home/me/work", "work" })},
		{"a relative directory", "hermod attach prod-box -C ../web", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/home/me/dev/web", "dev-web" })},
		{"a directory outside the home", "hermod attach prod-box -C /opt/work/api", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/opt/work/api", "opt-work-api" })},
		{"the root directory", "hermod attach prod-box -C /", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/", "8a5edab2" })},
		{"a directory in another script", "hermod attach prod-box -C ~/проект", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/home/me/проект", "e5f78e8f" })},
		{"a directory partly in another script", "hermod attach prod-box -C ~/a-проект", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = "/home/me/a-проект", "a-f80b8c35" })},
		{"the home itself", "hermod attach prod-box -C ~", vars{}, true,
			attachWith(func(v *attachView) { v.dir, v.name = testHome, "me" })},
		{"a command", "hermod attach prod-box -- htop -d 5", vars{}, true,
			attachWith(func(v *attachView) { v.args = []string{"htop", "-d", "5"} })},
		{"a bare -- is the shell", "hermod attach prod-box --", vars{}, true, attachBase},
		{"a relay", "hermod attach prod-box -R 9000:8080", vars{}, true,
			attachWith(func(v *attachView) { v.forwards = []session.Forward{{RemotePort: 9000, LocalPort: 8080}} })},
		{"two relays", "hermod attach prod-box -R 9000:8080 -R 9001:8081", vars{}, true,
			attachWith(func(v *attachView) {
				v.forwards = []session.Forward{{RemotePort: 9000, LocalPort: 8080}, {RemotePort: 9001, LocalPort: 8081}}
			})},
		{"a relay between the highest ports", "hermod attach prod-box -R 65535:65535", vars{}, true,
			attachWith(func(v *attachView) { v.forwards = []session.Forward{{RemotePort: 65535, LocalPort: 65535}} })},
		{"a dry run", "hermod attach prod-box -n", vars{}, true,
			attachWith(func(v *attachView) { v.plan = "stdout" })},
		{"strict", "hermod attach prod-box --strict -R 9000:8080", vars{}, true,
			attachWith(func(v *attachView) {
				v.strict, v.forwards = true, []session.Forward{{RemotePort: 9000, LocalPort: 8080}}
			})},
		{"an origin", "hermod attach prod-box", vars{envOrigin: "work-laptop"}, true,
			attachWith(func(v *attachView) { v.origin = "work-laptop" })},
		{"an empty origin names none", "hermod attach prod-box", vars{envOrigin: ""}, true,
			attachWith(func(v *attachView) { v.origin = "" })},
		{"a runtime directory for the locks", "hermod attach prod-box", vars{envRuntimeDir: "/run/user/1000"}, true,
			attachWith(func(v *attachView) { v.locks = "/run/user/1000/hermod/lease" })},
		{"a cache home for the locks", "hermod attach prod-box", vars{envCacheHome: "/xdg/cache"}, true,
			attachWith(func(v *attachView) { v.locks = "/xdg/cache/hermod/lease" })},
		{"a relative cache home is ignored", "hermod attach prod-box", vars{envCacheHome: "cache"}, true, attachBase},
		{"hermod by its path", "/usr/local/bin/hermod attach prod-box -- claude --version", vars{}, true,
			attachWith(func(v *attachView) { v.args = []string{"claude", "--version"} })},

		{"started as claude", "claude --session-id 0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e", vars{envRemote: "prod-box"}, true,
			attachWith(func(v *attachView) {
				v.args = []string{"claude", "--session-id", "0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e"}
				v.conversation = "0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e"
			})},
		{"started by the link's path", "/home/me/.local/share/hermod/bin/claude auth status", vars{envRemote: "prod-box"}, false,
			attachWith(func(v *attachView) { v.args, v.once = []string{"claude", "auth", "status"}, true })},
		{"Hermod's flags stay Claude's", "claude -n", vars{envRemote: "prod-box"}, true,
			attachWith(func(v *attachView) { v.args = []string{"claude", "-n"} })},
		{"Hermod's strict stays Claude's", "claude --strict", vars{envRemote: "prod-box"}, true,
			attachWith(func(v *attachView) { v.args = []string{"claude", "--strict"} })},
		{"Hermod's command stays Claude's", "claude attach other-box", vars{envRemote: "prod-box"}, false,
			attachWith(func(v *attachView) { v.args, v.once = []string{"claude", "attach", "other-box"}, true })},
		{"a call that ends by itself, without a terminal", "claude --version", vars{envRemote: "prod-box"}, false,
			attachWith(func(v *attachView) { v.args, v.once = []string{"claude", "--version"}, true })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: tc.env, terminal: tc.terminal})
			if err := execute(context.Background(), a, strings.Fields(tc.argv)); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if len(r.attached) != 1 {
				t.Fatalf("attached %d times, want once", len(r.attached))
			}
			req := r.attached[0]
			if got := viewAttach(0, r); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("request\n%+v\nwant\n%+v", got, tc.want)
			}
			if req.IsHook == nil {
				t.Error("no hook test given")
			}
			if req.ReadFile == nil {
				t.Error("no reader of the caller's files given")
			}
		})
	}
}

// The git commands an attach reads the developer's facts with.
const (
	gitName      = "git config --get user.name"
	gitEmail     = "git config --get user.email"
	gitRevParse  = "git rev-parse --path-format=absolute --git-dir --git-common-dir --show-toplevel"
	gitWorktrees = "git worktree list --porcelain"
)

// TestAttachReadsGit checks that the developer's git identity and the linked
// worktree the directory lies in reach the request.
func TestAttachReadsGit(t *testing.T) {
	cases := []struct {
		name         string
		git          map[string]string
		wantIdentity session.Identity
		wantMain     string
		wantRoot     string
	}{
		{"no repository", nil, session.Identity{}, "", ""},
		{"an identity", map[string]string{gitName: "Ann\n", gitEmail: "ann@example.com\n"},
			session.Identity{Name: "Ann", Email: "ann@example.com"}, "", ""},
		{"a main working tree", map[string]string{
			gitRevParse: "/home/me/dev/api/.git\n/home/me/dev/api/.git\n/home/me/dev/api\n",
		}, session.Identity{}, "", ""},
		{"a linked worktree", map[string]string{
			gitRevParse:  "/home/me/src/api/.git/worktrees/api\n/home/me/src/api/.git\n/home/me/dev/api\n",
			gitWorktrees: "worktree /home/me/src/api\nHEAD abc\nbranch refs/heads/main\n\nworktree /home/me/dev/api\n",
		}, session.Identity{}, "/home/me/src/api", "/home/me/dev/api"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{answers: tc.git})
			if err := execute(context.Background(), a, strings.Fields("hermod attach prod-box")); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if len(r.attached) != 1 {
				t.Fatalf("attached %d times, want once", len(r.attached))
			}
			req := r.attached[0]
			if req.Identity != tc.wantIdentity || req.Tree.Main != tc.wantMain || req.Tree.Root != tc.wantRoot {
				t.Errorf("identity, main, root = %+v, %q, %q, want %+v, %q, %q",
					req.Identity, req.Tree.Main, req.Tree.Root, tc.wantIdentity, tc.wantMain, tc.wantRoot)
			}
		})
	}
}

// TestRefusesBeforeAnything checks that an invocation that cannot be
// resolved fails before it runs any command or hands anything to the core.
func TestRefusesBeforeAnything(t *testing.T) {
	cases := []struct {
		name     string
		argv     string
		env      vars
		terminal bool
		wantErr  string
	}{
		{"attach without a remote", "hermod attach", vars{}, true, envRemote},
		{"attach with a blank remote", "hermod attach", vars{envRemote: "  "}, true, envRemote},
		{"a remote read as an ssh option", "hermod attach", vars{envRemote: "-oProxyCommand=x"}, true, "starts with '-'"},
		{"a remote holding a quote", "hermod attach", vars{envRemote: "prod'box"}, true, "quote"},
		{"two remotes", "hermod attach prod-box dev-box", vars{}, true, "only one remote"},
		{"a relay without a local port", "hermod attach prod-box -R 9000", vars{}, true, "want REMOTE_PORT:LOCAL_PORT"},
		{"a relay from no port", "hermod attach prod-box -R http:8080", vars{}, true, "REMOTE_PORT a port number"},
		{"a relay from port zero", "hermod attach prod-box -R 0:8080", vars{}, true, "REMOTE_PORT a port number"},
		{"a relay to no port", "hermod attach prod-box -R 9000:http", vars{}, true, "LOCAL_PORT a port number"},
		{"a relay past the highest port", "hermod attach prod-box -R 9000:65536", vars{}, true, "LOCAL_PORT a port number"},
		{"a relay to an address", "hermod attach prod-box -R 9000:localhost:8080", vars{}, true, "LOCAL_PORT a port number"},
		{"the bare form", "hermod prod-box", vars{envRemote: "prod-box"}, true, "unknown command"},
		{"acp without a remote", "hermod air acp claude", vars{}, true, envRemote},
		{"acp for another agent", "hermod air acp codex prod-box", vars{}, true, "unknown agent"},
		{"acp without an agent", "hermod air acp", vars{envRemote: "prod-box"}, true, "name the agent"},
		{"configure without a remote", "hermod air configure claude", vars{}, true, envRemote},
		{"configure with two remotes", "hermod air configure claude a b", vars{}, true, "only one remote"},
		{"air without a subcommand", "hermod air", vars{}, true, "name a subcommand"},
		{"the stand-in without a remote", "claude --version", vars{}, true, envRemote},
		{"the stand-in's argument is no remote", "claude prod-box", vars{}, true, envRemote},
		{"the stand-in with a remote holding a newline", "claude --version", vars{envRemote: "prod\nbox"}, true, "control character"},
		{"a conversation without a terminal", "claude --session-id 0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e", vars{envRemote: "prod-box"}, false, "hermod air acp"},
		{"Claude's own session without a terminal", "claude", vars{envRemote: "prod-box"}, false, "hermod air acp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: tc.env, terminal: tc.terminal})
			err := execute(context.Background(), a, strings.Fields(tc.argv))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("execute: %v, want an error mentioning %q", err, tc.wantErr)
			}
			if r.called() != 0 || len(r.local.ran) != 0 || len(r.logs) != 0 {
				t.Errorf("handed in %d requests, ran %q and opened %d logs, want nothing", r.called(), r.local.ran, len(r.logs))
			}
		})
	}
}

// chatView is what an `air acp`'s request resolved.
type chatView struct {
	remote, remoteHome string
	origin, locks      string
}

// TestACPResolves checks the request `air acp` hands the core.
func TestACPResolves(t *testing.T) {
	base := chatView{remote: "prod-box", remoteHome: testRemoteHome, origin: testHostname, locks: testHome + "/.cache/hermod/lease"}
	cases := []struct {
		name string
		argv string
		env  vars
		want chatView
	}{
		{"the remote as an argument", "hermod air acp claude prod-box", vars{}, base},
		{"the remote from the environment", "hermod air acp claude", vars{envRemote: "prod-box"}, base},
		{"an argument wins over the environment", "hermod air acp claude prod-box", vars{envRemote: "other"}, base},
		{"an origin from the entry", "hermod air acp claude prod-box", vars{envOrigin: "work"}, chatView{
			remote: "prod-box", remoteHome: testRemoteHome, origin: "work", locks: base.locks,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: tc.env})
			if err := execute(context.Background(), a, strings.Fields(tc.argv)); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if len(r.chats) != 1 {
				t.Fatalf("served %d chats, want one", len(r.chats))
			}
			if req := r.chats[0]; req.Client.In == nil || req.Client.Out == nil || req.Agent == nil {
				t.Errorf("client in, out, agent = %v, %v, %v; want all given", req.Client.In != nil, req.Client.Out != nil, req.Agent != nil)
			}
			if len(r.servers) != 1 {
				t.Fatalf("built %d servers, want one", len(r.servers))
			}
			cfg := r.servers[0].cfg
			att := session.NewAttachRequest(cfg.Attach...)
			got := chatView{remote: att.Remote.Host, remoteHome: att.Remote.Home, origin: att.Local.Origin, locks: att.Local.Locks}
			if got != tc.want {
				t.Errorf("request %+v, want %+v", got, tc.want)
			}
			if cfg.ACP == nil || att.Teardown == nil || cfg.Identity == nil || cfg.MainWorktree == nil || cfg.Errors == nil {
				t.Errorf("registry, teardown, identity, worktree, errors = %v, %v, %v, %v, %v; want all given",
					cfg.ACP != nil, att.Teardown != nil, cfg.Identity != nil, cfg.MainWorktree != nil, cfg.Errors != nil)
			}
			if _, dry := r.planOf(att.Remote); dry {
				t.Error("a chat plans its commands, want them run")
			}
		})
	}
}

// configureView is what an `air configure`'s request resolved.
type configureView struct {
	remote, name, hermod, dataHome string
	chatArgs                       []string
	standIn                        string
	env                            map[string]string
	searchPath                     []string
	dryRun                         bool
}

// TestConfigureResolves checks the request `air configure` hands Air's
// adapter, and what it prints.
func TestConfigureResolves(t *testing.T) {
	base := configureView{
		remote: "prod-box", hermod: testHermod, dataHome: testHome + "/.local/share",
		chatArgs: []string{"air", "acp", "claude"}, standIn: "claude",
	}
	with := func(change func(v *configureView)) configureView {
		v := base
		change(&v)
		return v
	}
	cases := []struct {
		name       string
		argv       string
		env        vars
		want       configureView
		wantOutput []string
	}{
		{"the remote as an argument", "hermod air configure claude prod-box", vars{}, base,
			[]string{"written to " + testHome + "/.jetbrains/acp.json", envRemote + "=prod-box", "make install"}},
		{"the remote from the environment", "hermod air configure claude", vars{envRemote: "prod-box"}, base,
			[]string{"written to"}},
		{"an argument wins over the environment", "hermod air configure claude prod-box", vars{envRemote: "other"}, base,
			[]string{envRemote + "=prod-box"}},
		{"a name", "hermod air configure claude prod-box --name Prod", vars{}, with(func(v *configureView) { v.name = "Prod" }),
			[]string{`"Prod"`}},
		{"an origin", "hermod air configure claude prod-box --origin=work", vars{},
			with(func(v *configureView) { v.env = map[string]string{envOrigin: "work"} }), nil},
		{"an empty origin", "hermod air configure claude prod-box --origin=", vars{envOrigin: "home"},
			with(func(v *configureView) { v.env = map[string]string{envOrigin: ""} }), nil},
		{"an origin from the environment", "hermod air configure claude prod-box", vars{envOrigin: "home"},
			with(func(v *configureView) { v.env = map[string]string{envOrigin: "home"} }), nil},
		{"an empty origin from the environment", "hermod air configure claude prod-box", vars{envOrigin: ""},
			with(func(v *configureView) { v.env = map[string]string{envOrigin: ""} }), nil},
		{"a data home", "hermod air configure claude prod-box", vars{envDataHome: "/xdg/data"},
			with(func(v *configureView) { v.dataHome = "/xdg/data" }), nil},
		{"the search path", "hermod air configure claude prod-box", vars{envPath: "/usr/bin:/home/me/bin"},
			with(func(v *configureView) { v.searchPath = []string{"/usr/bin", "/home/me/bin"} }), nil},
		{"a dry run", "hermod air configure claude prod-box -n", vars{}, with(func(v *configureView) { v.dryRun = true }),
			[]string{"Dry run", `"command": "` + testHermod + `"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: tc.env})
			if err := execute(context.Background(), a, strings.Fields(tc.argv)); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if len(r.configured) != 1 {
				t.Fatalf("configured %d times, want once", len(r.configured))
			}
			req := r.configured[0]
			got := configureView{
				remote: req.Remote, name: req.Name, hermod: req.Hermod, dataHome: req.DataHome,
				chatArgs: req.ChatArgs, standIn: req.StandInName,
				env: varsMap(req.Env), searchPath: req.SearchPath, dryRun: req.DryRun,
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("request\n%+v\nwant\n%+v", got, tc.want)
			}
			if req.Home != testHome || req.RemoteVariable != envRemote {
				t.Errorf("home, remote variable = %q, %q, want %q, %q", req.Home, req.RemoteVariable, testHome, envRemote)
			}
			for _, want := range tc.wantOutput {
				if !strings.Contains(r.stdout.String(), want) {
					t.Errorf("output %q, want it to hold %q", r.stdout.String(), want)
				}
			}
			if len(r.local.ran) != 0 {
				t.Errorf("ran %q, want nothing", r.local.ran)
			}
		})
	}
}

// TestStandInOutput checks that the stand-in leaves stdout to Claude's
// caller, writing Hermod's own lines to stderr and to the log of the
// session, named after the conversation or the worker; that a log that
// cannot be opened costs only the log; and that a stderr whose reader has
// gone costs no line of the log and does not fail the run.
func TestStandInOutput(t *testing.T) {
	const say = "worker dev-api: attach"
	logs := testHome + "/.cache/hermod/air/"
	cases := []struct {
		name       string
		argv       string
		env        vars
		logFails   bool
		stderrGone bool
		wantLog    string // "" opens none
		wantStderr []string
	}{
		{"a conversation", "claude --resume 0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e", vars{envRemote: "prod-box"}, false, false,
			logs + "0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e.log", []string{say}},
		{"Claude's own session", "claude", vars{envRemote: "prod-box"}, false, false, logs + "dev-api.log", []string{say}},
		{"a cache home", "claude", vars{envRemote: "prod-box", envCacheHome: "/xdg/cache"}, false, false,
			"/xdg/cache/hermod/air/dev-api.log", []string{say}},
		{"a log that cannot be opened", "claude", vars{envRemote: "prod-box"}, true, false, "",
			[]string{say, "read-only file system"}},
		{"stderr gone", "claude", vars{envRemote: "prod-box"}, false, true, logs + "dev-api.log", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: tc.env, terminal: true, say: say, logFails: tc.logFails, stderrGone: tc.stderrGone})
			if err := execute(context.Background(), a, strings.Fields(tc.argv)); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if r.stdout.Len() != 0 {
				t.Errorf("stdout %q, want nothing of Hermod's", r.stdout.String())
			}
			for _, want := range tc.wantStderr {
				if !strings.Contains(r.stderr.String(), want) {
					t.Errorf("stderr %q, want it to hold %q", r.stderr.String(), want)
				}
			}
			if tc.wantLog == "" {
				if len(r.logs) != 0 {
					t.Errorf("opened logs %v, want none", r.logs)
				}
				return
			}
			l, ok := r.logs[tc.wantLog]
			if !ok || len(r.logs) != 1 {
				t.Fatalf("opened logs %v, want only %s", r.logs, tc.wantLog)
			}
			if !strings.Contains(l.String(), say) || !l.closed {
				t.Errorf("log %q, closed %v, want it to hold %q and be closed", l.String(), l.closed, say)
			}
		})
	}
}

// TestSessionLogNeverFails checks that a write to the stand-in's own output
// succeeds whether or not its log opened and its stderr still has a reader,
// so a closed terminal fails none of the commands that print there.
func TestSessionLogNeverFails(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		logFails   bool
		stderrGone bool
	}{
		{"a log and a stderr", "Pausing the session\n", false, false},
		{"a log and no stderr", "Pausing the session\n", false, true},
		{"no log and a stderr", "Pausing the session\n", true, false},
		{"no log and no stderr", "Pausing the session\n", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newApp(t, setup{logFails: tc.logFails, stderrGone: tc.stderrGone})
			own, finish := a.sessionLog(testHome + "/.cache/hermod/air/dev-api.log")
			defer finish(nil)
			if n, err := io.WriteString(own, tc.line); err != nil || n != len(tc.line) {
				t.Errorf("wrote %d of %d bytes, error %v, want all with none", n, len(tc.line), err)
			}
		})
	}
}

// TestMutagenOutput checks where each command has the FS relays write
// Mutagen's output: the stand-in to stderr and its log, and never to stdout,
// which may be its caller's to read; attach leaves it to the core.
func TestMutagenOutput(t *testing.T) {
	const printed = "Flushed the session"
	logName := testHome + "/.cache/hermod/air/dev-api.log"
	cases := []struct {
		name       string
		argv       string
		wantStderr bool
		wantLog    bool
	}{
		{"the stand-in", "claude", true, true},
		{"attach", "hermod attach prod-box", false, false},
		{"attach's dry run", "hermod attach -n prod-box", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: vars{envRemote: "prod-box"}, terminal: true, mutagenSays: printed})
			if err := execute(context.Background(), a, strings.Fields(tc.argv)); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if r.stdout.Len() != 0 {
				t.Errorf("stdout %q, want nothing", r.stdout.String())
			}
			if got := strings.Contains(r.stderr.String(), printed); got != tc.wantStderr {
				t.Errorf("stderr %q holds the output: %v, want %v", r.stderr.String(), got, tc.wantStderr)
			}
			l := r.logs[logName]
			if got := l != nil && strings.Contains(l.String(), printed); got != tc.wantLog {
				t.Errorf("log %v holds the output: %v, want %v", r.logs, got, tc.wantLog)
			}
		})
	}
}

// TestReadRemote checks the read of the remote's home. A row with a remote
// environment runs the command readRemote sends under a real sh, so its
// quoting is checked as well as the parsing of its answer.
func TestReadRemote(t *testing.T) {
	cases := []struct {
		name      string
		out       string
		err       error
		remoteEnv envs.Vars // none answers out
		wantHome  string
		wantErr   bool
	}{
		{"an answer", "/home/u\n", nil, envs.Vars{}, "/home/u", false},
		{"after a profile's own lines", "Welcome!\n/home/u\n", nil, envs.Vars{}, "/home/u", false},
		{"a relative home", "u\n", nil, envs.Vars{}, "", true},
		{"no answer", "", nil, envs.Vars{}, "", true},
		{"ssh fails", "", errors.New("exit status 255"), envs.Vars{}, "", true},
		{"the command", "", nil, envs.New(envs.VarPlain("SHELL", "/bin/sh"), envs.VarPlain("HOME", "/nonexistent/u")), "/nonexistent/u", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{})
			r.local.remoteOut, r.local.remoteErr, r.local.remoteEnv = tc.out, tc.err, tc.remoteEnv
			remote, err := a.readRemote(context.Background(), "prod-box", r.local, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("readRemote: %v, want error %v", err, tc.wantErr)
			}
			if remote.Home != tc.wantHome {
				t.Errorf("home = %q, want %q", remote.Home, tc.wantHome)
			}
		})
	}
}

// TestAdapterLog checks where `air acp` logs an adapter's stderr: a
// timestamped log named by the adapter's key, closed with it.
func TestAdapterLog(t *testing.T) {
	cases := []struct {
		name     string
		env      vars
		key      string
		logFails bool
		wantLog  string // "" opens none
	}{
		{"by the key", vars{}, "hermod-acp-api", false, testHome + "/.cache/hermod/air/hermod-acp-api.log"},
		{"under a cache home", vars{envCacheHome: "/xdg/cache"}, "hermod-acp-api", false, "/xdg/cache/hermod/air/hermod-acp-api.log"},
		{"a log that cannot be opened", vars{}, "hermod-acp-api", true, ""},
	}
	const line = "adapter: bad request\n"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: tc.env, logFails: tc.logFails})
			key, err := workspace.NewKey(tc.key)
			if err != nil {
				t.Fatal(err)
			}
			w, err := a.adapterLog(testHome)(key)
			if (err != nil) != (tc.wantLog == "") {
				t.Fatalf("open: %v, want a log %q", err, tc.wantLog)
			}
			if tc.wantLog == "" {
				if len(r.logs) != 0 {
					t.Errorf("opened logs %v, want none", r.logs)
				}
				return
			}
			if _, err := io.WriteString(w, line); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			l, ok := r.logs[tc.wantLog]
			if !ok || len(r.logs) != 1 {
				t.Fatalf("opened logs %v, want only %s", r.logs, tc.wantLog)
			}
			if got := l.String(); !strings.HasSuffix(got, " "+line) || got == line || !l.closed {
				t.Errorf("log %q, closed %v, want %q timestamped and closed", got, l.closed, line)
			}
		})
	}
}

func TestExitCode(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantCode   int
		wantStderr string
	}{
		{"success", nil, 0, ""},
		{"the program's code passed on silently", session.ExitStatus(3), 3, ""},
		{"a wrapped program's code", fmt.Errorf("run: %w", session.ExitStatus(127)), 127, ""},
		{"Hermod's own failure", errors.New("open workspace: boom"), 1, "hermod: open workspace: boom\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr strings.Builder
			if got := exitCode(tc.err, &stderr); got != tc.wantCode || stderr.String() != tc.wantStderr {
				t.Errorf("exitCode = %d, %q, want %d, %q", got, stderr.String(), tc.wantCode, tc.wantStderr)
			}
		})
	}
}

func TestOpenLogIsPrivate(t *testing.T) {
	cases := []struct {
		name     string
		under    string // the log's place under a temporary directory
		wantMode os.FileMode
	}{
		{"in a directory that exists", "a.log", 0o600},
		{"in directories it makes", "hermod/air/a.log", 0o600},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := filepath.Join(t.TempDir(), tc.under)
			f, err := openLog(name)
			if err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
			info, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != tc.wantMode {
				t.Errorf("mode %o, want %o", got, tc.wantMode)
			}
		})
	}
}

func TestTimestamped(t *testing.T) {
	at := time.Date(2026, 11, 24, 9, 30, 0, 0, time.UTC)
	cases := []struct {
		name   string
		writes []string
		want   string
	}{
		{"one line", []string{"a\n"}, "2026/11/24 09:30:00 a\n"},
		{"a line in two writes", []string{"a", "b\n"}, "2026/11/24 09:30:00 ab\n"},
		{"two lines in one write", []string{"a\nb\n"}, "2026/11/24 09:30:00 a\n2026/11/24 09:30:00 b\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			w := &timestamped{w: &b, now: func() time.Time { return at }}
			for _, s := range tc.writes {
				if _, err := w.Write([]byte(s)); err != nil {
					t.Fatal(err)
				}
			}
			if b.String() != tc.want {
				t.Errorf("log %q, want %q", b.String(), tc.want)
			}
		})
	}
}

func TestIsTerminal(t *testing.T) {
	// A pty's master side answers for its terminal, so it stands for one
	// without a controlling terminal; a system without ptys skips its row.
	ptmx, ptmxErr := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if ptmxErr == nil {
		defer ptmx.Close()
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipeR.Close()
	defer pipeW.Close()
	cases := []struct {
		name string
		f    *os.File
		want bool
	}{
		{"a terminal", ptmx, true},
		{"a character device that is no terminal", devNull, false},
		{"a pipe", pipeR, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.f == nil {
				t.Skipf("no pty: %v", ptmxErr)
			}
			if got := isTerminal(tc.f); got != tc.want {
				t.Errorf("isTerminal = %v, want %v", got, tc.want)
			}
		})
	}
}

// fakeAttrs is a terminal's attributes as keepTerminal reads and sets them.
type fakeAttrs struct {
	now     syscall.Termios
	gone    bool // reading the attributes fails, as with no terminal
	setting []syscall.Termios
}

func (f *fakeAttrs) get() (syscall.Termios, error) {
	if f.gone {
		return syscall.Termios{}, syscall.ENOTTY
	}
	return f.now, nil
}

func (f *fakeAttrs) set(attrs syscall.Termios) error {
	f.setting = append(f.setting, attrs)
	f.now = attrs
	return nil
}

// TestKeepTerminal checks that the attributes a terminal had are put back
// once something changed them, and that nothing is set otherwise.
func TestKeepTerminal(t *testing.T) {
	cooked := syscall.Termios{Lflag: syscall.ICANON | syscall.ECHO}
	raw := syscall.Termios{}
	cases := []struct {
		name        string
		before      syscall.Termios
		goneBefore  bool // no terminal when kept
		after       syscall.Termios
		goneAfter   bool // no terminal when restored, as after a hangup
		wantSetting []syscall.Termios
		wantFinal   syscall.Termios
	}{
		{"raw mode left behind is put back", cooked, false, raw, false, []syscall.Termios{cooked}, cooked},
		{"unchanged attributes are not set", cooked, false, cooked, false, nil, cooked},
		{"no terminal has nothing to keep", cooked, true, raw, false, nil, raw},
		{"a terminal gone is not restored", cooked, false, raw, true, nil, raw},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attrs := &fakeAttrs{now: tc.before, gone: tc.goneBefore}
			restore := keepTerminal(attrs)
			attrs.now, attrs.gone = tc.after, tc.goneAfter
			restore()
			if !reflect.DeepEqual(attrs.setting, tc.wantSetting) {
				t.Errorf("set %+v, want %+v", attrs.setting, tc.wantSetting)
			}
			if attrs.now != tc.wantFinal {
				t.Errorf("attributes %+v, want %+v", attrs.now, tc.wantFinal)
			}
		})
	}
}

// TestFileAttrs checks that a terminal's attributes, once set, read back as
// set, on a pty's master side, which stands for its terminal.
func TestFileAttrs(t *testing.T) {
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	defer ptmx.Close()
	cases := []struct {
		name   string
		change func(*syscall.Termios)
	}{
		{"raw mode", func(a *syscall.Termios) { a.Lflag &^= syscall.ICANON | syscall.ECHO }},
		{"no change", func(*syscall.Termios) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attrs := fileAttrs{ptmx}
			want, err := attrs.get()
			if err != nil {
				t.Fatal(err)
			}
			tc.change(&want)
			if err := attrs.set(want); err != nil {
				t.Fatal(err)
			}
			got, err := attrs.get()
			if err != nil {
				t.Fatal(err)
			}
			if got.Lflag != want.Lflag {
				t.Errorf("Lflag = %#x, want %#x", got.Lflag, want.Lflag)
			}
		})
	}
}

// TestReadOnce checks that every read of a file gets its first answer, for a
// file that gives its bytes to one read only, such as a pipe, and for one that
// fails.
func TestReadOnce(t *testing.T) {
	errRead := errors.New("no such file")
	cases := []struct {
		name      string
		first     []byte // the file's bytes on its first read; later reads get none
		firstErr  error
		reads     int
		want      []byte
		wantErr   error
		wantCalls int
	}{
		{"a file read once however often it is asked for", []byte(`{"hooks":{}}`), nil, 3, []byte(`{"hooks":{}}`), nil, 1},
		{"a failed read kept", nil, errRead, 2, nil, errRead, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			read := readOnce(func(string) ([]byte, error) {
				calls++
				if calls > 1 {
					return nil, nil
				}
				return tc.first, tc.firstErr
			})
			for i := range tc.reads {
				got, err := read("/dev/fd/63")
				if !errors.Is(err, tc.wantErr) || !bytes.Equal(got, tc.want) {
					t.Errorf("read %d = %q, %v, want %q, %v", i+1, got, err, tc.want, tc.wantErr)
				}
			}
			if calls != tc.wantCalls {
				t.Errorf("read the file %d times, want %d", calls, tc.wantCalls)
			}
		})
	}
}

// TestAgentWiring checks which workstation each agent a command hands the
// core asks: the agent that answers for the remote reaches it over ssh, and
// the local one runs on this workstation. A conversation's transcripts are
// asked of both, this workstation's first.
func TestAgentWiring(t *testing.T) {
	const remote, local = "prod-box", "local"
	const uuid = "0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e"
	ctx := context.Background()
	conversation := func(r *recorder) { _, _ = r.attached[0].Conversation.Agent.Lookup(ctx, uuid) }
	// The transcripts are asked of the remote only once this workstation's
	// Claude names its config directory, so the first ask primes its answer.
	transcripts := func(r *recorder) {
		place := r.attached[0].Places[0]
		_, _ = place(ctx, testCwd, pathmap.Map{})
		r.local.answers = map[string]string{r.local.ran[len(r.local.ran)-1]: "conversations:\n" + testHome + "/.claude\n"}
		_, _ = place(ctx, testCwd, pathmap.Map{})
	}
	chatAgent := func(r *recorder) { _, _ = r.servers[0].agent.Lookup(ctx, uuid) }
	cases := []struct {
		name string
		argv string
		ask  func(r *recorder)
		want []string // the workstation of each command asked, in order
	}{
		{"the stand-in's conversation", "claude --session-id " + uuid, conversation, []string{remote}},
		{"the stand-in's transcripts", "claude --session-id " + uuid, transcripts, []string{local, local, remote}},
		{"the chat's agent", "hermod air acp claude prod-box", chatAgent, []string{remote}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: vars{envRemote: remote}, terminal: true})
			if err := execute(ctx, a, strings.Fields(tc.argv)); err != nil {
				t.Fatalf("execute: %v", err)
			}
			before := len(r.local.ran)
			tc.ask(r)
			var got []string
			for _, ran := range r.local.ran[before:] {
				at := local
				if words := strings.Fields(ran); len(words) > 1 && words[0] == "ssh" && slices.Contains(words, remote) {
					at = remote
				}
				got = append(got, at)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("asked %q by %q, want %q", got, r.local.ran[before:], tc.want)
			}
		})
	}
}

// TestHookWiring checks that attach hands the core Air's hook test.
func TestHookWiring(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want bool
	}{
		{"Air's endpoint", "http://127.0.0.1:63342/air/hooks/claude", true},
		{"another loopback endpoint", "http://127.0.0.1:8080/hooks", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{})
			if err := execute(context.Background(), a, strings.Fields("hermod attach prod-box")); err != nil {
				t.Fatalf("execute: %v", err)
			}
			u, err := url.Parse(tc.url)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.attached[0].IsHook(u); got != tc.want {
				t.Errorf("IsHook(%s) = %v, want %v", tc.url, got, tc.want)
			}
		})
	}
}

// TestChatRegistry checks that the chat's client connection reads stdin and
// answers on stdout with ACP's methods and Air's: Air's own messages arrive
// by what they mean, and a method neither registers never reaches the core, a
// request being answered with method not found and a notification only
// logged.
func TestChatRegistry(t *testing.T) {
	cases := []struct {
		name    string
		line    string
		want    []proxy.Kind
		wantOut string
		wantLog string
	}{
		{
			name: "Air's close of a tab",
			line: `{"jsonrpc":"2.0","id":1,"method":"session/close","params":{"sessionId":"s1"}}`,
			want: []proxy.Kind{proxy.Suspend},
		},
		{
			name: "Air's archive",
			line: `{"jsonrpc":"2.0","id":1,"method":"_session/archive","params":{"sessionId":"s1"}}`,
			want: []proxy.Kind{proxy.Close},
		},
		{
			name: "a standard message",
			line: `{"jsonrpc":"2.0","id":1,"method":"session/list","params":{"cwd":"/home/me/dev/api"}}`,
			want: []proxy.Kind{proxy.List},
		},
		{
			name:    "a request of an unknown method",
			line:    `{"jsonrpc":"2.0","id":1,"method":"_other/thing","params":{}}`,
			wantOut: `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method not found: no request \"_other/thing\" from the client"}}` + "\n",
			wantLog: `acp: dropped a message from the client: method not found: no request "_other/thing" from the client` + "\n",
		},
		{
			name:    "a notification of an unknown method",
			line:    `{"jsonrpc":"2.0","method":"_other/thing","params":{}}`,
			wantLog: `acp: dropped a message from the client: method not found: no notification "_other/thing" from the client` + "\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{stdin: tc.line + "\n"})
			if err := execute(context.Background(), a, strings.Fields("hermod air acp claude prod-box")); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if !reflect.DeepEqual(r.received, tc.want) {
				t.Errorf("received %v, want %v", r.received, tc.want)
			}
			if got := r.stdout.String(); got != tc.wantOut {
				t.Errorf("stdout %q, want %q", got, tc.wantOut)
			}
			if got := r.stderr.String(); got != tc.wantLog {
				t.Errorf("stderr %q, want %q", got, tc.wantLog)
			}
		})
	}
}

// TestEntryServesChat checks that the command an `air configure` entry runs is
// the command that serves Air's chat, for the remote the entry names.
func TestEntryServesChat(t *testing.T) {
	cases := []struct {
		name       string
		argv       string
		wantRemote string
	}{
		{"the remote as an argument", "hermod air configure claude prod-box", "prod-box"},
		{"the remote from the environment", "hermod air configure claude", "dev-box"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, r := newApp(t, setup{env: vars{envRemote: "dev-box"}})
			if err := execute(context.Background(), a, strings.Fields(tc.argv)); err != nil {
				t.Fatalf("configure: %v", err)
			}
			req := r.configured[0]
			entry := append(append([]string{req.Hermod}, req.ChatArgs...), req.Remote)
			if err := execute(context.Background(), a, entry); err != nil {
				t.Fatalf("the entry's command %q: %v", entry, err)
			}
			if len(r.chats) != 1 || len(r.servers) != 1 || session.NewAttachRequest(r.servers[0].cfg.Attach...).Remote.Host != tc.wantRemote {
				t.Errorf("served %d chats, want one for %s", len(r.chats), tc.wantRemote)
			}
		})
	}
}

// varsMap is vars by key, each value revealed; nil for none.
func varsMap(vars envs.Vars) map[string]string {
	if vars.Len() == 0 {
		return nil
	}
	return vars.ToMap(envs.Value.Reveal)
}
