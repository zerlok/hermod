// Package session attaches a local client to a workspace on a remote. It
// decides from states what to do for a pair of an agent's and a worker's
// states. It reaches relays and workers only through workspace, and an agent
// only through agent.Agent, whose operations the agent performs itself; a
// start is handed the workspace's Host, so the agent runs and the workspace
// hosts. Three calls take the same options: Attach runs a command in a worker,
// Serve hosts a program that serves the caller over its stdio, as an agent's
// ACP adapter does, and Run runs a command once. It keeps nothing past the
// process.
package session

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/zerlok/hermod/internal/core/domain/agent"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
	"github.com/zerlok/hermod/internal/core/foundation/loglines"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
	"github.com/zerlok/hermod/internal/core/foundation/secret"
)

// AttachRequest is what Attach, Serve or Run is asked, built from
// AttachOptions. To Attach, its zero configuration runs Args as a
// long-running process: in a worker of its own, with the project's FS relay
// and the IO relay of the caller's terminal.
type AttachRequest struct {
	Remote workspace.Remote
	Local  workspace.Local
	Dir    string             // the local directory the session works in, absolute
	Tree   workspace.Worktree // the linked git worktree Dir lies in; zero for none

	// Args is the command, program first; none runs the remote user's login
	// shell.
	Args []string
	// Name is the key of the worker of a command no agent runs. A
	// conversation's worker is keyed by the conversation.
	Name string
	// Conversation is the agent's conversation Args run, nil for a command no
	// agent runs.
	Conversation *Conversation
	// Places are the FS relays a start needs besides the project's, resolved
	// once the workspace's path map is fixed.
	Places []Place
	// IsHook tells the client's hook endpoint by a hook's URL; nil aims no
	// hook at the client.
	IsHook func(u *url.URL) bool
	// Forwards are the user's own Net relays, unfiltered.
	Forwards []Forward

	// ReadFile reads a file of the caller's workstation, which a start's
	// arguments may name; nil reads none.
	ReadFile func(name string) ([]byte, error)

	Env      envs.Vars // the caller's environment, of which a worker gets only what its agent declares
	Identity Identity
	Streams  workspace.Streams

	// Teardown starts the context of the detach that ends the session, or
	// follows an open that failed.
	Teardown workspace.Teardown

	// Strict stops an attach on a warning, before it joins the worker, rather
	// than running it without what the warning is about. Run sets nothing up
	// that it could go without, so it finds none.
	Strict bool

	// Log is where the session logs until it knows its workspace; nil
	// discards.
	Log *slog.Logger
	// ProjectLog is where it logs from then on, by the workspace's name; nil
	// keeps Log.
	ProjectLog func(workspace string) *slog.Logger
	Random     io.Reader // hook tokens and ports; nil is crypto/rand
}

// Conversation is an agent's conversation that an attach runs: the agent
// looks it up and starts it, answering for the remote, and its worker is keyed
// by its ID.
type Conversation struct {
	Agent agent.Agent
	ID    string
}

// Server is a program that serves the caller over its stdio, one per
// workspace: it runs in the workspace's server worker, in the workspace's
// root, and the caller's Streams are joined to it as a line stream.
type Server struct {
	// Process is the program's process as the launch says, which a worker of
	// the workspace starts when none runs it.
	Process func(launch agent.Launch) (agent.Process, error)
	// Ready is sent, once the caller's Streams reach the program, whether
	// Start started it and the project's log.
	Ready chan<- Ready
	// Errors opens the log of what the program writes to its stderr, by its
	// worker's key. nil, or a log that cannot be opened, leaves those lines
	// to the request's Log.
	Errors func(key workspace.Key) (io.WriteCloser, error)
}

// Ready is a server that reaches the caller.
type Ready struct {
	// Started is whether Serve started the program: one that already ran was
	// not.
	Started bool
	// Log is the log of the server's project.
	Log *slog.Logger
}

// ErrServed is the cause a caller cancels the context of a server's attach
// with once the program has nothing more to serve: the attach then ends the
// program's worker instead of leaving it running.
var ErrServed = errors.New("session: the server has nothing more to serve")

// Place resolves the two ends of an FS relay a start needs, from the local
// directory the session works in and the workspace's path map.
type Place func(ctx context.Context, dir string, paths pathmap.Map) (pathmap.Place, error)

// Forward is a Net relay of the user's own: calls to RemotePort on the remote
// reach LocalPort on this workstation's loopback.
type Forward struct {
	RemotePort int
	LocalPort  int
}

// local is the address on this workstation the forward reaches. localhost,
// not 127.0.0.1: the dial then tries each loopback address the name has, and
// reaches a listener bound to ::1 alone as well.
func (f Forward) local() string { return net.JoinHostPort("localhost", strconv.Itoa(f.LocalPort)) }

// Identity is the developer's git identity, which a worker commits as.
type Identity struct {
	Name  string
	Email string
}

// vars are the identity as git reads it from the environment. Both author and
// committer are set, since git derives the committer on its own and would
// commit as the remote's user, or fail on a remote that has none.
func (i Identity) vars() []envs.Var {
	var pairs []envs.Var
	if i.Name != "" {
		pairs = append(pairs, envs.VarPlain("GIT_AUTHOR_NAME", i.Name), envs.VarPlain("GIT_COMMITTER_NAME", i.Name))
	}
	if i.Email != "" {
		pairs = append(pairs, envs.VarPlain("GIT_AUTHOR_EMAIL", i.Email), envs.VarPlain("GIT_COMMITTER_EMAIL", i.Email))
	}
	return pairs
}

// record is the record of a worker that is given the developer's git
// identity and nothing else.
func (i Identity) record() workspace.Record {
	return workspace.Record{Vars: envs.New(i.vars()...)}
}

func (r AttachRequest) logger() *slog.Logger {
	if r.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return r.Log
}

// in is the request once its workspace is open: it logs to the project's log
// from then on.
func (r AttachRequest) in(ws *workspace.Workspace) AttachRequest {
	if r.ProjectLog != nil {
		r.Log = r.ProjectLog(ws.Name())
	}
	return r
}

func (r AttachRequest) random() io.Reader {
	if r.Random == nil {
		return rand.Reader
	}
	return r.Random
}

// ErrWarned is the failure of a strict attach that found a warning: it
// stopped before joining the worker, and its message carries the warnings.
var ErrWarned = errors.New("stopped on a warning")

// warnings are what an attach set up without, such as a Net relay whose
// remote port another process took. Each is logged as it is found, and the
// worker's screen shows them all once joined, since it hides the log from
// then on; a strict attach stops on them before it joins, its failure
// reporting them instead of the log. Anything else an attach would go on
// without, such as an FS relay's conflicts, is added the same way.
type warnings struct {
	strict bool
	log    *slog.Logger
	found  []string
}

func newWarnings(req AttachRequest) *warnings {
	return &warnings{strict: req.Strict, log: req.logger()}
}

// add finds one warning.
func (w *warnings) add(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if !w.strict {
		w.log.Warn(msg)
	}
	w.found = append(w.found, msg)
}

// stop is the failure of a strict attach that found any, nil otherwise.
func (w *warnings) stop() error {
	if !w.strict || len(w.found) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrWarned, strings.Join(w.found, "; "))
}

// ExitStatus is the exit code of a program run on the remote in the caller's
// place. The caller exits with it and adds nothing of its own, since its own
// caller reads the program's output as if it had run the program.
type ExitStatus int

func (e ExitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// The files of a hooked worker's directory that keep its Net relay's port,
// its token and the routes its hooks call for as long as the worker exists:
// its agent's settings carry the first two, and every session that attaches
// it later serves the same ones.
const (
	portFile   = "hook-port"
	tokenFile  = "hook-token"
	routesFile = "hook-routes"
)

// Hook ports are drawn below Linux's default ephemeral range (32768–60999),
// where outgoing connections would otherwise take them.
const (
	hookPortMin        = 10000
	hookPortMax        = 32767
	hookPortCandidates = 16
)

// Attach runs one session, as the request its options build says: it opens
// the workspace the directory belongs to, reads the worker's and the agent's
// states, decides from them, starts the worker when the decision says so,
// attaches the client to it and detaches the workspace when the attach ends.
// A detach that the client caused, by leaving, a signal or the worker's end,
// returns nil, so the caller exits at once and nothing has to kill it. A
// strict attach that stops on a warning closes the worker if it started it,
// rather than leave running a worker nobody joined; one it found running is
// left as it runs.
func Attach(ctx context.Context, opts ...AttachOption) error {
	req := NewAttachRequest(opts...)
	key, err := workerKey(req)
	if err != nil {
		return err
	}
	ws, err := workspace.Open(ctx, req.Remote, req.Local, req.Dir, req.Tree, req.Teardown)
	if err != nil {
		return err
	}
	req = req.in(ws)
	for _, p := range ws.Nested() {
		req.logger().Warn(fmt.Sprintf("workspace %s holds the workspace of %s, whose files are now carried twice", ws.Root(), p.Local))
	}
	started, err := run(ctx, req, ws, key)
	if started && errors.Is(err, ErrWarned) {
		endCtx, cancel := req.Teardown()
		defer cancel()
		return errors.Join(err, ws.Close(endCtx, key, req.Teardown))
	}
	return errors.Join(err, req.Teardown.Detach(ws))
}

// Serve hosts s for the caller, as the request its options build says: it
// opens the workspace, starts the program unless its worker runs, joins the
// caller's Streams to it, and detaches when the attach ends, ending the worker
// too when the caller's context ended with ErrServed.
func Serve(ctx context.Context, s Server, opts ...AttachOption) error {
	req := NewAttachRequest(opts...)
	ws, err := workspace.Open(ctx, req.Remote, req.Local, req.Dir, req.Tree, req.Teardown)
	if err != nil {
		return err
	}
	req = req.in(ws)
	for _, p := range ws.Nested() {
		req.logger().Warn(fmt.Sprintf("workspace %s holds the workspace of %s, whose files are now carried twice", ws.Root(), p.Local))
	}
	key, err := ws.AdapterKey()
	if err == nil {
		err = hostServer(ctx, req, s, ws, key)
	}
	if err == nil && errors.Is(context.Cause(ctx), ErrServed) {
		endCtx, cancel := req.Teardown()
		defer cancel()
		return ws.Close(endCtx, key, req.Teardown)
	}
	return errors.Join(err, req.Teardown.Detach(ws))
}

// hostServer starts s in the worker of key as a line stream when none runs,
// an Exited one removed first, and serves the caller's Streams until the
// attach ends.
func hostServer(ctx context.Context, req AttachRequest, s Server, ws *workspace.Workspace, key workspace.Key) error {
	seen, err := ws.Look(ctx, key)
	if err != nil {
		return err
	}
	act, err := decide(states{worker: seen.State})
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	req.logger().Info(fmt.Sprintf("server %s: %s", key, act))
	started := false
	err = carryOut(ctx, ws, key, act, func() error {
		started = true
		p, err := s.Process(agent.Launch{Dir: remoteDir(ws, ws.Root()), Path: ws.PathMap().ToRemote, Env: req.Env})
		if err != nil {
			return err
		}
		return ws.Start(ctx, key, workspace.LineStream, process(p), req.Identity.record())
	})
	if err != nil {
		return err
	}
	streams := req.Streams
	errs, closeErrs := serverErrors(req, s, key)
	defer closeErrs()
	streams.Err = errs
	wait, err := ws.Join(ctx, key, workspace.LineStream, streams)
	if err != nil {
		return err
	}
	if s.Ready != nil {
		select {
		case s.Ready <- Ready{Started: started, Log: req.logger()}:
		case <-ctx.Done():
		}
	}
	return left(ctx, wait())
}

// serverErrors is where the server of key writes its stderr, and how to close
// it once its relay has stopped. A log that cannot be opened costs only
// itself: the lines go to the request's log instead.
func serverErrors(req AttachRequest, s Server, key workspace.Key) (io.Writer, func()) {
	logger := req.logger()
	if s.Errors != nil {
		f, err := s.Errors(key)
		if err == nil {
			return f, func() { _ = f.Close() }
		}
		logger.Warn(fmt.Sprintf("server %s: %v", key, err))
	}
	lines := loglines.New(logger, slog.LevelInfo)
	return lines, func() { _ = lines.Close() }
}

// workerKey is the key of the request's worker: its conversation's, else the
// name it was given.
func workerKey(req AttachRequest) (workspace.Key, error) {
	if req.Conversation != nil {
		return workspace.ConversationKey(req.Conversation.ID)
	}
	return workspace.NewKey(req.Name)
}

// Run runs the command the request its options build names once on the
// workspace's remote, with the caller's streams: no worker, and no relay is
// made, connected or leased. A program that failed is its ExitStatus. The workspace is opened without relays, so its path map
// only places the command in the project's remote directory.
func Run(ctx context.Context, opts ...AttachOption) error {
	req := NewAttachRequest(opts...)
	ws, err := workspace.Open(ctx, req.Remote, req.Local, req.Dir, req.Tree, req.Teardown,
		workspace.WithoutRelays(func(err error) {
			req.logger().Warn(fmt.Sprintf("running outside the project's remote directory: %v", err))
		}))
	if err != nil {
		return err
	}
	req = req.in(ws)
	exit, err := ws.Run(ctx, req.Dir, req.Args, req.Streams)
	switch {
	case err != nil:
		return fmt.Errorf("run %q on %s: %w", req.Args, req.Remote.Host, err)
	case exit.Code != 0:
		return ExitStatus(exit.Code)
	}
	return nil
}

// run is a session on an opened workspace, up to the end of its attach. It
// reports whether it started the worker, which a replace does too.
func run(ctx context.Context, req AttachRequest, ws *workspace.Workspace, key workspace.Key) (bool, error) {
	seen, err := ws.Look(ctx, key, portFile, tokenFile, routesFile)
	if err != nil {
		return false, err
	}
	st := states{worker: seen.State}
	if req.Conversation != nil {
		st.runsAgent = true
		conv, err := req.Conversation.Agent.Lookup(ctx, req.Conversation.ID)
		switch {
		case errors.Is(err, agent.ErrUnknown):
			// A conversation the program does not have has not started yet.
			st.agent = agent.Stopped
		case err != nil:
			return false, err
		default:
			st.agent = conv.State
		}
	}
	act, err := decide(st)
	if err != nil {
		return false, fmt.Errorf("%s: %w", key, err)
	}
	req.logger().Info(fmt.Sprintf("worker %s: %s", key, act))

	started := false
	var aimed *hooks
	err = carryOut(ctx, ws, key, act, func() error {
		started = true
		var err error
		aimed, err = startWorker(ctx, req, ws, key)
		return err
	})
	if err != nil {
		return started, err
	}
	warned := newWarnings(req)
	if act == join && req.Conversation != nil {
		aimed = rejoinHooks(req, ws, seen, warned)
	}
	addNets(ctx, req, ws, aimed, warned)
	if err := warned.stop(); err != nil {
		return started, err
	}
	return started, left(ctx, ws.Attach(ctx, key, workspace.Terminal, req.Streams, warned.found...))
}

// carryOut carries out a decision on the worker of key: a join leaves it as it
// runs, a replace ends it and then starts it with begin, and a start starts it
// with begin.
func carryOut(ctx context.Context, ws *workspace.Workspace, key workspace.Key, act action, begin func() error) error {
	switch act {
	case join:
		return nil
	case replace:
		if err := ws.End(ctx, key); err != nil {
			return err
		}
		return begin()
	case start:
		return begin()
	}
	return fmt.Errorf("session: unhandled action %s", act)
}

// left is nil for an attach that ended because the client left, the worker's
// process ended or a signal stopped the session: those end a session as it is
// meant to end. Any other reason is the attach's failure. A stopped session is
// read from its context, not from the error: the signal also kills the
// relays' processes, and the attach may return one of their failures instead.
func left(ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, workspace.ErrLeft) || errors.Is(err, workspace.ErrEnded) {
		return nil
	}
	return err
}

// startWorker starts the worker of key in req.Dir on a terminal. It first adds
// the FS relays of the request's Places, connected and flushed so what the
// start needs there, such as a conversation's transcripts, is on the remote.
// A conversation's agent then says its process, its hooks aimed at the client
// and its files placed in the worker's directory, and the workspace starts it;
// a command no agent runs is started as given. It returns the
// hooks the agent's settings call, nil for none.
func startWorker(ctx context.Context, req AttachRequest, ws *workspace.Workspace, key workspace.Key) (*hooks, error) {
	for _, place := range req.Places {
		p, err := place(ctx, req.Dir, ws.PathMap())
		if err != nil {
			return nil, err
		}
		if err := ws.AddFS(ctx, p); err != nil {
			return nil, err
		}
	}
	if req.Conversation == nil {
		p := workspace.Process{Args: req.Args, Dir: ws.PathMap().ToRemote(req.Dir)}
		return nil, ws.Start(ctx, key, workspace.Terminal, p, req.Identity.record())
	}
	client, err := clientOf(req, ws)
	if err != nil {
		return nil, err
	}
	a := newAimer(req, client, func() (workerHook, error) { return newWorkerHook(ctx, req, ws) })
	var placed []workspace.File
	place := func(name string, content secret.Token) string {
		placed = append(placed, workspace.File{Name: name, Content: content})
		return path.Join(key.Dir(req.Remote.Home), name)
	}
	p, err := req.Conversation.Agent.Process(launch(req, ws, a.aim, place))
	if err != nil {
		return nil, err
	}
	// The record is read once the agent's settings aimed their hooks, which
	// decides what of the hooks it holds.
	rec, err := a.record()
	if err != nil {
		return nil, err
	}
	rec.Files = append(placed, rec.Files...)
	if err := ws.Start(ctx, key, workspace.Terminal, process(p), rec); err != nil {
		return nil, err
	}
	return a.aimed(), nil
}

// rejoinHooks are the hooks of a running worker its directory records, aimed
// at the client's endpoint the caller's settings name now: the client's
// address and token change with every run of the client, while the worker's
// settings keep the port, token and routes they were started with. A worker
// that records none, or settings that cannot be read now, run without the
// hooks' Net relay, which is a warning.
func rejoinHooks(req AttachRequest, ws *workspace.Workspace, seen workspace.Look, warned *warnings) *hooks {
	client, err := clientOf(req, ws)
	if err != nil {
		warned.add("no hooks: %v", err)
		return nil
	}
	if client == nil {
		return nil
	}
	rec, ok := readHook(seen)
	if !ok {
		warned.add("no hooks: %v", errNotRecorded)
		return nil
	}
	return &hooks{recorded: rec, client: *client}
}

// errNotRecorded is a running worker whose directory records no hooks.
var errNotRecorded = errors.New("the worker's directory records no hook port, token and routes")

// launch is what the agent is given to start req's conversation in ws: the
// caller's directory and paths as the remote has them, and the caller's files
// read where the caller is.
func launch(req AttachRequest, ws *workspace.Workspace, hook func(agent.Hook) (agent.Hook, bool), place func(string, secret.Token) string) agent.Launch {
	return agent.Launch{
		Args: req.Args, Dir: remoteDir(ws, req.Dir), Path: ws.PathMap().ToRemote, Read: req.readCallerFile,
		Env: req.Env, Hook: hook, Place: place,
	}
}

// remoteDir is the local directory dir where the workspace's remote has it.
func remoteDir(ws *workspace.Workspace, dir string) string {
	return ws.PathMap().ToRemote(path.Clean(dir))
}

// readCallerFile reads a file the caller's arguments name: a relative name is
// under the directory the session works in.
func (r AttachRequest) readCallerFile(name string) ([]byte, error) {
	if r.ReadFile == nil {
		return nil, fmt.Errorf("session: no reader of the caller's files for %s", name)
	}
	if !path.IsAbs(name) {
		name = path.Join(r.Dir, name)
	}
	return r.ReadFile(name)
}

// process is an agent's process as a worker of the workspace runs it.
func process(p agent.Process) workspace.Process {
	return workspace.Process{Args: p.Args, Dir: p.Dir, Vars: p.Env}
}

// readHook is the hook a look found recorded in the worker's directory.
func readHook(seen workspace.Look) (recorded, bool) {
	portFound, okPort := seen.File(portFile)
	tokenFound, okToken := seen.File(tokenFile)
	routesFound, okRoutes := seen.File(routesFile)
	if !okPort || !okToken || !okRoutes {
		return recorded{}, false
	}
	port, err := strconv.Atoi(strings.TrimSpace(string(portFound.Content)))
	token := secret.FromString(string(tokenFound.Content))
	routes := strings.Fields(string(routesFound.Content))
	if err != nil || port <= 0 || token.IsZero() || len(routes) == 0 {
		return recorded{}, false
	}
	return recorded{workerHook: workerHook{port: port, token: token}, routes: routes}, true
}

// addNets adds the session's Net relays: the hooks' through their filter, and
// the user's own. A relay that cannot be added costs only what it carries,
// such as a port another process took on the remote: the session runs without
// it, which is a warning, and the next session tries the same port again.
func addNets(ctx context.Context, req AttachRequest, ws *workspace.Workspace, h *hooks, warned *warnings) {
	if h != nil {
		if err := ws.AddNet(ctx, h.port, h.client.address, h.filter(ws.PathMap())); err != nil {
			warned.add("no hooks: remote port %d: %v", h.port, err)
		}
	}
	for _, f := range req.Forwards {
		if err := ws.AddNet(ctx, f.RemotePort, f.local(), nil); err != nil {
			warned.add("no relay from remote port %d to local port %d: %v", f.RemotePort, f.LocalPort, err)
		}
	}
}

// newWorkerHook picks the worker's hook port free on the remote and
// generates its token.
func newWorkerHook(ctx context.Context, req AttachRequest, ws *workspace.Workspace) (workerHook, error) {
	raw := make([]byte, 2*hookPortCandidates)
	if _, err := io.ReadFull(req.random(), raw); err != nil {
		return workerHook{}, fmt.Errorf("pick hook ports: %w", err)
	}
	candidates := make([]int, hookPortCandidates)
	for i := range candidates {
		candidates[i] = hookPortMin + int(binary.BigEndian.Uint16(raw[2*i:]))%(hookPortMax-hookPortMin+1)
	}
	port, err := ws.FreePort(ctx, portFile, candidates)
	if err != nil {
		return workerHook{}, err
	}
	token, err := secret.NewToken(req.random())
	if err != nil {
		return workerHook{}, err
	}
	return workerHook{port: port, token: token}, nil
}
