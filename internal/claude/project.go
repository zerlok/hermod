package claude

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/zerlok/hermod/internal/acp"
	"github.com/zerlok/hermod/internal/pathmap"
	"github.com/zerlok/hermod/internal/proxy"
	"github.com/zerlok/hermod/internal/session"
	"github.com/zerlok/hermod/internal/workspace"
)

// project is the adapter of one local directory's workspace, attached for
// the chats the client opens there: every chat of the directory runs in it,
// and it is given up once the client shows none of them.
type project struct {
	conn  *connection
	dir   proxy.Path
	paths pathmap.Map
	adapt proxy.Channel
	stop  context.CancelCauseFunc // ends the attach: nil detaches, session.ErrServed ends the adapter too
	done  chan struct{}           // closed once the attach has returned
	err   error                   // why the attach returned, once done

	// events reach the forwarder, the one goroutine that sends on a chat's
	// In: a chat whose context ended, or an answer the project gives itself.
	events chan func()
	// writers are the chats' goroutines that put on the adapter's Out, which
	// closes once they all have ended.
	writers sync.WaitGroup

	mu      sync.Mutex
	chats   map[proxy.ChatID]*chat             // by ID; a new chat joins once its open names it
	all     map[*chat]bool                     // every chat held, named or not
	calls   map[proxy.Token]call               // the requests passed on to the adapter, by token
	own     map[proxy.Token]chan proxy.Inbound // the project's own requests, by token
	closing int                                // closes whose answers have not come back
	closed  bool                               // the last chat to leave was closed, not suspended
	over    bool                               // the attach is being given up
}

// call is a request a chat passed on to the adapter: the chat its answer goes
// back to, and what the request means.
type call struct {
	chat *chat
	kind proxy.Kind
}

// attach attaches dir's project: its workspace, and its adapter, started
// when none runs and greeted with the client's hello. An adapter that already
// ran was greeted by the connection that started it.
func (c *connection) attach(ctx context.Context, dir proxy.Path) (*project, error) {
	s := c.server
	actx, stop := context.WithCancelCause(c.ctx)
	in, toAdapter := io.Pipe()
	fromAdapter, out := io.Pipe()
	ready := make(chan bool, 1)
	p := &project{
		conn: c, dir: dir, stop: stop, done: make(chan struct{}), events: make(chan func()),
		chats: map[proxy.ChatID]*chat{}, all: map[*chat]bool{},
		calls: map[proxy.Token]call{}, own: map[proxy.Token]chan proxy.Inbound{},
	}
	var tree workspace.Worktree
	if s.cfg.MainWorktree != nil {
		if main, root, ok := s.cfg.MainWorktree(ctx, string(dir)); ok {
			tree = workspace.Worktree{Main: main, Root: root}
		}
	}
	opts := append(append([]session.AttachOption(nil), s.cfg.Attach...),
		session.WithDir(string(dir), tree),
		session.WithServer(session.Server{Start: s.agent.Adapter, Ready: ready, Errors: s.cfg.Errors}),
		session.WithStreams(workspace.Streams{In: in, Out: out}),
	)
	if s.cfg.Identity != nil {
		opts = append(opts, session.WithIdentity(s.cfg.Identity(ctx, string(dir))))
	}
	go func() {
		defer close(p.done)
		p.err = s.deps.attach(actx, opts...)
		_ = out.CloseWithError(io.EOF)
		_ = in.Close()
	}()
	var started bool
	select {
	case started = <-ready:
	case <-p.done:
		stop(nil)
		return nil, errors.Join(errors.New("claude: the project's adapter ended before it served"), p.err)
	case <-ctx.Done():
		stop(nil)
		<-p.done
		return nil, ctx.Err()
	}
	paths, err := s.deps.paths(ctx, string(dir))
	if err != nil {
		stop(nil)
		<-p.done
		return nil, err
	}
	p.paths = paths
	p.adapt = acp.NewConn(actx, fromAdapter, toAdapter, s.cfg.ACP, acp.Agent, s.log).Channel()
	if !c.join(p) {
		stop(nil)
		close(p.adapt.Out)
		<-p.done
		return nil, errors.New("claude: the connection is closed")
	}
	go p.forward()
	if started {
		if err := p.greet(ctx); err != nil {
			p.stop(session.ErrServed)
			<-p.done
			return nil, err
		}
	}
	return p, nil
}

// greet greets the adapter the attach started with the client's hello, and
// refuses it unless it offers at least what the client was told.
func (p *project) greet(ctx context.Context) error {
	hello, offered := p.conn.handshake()
	if hello == nil {
		return errors.New("claude: the client has not said hello")
	}
	t := proxy.NewToken()
	answer := make(chan proxy.Inbound, 1)
	p.mu.Lock()
	p.own[t] = answer
	p.mu.Unlock()
	p.adapt.Out <- proxy.Outbound{Message: hello, Context: ctx, Request: t}
	select {
	case in := <-answer:
		if in.Err != nil {
			return fmt.Errorf("claude: the adapter of %s refused the hello: %w", p.dir, in.Err)
		}
		got, ok := in.Message.Result().(proxy.HandshakeResult)
		if !ok || !got.Handshake.Covers(offered) {
			return fmt.Errorf("claude: the adapter of %s offers less than the client was told", p.dir)
		}
		return nil
	case <-p.done:
		return errors.Join(fmt.Errorf("claude: the adapter of %s ended before its hello was answered", p.dir), p.err)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ending reports whether the project is being given up, so a new chat needs
// a new attach.
func (p *project) ending() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.over {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// forward is the one goroutine that sends on the chats' In: what the adapter
// sends of a chat goes to that chat, mapped to this workstation, an answer to
// the chat that asked, and what names no chat held to the connection. It
// ends each chat whose context ends, and every chat once the adapter's
// connection ends.
func (p *project) forward() {
	defer p.conn.senders.Done()
	for {
		select {
		case ev := <-p.events:
			ev()
		case in, ok := <-p.adapt.In:
			if !ok {
				p.ended()
				return
			}
			p.fromAdapter(in)
		}
	}
}

// fromAdapter routes one thing the adapter sent.
func (p *project) fromAdapter(in proxy.Inbound) {
	if in.Answers != 0 {
		p.answered(in)
		return
	}
	in = p.inbound(in)
	p.mu.Lock()
	ch := p.chats[in.Message.Chat()]
	p.mu.Unlock()
	if ch != nil && in.Message.Chat() != "" {
		ch.in <- in
		return
	}
	p.conn.send(in)
}

// answered hands an answer to whoever asked: the project itself, or a chat,
// mapped to this workstation. An open's answer names a new chat, and a
// close's ends the chat once it is handed over.
func (p *project) answered(in proxy.Inbound) {
	p.mu.Lock()
	own, isOwn := p.own[in.Answers]
	c, isCall := p.calls[in.Answers]
	delete(p.own, in.Answers)
	delete(p.calls, in.Answers)
	p.mu.Unlock()
	switch {
	case isOwn:
		own <- in
		return
	case !isCall:
		p.conn.server.log.Printf("adapter of %s: dropped an answer to a request it was not passed", p.dir)
		return
	}
	in = p.inbound(in)
	ch := c.chat
	switch c.kind {
	case proxy.Open:
		p.mu.Lock()
		if in.Err == nil && in.Message != nil && in.Message.Chat() != "" && ch.id == "" {
			ch.id = in.Message.Chat()
			p.chats[ch.id] = ch
		}
		p.mu.Unlock()
		ch.in <- in
	case proxy.Close:
		ch.in <- in
		p.mu.Lock()
		p.closing--
		p.mu.Unlock()
		p.end(ch, true)
	default:
		ch.in <- in
	}
}

// inbound is what the adapter sent, its paths mapped to this workstation.
func (p *project) inbound(in proxy.Inbound) proxy.Inbound {
	if in.Message != nil {
		in.Message = in.Message.Mapped(toLocal(p.paths))
	}
	if in.Err != nil {
		in.Err = mapError(in.Err, toLocal(p.paths))
	}
	return in
}

// ended ends every chat of the project and drops it from the connection, once
// the adapter's connection has ended.
func (p *project) ended() {
	p.mu.Lock()
	p.over = true
	chats := make([]*chat, 0, len(p.all))
	for ch := range p.all {
		chats = append(chats, ch)
	}
	own := p.own
	p.own = map[proxy.Token]chan proxy.Inbound{}
	p.mu.Unlock()
	for _, ch := range chats {
		p.end(ch, false)
	}
	for _, answer := range own {
		answer <- proxy.Inbound{Err: errors.New("claude: the adapter's connection ended")}
	}
	p.stop(nil)
	p.conn.forget(p)
	if err := p.adapt.Ended(); err != nil {
		p.conn.server.log.Printf("adapter of %s: %v", p.dir, err)
	}
	go func() {
		p.writers.Wait()
		close(p.adapt.Out)
	}()
}

// end ends ch, from the forwarder: its In closes, and the project no longer
// holds it. A chat the client closed may leave the project showing none.
func (p *project) end(ch *chat, closed bool) {
	p.mu.Lock()
	if ch.ended {
		p.mu.Unlock()
		return
	}
	ch.ended = true
	delete(p.all, ch)
	if p.chats[ch.id] == ch {
		delete(p.chats, ch.id)
	}
	for t, c := range p.calls {
		if c.chat == ch {
			delete(p.calls, t)
		}
	}
	p.mu.Unlock()
	close(ch.in)
	p.leave(ch, closed)
}

// post runs ev on the forwarder, unless the project has ended.
func (p *project) post(ev func()) {
	select {
	case p.events <- ev:
	case <-p.done:
	}
}

// chat is a new chat of the project for the chat id names, "" for one the
// open is to name, lasting as long as ctx.
func (p *project) chat(ctx context.Context, id proxy.ChatID) (proxy.Channel, error) {
	ch := &chat{project: p, id: id, in: make(chan proxy.Inbound), out: make(chan proxy.Outbound, proxy.OutBuffer), fresh: true}
	p.mu.Lock()
	if p.over {
		p.mu.Unlock()
		return proxy.Channel{}, errors.New("claude: the project's adapter has ended")
	}
	p.all[ch] = true
	if id != "" {
		p.chats[id] = ch
	}
	p.writers.Add(1)
	p.mu.Unlock()
	go ch.toAdapter()
	context.AfterFunc(ctx, func() { p.post(func() { p.end(ch, false) }) })
	return proxy.Channel{In: ch.in, Out: ch.out, Err: ch.err}, nil
}

// leave is the client no longer showing ch. Showing none of the project's
// chats, with no close waiting for its answer, the project is given up: its
// adapter keeps running, unless the last chat to leave was closed and the
// program runs no conversation of the directory any more.
func (p *project) leave(ch *chat, closed bool) {
	p.mu.Lock()
	ch.shown, ch.fresh = false, false
	p.closed = closed
	if p.over || p.closing > 0 {
		p.mu.Unlock()
		return
	}
	for other := range p.all {
		if other.shown || other.fresh {
			p.mu.Unlock()
			return
		}
	}
	p.over = true
	end := p.closed
	p.mu.Unlock()
	go p.giveUp(end)
}

// giveUp ends the attach: the adapter too when end and the program runs no
// conversation of the directory, which a listing that cannot be read counts
// as running.
func (p *project) giveUp(end bool) {
	cause := error(nil)
	if end {
		ctx, cancel := p.conn.server.base.Teardown()
		runs, err := p.conn.server.deps.runs(ctx, remoteDirOf(p.paths, p.dir))
		cancel()
		if err != nil {
			p.conn.server.log.Printf("adapter of %s: keeping it: %v", p.dir, err)
		}
		if err == nil && !runs {
			cause = session.ErrServed
		}
	}
	p.stop(cause)
}

// chat is one chat of a project, as the proxy holds it.
type chat struct {
	project *project
	id      proxy.ChatID // empty until the open names it
	in      chan proxy.Inbound
	out     chan proxy.Outbound
	shown   bool // the client shows it: an open went through it, and no suspend or close since
	// fresh is a chat the proxy has not sent the message it was found for
	// yet: it holds the project as a shown one does.
	fresh bool
	ended bool // its In is closed
}

func (ch *chat) err() error {
	select {
	case <-ch.project.done:
		return ch.project.err
	default:
		return nil
	}
}

// toAdapter passes on what the proxy sends the chat, its paths mapped to the
// remote, until the proxy closes the chat's Out. An open shows the chat, and a
// suspend hides it: a suspend never reaches the adapter, which would end the
// chat, and is answered here.
func (ch *chat) toAdapter() {
	p := ch.project
	defer p.writers.Done()
	for o := range ch.out {
		if o.Message != nil {
			o.Message = o.Message.Mapped(toRemote(p.paths))
		}
		if o.Err != nil {
			o.Err = mapError(o.Err, toRemote(p.paths))
		}
		if o.Request == 0 {
			p.adapt.Out <- o
			continue
		}
		kind := o.Message.Kind()
		p.mu.Lock()
		ch.fresh = false
		switch kind {
		case proxy.Open:
			ch.shown = true
		case proxy.Close:
			p.closing++
		}
		if kind != proxy.Suspend {
			p.calls[o.Request] = call{chat: ch, kind: kind}
		}
		p.mu.Unlock()
		if kind == proxy.Suspend {
			token := o.Request
			// NOTE: posted from a goroutine of its own, so this one never
			// waits on the forwarder, which may wait on the proxy, which may
			// wait for room on this chat's Out.
			go p.post(func() {
				if !ch.ended {
					ch.in <- proxy.Inbound{Answers: token, Reply: proxy.EmptyResult{}}
				}
				p.leave(ch, false)
			})
			continue
		}
		p.adapt.Out <- o
	}
}
