package proxy

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// event is what reaches the router's one loop from elsewhere: a message a
// Chat or the connection sent, or what a call returned.
type event func(ctx context.Context) error

// router is what Serve keeps across messages: the agent's connection, and
// the Chat each chat the client names runs in.
type router struct {
	req     Request
	running context.Context // ends the forwarders and the calls
	conn    Connection      // nil until the client connects
	chats   map[ChatID]*chat
	// finding holds what the client sent for a chat while the connection
	// looks it up, in order: it is routed once the Chat is found.
	finding map[ChatID][]Inbound

	events     chan event
	forwarders sync.WaitGroup
	calls      sync.WaitGroup // the calls whose return has not reached the loop, which close waits for
}

// chat is one Chat the router holds and what the client sees of it.
type chat struct {
	ctl *ChatControl
	ch  Chat
	// closed is set once the client closed the chat: what the Chat still
	// sends goes to the client as a message of no chat.
	closed bool
	// returns carry the returns of the calls made through ch to its
	// forwarder, so that each keeps its place among the Chat's messages; gone
	// is closed once the forwarder has stopped.
	returns chan event
	gone    chan struct{}
}

// callKind is what the router does when a call through a Chat returns.
type callKind int

const (
	passCall  callKind = iota // only answer the client
	openCall                  // the chat opens with the answer
	closeCall                 // answer the client of a closed chat
)

func newRouter(running context.Context, req Request) *router {
	return &router{
		req:     req,
		running: running,
		chats:   map[ChatID]*chat{},
		finding: map[ChatID][]Inbound{},
		events:  make(chan event),
	}
}

// close closes the agent's connection, which ends every Chat, and stops the
// forwarders and the calls.
func (r *router) close(stop context.CancelFunc) error {
	var err error
	if r.conn != nil {
		err = r.conn.Close()
	}
	// stop ends the calls, and frees a goroutine blocked handing an event to
	// the loop that has returned.
	stop()
	r.forwarders.Wait()
	r.calls.Wait()
	return err
}

// post hands ev to the loop, unless the router has stopped.
func (r *router) post(ev event) {
	select {
	case r.events <- ev:
	case <-r.running.Done():
	}
}

// requestContext is the context a request in is passed on under: the
// client's own for it, for as long as the router runs.
func (r *router) requestContext(in Inbound) (context.Context, context.CancelFunc) {
	parent := in.Context
	if parent == nil {
		parent = r.running
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(r.running, cancel)
	return ctx, func() { stop(); cancel() }
}

func (r *router) fromClient(ctx context.Context, in Inbound) error {
	msg := in.Message
	if msg.Kind() == Connect {
		return r.connect(ctx, in)
	}
	if r.conn == nil {
		return r.fail(in, errors.New("hermod: the client has not started its connection"))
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
		r.list(in)
		return nil
	case Open, Close:
		if held {
			return r.deliver(c, in)
		}
		r.find(in)
		return nil
	case Suspend:
		if !held {
			return reply(in, EmptyResult{}) // the client shows nothing of it
		}
		return r.deliver(c, in)
	case Pass:
		if !held {
			return r.fail(in, fmt.Errorf("hermod: no chat %q is open", id))
		}
		return r.deliver(c, in)
	}
	return fmt.Errorf("proxy: unhandled message kind %s", msg.Kind())
}

// connect connects to the agent with the client's hello and answers with the
// agent's handshake. A client connects once.
func (r *router) connect(ctx context.Context, in Inbound) error {
	if r.conn != nil {
		return r.fail(in, errors.New("hermod: the client has started its connection already"))
	}
	conn, err := r.req.Agent.Connect(ctx, in.Message)
	if err != nil {
		return r.fail(in, err)
	}
	r.conn = conn
	r.forwarders.Go(func() { r.forwardConnection(conn) })
	if in.Answer == nil {
		return nil
	}
	return in.Answer.Return(conn.Handshake())
}

// list asks the connection for a directory's chats, without holding the
// loop, and answers the client from the loop.
func (r *router) list(in Inbound) {
	ctx, cancel := r.requestContext(in)
	r.calls.Go(func() {
		defer cancel()
		res, err := r.conn.List(ctx, in.Message)
		r.post(func(context.Context) error { return answer(in, res, err) })
	})
}

// find asks the connection for the Chat of a message, without holding the
// loop: finding it may start what runs it.
func (r *router) find(in Inbound) {
	id := in.Message.Chat()
	if id != "" {
		r.finding[id] = nil
	}
	ctx, cancel := r.requestContext(in)
	r.calls.Go(func() {
		defer cancel()
		ch, err := r.conn.Chat(ctx, in.Message)
		r.post(func(ctx context.Context) error { return r.found(ctx, in, ch, err) })
	})
}

// found routes in, and what waited for its chat, now that the Chat is found.
func (r *router) found(ctx context.Context, in Inbound, ch Chat, err error) error {
	id := in.Message.Chat()
	queued := r.finding[id]
	delete(r.finding, id)
	if err != nil {
		errs := []error{r.fail(in, err)}
		for _, q := range queued {
			errs = append(errs, r.fail(q, err))
		}
		return errors.Join(errs...)
	}
	c := r.hold(id, ch)
	if err := r.deliver(c, in); err != nil {
		return err
	}
	for _, q := range queued {
		if err := r.fromClient(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// hold keeps ch as the chat of id, "" for a new chat until its open names
// it, and carries what it sends into the loop.
func (r *router) hold(id ChatID, ch Chat) *chat {
	c := &chat{ctl: newChat(id, r.toClient), ch: ch, returns: make(chan event), gone: make(chan struct{})}
	if id != "" {
		r.chats[id] = c
	}
	r.forwarders.Go(func() {
		defer close(c.gone)
		r.forwardChat(c)
	})
	return c
}

// deliver hands the chat c a client's message for it.
func (r *router) deliver(c *chat, in Inbound) error {
	switch in.Message.Kind() {
	case Open:
		if in.Answer == nil {
			return errors.New("proxy: an open that is no request")
		}
		if err := c.ctl.Open(in.Answer); err != nil {
			return err
		}
		r.call(c, in, openCall)
		return nil
	case Suspend:
		waited, err := c.ctl.Suspend()
		if err != nil {
			return err
		}
		if waited {
			c.ch.Leave()
		}
		return reply(in, EmptyResult{})
	case Close:
		if _, err := c.ctl.Close(); err != nil {
			return err
		}
		r.forget(c)
		return r.send(c, in, closeCall)
	}
	return r.send(c, in, passCall)
}

// forget drops a closed chat, so the client's next message of it finds it
// again, and what its Chat still sends goes to the client as of no chat.
func (r *router) forget(c *chat) {
	c.closed = true
	if id := c.ctl.ID(); r.chats[id] == c {
		delete(r.chats, id)
	}
}

// send passes in on through c: a notification at once, a request as a call.
func (r *router) send(c *chat, in Inbound, kind callKind) error {
	if in.Answer == nil {
		return c.ch.Notify(in.Message)
	}
	r.call(c, in, kind)
	return nil
}

// call passes in's request on through c, and brings what it returns back
// into the loop in order with c's messages. A request that could not be sent
// returns its error the same way.
func (r *router) call(c *chat, in Inbound, kind callKind) {
	ctx, cancel := r.requestContext(in)
	returned := func(msg Message, err error) {
		defer r.calls.Done()
		cancel()
		r.back(c, func(ctx context.Context) error { return r.returned(c, in, kind, msg, err) })
	}
	r.calls.Add(1)
	if err := c.ch.Call(ctx, in.Message, returned); err != nil {
		// Called from the loop, the error cannot be handed to it here.
		go returned(nil, err)
	}
}

// back hands ev to c's forwarder, or to the loop once the forwarder has
// gone: a call cancelled as the Chat ended can return after it.
func (r *router) back(c *chat, ev event) {
	select {
	case c.returns <- ev:
	case <-c.gone:
		r.post(ev)
	case <-r.running.Done():
	}
}

// returned acts on what a call through c returned.
func (r *router) returned(c *chat, in Inbound, kind callKind, msg Message, err error) error {
	if kind != openCall {
		return answer(in, msg, err)
	}
	opened, aerr := c.ctl.Answered(in.Answer, msg, err)
	if aerr != nil {
		return aerr
	}
	if !opened {
		// A chat suspended or closed while it opened, or opened again since,
		// stays as it is, and the client's request still gets its answer.
		return answer(in, msg, err)
	}
	id := c.ctl.ID()
	if id == "" {
		// A new chat whose open failed has no ID the client could name.
		r.req.Log.Printf("the answer to an open names no chat; the chat cannot be reached")
		c.ch.Leave()
		return nil
	}
	if held, ok := r.chats[id]; ok && held != c {
		r.req.Log.Printf("chat %q opened again in another chat of the agent's; the later one is kept", id)
	}
	if !c.closed {
		r.chats[id] = c
	}
	return nil
}

// fromChat hands the client what a Chat sent, as the chat's state allows.
func (r *router) fromChat(c *chat, in Inbound) error {
	if c.closed {
		return r.toClient(in)
	}
	return c.ctl.Output(in)
}

// ended drops a Chat that has ended; the questions it held go unanswered,
// as the agent's end of them has gone.
func (r *router) ended(c *chat) error {
	if err := c.ch.Err(); err != nil {
		r.req.Log.Printf("chat %q ended: %v", c.ctl.ID(), err)
	}
	r.forget(c)
	return nil
}

// toClient hands the client what the agent sent: a notification at once, and
// a request as a call whose answer returns to the agent.
func (r *router) toClient(in Inbound) error {
	if in.Answer == nil {
		return r.req.Client.Notify(in.Message)
	}
	ctx, cancel := r.requestContext(in)
	r.calls.Add(1)
	returned := func(msg Message, err error) {
		defer r.calls.Done()
		cancel()
		r.post(func(context.Context) error { return answer(in, msg, err) })
	}
	if err := r.req.Client.Call(ctx, in.Message, returned); err != nil {
		go returned(nil, err)
	}
	return nil
}

// forwardChat carries c's messages and the returns of the calls made through
// it into the loop, in the order they arrived, and then the news that it
// ended.
func (r *router) forwardChat(c *chat) {
	for {
		select {
		case ev := <-c.returns:
			r.post(ev)
		case in, ok := <-c.ch.Receive():
			if !ok {
				r.post(func(context.Context) error { return r.ended(c) })
				return
			}
			r.post(func(context.Context) error { return r.fromChat(c, in) })
		case <-r.running.Done():
			return
		}
	}
}

// forwardConnection carries what the agent sends of no chat to the client,
// and ends the serving once the agent's connection has ended.
func (r *router) forwardConnection(conn Connection) {
	for {
		select {
		case in, ok := <-conn.Receive():
			if !ok {
				r.post(func(context.Context) error { return connectionEnded(conn.Err()) })
				return
			}
			r.post(func(context.Context) error { return r.toClient(in) })
		case <-r.running.Done():
			return
		}
	}
}

func connectionEnded(err error) error {
	if err == nil {
		return errors.New("hermod: the agent's connection ended")
	}
	return fmt.Errorf("hermod: the agent's connection ended: %w", err)
}

// fail answers a request the router could not route with err; a notification
// has no answer, so its failure is only logged.
func (r *router) fail(in Inbound, err error) error {
	if in.Answer == nil {
		r.req.Log.Printf("dropped a %s of chat %q: %v", in.Message.Kind(), in.Message.Chat(), err)
		return nil
	}
	return in.Answer.Fail(err)
}

// reply answers a request the proxy answers itself; a notification has no
// answer.
func reply(in Inbound, result Result) error {
	if in.Answer == nil {
		return nil
	}
	return in.Answer.Reply(result)
}

// answer answers in with what a call returned; a notification has no answer.
func answer(in Inbound, msg Message, err error) error {
	if in.Answer == nil {
		return nil
	}
	return respond(in.Answer, msg, err)
}

// respond answers with what a call returned: its answer, or its error.
func respond(a Answer, msg Message, err error) error {
	if err != nil {
		return a.Fail(err)
	}
	return a.Return(msg)
}
