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
	adapt *acp.Conn
	// returns carry what a call on adapt returned to the forwarder, so that it
	// keeps its place among the adapter's messages.
	returns chan func()
	stop    context.CancelCauseFunc // ends the attach: nil detaches, session.ErrServed ends the adapter too
	done    chan struct{}           // closed once the attach has returned
	err     error                   // why the attach returned, once done

	mu      sync.Mutex
	chats   map[proxy.ChatID]*chat // by ID; a new chat joins once its open names it
	all     map[*chat]bool         // every chat held, named or not
	closing int                    // closes whose answers have not come back
	closed  bool                   // the last chat to leave was closed, not suspended
	over    bool                   // the attach is being given up
}

// attach attaches dir's project: its workspace, and its adapter, started
// when none runs and greeted with the client's hello. An adapter that already
// ran was greeted by the connection that started it.
func (c *connection) attach(ctx context.Context, dir proxy.Path) (*project, error) {
	s := c.server
	actx, stop := context.WithCancelCause(context.Background())
	in, toAdapter := io.Pipe()
	fromAdapter, out := io.Pipe()
	ready := make(chan bool, 1)
	p := &project{
		conn: c, dir: dir, returns: make(chan func()), stop: stop, done: make(chan struct{}),
		chats: map[proxy.ChatID]*chat{}, all: map[*chat]bool{},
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
	p.adapt = acp.NewConn(actx, fromAdapter, toAdapter, s.cfg.ACP, acp.Agent, s.log)
	go p.forward()
	fail := func(err error, cause error) (*project, error) {
		stop(cause)
		<-p.done
		return nil, err
	}
	paths, err := s.deps.paths(ctx, string(dir))
	if err != nil {
		return fail(err, nil)
	}
	p.paths = paths
	if started {
		answer, err := callOnce(ctx, p.adapt, c.hello)
		if err != nil {
			return fail(fmt.Errorf("claude: the adapter of %s refused the hello: %w", dir, err), session.ErrServed)
		}
		got, ok := answer.Result().(proxy.HandshakeResult)
		if !ok || !got.Handshake.Covers(c.offered) {
			return fail(fmt.Errorf("claude: the adapter of %s offers less than the client was told", dir), session.ErrServed)
		}
	}
	return p, nil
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

// wait waits for the attach to return, and is why it did.
func (p *project) wait() error {
	<-p.done
	return p.err
}

// forward hands each chat what the adapter sent of it, and the returns of the
// calls made through the chats, in the order they arrived; what names no chat
// held goes to the connection. Once the adapter's connection ends, every chat
// of the project ends with it.
func (p *project) forward() {
	for {
		select {
		case ret := <-p.returns:
			ret()
		case in, ok := <-p.adapt.Receive():
			if !ok {
				p.ended()
				return
			}
			in = p.inbound(in)
			p.mu.Lock()
			ch := p.chats[in.Message.Chat()]
			p.mu.Unlock()
			if ch != nil && in.Message.Chat() != "" {
				ch.inbox.push(in)
			} else {
				p.conn.inbox.push(in)
			}
		}
	}
}

// abort stops delivering to every chat of the project, whose reader has gone.
func (p *project) abort() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for ch := range p.all {
		ch.inbox.abort()
	}
}

// ended ends every chat of the project and drops it from the connection.
func (p *project) ended() {
	p.mu.Lock()
	p.over = true
	chats := make([]*chat, 0, len(p.all))
	for ch := range p.all {
		chats = append(chats, ch)
	}
	p.mu.Unlock()
	for _, ch := range chats {
		ch.inbox.close()
	}
	p.stop(nil)
	p.conn.forget(p)
	if err := p.adapt.Err(); err != nil {
		p.conn.server.log.Printf("adapter of %s: %v", p.dir, err)
	}
}

// inbound is what the adapter sent, its paths mapped to this workstation, and
// the answer the client gives mapped back.
func (p *project) inbound(in proxy.Inbound) proxy.Inbound {
	in.Message = in.Message.Mapped(toLocal(p.paths))
	if in.Answer != nil {
		in.Answer = mappedAnswer{a: in.Answer, back: toRemote(p.paths)}
	}
	return in
}

// chat is a new chat of the project for the chat id names, "" for one the
// open is to name.
func (p *project) chat(id proxy.ChatID) *chat {
	ch := &chat{project: p, id: id, inbox: newInbox(), fresh: true}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.all[ch] = true
	if id != "" {
		p.chats[id] = ch
	}
	return ch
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

// mappedAnswer answers the adapter's request with the client's answer, its
// paths mapped back to the remote.
type mappedAnswer struct {
	a    proxy.Answer
	back func(proxy.Path) proxy.Path
}

func (m mappedAnswer) Return(msg proxy.Message) error { return m.a.Return(msg.Mapped(m.back)) }
func (m mappedAnswer) Reply(r proxy.Result) error     { return m.a.Reply(r) }
func (m mappedAnswer) Fail(err error) error           { return m.a.Fail(mapError(err, m.back)) }

// chat is one chat of a project, as the proxy holds it.
type chat struct {
	project *project
	inbox   *inbox
	id      proxy.ChatID // empty until the open names it
	shown   bool         // the client shows it: an open went through it, and no suspend or close since
	// fresh is a chat the proxy has not sent the message it was found for
	// yet: it holds the project as a shown one does.
	fresh bool
}

var _ proxy.Chat = (*chat)(nil)

func (ch *chat) Receive() <-chan proxy.Inbound { return ch.inbox.out }

func (ch *chat) Err() error {
	select {
	case <-ch.project.done:
		return ch.project.err
	default:
		return nil
	}
}

// Call passes msg on to the adapter, its paths mapped to the remote, and
// returns its answer mapped back, in order with what the adapter sent of the
// chat. An open shows the chat, and its answer names a new one; a close ends
// the chat once it is answered.
func (ch *chat) Call(ctx context.Context, msg proxy.Message, returned func(proxy.Message, error)) error {
	p := ch.project
	kind := msg.Kind()
	p.mu.Lock()
	ch.fresh = false
	switch kind {
	case proxy.Open:
		ch.shown = true
	case proxy.Close:
		p.closing++
	}
	p.mu.Unlock()
	err := p.adapt.Call(ctx, msg.Mapped(toRemote(p.paths)), func(answer proxy.Message, err error) {
		if err != nil {
			answer, err = nil, mapError(err, toLocal(p.paths))
		} else {
			answer = answer.Mapped(toLocal(p.paths))
		}
		ret := func() {
			ch.answered(kind, answer, err)
			ch.inbox.pushReturn(func() { returned(answer, err) })
		}
		select {
		case p.returns <- ret:
		case <-p.done:
			ret()
		}
	})
	if err != nil {
		p.mu.Lock()
		if kind == proxy.Close {
			p.closing--
		}
		p.mu.Unlock()
	}
	return err
}

// answered acts on the answer to the client's kind of message: an open's
// names the chat, and a close's ends it.
func (ch *chat) answered(kind proxy.Kind, answer proxy.Message, err error) {
	p := ch.project
	switch kind {
	case proxy.Open:
		p.mu.Lock()
		if err == nil && answer.Chat() != "" && ch.id == "" {
			ch.id = answer.Chat()
			p.chats[ch.id] = ch
		}
		p.mu.Unlock()
	case proxy.Close:
		p.mu.Lock()
		p.closing--
		delete(p.all, ch)
		if p.chats[ch.id] == ch {
			delete(p.chats, ch.id)
		}
		p.mu.Unlock()
		ch.inbox.closeAfterReturns()
		p.leave(ch, true)
	}
}

func (ch *chat) Notify(msg proxy.Message) error {
	return ch.project.adapt.Notify(msg.Mapped(toRemote(ch.project.paths)))
}

// Leave is the client no longer showing the chat.
func (ch *chat) Leave() { ch.project.leave(ch, false) }
