package claude

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"

	"github.com/zerlok/hermod/internal/adapters/acp"
	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/domain/agent"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/loglines"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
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
	Log    *slog.Logger // nil discards
}

// Server is Claude serving a chat client through its ACP adapter: one adapter
// in the remote's home answers the client's connection and lists chats, and
// each project's chats run in that project's own adapter, which an attach
// hosts in the project's workspace.
type Server struct {
	agent Agent
	cfg   ServerConfig
	base  session.AttachRequest
	log   *slog.Logger
	deps  serverDeps
}

// serverDeps are how a Server reaches what it runs, which a test replaces.
type serverDeps struct {
	// home starts the adapter that serves no project.
	home func(ctx context.Context) (in io.WriteCloser, out io.Reader, wait func() error, err error)
	// serve runs one project's attach of its adapter, as session.Serve does.
	serve func(ctx context.Context, s session.Server, opts ...session.AttachOption) error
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
		s.log = slog.New(slog.DiscardHandler)
	}
	s.deps = serverDeps{
		home:  s.startHome,
		serve: session.Serve,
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
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		errs := loglines.New(s.log, slog.LevelInfo)
		defer func() { _ = errs.Close() }()
		exit, err := s.agent.run(ctx, []string{"sh", "-c", adapterScript, "adapter"},
			workspace.Streams{In: inR, Out: outW, Err: errs})
		if err == nil && exit.Code != 0 {
			err = fmt.Errorf("claude: the adapter exited with status %d", exit.Code)
		}
		// The adapter's output ends with it, and what is still written to it
		// fails rather than waits for a reader that is gone.
		_ = outW.CloseWithError(err)
		_ = inR.CloseWithError(io.ErrClosedPipe)
		done <- err
	}()
	return inW, outR, func() error { return <-done }, nil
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
	c := &connection{
		server:       s,
		ctx:          cctx,
		cancel:       cancel,
		in:           make(chan proxy.Inbound),
		out:          make(chan proxy.Outbound, proxy.OutBuffer),
		home:         acp.NewConn(cctx, out, in, s.cfg.ACP, acp.Agent, s.log).Channel(),
		finds:        make(chan find),
		joins:        make(chan join),
		abandons:     make(chan proxy.Path),
		attaching:    map[proxy.Path][]find{},
		fromProjects: make(chan proxy.Inbound),
		forgets:      make(chan forget),
		mapped:       make(chan mapped),
		replayCalls:  make(chan replayCall),
		done:         make(chan struct{}),
		hellos:       map[proxy.Token]bool{},
		lists:        map[proxy.Token]pathmap.Map{},
		projects:     map[proxy.Path]*project{},
		replays:      map[proxy.ChatID]*replay{},
		replayAsked:  map[proxy.Token]*replay{},
	}
	go c.run(in, wait)
	return c, nil
}

// connection is one client's connection to Claude: the home adapter, and the
// projects whose chats the client opened. One loop owns what it keeps: the
// proxy, the home adapter, the projects and the lookups of Chat reach it on
// channels.
type connection struct {
	server Server
	ctx    context.Context // ends with the connection, and every project with it
	cancel context.CancelFunc
	in     chan proxy.Inbound  // to the proxy: what names no chat
	out    chan proxy.Outbound // from the proxy
	home   proxy.Channel

	finds        chan find          // Chat's lookups of a directory's project
	joins        chan join          // projects attached, to be held
	abandons     chan proxy.Path    // attaches that failed before their project joined
	fromProjects chan proxy.Inbound // what a project's adapter sent of no chat it holds
	forgets      chan forget        // projects given up, or whose loop returned
	mapped       chan mapped        // lists whose directory is mapped to the remote
	replayCalls  chan replayCall    // what the loaded chats pass on to the home adapter
	done         chan struct{}      // closed once the loop has returned

	// The loop's own.
	hello    proxy.Message // the client's, as every adapter is greeted with it
	offered  proxy.Handshake
	hellos   map[proxy.Token]bool        // the hellos passed on to the home adapter
	lists    map[proxy.Token]pathmap.Map // the lists passed on, by the map their answers go back by
	projects map[proxy.Path]*project     // by directory, until given up
	// attaching is the directories whose project is being attached, with the
	// lookups that wait for it: one attach runs for a directory at a time.
	attaching map[proxy.Path][]find
	live      int              // projects joined whose loop has not returned
	mapping   int              // lists whose directory is being mapped
	toProxy   []proxy.Inbound  // what In has not taken yet, in order
	toHome    []proxy.Outbound // what the home adapter's Out has not taken yet, in order
	// replays is the loaded chats whose notifications the home adapter sends,
	// by ID, and replayAsked the requests they passed on to it, by token.
	replays     map[proxy.ChatID]*replay
	replayAsked map[proxy.Token]*replay
	homeOut     bool // the home adapter's Out is closed
	homeDone    bool // the home adapter's connection has ended
}

// find is a lookup of dir's project.
type find struct {
	dir   proxy.Path
	reply chan held
}

// held is what a lookup finds: the project, or, when none is held, that the
// one who looked is to attach it, and what a new one's adapter is greeted
// with and must cover.
type held struct {
	project *project
	attach  bool
	hello   proxy.Message
	offered proxy.Handshake
}

// join is a project attached, to be held; false comes back once the
// connection is ending.
type join struct {
	project *project
	reply   chan bool
}

// forget is a project no longer found by its directory: last once its loop
// has returned, and it sends nothing more.
type forget struct {
	project *project
	last    bool
}

// mapped is a list whose directory was mapped to the remote, or why it was
// not.
type mapped struct {
	list  proxy.Outbound
	paths pathmap.Map
	err   error
}

func (c *connection) Channel() proxy.Channel {
	return proxy.Channel{In: c.in, Out: c.out, Err: func() error { return nil }}
}

// run is the loop: it waits for whatever comes first of what the proxy or the
// home adapter sends, In or the home adapter taking what is held for it, a
// list mapped, a project's message, join, failed attach or end, a lookup, and
// the connection's end. It reads the home adapter only once In has taken what
// came before. The home adapter's Out closes once the proxy's does, no list is
// being mapped and the home adapter has taken what was held for it; In closes
// once the connection has ended, the home adapter with it, and no project
// sends any more.
func (c *connection) run(stdin io.Closer, wait func() error) {
	defer close(c.done)
	out := (<-chan proxy.Outbound)(c.out)
	homeIn := c.home.In
	ending := c.ctx.Done()
	inClosed := false
	for {
		if out == nil && c.mapping == 0 && len(c.toHome) == 0 && !c.homeOut {
			close(c.home.Out)
			c.homeOut = true
		}
		if !inClosed && ending == nil && homeIn == nil && c.live == 0 && c.mapping == 0 && len(c.toProxy) == 0 {
			close(c.in)
			inClosed = true
		}
		if inClosed && c.homeOut {
			return
		}
		var (
			fromHome <-chan proxy.Inbound
			toProxy  chan<- proxy.Inbound
			next     proxy.Inbound
			toHome   chan<- proxy.Outbound
			nextHome proxy.Outbound
		)
		if len(c.toProxy) > 0 {
			toProxy, next = c.in, c.toProxy[0]
		} else {
			fromHome = homeIn
		}
		if len(c.toHome) > 0 && !c.homeOut {
			toHome, nextHome = c.home.Out, c.toHome[0]
		}
		select {
		case <-ending:
			ending = nil
		case o, ok := <-out:
			if !ok {
				out = nil
				continue
			}
			c.fromProxy(o)
		case m := <-c.mapped:
			c.mapping--
			c.listMapped(m)
		case in, ok := <-fromHome:
			if !ok {
				homeIn = nil
				c.homeGone()
				go c.homeEnded(stdin, wait)
				continue
			}
			c.fromHome(in)
		case toProxy <- next:
			c.toProxy = c.toProxy[1:]
		case toHome <- nextHome:
			c.toHome = c.toHome[1:]
		case f := <-c.finds:
			c.find(f)
		case j := <-c.joins:
			ok := c.ctx.Err() == nil
			if ok {
				c.projects[j.project.dir] = j.project
				c.live++
			}
			j.reply <- ok
			c.attached(j.project.dir)
		case dir := <-c.abandons:
			c.attached(dir)
		case rc := <-c.replayCalls:
			c.replayCall(rc)
		case in := <-c.fromProjects:
			c.toProxy = append(c.toProxy, in)
		case f := <-c.forgets:
			if c.projects[f.project.dir] == f.project {
				delete(c.projects, f.project.dir)
			}
			if f.last {
				c.live--
			}
		}
	}
}

// find answers a lookup of a directory's project: the project held, else
// that the lookup is to attach it, unless an attach of the directory runs
// already, whose end the lookup waits for.
func (c *connection) find(f find) {
	if p := c.projects[f.dir]; p != nil {
		f.reply <- held{project: p, hello: c.hello, offered: c.offered}
		return
	}
	if waiting, ok := c.attaching[f.dir]; ok {
		c.attaching[f.dir] = append(waiting, f)
		return
	}
	c.attaching[f.dir] = nil
	f.reply <- held{attach: true, hello: c.hello, offered: c.offered}
}

// attached is the end of dir's attach, joined or not: the lookups that waited
// for it are answered anew.
func (c *connection) attached(dir proxy.Path) {
	waiting := c.attaching[dir]
	delete(c.attaching, dir)
	for _, f := range waiting {
		c.find(f)
	}
}

// fromProxy passes on what the proxy sends of no chat to the home adapter: the
// client's hello without its own workstation's capabilities, and a list once
// its directory is mapped to the remote.
func (c *connection) fromProxy(o proxy.Outbound) {
	if o.Request == 0 || o.Message == nil {
		c.toHome = append(c.toHome, o)
		return
	}
	switch o.Message.Kind() {
	case proxy.Connect:
		hello := acp.WithClientCapabilities(o.Message, adapterCapabilities)
		c.hello = hello
		c.hellos[o.Request] = true
		o.Message = hello
	case proxy.List:
		if o.Message.Dir() == "" {
			c.toProxy = append(c.toProxy, proxy.Inbound{Answers: o.Request, Err: errors.New("claude: a list names no directory")})
			return
		}
		// NOTE: mapped off the loop, since it may ask the remote.
		c.mapping++
		go func() {
			paths, err := c.server.deps.paths(c.ctx, string(o.Message.Dir()))
			c.mapped <- mapped{list: o, paths: paths, err: err}
		}()
		return
	}
	c.toHome = append(c.toHome, o)
}

// listMapped passes a list on to the home adapter with its directory mapped,
// or answers it with why it could not be.
func (c *connection) listMapped(m mapped) {
	if m.err != nil {
		c.toProxy = append(c.toProxy, proxy.Inbound{Answers: m.list.Request, Err: m.err})
		return
	}
	c.lists[m.list.Request] = m.paths
	m.list.Message = m.list.Message.Mapped(toRemote(m.paths))
	c.toHome = append(c.toHome, m.list)
}

// fromHome passes on what the home adapter sends: what is of a loaded chat to
// that chat, the answer to the hello, whose handshake every project's adapter
// must cover, and a list's answer mapped back.
func (c *connection) fromHome(in proxy.Inbound) {
	if r := c.replayOf(in); r != nil {
		c.toReplay(r, in)
		return
	}
	if in.Answers != 0 {
		hello := c.hellos[in.Answers]
		paths, listed := c.lists[in.Answers]
		delete(c.hellos, in.Answers)
		delete(c.lists, in.Answers)
		switch {
		case hello && in.Err == nil:
			if got, ok := in.Message.Result().(proxy.HandshakeResult); ok {
				c.offered = got.Handshake
			}
		case listed && in.Err == nil:
			in.Message = in.Message.Mapped(toLocal(paths))
		case listed:
			in.Err = mapError(in.Err, toLocal(paths))
		}
	}
	c.toProxy = append(c.toProxy, in)
}

// replayOf is the loaded chat in is for: the one whose request it answers,
// or the one a notification names. A request goes to the proxy, which
// answers it on the connection.
func (c *connection) replayOf(in proxy.Inbound) *replay {
	if in.Answers != 0 {
		r := c.replayAsked[in.Answers]
		delete(c.replayAsked, in.Answers)
		return r
	}
	if in.Request != 0 || in.Message == nil || in.Message.Chat() == "" {
		return nil
	}
	return c.replays[in.Message.Chat()]
}

// toReplay hands r what the home adapter sent of it. The replay's loop never
// blocks, so the wait is short; a replay that has returned takes nothing.
func (c *connection) toReplay(r *replay, in proxy.Inbound) {
	select {
	case r.fromHome <- in:
	case <-r.done:
		if c.replays[r.id] == r {
			delete(c.replays, r.id)
		}
	}
}

// replayCall does what a loaded chat asks: routes the home adapter's
// notifications of it, or stops, and passes its request on, which fails once
// the home adapter can take no more.
func (c *connection) replayCall(rc replayCall) {
	r := rc.replay
	switch {
	case rc.watch:
		c.replays[r.id] = r
	case rc.unwatch && c.replays[r.id] == r:
		delete(c.replays, r.id)
	}
	if rc.out == nil {
		return
	}
	o := *rc.out
	if c.homeOut || c.homeDone {
		c.toReplay(r, proxy.Inbound{Answers: o.Request, Err: errClosed})
		return
	}
	c.replayAsked[o.Request] = r
	c.toHome = append(c.toHome, o)
}

// homeGone fails what the loaded chats asked of the home adapter, whose
// connection has ended.
func (c *connection) homeGone() {
	c.homeDone = true
	for t, r := range c.replayAsked {
		c.toReplay(r, proxy.Inbound{Answers: t, Err: errClosed})
	}
	clear(c.replayAsked)
}

// homeEnded waits for the home adapter once its connection has ended: its end
// is the connection's.
func (c *connection) homeEnded(stdin io.Closer, wait func() error) {
	_ = stdin.Close()
	if err := wait(); err != nil {
		c.server.log.Warn(fmt.Sprintf("the adapter in the remote's home: %v", err))
	}
	c.cancel()
}

// errClosed is a lookup or a join once the connection has ended.
var errClosed = errors.New("claude: the connection is closed")

// Chat is the Channel of the chat msg is for, in the project of its
// directory: the one an open names, else the one the program says the chat
// runs in. A load is a replay, which the home adapter answers, and which
// attaches the project only once the agent must act on the chat.
func (c *connection) Chat(ctx context.Context, msg proxy.Message) (proxy.Channel, error) {
	dir := msg.Dir()
	if acp.Replays(msg) && dir != "" && msg.Chat() != "" {
		paths, err := c.server.deps.paths(ctx, string(dir))
		if err != nil {
			return proxy.Channel{}, err
		}
		select {
		case <-c.done:
			return proxy.Channel{}, errClosed
		default:
		}
		return c.newReplay(ctx, msg.Chat(), dir, paths).channel(), nil
	}
	if dir == "" || msg.Kind() != proxy.Open {
		located, err := c.locate(ctx, msg.Chat())
		if err != nil {
			return proxy.Channel{}, err
		}
		dir = located
	}
	return c.projectChat(ctx, dir, msg.Chat())
}

// projectChat is the chat id, "" for one an open is to name, in dir's
// project. The project's adapter is attached when no chat of it is held; a
// project given up while the chat joins it is attached anew.
func (c *connection) projectChat(ctx context.Context, dir proxy.Path, id proxy.ChatID) (proxy.Channel, error) {
	for {
		h, err := c.held(ctx, dir)
		if err != nil {
			return proxy.Channel{}, err
		}
		p := h.project
		if h.attach {
			if p, err = c.attach(ctx, dir, h.hello, h.offered); err != nil {
				return proxy.Channel{}, err
			}
		}
		ch, err := p.chat(ctx, id)
		if !errors.Is(err, errGivenUp) {
			return ch, err
		}
	}
}

// held is what the loop holds for dir.
func (c *connection) held(ctx context.Context, dir proxy.Path) (held, error) {
	f := find{dir: dir, reply: make(chan held, 1)}
	select {
	case c.finds <- f:
	case <-c.done:
		return held{}, errClosed
	case <-ctx.Done():
		return held{}, ctx.Err()
	}
	select {
	case h := <-f.reply:
		if h.attach && ctx.Err() != nil {
			// Nobody attaches for a lookup that gave up: the next one does.
			c.abandon(dir)
			return held{}, ctx.Err()
		}
		return h, nil
	case <-c.done:
		return held{}, errClosed
	case <-ctx.Done():
		go func() {
			select {
			case h := <-f.reply:
				if h.attach {
					c.abandon(dir)
				}
			case <-c.done:
			}
		}()
		return held{}, ctx.Err()
	}
}

// abandon tells the loop that dir's attach ended before its project joined.
func (c *connection) abandon(dir proxy.Path) {
	select {
	case c.abandons <- dir:
	case <-c.done:
	}
}

// join holds p as the project of its directory, and among what sends to the
// loop; false once the connection is ending.
func (c *connection) join(p *project) bool {
	j := join{project: p, reply: make(chan bool, 1)}
	select {
	case c.joins <- j:
		return <-j.reply
	case <-c.done:
		return false
	}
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

// adapterCapabilities are what of the client's capabilities every adapter
// is offered: none that acts on the client's own workstation, its files and
// its terminals. An adapter runs on the remote, and would ask the client to
// read, write or run there under the remote's paths; what it runs, it runs
// where it is.
func adapterCapabilities(c acp.ClientCapabilities) acp.ClientCapabilities {
	c.FS, c.Terminal = nil, nil
	return c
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
