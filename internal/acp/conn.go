// Package acp is the Agent Client Protocol on the wire: a JSON-RPC 2.0
// connection, one message per line, that knows no method, and a Registry that
// gives each of ACP's messages a Go type, reads it fully into that type or
// rejects it. A connection is a proxy.Channel, and each of ACP's messages a
// proxy.Message. acp routes nothing itself.
package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"reflect"
	"sync"

	"github.com/zerlok/hermod/internal/proxy"
	"github.com/zerlok/hermod/internal/serder"
)

// cancelMethod is the notification either side cancels one of its requests
// with. A Conn sends and serves it itself: it is the end of a request's
// context, never a message.
const cancelMethod = "$/cancel_request"

// Conn is one side's ACP connection over a pair of streams, as a
// proxy.Channel: what the peer writes arrives on In in the order it wrote it,
// answers among them, and what is put on Out is written. Each hop owns its
// IDs: a request is written under this connection's next ID and its answer
// arrives under the request's token; a request the peer writes arrives under
// a token of its own, and its answer is written under the peer's ID.
type Conn struct {
	reg  *Registry
	peer Peer // the side that writes what the connection reads
	log  *log.Logger

	ctx context.Context // ends with the connection
	end context.CancelFunc

	in  chan proxy.Inbound
	out chan proxy.Outbound
	err error // why reading ended; set before In is closed

	dmu    sync.Mutex // one delivery at a time, and none once In is closed
	closed bool

	wmu sync.Mutex // one message per line, however many writers
	w   io.Writer

	mu     sync.Mutex
	next   int64
	calls  map[ID]*call             // this side's requests, until answered
	served map[proxy.Token]*request // the peer's requests, until answered
	byID   map[ID]proxy.Token       // the peer's requests by their IDs, for a cancel
}

// call is one of this side's requests waiting for its answer.
type call struct {
	token proxy.Token
	name  string
	m     method
	stop  func() bool // ends the watch on the request's context
}

// request is one of the peer's requests waiting for its answer.
type request struct {
	id        ID
	name      string
	m         method
	cancelCtx context.CancelFunc
}

// NewConn is the connection to peer over in and out, carrying the methods of
// reg. It ends when in ends or ctx does. It writes every message as it is
// given: what a message says is its sender's to decide. Whoever puts on its
// Out closes it once done; until then the connection takes from it, and drops
// what it takes once it has ended.
func NewConn(ctx context.Context, in io.Reader, out io.Writer, reg *Registry, peer Peer, logger *log.Logger) *Conn {
	ctx, end := context.WithCancel(ctx)
	c := &Conn{
		reg:  reg,
		peer: peer,
		log:  logger,
		ctx:  ctx,
		end:  end,
		in:   make(chan proxy.Inbound),
		out:  make(chan proxy.Outbound, proxy.OutBuffer),
		w:    out,
		// An adapter's line stream outlives each connection to it, so an
		// answer to an earlier connection's request may arrive on this one:
		// numbering from a random start keeps it from matching one of ours.
		next:   rand.Int64N(1 << 52),
		calls:  map[ID]*call{},
		served: map[proxy.Token]*request{},
		byID:   map[ID]proxy.Token{},
	}
	go c.read(in)
	go c.writeAll()
	return c
}

// Channel is the connection as a proxy.Channel.
func (c *Conn) Channel() proxy.Channel {
	return proxy.Channel{In: c.in, Out: c.out, Err: c.Err}
}

// Err is why the connection ended once In is closed: nil when its input
// ended between messages, or when its context ended.
func (c *Conn) Err() error { return c.err }

// deliver hands in to whoever reads In, unless the connection has ended.
func (c *Conn) deliver(in proxy.Inbound) {
	c.dmu.Lock()
	defer c.dmu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.in <- in:
	case <-c.ctx.Done():
	}
}

// writeAll writes what is put on Out, in order, until Out is closed; once the
// connection has ended it drops it.
func (c *Conn) writeAll() {
	for o := range c.out {
		if c.ctx.Err() != nil {
			continue
		}
		var err error
		switch {
		case o.Answers != 0:
			err = c.answer(o)
		case o.Request != 0:
			c.request(o)
		default:
			err = c.notify(o.Message)
		}
		if err != nil {
			c.log.Printf("acp: %v", err)
		}
	}
}

// request writes o as a request under the connection's next ID. A request
// that cannot be written is answered with why, and one whose context ends
// before its answer is cancelled on the wire, its answer still awaited.
func (c *Conn) request(o proxy.Outbound) {
	name, m, params, err := c.buildOutgoing(o.Message, true)
	if err != nil {
		c.deliver(proxy.Inbound{Answers: o.Request, Err: err})
		return
	}
	c.mu.Lock()
	c.next++
	id := numberID(c.next)
	cl := &call{token: o.Request, name: name, m: m}
	c.calls[id] = cl
	c.mu.Unlock()
	if err := c.write(frame{ID: &id, Method: name}, params); err != nil {
		if c.take(id) != nil {
			c.deliver(proxy.Inbound{Answers: o.Request, Err: err})
		}
		return
	}
	if o.Context == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls[id] == cl {
		cl.stop = context.AfterFunc(o.Context, func() {
			c.mu.Lock()
			waiting := c.calls[id] == cl
			c.mu.Unlock()
			if !waiting {
				return // its answer won
			}
			if err := c.write(frame{Method: cancelMethod}, cancelParams{RequestID: &id}); err != nil {
				c.log.Printf("acp: cancel %s %s: %v", name, id.String(), err)
			}
		})
	}
}

// take removes the request id from those waiting, for its answer; nil when
// none waits under it.
func (c *Conn) take(id ID) *call {
	c.mu.Lock()
	defer c.mu.Unlock()
	cl, ok := c.calls[id]
	if !ok {
		return nil
	}
	delete(c.calls, id)
	if cl.stop != nil {
		cl.stop()
	}
	return cl
}

// notify writes msg as a notification.
func (c *Conn) notify(msg proxy.Message) error {
	name, _, params, err := c.buildOutgoing(msg, false)
	if err != nil {
		return err
	}
	return c.write(frame{Method: name}, params)
}

// answer writes o as the answer to the peer's request of its token: a
// message, which must be the result of the request's method and pass the
// check an answer read does, a Result the proxy answers itself, or an error.
func (c *Conn) answer(o proxy.Outbound) error {
	c.mu.Lock()
	r, ok := c.served[o.Answers]
	if ok {
		delete(c.served, o.Answers)
		delete(c.byID, r.id)
	}
	c.mu.Unlock()
	if !ok {
		return errors.New("an answer to a request the peer did not make, or that is answered already")
	}
	r.cancelCtx()
	result, err := c.result(r, o)
	if err != nil {
		return c.write(frame{ID: &r.id, Error: errorOf(err)}, nil)
	}
	return c.write(frame{ID: &r.id}, result)
}

// result is what o answers r with, or the error it answers with.
func (c *Conn) result(r *request, o proxy.Outbound) (any, error) {
	switch {
	case o.Err != nil:
		return nil, o.Err
	case o.Reply != nil:
		return fromSession(o.Reply)
	case o.Message == nil:
		return nil, fmt.Errorf("hermod: an empty answer to %s", r.name)
	}
	result := carried(o.Message)
	if reflect.TypeOf(result) != r.m.resultType {
		return nil, fmt.Errorf("hermod: a %T is no answer to %s", result, r.name)
	}
	if err := validate(result); err != nil {
		return nil, fmt.Errorf("hermod: an invalid answer to %s: %w", r.name, err)
	}
	return result, nil
}

// errorOf is err as a JSON-RPC error: an error the other side answered with
// as it was, a cancelled request as ACP's cancelled request, and any other as
// an internal error.
func errorOf(err error) *Error {
	var e *Error
	switch {
	case errors.As(err, &e):
		return e
	case errors.Is(err, context.Canceled):
		return &Error{Code: codeCancelled, Message: "request cancelled"}
	}
	return &Error{Code: codeInternal, Message: err.Error()}
}

// buildOutgoing is what msg carries to the wire as its params, and the method
// its Go type is the params of, which c's registry registers as a request or
// as a notification as asked. A message of any type goes on the wire when it
// is such params, and passes the check a message read does.
func (c *Conn) buildOutgoing(msg proxy.Message, request bool) (string, method, any, error) {
	params := carried(msg)
	name, ok := c.reg.byParams[reflect.TypeOf(params)]
	m := c.reg.methods[name]
	if !ok || m.request != request {
		return "", method{}, nil, fmt.Errorf("acp: a %T is the params of no %s this connection carries", params, kindOf(request))
	}
	if err := validate(params); err != nil {
		return "", method{}, nil, fmt.Errorf("acp: invalid params of %q: %w", name, err)
	}
	return name, m, params, nil
}

// cancelParams are the params of $/cancel_request.
type cancelParams struct {
	RequestID *ID `json:"requestId" acp:"required"`
	Extensible
}

// write writes f as one line, with v as its params or result.
func (c *Conn) write(f frame, v any) error {
	f.JSONRPC = jsonrpcVersion
	if v != nil {
		b, err := serder.MarshalJSON(v)
		if err != nil {
			return fmt.Errorf("acp: encode %T: %w", v, err)
		}
		if f.Method != "" {
			f.Params = b
		} else {
			f.Result = b
		}
	}
	line, err := serder.MarshalJSON(f)
	if err != nil {
		return fmt.Errorf("acp: encode a message: %w", err)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := c.w.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("acp: send: %w", err)
	}
	return nil
}

// read serves each line of in until in ends. A final line without its newline
// is served when it is a whole message, and is the error the connection ends
// with when it is cut inside one.
func (c *Conn) read(in io.Reader) {
	r := bufio.NewReader(in)
	for {
		line, readErr := r.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 {
			if readErr != nil && !json.Valid(line) {
				c.close(fmt.Errorf("acp: the connection ended inside a message: %.200s", line))
				return
			}
			c.serve(line)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				readErr = nil
			} else {
				readErr = fmt.Errorf("acp: read: %w", readErr)
			}
			c.close(readErr)
			return
		}
	}
}

// close ends the connection's context, and every served request's context
// with it, and closes In: whoever reads it fails what it still waits for.
func (c *Conn) close(err error) {
	if c.ctx.Err() == nil {
		c.err = err
	}
	c.end()
	c.dmu.Lock()
	c.closed = true
	close(c.in)
	c.dmu.Unlock()
}

// serve handles one line: an answer to one of this side's requests, a
// cancel, or a message to deliver. A request has an ID; JSON-RPC's null ID
// names none.
func (c *Conn) serve(line []byte) {
	var f frame
	err := json.Unmarshal(line, &f)
	if err == nil && f.JSONRPC != jsonrpcVersion {
		err = fmt.Errorf("version %q", f.JSONRPC)
	}
	if err != nil {
		c.log.Printf("acp: dropped a line from the %s that is no JSON-RPC %s message: %v: %.200s", c.peer, jsonrpcVersion, err, line)
		return
	}
	switch {
	case f.Method == "":
		c.buildAnswer(f)
	case f.Method == cancelMethod && f.ID == nil:
		c.cancel(f.Params)
	default:
		c.dispatch(f)
	}
}

// buildAnswer delivers an answer under the token of the request it answers,
// in its place among the messages read around it.
func (c *Conn) buildAnswer(f frame) {
	var cl *call
	if f.ID != nil {
		cl = c.take(*f.ID)
	}
	var err error
	switch {
	case cl == nil:
		c.log.Printf("acp: dropped an answer from the %s to %v, which this side does not wait for", c.peer, f.ID)
		return
	case f.Error != nil && f.Result == nil:
		err = f.Error
	case f.Result == nil || f.Error != nil:
		err = errors.New("acp: an answer has a result or an error, and not both")
	}
	in := proxy.Inbound{Answers: cl.token}
	if err == nil {
		msg, rerr := cl.m.result(f.Result)
		if rerr != nil {
			err = fmt.Errorf("acp: the answer to %s: %w", cl.name, rerr)
		} else {
			in.Message = msg
		}
	}
	in.Err = err
	c.deliver(in)
}

// cancel ends the context of the peer's request that params name. The
// request is still answered.
func (c *Conn) cancel(params json.RawMessage) {
	var p cancelParams
	if err := decode(params, &p); err != nil {
		c.log.Printf("acp: dropped a cancel from the %s of no request: %v: %s", c.peer, err, params)
		return
	}
	c.mu.Lock()
	var r *request
	if t, ok := c.byID[*p.RequestID]; ok {
		r = c.served[t]
	}
	c.mu.Unlock()
	if r != nil {
		r.cancelCtx()
	}
}

// dispatch reads a request or a notification by its method and delivers it.
// A request whose method has no handler is answered -32601, and one whose
// params do not read -32602; a notification either way is dropped.
func (c *Conn) dispatch(f frame) {
	isRequest := f.ID != nil
	m, ok := c.reg.methods[f.Method]
	if !ok || m.from != c.peer || m.request != isRequest {
		c.reject(f, codeMethodNotFound, fmt.Errorf("method not found: no %s %q from the %s", kindOf(isRequest), f.Method, c.peer))
		return
	}
	msg, err := m.params(f.Params)
	if err != nil {
		c.reject(f, codeInvalidParams, fmt.Errorf("invalid params of %q: %w", f.Method, err))
		return
	}
	in := proxy.Inbound{Message: msg}
	if isRequest {
		ctx, cancel := context.WithCancel(c.ctx)
		token := proxy.NewToken()
		c.mu.Lock()
		c.served[token] = &request{id: *f.ID, name: f.Method, m: m, cancelCtx: cancel}
		c.byID[*f.ID] = token
		c.mu.Unlock()
		in.Context, in.Request = ctx, token
	}
	c.deliver(in)
}

func kindOf(isRequest bool) string {
	if isRequest {
		return "request"
	}
	return "notification"
}

// reject logs a message that is not delivered, and answers it when it is a
// request: nothing undecoded reaches the other side.
func (c *Conn) reject(f frame, code int, err error) {
	c.log.Printf("acp: dropped a message from the %s: %v", c.peer, err)
	if f.ID != nil {
		if err := c.write(frame{ID: f.ID, Error: &Error{Code: code, Message: err.Error()}}, nil); err != nil {
			c.log.Printf("acp: could not answer the rejected request %s: %v", f.ID.String(), err)
		}
	}
}
