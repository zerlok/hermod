package proxy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
)

// side is one end the router talks to: the client, the agent's connection,
// or one chat.
type side struct {
	name  string
	ch    Channel
	chat  *chat // the chat this side is; nil for the client and the connection
	ended bool  // In is closed: nothing more is sent to it
	// queue is what the side has not taken from Out yet, in order. The loop
	// sends it only while the side takes it, so a side slow to take waits on
	// no other.
	queue []Outbound
}

// send hands out to the side, after what it has not taken yet, unless it has
// ended.
func (s *side) send(out Outbound) {
	if !s.ended {
		s.queue = append(s.queue, out)
	}
}

// taking is the arm that hands the side the first of its queue, when it holds
// any.
func (s *side) taking(arms []arm) []arm {
	if len(s.queue) == 0 {
		return arms
	}
	return append(arms, arm{
		c: reflect.SelectCase{Dir: reflect.SelectSend, Chan: reflect.ValueOf(s.ch.Out), Send: reflect.ValueOf(s.queue[0])},
		handle: func(reflect.Value, bool) (bool, error) {
			s.queue = s.queue[1:]
			return false, nil
		},
	})
}

// flush hands the side what it has not taken yet, then closes its Out.
func (s *side) flush() {
	for _, o := range s.queue {
		s.ch.Out <- o
	}
	s.queue = nil
	close(s.ch.Out)
}

// callKind is what the router does when a request it passed on is answered.
type callKind int

const (
	passCall  callKind = iota // only pass the answer back
	openCall                  // the chat opens with the answer
	closeCall                 // pass the answer back to the client of a closed chat
)

// pending is a request the router passed on, by the token it was sent under:
// the side it went to, the side whose request it passes on and that request's
// token, and what the answer does. A close keeps the client's request, which
// is passed on again when its chat ends before answering it.
type pending struct {
	to, from *side
	answers  Token
	kind     callKind
	chat     *chat
	close    *Inbound
}

// chat is one chat the router holds, and what the client sees of it.
type chat struct {
	ctl    *ChatControl
	side   *side
	cancel context.CancelFunc
	// closed is set once the client closed the chat: what it still sends goes
	// to the client as a message of no chat.
	closed bool
}

// found is what a lookup of a chat's Channel brought: the message it was
// looked up for, and the Channel or why there is none.
type found struct {
	in     Inbound
	ch     Channel
	cancel context.CancelFunc
	err    error
}

// router is what Serve keeps across messages.
type router struct {
	req    Request
	client *side

	conn       Connection // nil until the client's hello
	connSide   *side
	connCtx    context.Context
	connCancel context.CancelFunc

	chats   map[ChatID]*chat // by ID; a new chat once its open's answer names it
	sides   []*side          // every chat's side, held or not yet named
	pending map[Token]pending
	// finding holds what the client sent of a chat while its Channel is looked
	// up, in order: it is routed once the Channel is found.
	finding map[ChatID][]Inbound
	// reclosing is the client's closes passed on again, by the client's
	// token: a close is passed on again once.
	reclosing map[Token]bool
	found     chan found
	lookups   sync.WaitGroup
	stopped   chan struct{} // closed once the loop has returned
}

func newRouter(req Request) *router {
	return &router{
		req:       req,
		client:    &side{name: "client", ch: req.Client},
		chats:     map[ChatID]*chat{},
		pending:   map[Token]pending{},
		finding:   map[ChatID][]Inbound{},
		reclosing: map[Token]bool{},
		found:     make(chan found),
		stopped:   make(chan struct{}),
	}
}

// arm is one case of the loop's select and what handles it. A handler that
// returns stop, or an error, ends the loop with that error.
type arm struct {
	c      reflect.SelectCase
	handle func(v reflect.Value, ok bool) (stop bool, err error)
}

// recv is the arm that receives from ch, handled by handle with what it
// received, or with ok false once ch is closed.
func recv[T any](ch <-chan T, handle func(v T, ok bool) (stop bool, err error)) arm {
	return arm{
		c: reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)},
		handle: func(v reflect.Value, ok bool) (bool, error) {
			var t T
			if ok {
				// NOTE: v came from ch, so it is a T.
				t = v.Interface().(T)
			}
			return handle(t, ok)
		},
	}
}

// run waits for whatever arrives first and handles it, until the client, the
// agent's connection or ctx ends.
func (r *router) run(ctx context.Context) error {
	r.connCtx, r.connCancel = context.WithCancel(ctx)
	defer close(r.stopped)
	for {
		arms := r.arms(ctx)
		cases := make([]reflect.SelectCase, len(arms))
		for i, a := range arms {
			cases[i] = a.c
		}
		chosen, v, ok := reflect.Select(cases)
		if stop, err := arms[chosen].handle(v, ok); stop || err != nil {
			return err
		}
	}
}

// arms are what the loop waits on now: ctx's end, the client, the chats
// looked up, the agent's connection once there is one, and every chat, and
// each side taking what is queued for it.
func (r *router) arms(ctx context.Context) []arm {
	arms := []arm{
		recv(ctx.Done(), func(struct{}, bool) (bool, error) { return true, nil }),
		recv(r.client.ch.In, func(in Inbound, ok bool) (bool, error) {
			if !ok {
				return true, r.client.ch.Ended()
			}
			return false, r.fromClient(in)
		}),
		recv(r.found, func(f found, _ bool) (bool, error) { return false, r.chatFound(f) }),
	}
	if r.connSide != nil {
		arms = append(arms, recv(r.connSide.ch.In, func(in Inbound, ok bool) (bool, error) {
			if !ok {
				r.connSide.ended = true
				return true, connectionEnded(r.connSide.ch.Ended())
			}
			return false, r.fromConnection(in)
		}))
	}
	for _, s := range r.sides {
		arms = append(arms, recv(s.ch.In, func(in Inbound, ok bool) (bool, error) {
			if !ok {
				r.chatEnded(s)
				return false, nil
			}
			return false, r.fromChat(s, in)
		}))
	}
	arms = r.client.taking(arms)
	if r.connSide != nil {
		arms = r.connSide.taking(arms)
	}
	for _, s := range r.sides {
		arms = s.taking(arms)
	}
	return arms
}

// stop ends the agent's connection and every chat, hands each side what is
// queued for it, and waits until each side it opened has ended: the agent
// gives up what it started within its own teardown. Every side is drained at
// once, since one side's end may wait for another's message to be taken.
func (r *router) stop() error {
	if r.connCancel != nil {
		r.connCancel()
	}
	r.lookups.Wait()
	var drained sync.WaitGroup
	drain := func(s *side) {
		drained.Go(s.flush)
		drained.Go(func() {
			for range s.ch.In {
			}
		})
	}
	for _, s := range r.sides {
		s.chat.cancel()
		drain(s)
	}
	drained.Go(r.client.flush)
	if r.connSide != nil && !r.connSide.ended {
		drain(r.connSide)
	} else if r.connSide != nil {
		close(r.connSide.ch.Out)
	}
	drained.Wait()
	return nil
}

func connectionEnded(err error) error {
	if err == nil {
		return errors.New("hermod: the agent's connection ended")
	}
	return fmt.Errorf("hermod: the agent's connection ended: %w", err)
}

// fromClient routes what the client sent.
func (r *router) fromClient(in Inbound) error {
	if in.Answers != 0 {
		r.answered(r.client, in)
		return nil
	}
	msg := in.Message
	if msg.Kind() == Connect {
		return r.connect(in)
	}
	if r.conn == nil {
		r.fail(in, errors.New("hermod: the client has not started its connection"))
		return nil
	}
	id := msg.Chat()
	if queued, ok := r.finding[id]; ok && id != "" {
		r.finding[id] = append(queued, in)
		return nil
	}
	c, held := r.chats[id]
	held = held && id != ""
	switch msg.Kind() {
	case List:
		r.pass(in, r.client, r.connSide, passCall, nil)
		return nil
	case Open, Close:
		if held {
			return r.deliver(c, in)
		}
		r.find(in)
		return nil
	case Suspend:
		if !held {
			r.reply(in, EmptyResult{}) // the client shows nothing of it
			return nil
		}
		return r.deliver(c, in)
	case Pass:
		if !held {
			r.fail(in, fmt.Errorf("hermod: no chat %q is open", id))
			return nil
		}
		return r.deliver(c, in)
	}
	return fmt.Errorf("proxy: unhandled message kind %s", msg.Kind())
}

// connect opens the agent's connection, once, and passes the client's hello
// on to it.
func (r *router) connect(in Inbound) error {
	if r.conn != nil {
		r.fail(in, errors.New("hermod: the client has started its connection already"))
		return nil
	}
	conn, err := r.req.Agent.Connect(r.connCtx)
	if err != nil {
		r.fail(in, err)
		return nil
	}
	r.conn = conn
	r.connSide = &side{name: "connection", ch: conn.Channel()}
	r.pass(in, r.client, r.connSide, passCall, nil)
	return nil
}

// pass passes in on from one side to another: a notification at once, and a
// request under a token of its own, whose answer the router brings back.
func (r *router) pass(in Inbound, from, to *side, kind callKind, c *chat) {
	if in.Request == 0 {
		to.send(Outbound{Message: in.Message})
		return
	}
	if to.ended {
		r.failOn(from, in.Request, fmt.Errorf("hermod: the %s has ended", to.name))
		return
	}
	t := NewToken()
	p := pending{to: to, from: from, answers: in.Request, kind: kind, chat: c}
	if kind == closeCall && from == r.client {
		if r.reclosing[in.Request] {
			delete(r.reclosing, in.Request)
		} else {
			p.close = &in
		}
	}
	r.pending[t] = p
	to.send(Outbound{Message: in.Message, Context: in.Context, Request: t})
}

// answered brings back what a side answered to a request the router passed
// it, to the side whose request that was.
func (r *router) answered(on *side, in Inbound) {
	p, ok := r.pending[in.Answers]
	if !ok || p.to != on {
		r.req.Log.Warn(fmt.Sprintf("dropped an answer from the %s to a request it was not asked", on.name))
		return
	}
	delete(r.pending, in.Answers)
	if p.kind == openCall && !p.chat.closed {
		if err := r.opened(p, in); err != nil {
			r.req.Log.Warn(fmt.Sprintf("chat %q: %v", p.chat.ctl.ID(), err))
		}
		return
	}
	p.from.send(Outbound{Answers: p.answers, Message: in.Message, Reply: in.Reply, Err: in.Err})
}

// opened is the answer to a chat's open: the chat's state answers the client
// and names the chat.
func (r *router) opened(p pending, in Inbound) error {
	c := p.chat
	ok, err := c.ctl.Answered(p.answers, in.Message, in.Reply, in.Err)
	if err != nil {
		return err
	}
	if !ok {
		// A chat suspended or closed while it opened, or opened again since,
		// stays as it is, and the client's request still gets its answer.
		p.from.send(Outbound{Answers: p.answers, Message: in.Message, Reply: in.Reply, Err: in.Err})
		return nil
	}
	id := c.ctl.ID()
	if id == "" {
		// A new chat whose open failed has no ID the client could name.
		r.req.Log.Warn("the answer to an open names no chat; the chat cannot be reached")
		c.cancel()
		return nil
	}
	if held, ok := r.chats[id]; ok && held != c {
		r.req.Log.Warn(fmt.Sprintf("chat %q opened again in another chat of the agent's; the later one is kept", id))
	}
	r.chats[id] = c
	return nil
}

// find looks the Channel of a message's chat up, outside the loop: finding it
// may start what runs it.
func (r *router) find(in Inbound) {
	id := in.Message.Chat()
	if id != "" {
		r.finding[id] = nil
	}
	ctx, cancel := context.WithCancel(r.connCtx)
	r.lookups.Go(func() {
		ch, err := r.conn.Chat(ctx, in.Message)
		if err != nil {
			cancel()
		}
		res := found{in: in, ch: ch, cancel: cancel, err: err}
		select {
		case r.found <- res:
		case <-r.stopped:
			if err == nil {
				// Nobody routes to the chat any more.
				cancel()
				close(ch.Out)
				for range ch.In {
				}
			}
		}
	})
}

// findAgain looks a client's message's chat up once more, after a lookup of
// the chat already under way when there is one.
func (r *router) findAgain(in Inbound) {
	id := in.Message.Chat()
	if queued, ok := r.finding[id]; ok && id != "" {
		r.finding[id] = append(queued, in)
		return
	}
	r.find(in)
}

// chatFound routes what a lookup was for, and what waited for it.
func (r *router) chatFound(f found) error {
	id := f.in.Message.Chat()
	queued := r.finding[id]
	delete(r.finding, id)
	if f.err != nil {
		r.fail(f.in, f.err)
		for _, q := range queued {
			r.fail(q, f.err)
		}
		return nil
	}
	c := &chat{cancel: f.cancel}
	c.side = &side{name: "chat", ch: f.ch, chat: c}
	c.ctl = newChat(id, func(in Inbound) error { r.toClient(c.side, in); return nil },
		func(request Token, msg Message, reply Result, err error) error {
			r.client.send(Outbound{Answers: request, Message: msg, Reply: reply, Err: err})
			return nil
		})
	if id != "" {
		r.chats[id] = c
	}
	r.sides = append(r.sides, c.side)
	if err := r.deliver(c, f.in); err != nil {
		return err
	}
	for _, q := range queued {
		if err := r.fromClient(q); err != nil {
			return err
		}
	}
	return nil
}

// deliver hands the chat c a client's message for it.
func (r *router) deliver(c *chat, in Inbound) error {
	switch in.Message.Kind() {
	case Open:
		if in.Request == 0 {
			return errors.New("proxy: an open that is no request")
		}
		if err := c.ctl.Open(in.Request); err != nil {
			return err
		}
		r.pass(in, r.client, c.side, openCall, c)
		return nil
	case Suspend:
		if _, err := c.ctl.Suspend(); err != nil {
			return err
		}
	case Close:
		if _, err := c.ctl.Close(); err != nil {
			return err
		}
		r.forget(c)
		r.pass(in, r.client, c.side, closeCall, c)
		return nil
	}
	r.pass(in, r.client, c.side, passCall, c)
	return nil
}

// forget drops a closed chat, so the client's next message of it finds it
// again.
func (r *router) forget(c *chat) {
	c.closed = true
	if id := c.ctl.ID(); r.chats[id] == c {
		delete(r.chats, id)
	}
}

// fromConnection routes what the agent's connection sent: an answer back to
// the client, and anything else of no chat to the client.
func (r *router) fromConnection(in Inbound) error {
	if in.Answers != 0 {
		r.answered(r.connSide, in)
		return nil
	}
	r.toClient(r.connSide, in)
	return nil
}

// fromChat routes what a chat sent: an answer back to whoever asked, and
// anything else to the client as the chat's state allows.
func (r *router) fromChat(s *side, in Inbound) error {
	if in.Answers != 0 {
		r.answered(s, in)
		return nil
	}
	if s.chat.closed {
		r.toClient(s, in)
		return nil
	}
	return s.chat.ctl.Output(in)
}

// toClient hands the client what a side sent: a notification at once, and a
// request as one of the router's own, whose answer goes back to that side.
func (r *router) toClient(from *side, in Inbound) {
	r.pass(in, from, r.client, passCall, nil)
}

// chatEnded drops a chat whose side has ended: what it was asked is answered
// with an error, and the questions it held go unanswered, as its end of them
// has gone.
func (r *router) chatEnded(s *side) {
	s.ended = true
	c := s.chat
	if err := s.ch.Ended(); err != nil {
		r.req.Log.Warn(fmt.Sprintf("chat %q ended: %v", c.ctl.ID(), err))
	}
	for t, p := range r.pending {
		switch {
		case p.to == s && p.close != nil:
			// A close must reach the agent: the chat that ended before it was
			// answered, such as one the agent let go as the client hid it,
			// is found anew for it.
			delete(r.pending, t)
			r.reclosing[p.answers] = true
			r.findAgain(*p.close)
		case p.to == s:
			delete(r.pending, t)
			r.failOn(p.from, p.answers, fmt.Errorf("hermod: chat %q has ended", c.ctl.ID()))
		case p.from == s:
			delete(r.pending, t)
		}
	}
	r.forget(c)
	c.cancel()
	s.queue = nil
	close(s.ch.Out)
	for i, held := range r.sides {
		if held == s {
			r.sides = append(r.sides[:i], r.sides[i+1:]...)
			break
		}
	}
}

// fail answers a client's request with err; a notification has no answer, so
// its failure is only logged.
func (r *router) fail(in Inbound, err error) {
	if in.Request == 0 {
		r.req.Log.Warn(fmt.Sprintf("dropped a %s of chat %q: %v", in.Message.Kind(), in.Message.Chat(), err))
		return
	}
	delete(r.reclosing, in.Request)
	r.failOn(r.client, in.Request, err)
}

// failOn answers the request of token on s with err.
func (r *router) failOn(s *side, token Token, err error) {
	s.send(Outbound{Answers: token, Err: err})
}

// reply answers a client's request with a Result the proxy answers itself.
func (r *router) reply(in Inbound, result Result) {
	if in.Request != 0 {
		r.client.send(Outbound{Answers: in.Request, Reply: result})
	}
}
