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

// Connect starts the adapter in the remote's home for one client, for as long
// as ctx lasts. The connection passes the client's hello on to it, offering
// none of the client's own workstation's capabilities, since the adapter acts
// on the remote, and the client's lists, the directory mapped to the remote and
// the chats' back.
func (s Server) Connect(ctx context.Context) (proxy.Connection, error) {
	cctx, cancel := context.WithCancel(ctx)
	in, out, wait, err := s.deps.home(cctx)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("claude: start the adapter: %w", err)
	}
	home := acp.NewConn(cctx, out, in, s.cfg.ACP, acp.Agent, s.log).Channel()
	c := &connection{
		server:   s,
		ctx:      cctx,
		cancel:   cancel,
		in:       make(chan proxy.Inbound),
		out:      make(chan proxy.Outbound, proxy.OutBuffer),
		home:     home,
		hellos:   map[proxy.Token]bool{},
		lists:    map[proxy.Token]pathmap.Map{},
		projects: map[proxy.Path]*project{},
	}
	c.senders.Add(1)
	go c.fromHome(in, wait)
	go c.fromProxy()
	go c.closeIn()
	return c, nil
}

// connection is one client's connection to Claude: the home adapter, and the
// projects whose chats the client opened.
type connection struct {
	server Server
	ctx    context.Context // ends with the connection, and every project with it
	cancel context.CancelFunc
	in     chan proxy.Inbound  // to the proxy: what names no chat
	out    chan proxy.Outbound // from the proxy
	home   proxy.Channel

	// senders are what sends on in: the home adapter's reader and every
	// project's; in closes once they all have ended.
	senders sync.WaitGroup

	mu       sync.Mutex
	hello    proxy.Message // the client's, as every adapter is greeted with it
	offered  proxy.Handshake
	hellos   map[proxy.Token]bool        // the hellos passed on to the home adapter
	lists    map[proxy.Token]pathmap.Map // the lists passed on, by the map their answers go back by
	projects map[proxy.Path]*project
	ending   bool // no project joins the senders any more
}

func (c *connection) Channel() proxy.Channel {
	return proxy.Channel{In: c.in, Out: c.out, Err: func() error { return nil }}
}

// fromProxy passes on what the proxy sends of no chat to the home adapter: the
// client's hello without its own workstation's capabilities, and a list with
// its directory mapped to the remote.
func (c *connection) fromProxy() {
	defer close(c.home.Out)
	for o := range c.out {
		if o.Request == 0 || o.Message == nil {
			c.home.Out <- o
			continue
		}
		switch o.Message.Kind() {
		case proxy.Connect:
			hello := acp.WithoutClientCapabilities(o.Message) // the claude should provide capabilities; for now acp knows which capabilities should be dropped (terminal & fs)
			c.mu.Lock()
			c.hello = hello
			c.hellos[o.Request] = true
			c.mu.Unlock()
			o.Message = hello
		case proxy.List:
			if o.Message.Dir() == "" {
				c.send(proxy.Inbound{Answers: o.Request, Err: errors.New("claude: a list names no directory")})
				continue
			}
			paths, err := c.server.deps.paths(c.ctx, string(o.Message.Dir()))
			if err != nil {
				c.send(proxy.Inbound{Answers: o.Request, Err: err})
				continue
			}
			c.mu.Lock()
			c.lists[o.Request] = paths
			c.mu.Unlock()
			o.Message = o.Message.Mapped(toRemote(paths))
		}
		c.home.Out <- o
	}
}

// fromHome passes on what the home adapter sends: the answer to the hello,
// whose handshake every project's adapter must cover, and a list's answer
// mapped back. Its end is the connection's.
func (c *connection) fromHome(stdin io.Closer, wait func() error) {
	defer c.senders.Done()
	for in := range c.home.In {
		if in.Answers != 0 {
			c.mu.Lock()
			hello := c.hellos[in.Answers]
			paths, listed := c.lists[in.Answers]
			delete(c.hellos, in.Answers)
			delete(c.lists, in.Answers)
			c.mu.Unlock()
			switch {
			case hello && in.Err == nil:
				if got, ok := in.Message.Result().(proxy.HandshakeResult); ok {
					c.mu.Lock()
					c.offered = got.Handshake
					c.mu.Unlock()
				}
			case listed && in.Err == nil:
				in.Message = in.Message.Mapped(toLocal(paths))
			case listed:
				in.Err = mapError(in.Err, toLocal(paths))
			}
		}
		c.send(in)
	}
	_ = stdin.Close()
	if err := wait(); err != nil {
		c.server.log.Printf("the adapter in the remote's home: %v", err)
	}
	c.cancel()
}

// closeIn closes in once the connection has ended and nothing sends on it.
func (c *connection) closeIn() {
	<-c.ctx.Done()
	c.mu.Lock()
	c.ending = true
	c.mu.Unlock()
	c.senders.Wait()
	close(c.in)
}

// send hands the proxy in.
func (c *connection) send(in proxy.Inbound) { c.in <- in }

// Chat is the Channel of the chat msg is for, in the project of its
// directory: the one an open names, else the one the program says the chat
// runs in. The project's adapter is attached when no chat of it is held.
func (c *connection) Chat(ctx context.Context, msg proxy.Message) (proxy.Channel, error) {
	dir := msg.Dir()
	if dir == "" || msg.Kind() != proxy.Open {
		located, err := c.locate(ctx, msg.Chat())
		if err != nil {
			return proxy.Channel{}, err
		}
		dir = located
	}
	p, err := c.project(ctx, dir)
	if err != nil {
		return proxy.Channel{}, err
	}
	return p.chat(ctx, msg.Chat())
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
	if p, ok := c.projects[dir]; ok && !p.ending() {
		c.mu.Unlock()
		return p, nil
	}
	c.mu.Unlock()
	return c.attach(ctx, dir)
}

// join holds p as the project of its directory, and among what sends on in;
// false once the connection is ending.
func (c *connection) join(p *project) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ending {
		return false
	}
	c.senders.Add(1)
	c.projects[p.dir] = p
	return true
}

// forget drops p once it has ended.
func (c *connection) forget(p *project) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.projects[p.dir] == p {
		delete(c.projects, p.dir)
	}
}

// handshake is what the home adapter offered the client, and the hello every
// adapter is greeted with.
func (c *connection) handshake() (proxy.Message, proxy.Handshake) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hello, c.offered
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
