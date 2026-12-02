package claude

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"

	"github.com/zerlok/hermod/internal/adapters/acp"
	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
)

// project is the adapter of one local directory's workspace, attached for
// the chats the client opens there: every chat of the directory runs in it,
// and it is given up once the client shows none of them. One loop owns what
// it keeps: the adapter, every chat's Out and context, and new chats reach it
// on channels.
type project struct {
	conn  *connection
	dir   proxy.Path
	log   *slog.Logger // the project's log, once its attach is ready
	paths pathmap.Map
	adapt proxy.Channel
	stop  context.CancelCauseFunc // ends the attach: nil detaches, session.ErrServed ends the adapter too
	done  chan struct{}           // closed once the attach has returned
	err   error                   // why the attach returned, once done

	joins   chan joinChat // new chats, from Chat
	stopped chan struct{} // closed once the loop has returned

	// The loop's own.
	chats   map[proxy.ChatID]*chat // by ID; a new chat joins once its open names it
	all     map[*chat]bool         // every chat whose Out the proxy has not closed
	calls   map[proxy.Token]call   // the requests passed on to the adapter, by token
	toProxy []delivery             // what the chats' In and the connection have not taken yet, in order
	// toAdapter is what the adapter's Out has not taken yet, in order: the
	// loop never waits on the adapter, which may itself wait to be read.
	toAdapter []proxy.Outbound
	closing   int  // closes whose answers have not come back
	closed    bool // the last chat to leave was closed, not suspended
	over      bool // the attach is being given up
}

// call is a request a chat passed on to the adapter: the chat its answer goes
// back to, and what the request means.
type call struct {
	chat *chat
	kind proxy.Kind
}

// joinChat is a new chat for the loop to hold, or the error it cannot be
// held with.
type joinChat struct {
	chat  *chat
	reply chan error
}

// delivery is one thing the loop holds for the proxy: a message for a chat's
// In or for the connection, or, when close, a chat's In to close after what
// came before.
type delivery struct {
	to    chan<- proxy.Inbound
	in    proxy.Inbound
	close bool
}

// errGivenUp is a chat for a project that is given up: it joins a new attach.
var errGivenUp = errors.New("claude: the project is given up")

// attach attaches dir's project: its workspace, and its adapter, started
// when none runs and greeted with the client's hello, which must be answered
// with at least what offered offers. An adapter that already ran was greeted
// by the connection that started it.
func (c *connection) attach(ctx context.Context, dir proxy.Path, hello proxy.Message, offered proxy.Handshake) (*project, error) {
	s := c.server
	// Until the project joins, the loop holds the directory as being
	// attached, and a failed attach must say it ended.
	joined := false
	defer func() {
		if !joined {
			c.abandon(dir)
		}
	}()
	actx, stop := context.WithCancelCause(c.ctx)
	in, toAdapter := io.Pipe()
	fromAdapter, out := io.Pipe()
	ready := make(chan session.Ready, 1)
	p := &project{
		conn: c, dir: dir, stop: stop, done: make(chan struct{}),
		joins: make(chan joinChat), stopped: make(chan struct{}),
		chats: map[proxy.ChatID]*chat{}, all: map[*chat]bool{}, calls: map[proxy.Token]call{},
	}
	var tree workspace.Worktree
	if s.cfg.MainWorktree != nil {
		if main, root, ok := s.cfg.MainWorktree(ctx, string(dir)); ok {
			tree = workspace.Worktree{Main: main, Root: root}
		}
	}
	opts := append(append([]session.AttachOption(nil), s.cfg.Attach...),
		session.WithDir(string(dir), tree),
		session.WithStreams(workspace.Streams{In: in, Out: out}),
	)
	if s.cfg.Identity != nil {
		opts = append(opts, session.WithIdentity(s.cfg.Identity(ctx, string(dir))))
	}
	go func() {
		defer close(p.done)
		p.err = s.deps.serve(actx, session.Server{Process: s.agent.Adapter, Ready: ready, Errors: s.cfg.Errors}, opts...)
		_ = out.CloseWithError(io.EOF)
		_ = in.Close()
	}()
	var r session.Ready
	select {
	case r = <-ready:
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
	p.log = r.Log
	if p.log == nil {
		p.log = s.log
	}
	p.adapt = acp.NewConn(actx, fromAdapter, toAdapter, s.cfg.ACP, acp.Agent, p.log).Channel()
	joined = true
	if !c.join(p) {
		stop(nil)
		close(p.adapt.Out)
		<-p.done
		return nil, errClosed
	}
	if r.Started {
		if err := p.greet(ctx, hello, offered); err != nil {
			// NOTE: the loop still runs, to end the project as any other:
			// given up from the start, no chat joins it.
			p.over = true
			p.stop(session.ErrServed)
			go p.run()
			<-p.done
			return nil, err
		}
	}
	go p.run()
	return p, nil
}

// greet greets the adapter the attach started with the client's hello, and
// refuses it unless it offers at least offered. It runs before the loop, so
// it reads the adapter itself: what names no chat goes to the connection.
func (p *project) greet(ctx context.Context, hello proxy.Message, offered proxy.Handshake) error {
	if hello == nil {
		return errors.New("claude: the client has not said hello")
	}
	t := proxy.NewToken()
	p.adapt.Out <- proxy.Outbound{Message: hello, Context: ctx, Request: t}
	for {
		select {
		case in, ok := <-p.adapt.In:
			switch {
			case !ok:
				<-p.done
				return errors.Join(fmt.Errorf("claude: the adapter of %s ended before its hello was answered", p.dir), p.err)
			case in.Answers == t && in.Err != nil:
				return fmt.Errorf("claude: the adapter of %s refused the hello: %w", p.dir, in.Err)
			case in.Answers == t:
				got, ok := in.Message.Result().(proxy.HandshakeResult)
				if !ok || !got.Handshake.Covers(offered) {
					return fmt.Errorf("claude: the adapter of %s offers less than the client was told", p.dir)
				}
				return nil
			case in.Answers != 0:
				p.log.Warn(fmt.Sprintf("adapter of %s: dropped an answer to a request it was not passed", p.dir))
			default:
				p.conn.fromProjects <- p.inbound(in)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// arm is one case of the loop's select and what handles it.
type arm struct {
	c      reflect.SelectCase
	handle func(v reflect.Value, ok bool)
}

// recv is the arm that receives from ch, handled by handle with what it
// received, or with ok false once ch is closed.
func recv[T any](ch <-chan T, handle func(v T, ok bool)) arm {
	return arm{
		c: reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)},
		handle: func(v reflect.Value, ok bool) {
			var t T
			if ok {
				// NOTE: v came from ch, so it is a T.
				t = v.Interface().(T)
			}
			handle(t, ok)
		},
	}
}

// send is the arm that sends v on ch, handled by sent once it is taken.
func send[T any](ch chan<- T, v T, sent func()) arm {
	return arm{
		c:      reflect.SelectCase{Dir: reflect.SelectSend, Chan: reflect.ValueOf(ch), Send: reflect.ValueOf(v)},
		handle: func(reflect.Value, bool) { sent() },
	}
}

// run is the loop: it waits for whatever comes first of what the adapter
// sends, a new chat, the proxy or the adapter taking what is held for it,
// what the proxy sends a chat, and a chat's end. It reads the adapter only
// once what came before is taken. Once the adapter's connection has ended it ends every
// chat, and returns once the proxy has closed each chat's Out: the adapter's
// Out closes then.
func (p *project) run() {
	defer close(p.stopped)
	if p.over {
		p.conn.forgets <- forget{project: p}
	}
	adapterIn := p.adapt.In
	for {
		for len(p.toProxy) > 0 && p.toProxy[0].close {
			close(p.toProxy[0].to)
			p.toProxy = p.toProxy[1:]
		}
		if adapterIn == nil && len(p.all) == 0 && len(p.toProxy) == 0 {
			close(p.adapt.Out)
			p.conn.forgets <- forget{project: p, last: true}
			return
		}
		arms := []arm{
			recv(p.joins, func(j joinChat, _ bool) { j.reply <- p.join(j.chat) }),
		}
		switch {
		case len(p.toProxy) > 0:
			arms = append(arms, send(p.toProxy[0].to, p.toProxy[0].in, func() { p.toProxy = p.toProxy[1:] }))
		case adapterIn != nil:
			arms = append(arms, recv(adapterIn, func(in proxy.Inbound, ok bool) {
				if !ok {
					adapterIn = nil
					p.ended()
					return
				}
				p.fromAdapter(in)
			}))
		}
		if len(p.toAdapter) > 0 {
			arms = append(arms, send(p.adapt.Out, p.toAdapter[0], func() { p.toAdapter = p.toAdapter[1:] }))
		}
		for ch := range p.all {
			arms = append(arms, recv(ch.out, func(o proxy.Outbound, ok bool) {
				if !ok {
					p.end(ch, false)
					delete(p.all, ch)
					return
				}
				p.fromChat(ch, o)
			}))
			if !ch.ended {
				arms = append(arms, recv(ch.ctx.Done(), func(struct{}, bool) { p.end(ch, false) }))
			}
		}
		cases := make([]reflect.SelectCase, len(arms))
		for i, a := range arms {
			cases[i] = a.c
		}
		chosen, v, ok := reflect.Select(cases)
		arms[chosen].handle(v, ok)
	}
}

// join holds ch, unless the project is given up.
func (p *project) join(ch *chat) error {
	if p.over {
		return errGivenUp
	}
	p.all[ch] = true
	if ch.id != "" {
		p.chats[ch.id] = ch
	}
	return nil
}

// deliver holds in for to, after what is held already.
func (p *project) deliver(to chan<- proxy.Inbound, in proxy.Inbound) {
	p.toProxy = append(p.toProxy, delivery{to: to, in: in})
}

// fromAdapter routes one thing the adapter sent: of a chat held to that chat,
// mapped to this workstation, and what names no chat held to the connection.
func (p *project) fromAdapter(in proxy.Inbound) {
	if in.Answers != 0 {
		p.answered(in)
		return
	}
	in = p.inbound(in)
	if ch := p.chats[in.Message.Chat()]; ch != nil && in.Message.Chat() != "" {
		p.deliver(ch.in, in)
		return
	}
	p.deliver(p.conn.fromProjects, in)
}

// answered hands an answer to the chat that asked, mapped to this
// workstation. An open's answer names a new chat, and a close's ends the chat
// once it is handed over.
func (p *project) answered(in proxy.Inbound) {
	c, ok := p.calls[in.Answers]
	if !ok {
		p.log.Warn(fmt.Sprintf("adapter of %s: dropped an answer to a request it was not passed", p.dir))
		return
	}
	delete(p.calls, in.Answers)
	in = p.inbound(in)
	ch := c.chat
	p.deliver(ch.in, in)
	switch c.kind {
	case proxy.Open:
		if in.Err == nil && in.Message != nil && in.Message.Chat() != "" && ch.id == "" {
			ch.id = in.Message.Chat()
			p.chats[ch.id] = ch
		}
	case proxy.Close:
		p.closing--
		p.end(ch, true)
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

// fromChat passes on what the proxy sends a chat, its paths mapped to the
// remote. An open shows the chat, and a suspend hides it: a suspend never
// reaches the adapter, which would end the chat, and is answered here. What
// the proxy sends a chat that has ended is dropped: its In is closing, so
// nothing could be answered, and the proxy fails what it asked once In has
// closed.
func (p *project) fromChat(ch *chat, o proxy.Outbound) {
	if ch.ended {
		return
	}
	if o.Message != nil {
		o.Message = o.Message.Mapped(toRemote(p.paths))
	}
	if o.Err != nil {
		o.Err = mapError(o.Err, toRemote(p.paths))
	}
	if o.Request == 0 {
		p.toAdapter = append(p.toAdapter, o)
		return
	}
	kind := o.Message.Kind()
	ch.fresh = false
	switch kind {
	case proxy.Suspend:
		p.deliver(ch.in, proxy.Inbound{Answers: o.Request, Reply: proxy.EmptyResult{}})
		p.leave(ch, false)
		return
	case proxy.Open:
		ch.shown = true
	case proxy.Close:
		p.closing++
	}
	p.calls[o.Request] = call{chat: ch, kind: kind}
	p.toAdapter = append(p.toAdapter, o)
}

// ended ends every chat of the project, and the attach, once the adapter's
// connection has ended.
func (p *project) ended() {
	if !p.over {
		p.over = true
		p.conn.forgets <- forget{project: p}
	}
	for ch := range p.all {
		p.end(ch, false)
	}
	p.stop(nil)
	if err := p.adapt.Ended(); err != nil {
		p.log.Warn(fmt.Sprintf("adapter of %s: %v", p.dir, err))
	}
}

// end ends ch: its In closes after what is held for it, and the project no
// longer routes to it. A chat the client closed may leave the project showing
// none.
func (p *project) end(ch *chat, closed bool) {
	if ch.ended {
		return
	}
	ch.ended = true
	if p.chats[ch.id] == ch {
		delete(p.chats, ch.id)
	}
	for t, c := range p.calls {
		if c.chat == ch {
			delete(p.calls, t)
		}
	}
	p.toProxy = append(p.toProxy, delivery{to: ch.in, close: true})
	p.leave(ch, closed)
}

// chat is a new chat of the project for the chat id names, "" for one the
// open is to name, lasting as long as ctx.
func (p *project) chat(ctx context.Context, id proxy.ChatID) (proxy.Channel, error) {
	ch := &chat{project: p, id: id, ctx: ctx, in: make(chan proxy.Inbound), out: make(chan proxy.Outbound, proxy.OutBuffer), fresh: true}
	j := joinChat{chat: ch, reply: make(chan error, 1)}
	select {
	case p.joins <- j:
	case <-p.stopped:
		return proxy.Channel{}, errGivenUp
	}
	if err := <-j.reply; err != nil {
		return proxy.Channel{}, err
	}
	return proxy.Channel{In: ch.in, Out: ch.out, Err: ch.err}, nil
}

// leave is the client no longer showing ch. Showing none of the project's
// chats, with no close waiting for its answer, the project is given up: its
// adapter keeps running, unless the last chat to leave was closed and the
// program runs no conversation of the directory any more.
func (p *project) leave(ch *chat, closed bool) {
	ch.shown, ch.fresh = false, false
	p.closed = closed
	if p.over || p.closing > 0 {
		return
	}
	for other := range p.all {
		if !other.ended && (other.shown || other.fresh) {
			return
		}
	}
	p.over = true
	p.conn.forgets <- forget{project: p}
	go p.giveUp(p.closed)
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
			p.log.Warn(fmt.Sprintf("adapter of %s: keeping it: %v", p.dir, err))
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
	id      proxy.ChatID    // empty until the open names it
	ctx     context.Context // the chat lasts as long as it
	in      chan proxy.Inbound
	out     chan proxy.Outbound
	shown   bool // the client shows it: an open went through it, and no suspend or close since
	// fresh is a chat the proxy has not sent the message it was found for
	// yet: it holds the project as a shown one does.
	fresh bool
	ended bool // its In is closed, or is to close after what is held for it
}

func (ch *chat) err() error {
	select {
	case <-ch.project.done:
		return ch.project.err
	default:
		return nil
	}
}
