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
	"log/slog"
	"math/rand/v2"
	"reflect"

	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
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
//
// One loop owns what the connection keeps. A reader hands it each line read,
// and a writer writes each line it is handed, so the loop never waits on
// either stream: it always takes from Out, and holds what In and the writer
// have not taken yet in order.
type Conn struct {
	reg  *Registry
	peer Peer // the side that writes what the connection reads
	log  *slog.Logger

	ctx context.Context // ends with the connection
	end context.CancelFunc

	in  chan proxy.Inbound
	out chan proxy.Outbound
	err error // why reading ended; set by the loop before In is closed

	read    chan []byte   // each line the reader read, closed once it has ended
	readErr error         // why reading ended; set before read is closed
	write   chan line     // each line for the writer
	failed  chan failure  // requests the writer could not write
	cancels chan ID       // requests whose context ended before their answer
	stopped chan struct{} // closed once the loop has returned
	written chan struct{} // closed once the writer has written its last line

	// The loop's own.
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
	chat  proxy.ChatID // the chat the request names, which its answer is traced under
	stop  func() bool  // ends the watch on the request's context
}

// request is one of the peer's requests waiting for its answer.
type request struct {
	id        ID
	name      string
	m         method
	chat      proxy.ChatID // the chat the request names, which its answer is traced under
	cancelCtx context.CancelFunc
}

// line is one message for the writer: a request's carries its ID, so a line
// that cannot be written fails it.
type line struct {
	data    []byte
	request *ID
	what    string
}

// failure is a request the writer could not write, and why.
type failure struct {
	id  ID
	err error
}

// firstID is the ID before the first a connection to peer writes a request
// under. An adapter's line stream outlives each connection to it, so an
// answer to an earlier connection's request may arrive on this one: numbering
// from a random start keeps it from matching one of ours. A client's
// connection is its own, and is numbered from 1, as an adapter the client
// starts numbers it: Air shows no request under an ID as large as a random
// start.
func firstID(peer Peer) int64 {
	if peer == Client {
		return 0
	}
	return rand.Int64N(1 << 52)
}

// NewConn is the connection to peer over in and out, carrying the methods of
// reg. It ends when in ends or ctx does. It writes every message as it is
// given: what a message says is its sender's to decide. Whoever puts on its
// Out closes it once done; until then the connection takes from it, and drops
// what it takes once it has ended. It logs what it drops to logger, and at
// the debug level every message it reads and writes, its secrets masked; nil
// discards.
func NewConn(ctx context.Context, in io.Reader, out io.Writer, reg *Registry, peer Peer, logger *slog.Logger) *Conn {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	ctx, end := context.WithCancel(ctx)
	c := &Conn{
		reg:     reg,
		peer:    peer,
		log:     logger,
		ctx:     ctx,
		end:     end,
		in:      make(chan proxy.Inbound),
		out:     make(chan proxy.Outbound, proxy.OutBuffer),
		read:    make(chan []byte),
		write:   make(chan line),
		failed:  make(chan failure),
		cancels: make(chan ID),
		stopped: make(chan struct{}),
		written: make(chan struct{}),
		next:    firstID(peer),
		calls:   map[ID]*call{},
		served:  map[proxy.Token]*request{},
		byID:    map[ID]proxy.Token{},
	}
	go c.readAll(in)
	go c.writeAll(out)
	go c.run()
	return c
}

// Channel is the connection as a proxy.Channel.
func (c *Conn) Channel() proxy.Channel {
	return proxy.Channel{In: c.in, Out: c.out, Err: c.Err}
}

// Err is why the connection ended once In is closed: nil when its input
// ended between messages, or when its context ended.
func (c *Conn) Err() error { return c.err }

// Done is closed once Out is closed and what was taken from it is written,
// or dropped since the connection ended: a process whose stdout is the
// connection exits after it.
func (c *Conn) Done() <-chan struct{} { return c.written }

// queues are what the loop holds until it is taken: what goes on In, and the
// lines for the writer, each in order.
type queues struct {
	in    []proxy.Inbound
	lines []line
}

// run is the loop: it waits for whatever comes first of a line read, a
// message on Out, In or the writer taking what is held for it, a request
// the writer could not write or whose context ended, and the connection's
// end. It reads the next line only once In has taken what came before, and
// takes from Out while the writer keeps up. Once reading has ended it still
// writes what it holds and takes; once its context has ended it drops both.
// The writer ends once Out is closed and it has taken what was held, and In
// closes once reading has ended and In has taken what was read; the loop
// returns once both have.
func (c *Conn) run() {
	defer close(c.stopped)
	var q queues
	reading, taking, writing, inClosed := true, true, true, false
	done := c.ctx.Done()
	for {
		if !reading && len(q.in) == 0 && !inClosed {
			close(c.in)
			inClosed = true
		}
		if !taking && len(q.lines) == 0 && writing {
			close(c.write)
			writing = false
		}
		if inClosed && !writing {
			return
		}
		var (
			read   <-chan []byte
			out    <-chan proxy.Outbound
			in     chan<- proxy.Inbound
			write  chan<- line
			nextIn proxy.Inbound
			next   line
		)
		if reading && len(q.in) == 0 {
			read = c.read
		}
		if taking && len(q.lines) < proxy.OutBuffer {
			out = c.out
		}
		if len(q.in) > 0 {
			in, nextIn = c.in, q.in[0]
		}
		if writing && len(q.lines) > 0 {
			write, next = c.write, q.lines[0]
		}
		select {
		case l, ok := <-read:
			if !ok {
				reading = false
				if c.ctx.Err() == nil {
					c.err = c.readErr
				}
				// What was held before reading ended is still sent.
				done = nil
				c.end()
				continue
			}
			if c.ctx.Err() == nil {
				c.serve(&q, l)
			}
		case o, ok := <-out:
			if !ok {
				taking = false
				continue
			}
			if c.ctx.Err() == nil {
				c.take(&q, o)
			}
		case in <- nextIn:
			q.in = q.in[1:]
		case write <- next:
			q.lines = q.lines[1:]
		case f := <-c.failed:
			if cl := c.answeredCall(f.id); cl != nil {
				q.in = append(q.in, proxy.Inbound{Answers: cl.token, Err: f.err})
			}
		case id := <-c.cancels:
			if cl, ok := c.calls[id]; ok {
				l, err := c.encode(frame{Method: cancelMethod}, cancelParams{RequestID: &id})
				if err != nil {
					c.log.Warn(fmt.Sprintf("acp: cancel %s %s: %v", cl.name, id.String(), err))
					continue
				}
				q.lines = append(q.lines, line{data: l, what: "a cancel of " + cl.name})
			}
		case <-done:
			done = nil
			q = queues{}
		}
	}
}

// take handles what was put on Out.
func (c *Conn) take(q *queues, o proxy.Outbound) {
	switch {
	case o.Answers != 0:
		l, err := c.answer(o)
		if err != nil {
			c.log.Warn(fmt.Sprintf("acp: %v", err))
			return
		}
		q.lines = append(q.lines, l)
	case o.Request != 0:
		l, err := c.request(o)
		if err != nil {
			q.in = append(q.in, proxy.Inbound{Answers: o.Request, Err: err})
			return
		}
		q.lines = append(q.lines, l)
	default:
		data, err := c.notification(o.Message)
		if err != nil {
			c.log.Warn(fmt.Sprintf("acp: %v", err))
			return
		}
		q.lines = append(q.lines, line{data: data, what: "a notification"})
	}
}

// request is o as a request under the connection's next ID, waiting for its
// answer from now on. One whose context ends before its answer is cancelled
// on the wire, its answer still awaited.
func (c *Conn) request(o proxy.Outbound) (line, error) {
	name, m, params, err := c.buildOutgoing(o.Message, true)
	if err != nil {
		return line{}, err
	}
	c.next++
	id := numberID(c.next)
	data, err := c.encode(frame{ID: &id, Method: name}, params)
	if err != nil {
		return line{}, err
	}
	cl := &call{token: o.Request, name: name, m: m, chat: o.Message.Chat()}
	if o.Context != nil {
		cl.stop = context.AfterFunc(o.Context, func() {
			select {
			case c.cancels <- id:
			case <-c.stopped:
			}
		})
	}
	c.calls[id] = cl
	c.trace(sent, name, &id, cl.chat, params)
	return line{data: data, request: &id, what: name}, nil
}

// answeredCall removes the request id from those waiting, for its answer; nil
// when none waits under it.
func (c *Conn) answeredCall(id ID) *call {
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

// notification is msg as a notification's line.
func (c *Conn) notification(msg proxy.Message) ([]byte, error) {
	name, _, params, err := c.buildOutgoing(msg, false)
	if err != nil {
		return nil, err
	}
	c.trace(sent, name, nil, msg.Chat(), params)
	return c.encode(frame{Method: name}, params)
}

// answer is o as the answer to the peer's request of its token: a message,
// which must be the result of the request's method and pass the check an
// answer read does, a Result the proxy answers itself, or an error.
func (c *Conn) answer(o proxy.Outbound) (line, error) {
	r, ok := c.served[o.Answers]
	if !ok {
		return line{}, errors.New("an answer to a request the peer did not make, or that is answered already")
	}
	delete(c.served, o.Answers)
	delete(c.byID, r.id)
	r.cancelCtx()
	what := "the answer to " + r.name
	result, err := c.result(r, o)
	if err != nil {
		e := errorOf(err)
		c.trace(sent, r.name, &r.id, r.chat, e)
		data, err := c.encode(frame{ID: &r.id, Error: e}, nil)
		return line{data: data, what: what}, err
	}
	c.trace(sent, r.name, &r.id, chatOf(r.chat, o.Message), result)
	data, err := c.encode(frame{ID: &r.id}, result)
	return line{data: data, what: what}, err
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

// encode is f as one line, with v as its params or result.
func (c *Conn) encode(f frame, v any) ([]byte, error) {
	f.JSONRPC = jsonrpcVersion
	if v != nil {
		b, err := serder.MarshalJSON(v)
		if err != nil {
			return nil, fmt.Errorf("acp: encode %T: %w", v, err)
		}
		if f.Method != "" {
			f.Params = b
		} else {
			f.Result = b
		}
	}
	data, err := serder.MarshalJSON(f)
	if err != nil {
		return nil, fmt.Errorf("acp: encode a message: %w", err)
	}
	return append(data, '\n'), nil
}

// writeAll writes each line it is handed, until the loop returns. A request
// that cannot be written goes back to the loop, to be answered with why.
func (c *Conn) writeAll(w io.Writer) {
	defer close(c.written)
	for l := range c.write {
		_, err := w.Write(l.data)
		if err == nil {
			continue
		}
		err = fmt.Errorf("acp: send %s: %w", l.what, err)
		if l.request == nil {
			c.log.Warn(err.Error())
			continue
		}
		select {
		case c.failed <- failure{id: *l.request, err: err}:
		case <-c.stopped:
		}
	}
}

// readAll hands the loop each line of in until in ends. A final line without
// its newline is handed over when it is a whole message, and is the error the
// connection ends with when it is cut inside one.
func (c *Conn) readAll(in io.Reader) {
	defer close(c.read)
	r := bufio.NewReader(in)
	for {
		l, err := r.ReadBytes('\n')
		if l = bytes.TrimSpace(l); len(l) > 0 {
			if err != nil && !json.Valid(l) {
				c.readErr = fmt.Errorf("acp: the connection ended inside a message: %.200s", l)
				return
			}
			c.read <- l
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.readErr = fmt.Errorf("acp: read: %w", err)
			}
			return
		}
	}
}

// serve handles one line: an answer to one of this side's requests, a
// cancel, or a message to deliver. A request has an ID; JSON-RPC's null ID
// names none.
func (c *Conn) serve(q *queues, l []byte) {
	var f frame
	err := json.Unmarshal(l, &f)
	if err == nil && f.JSONRPC != jsonrpcVersion {
		err = fmt.Errorf("version %q", f.JSONRPC)
	}
	if err != nil {
		// NOTE: the line itself is left out, as it may carry a credential.
		c.log.Warn(fmt.Sprintf("acp: dropped a line of %d bytes from the %s that is no JSON-RPC %s message: %v", len(l), c.peer, jsonrpcVersion, err))
		return
	}
	switch {
	case f.Method == "":
		c.buildAnswer(q, f)
	case f.Method == cancelMethod && f.ID == nil:
		c.cancel(f.Params)
	default:
		c.dispatch(q, f)
	}
}

// buildAnswer delivers an answer under the token of the request it answers,
// in its place among the messages read around it.
func (c *Conn) buildAnswer(q *queues, f frame) {
	var cl *call
	if f.ID != nil {
		cl = c.answeredCall(*f.ID)
	}
	var err error
	switch {
	case cl == nil:
		c.log.Warn(fmt.Sprintf("acp: dropped an answer from the %s to %v, which this side does not wait for", c.peer, f.ID))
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
			c.trace(received, cl.name, f.ID, chatOf(cl.chat, msg), carried(msg))
		}
	}
	if f.Error != nil {
		c.trace(received, cl.name, f.ID, cl.chat, f.Error)
	}
	in.Err = err
	q.in = append(q.in, in)
}

// cancel ends the context of the peer's request that params name. The
// request is still answered.
func (c *Conn) cancel(params json.RawMessage) {
	var p cancelParams
	if err := decode(params, &p); err != nil {
		c.log.Warn(fmt.Sprintf("acp: dropped a cancel from the %s of no request: %v: %s", c.peer, err, params))
		return
	}
	if t, ok := c.byID[*p.RequestID]; ok {
		c.served[t].cancelCtx()
	}
}

// dispatch reads a request or a notification by its method and delivers it.
// A request whose method has no handler is answered -32601, and one whose
// params do not read -32602; a notification either way is dropped.
func (c *Conn) dispatch(q *queues, f frame) {
	isRequest := f.ID != nil
	m, ok := c.reg.methods[f.Method]
	if !ok || m.from != c.peer || m.request != isRequest {
		c.reject(q, f, codeMethodNotFound, fmt.Errorf("method not found: no %s %q from the %s", kindOf(isRequest), f.Method, c.peer))
		return
	}
	msg, err := m.params(f.Params)
	if err != nil {
		c.reject(q, f, codeInvalidParams, fmt.Errorf("invalid params of %q: %w", f.Method, err))
		return
	}
	c.trace(received, f.Method, f.ID, msg.Chat(), carried(msg))
	in := proxy.Inbound{Message: msg}
	if isRequest {
		ctx, cancel := context.WithCancel(c.ctx)
		token := proxy.NewToken()
		c.served[token] = &request{id: *f.ID, name: f.Method, m: m, chat: msg.Chat(), cancelCtx: cancel}
		c.byID[*f.ID] = token
		in.Context, in.Request = ctx, token
	}
	q.in = append(q.in, in)
}

func kindOf(isRequest bool) string {
	if isRequest {
		return "request"
	}
	return "notification"
}

// reject logs a message that is not delivered, and answers it when it is a
// request: nothing undecoded reaches the other side.
func (c *Conn) reject(q *queues, f frame, code int, err error) {
	c.log.Warn(fmt.Sprintf("acp: dropped a message from the %s: %v", c.peer, err))
	if f.ID == nil {
		return
	}
	data, err := c.encode(frame{ID: f.ID, Error: &Error{Code: code, Message: err.Error()}}, nil)
	if err != nil {
		c.log.Warn(fmt.Sprintf("acp: could not answer the rejected request %s: %v", f.ID.String(), err))
		return
	}
	q.lines = append(q.lines, line{data: data, what: "a rejection of " + f.Method})
}

// direction is which way a traced message went.
type direction string

const (
	received direction = "received"
	sent     direction = "sent"
)

// trace logs one message at the debug level: which way it went, its method,
// its ID when it is a request or an answer, the chat it is of, and what it
// carries, every value tagged secret masked. It costs nothing when the log
// leaves the debug level out.
func (c *Conn) trace(dir direction, method string, id *ID, chat proxy.ChatID, v any) {
	if !c.log.Enabled(c.ctx, slog.LevelDebug) {
		return
	}
	attrs := []slog.Attr{slog.String("peer", c.peer.String()), slog.String("method", method)}
	if id != nil {
		attrs = append(attrs, slog.String("id", id.String()))
	}
	if chat != "" {
		attrs = append(attrs, slog.String("chat", string(chat)))
	}
	body, err := serder.MarshalJSON(masked(v))
	if err != nil {
		body = []byte(fmt.Sprintf("(%T: %v)", v, err))
	}
	attrs = append(attrs, slog.String("message", string(body)))
	c.log.LogAttrs(c.ctx, slog.LevelDebug, "acp: "+string(dir), attrs...)
}

// chatOf is the chat an answer is traced under: its request's, else the one it
// names itself, as the answer that opens a chat does.
func chatOf(request proxy.ChatID, answer proxy.Message) proxy.ChatID {
	if request == "" && answer != nil {
		return answer.Chat()
	}
	return request
}
