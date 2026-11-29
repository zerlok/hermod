package claude

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"sync"

	"github.com/zerlok/hermod/internal/acp"
	"github.com/zerlok/hermod/internal/agent"
	"github.com/zerlok/hermod/internal/pathmap"
	"github.com/zerlok/hermod/internal/proxy"
	"github.com/zerlok/hermod/internal/session"
	"github.com/zerlok/hermod/internal/shell"
	"github.com/zerlok/hermod/internal/workspace"
)

// ServerConfig is what Claude serves a chat client with, besides what the
// Agent is built with.
type ServerConfig struct {
	// ACP is the registry of the methods a connection to Claude's adapter
	// carries.
	ACP *acp.Registry
	// Attach are the options every project's attach starts from: the remote,
	// this workstation, the caller's environment, the teardown and the log.
	Attach []session.AttachOption
	// Identity is the developer's git identity in a local directory, which an
	// adapter started there commits as.
	Identity func(ctx context.Context, dir string) session.Identity
	// MainWorktree is the main working tree of the linked git worktree that
	// holds a local directory, with that worktree's root; ok is false for a
	// directory in no linked worktree.
	MainWorktree func(ctx context.Context, dir string) (main, root string, ok bool)
	// Errors opens the log of what a project's adapter writes to its stderr,
	// by its worker's key; nil leaves those lines to the log.
	Errors func(key workspace.Key) (io.WriteCloser, error)
	Log    *log.Logger // nil discards
}

// Server is Claude serving a chat client through its ACP adapter: one adapter
// in the remote's home answers the client's connection and lists chats, and
// each project's chats run in that project's own adapter, which an attach
// hosts in the project's workspace.
type Server struct {
	agent Agent
	cfg   ServerConfig
	base  session.AttachRequest
	log   *log.Logger
	deps  serverDeps
}

// serverDeps are how a Server reaches what it runs, which a test replaces.
type serverDeps struct {
	// home starts the adapter that serves no project.
	home func(ctx context.Context) (in io.WriteCloser, out io.Reader, wait func() error, err error)
	// attach runs one project's attach, as session.Attach does.
	attach func(ctx context.Context, opts ...session.AttachOption) error
	// paths is the path map of the remote's workspaces that maps dirs too.
	paths func(ctx context.Context, dirs ...string) (pathmap.Map, error)
	// locate is where a chat runs: its directory on the remote.
	locate func(ctx context.Context, id string) (agent.Conversation, error)
	// runs reports whether a conversation runs in a remote directory or under
	// it.
	runs func(ctx context.Context, dir string) (bool, error)
}

var _ proxy.Agent = Server{}

// NewServer is a, serving chat clients as cfg says.
func NewServer(a Agent, cfg ServerConfig) Server {
	s := Server{agent: a, cfg: cfg, base: session.NewAttachRequest(cfg.Attach...), log: cfg.Log}
	if s.log == nil {
		s.log = log.New(io.Discard, "", 0)
	}
	s.deps = serverDeps{
		home:   s.startHome,
		attach: session.Attach,
		paths: func(ctx context.Context, dirs ...string) (pathmap.Map, error) {
			return workspace.Map(ctx, s.base.Remote, s.base.Local, dirs...)
		},
		locate: a.Lookup,
		runs: func(ctx context.Context, dir string) (bool, error) {
			found, err := a.List(ctx, dir)
			if err != nil {
				return false, err
			}
			for _, c := range found {
				if c.State == agent.Running {
					return true, nil
				}
			}
			return false, nil
		},
	}
	return s
}

// startHome runs the adapter where the Agent's commands run by default, in
// the remote's home. It serves no project: it answers the client's hello and
// lists chats, so it is given none of the caller's variables.
func (s Server) startHome(ctx context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	ex := s.agent.cfg.Exec.Exec(ctx, shell.NewCommand(
		shell.WithArgs("sh", "-c", adapterScript, "adapter"),
		shell.WithStdinPipe(), shell.WithStdoutPipe(), shell.WithStderrWriter(s.log.Writer()),
	))
	if ex.Stdin() == nil || ex.Stdout() == nil {
		return nil, nil, nil, errors.Join(errors.New("claude: the adapter's stdio is not piped"), ex.Wait())
	}
	return ex.Stdin(), ex.Stdout(), ex.Wait, nil
}

// Connect starts the adapter in the remote's home and connects to it with the
// client's hello, offering none of the client's own workstation's
// capabilities: the adapter acts on the remote.
func (s Server) Connect(ctx context.Context, hello proxy.Message) (proxy.Connection, error) {
	c := &connection{
		server:   s,
		hello:    acp.WithoutClientCapabilities(hello),
		projects: map[proxy.Path]*project{},
		inbox:    newInbox(),
	}
	h, answer, err := c.dialHome(ctx)
	if err != nil {
		return nil, err
	}
	result, ok := answer.Result().(proxy.HandshakeResult)
	if !ok {
		h.close()
		return nil, errors.New("claude: the adapter's answer to the hello is no handshake")
	}
	c.home, c.handshake, c.offered = h, answer, result.Handshake
	return c, nil
}

// connection is one client's connection to Claude.
type connection struct {
	server    Server
	hello     proxy.Message // the client's, as every adapter is greeted with it
	handshake proxy.Message // the home adapter's answer, which the client got
	offered   proxy.Handshake
	inbox     *inbox // what an adapter sends of no chat this connection holds

	mu       sync.Mutex
	home     *home // nil once it ended: the next list starts it again
	projects map[proxy.Path]*project
	closed   bool
}

func (c *connection) Receive() <-chan proxy.Inbound { return c.inbox.out }
func (c *connection) Err() error                    { return nil }
func (c *connection) Handshake() proxy.Message      { return c.handshake }

// home is the adapter in the remote's home.
type home struct {
	conn   *acp.Conn
	cancel context.CancelFunc
	wait   func() error
	done   chan struct{}
}

func (h *home) close() {
	h.cancel()
	<-h.done
}

// dialHome starts the home adapter and greets it with the hello.
func (c *connection) dialHome(ctx context.Context) (*home, proxy.Message, error) {
	s := c.server
	// The adapter serves the whole connection, past the request it starts for.
	hctx, cancel := context.WithCancel(context.Background())
	in, out, wait, err := s.deps.home(hctx)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("claude: start the adapter: %w", err)
	}
	h := &home{conn: acp.NewConn(hctx, out, in, s.cfg.ACP, acp.Agent, s.log), cancel: cancel, wait: wait, done: make(chan struct{})}
	go func() {
		defer close(h.done)
		for in := range h.conn.Receive() {
			c.inbox.push(in)
		}
		_ = in.Close()
		_ = wait()
	}()
	answer, err := callOnce(ctx, h.conn, c.hello)
	if err != nil {
		h.close()
		return nil, nil, fmt.Errorf("claude: the adapter's handshake: %w", err)
	}
	return h, answer, nil
}

// homeConn is the home adapter's connection, started again when it ended.
func (c *connection) homeConn(ctx context.Context) (*acp.Conn, error) {
	c.mu.Lock()
	h := c.home
	c.mu.Unlock()
	if h != nil {
		select {
		case <-h.done:
		default:
			return h.conn, nil
		}
	}
	h, _, err := c.dialHome(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.home = h
	c.mu.Unlock()
	return h.conn, nil
}

// List asks the home adapter for the chats of a directory, the directory
// mapped to the remote and the chats' back.
func (c *connection) List(ctx context.Context, req proxy.Message) (proxy.Message, error) {
	if req.Dir() == "" {
		return nil, errors.New("claude: a list names no directory")
	}
	paths, err := c.server.deps.paths(ctx, string(req.Dir()))
	if err != nil {
		return nil, err
	}
	conn, err := c.homeConn(ctx)
	if err != nil {
		return nil, err
	}
	answer, err := callOnce(ctx, conn, req.Mapped(toRemote(paths)))
	if err != nil {
		return nil, mapError(err, toLocal(paths))
	}
	return answer.Mapped(toLocal(paths)), nil
}

// Chat is the chat msg is for, in the project of its directory: the one an
// open names, else the one the program says the chat runs in. The project's
// adapter is attached when no chat of it is held.
func (c *connection) Chat(ctx context.Context, msg proxy.Message) (proxy.Chat, error) {
	dir := msg.Dir()
	if dir == "" || msg.Kind() != proxy.Open {
		located, err := c.locate(ctx, msg.Chat())
		if err != nil {
			return nil, err
		}
		dir = located
	}
	p, err := c.project(ctx, dir)
	if err != nil {
		return nil, err
	}
	return p.chat(msg.Chat()), nil
}

// locate is the local directory a chat runs in, as the program says.
func (c *connection) locate(ctx context.Context, id proxy.ChatID) (proxy.Path, error) {
	if id == "" {
		return "", errors.New("hermod: the request names neither a chat nor a directory")
	}
	conv, err := c.server.deps.locate(ctx, string(id))
	if errors.Is(err, agent.ErrUnknown) {
		return "", fmt.Errorf("hermod: the agent program on %s has no chat %q", c.server.base.Remote.Host, id)
	}
	if err != nil {
		return "", err
	}
	paths, err := c.server.deps.paths(ctx)
	if err != nil {
		return "", err
	}
	return proxy.Path(paths.ToLocal(conv.Dir)), nil
}

// project is the project of dir, attached when none is held.
func (c *connection) project(ctx context.Context, dir proxy.Path) (*project, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("claude: the connection is closed")
	}
	if p, ok := c.projects[dir]; ok && !p.ending() {
		c.mu.Unlock()
		return p, nil
	}
	c.mu.Unlock()
	p, err := c.attach(ctx, dir)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		p.stop(nil)
		return nil, errors.New("claude: the connection is closed")
	}
	c.projects[dir] = p
	return p, nil
}

// forget drops p once it has ended.
func (c *connection) forget(p *project) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.projects[p.dir] == p {
		delete(c.projects, p.dir)
	}
}

// Close ends the home adapter's connection and detaches every project; the
// adapters of the projects keep running.
func (c *connection) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	h := c.home
	projects := make([]*project, 0, len(c.projects))
	for _, p := range c.projects {
		projects = append(projects, p)
	}
	c.mu.Unlock()
	if h != nil {
		h.close()
	}
	var errs []error
	for _, p := range projects {
		p.stop(nil)
		errs = append(errs, p.wait())
		p.abort()
	}
	c.inbox.abort()
	return errors.Join(errs...)
}

// callOnce calls msg on conn and waits for what it returns.
func callOnce(ctx context.Context, conn proxy.Caller, msg proxy.Message) (proxy.Message, error) {
	type ret struct {
		msg proxy.Message
		err error
	}
	got := make(chan ret, 1)
	if err := conn.Call(ctx, msg, func(m proxy.Message, err error) { got <- ret{m, err} }); err != nil {
		return nil, err
	}
	r := <-got
	return r.msg, r.err
}

// mappedError is an error the other side answered with that names paths.
type mappedError interface {
	error
	Mapped(path func(proxy.Path) proxy.Path) error
}

// mapError is err with its paths taken through path, when it names any.
func mapError(err error, path func(proxy.Path) proxy.Path) error {
	if e, ok := errors.AsType[mappedError](err); ok {
		return e.Mapped(path)
	}
	return err
}

func toRemote(m pathmap.Map) func(proxy.Path) proxy.Path {
	return func(p proxy.Path) proxy.Path { return proxy.Path(m.ToRemote(string(p))) }
}

func toLocal(m pathmap.Map) func(proxy.Path) proxy.Path {
	return func(p proxy.Path) proxy.Path { return proxy.Path(m.ToLocal(string(p))) }
}

// remoteDirOf is dir on the remote, clean.
func remoteDirOf(m pathmap.Map, dir proxy.Path) string {
	return path.Clean(m.ToRemote(string(dir)))
}
