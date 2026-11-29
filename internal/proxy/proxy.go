package proxy

import (
	"context"
	"errors"
	"io"
	"log"
)

// Agent connects the proxy to an agent program.
type Agent interface {
	// Connect connects for one client: it performs the handshake with the
	// client's hello and returns the connection once the agent answered it.
	Connect(ctx context.Context, hello Message) (Connection, error)
}

// Connection is one client's connection to the agent. What runs a chat, and
// where, is the connection's to decide; the proxy only routes to it.
type Connection interface {
	// Receiver gives what the agent sends that belongs to no chat the proxy
	// holds. It is closed when the connection has ended; Err then says why.
	Receiver[Inbound]
	// Handshake is the agent's answer to the hello, which the client gets.
	Handshake() Message
	// List answers a client's request for the chats of a directory.
	List(ctx context.Context, req Message) (Message, error)
	// Chat is the chat msg is for: the one an Open starts or returns to, or
	// the one another message names that the proxy holds no Chat of. msg is
	// not sent: the proxy sends it through the Chat. ctx bounds finding the
	// chat, not the chat.
	Chat(ctx context.Context, msg Message) (Chat, error)
	// Close ends the connection and every chat of it, and gives up what it
	// started.
	Close() error
}

// Chat is one chat of the agent's. The client's messages for it go through
// its Caller and the agent's arrive on its Receiver, the two kept in order as
// a Channel keeps them; its Receiver is closed when the chat has ended.
type Chat interface {
	Channel
	// Leave tells the chat that the client no longer shows it; an Open sent
	// through it shows it again. A chat may end once the client shows none of
	// the chats its agent runs with.
	Leave()
}

// Request is one client's connection to serve, built from Options.
type Request struct {
	Client Channel
	Agent  Agent
	Log    *log.Logger // nil discards
}

// Option sets one part of a Request.
type Option func(r *Request)

// WithClient is the client's connection.
func WithClient(c Channel) Option { return func(r *Request) { r.Client = c } }

// WithAgent is the agent the client is connected to.
func WithAgent(a Agent) Option { return func(r *Request) { r.Agent = a } }

// WithLog is where the proxy says what it drops; nil discards.
func WithLog(l *log.Logger) Option { return func(r *Request) { r.Log = l } }

// NewRequest is the Request opts build.
func NewRequest(opts ...Option) Request {
	var r Request
	for _, o := range opts {
		o(&r)
	}
	if r.Log == nil {
		r.Log = log.New(io.Discard, "", 0)
	}
	return r
}

// Serve serves one client's connection: it connects to the agent when the
// client starts its connection, asks the connection what names no chat, and
// routes every chat's messages between the client and the Chat that runs it.
// It returns when the client's connection, the agent's, or ctx ends, after
// closing the agent's connection.
func Serve(ctx context.Context, opts ...Option) (err error) {
	req := NewRequest(opts...)
	if req.Client == nil || req.Agent == nil {
		return errors.New("proxy: a client and an agent are required")
	}
	running, stop := context.WithCancel(ctx)
	r := newRouter(running, req)
	defer func() { err = errors.Join(err, r.close(stop)) }()
	for {
		select {
		case <-ctx.Done():
			return nil
		case in, ok := <-req.Client.Receive():
			if !ok {
				return req.Client.Err()
			}
			if err := r.fromClient(running, in); err != nil {
				return err
			}
		case ev := <-r.events:
			if err := ev(running); err != nil {
				return err
			}
		}
	}
}
