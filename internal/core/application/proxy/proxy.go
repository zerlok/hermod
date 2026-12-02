package proxy

import (
	"context"
	"errors"
	"log/slog"
)

// Agent connects the proxy to an agent program.
type Agent interface {
	// Connect opens one client's connection to the agent, which lasts as long
	// as ctx.
	Connect(ctx context.Context) (Connection, error)
}

// Connection is one client's connection to the agent. What runs a chat, and
// where, is the connection's to decide; the proxy only routes to it.
type Connection interface {
	// Channel carries what names no chat: the client's hello and its lists,
	// and what the agent sends of no chat the proxy holds.
	Channel() Channel
	// Chat is the Channel of the chat msg is for: the one an Open starts or
	// returns to, or the one another message names that the proxy holds no
	// chat of. msg is not sent: the proxy sends it on the chat's Channel. The
	// chat lasts as long as ctx, a context of the connection's.
	Chat(ctx context.Context, msg Message) (Channel, error)
}

// Request is one client's connection to serve, built from Options.
type Request struct {
	Client Channel
	Agent  Agent
	Log    *slog.Logger // nil discards
}

// Option sets one part of a Request.
type Option func(r *Request)

// WithClient is the client's connection.
func WithClient(c Channel) Option { return func(r *Request) { r.Client = c } }

// WithAgent is the agent the client is connected to.
func WithAgent(a Agent) Option { return func(r *Request) { r.Agent = a } }

// WithLog is where the proxy says what it drops; nil discards.
func WithLog(l *slog.Logger) Option { return func(r *Request) { r.Log = l } }

// NewRequest is the Request opts build.
func NewRequest(opts ...Option) Request {
	var r Request
	for _, o := range opts {
		o(&r)
	}
	if r.Log == nil {
		r.Log = slog.New(slog.DiscardHandler)
	}
	return r
}

// Serve serves one client's connection. One loop waits for whatever any side
// sends first: the client, the agent's connection, or one of the chats. It
// changes what it keeps by what arrived, and routes it on: the client's hello
// opens the agent's connection, a message of a chat goes to that chat's
// Channel, found when it is not held yet, and every answer goes back to the
// side whose request it answers. It returns when the client, the agent's
// connection or ctx ends, once every side it opened has ended. The client's
// Out is closed once it returns, whether it served or not.
func Serve(ctx context.Context, opts ...Option) error {
	req := NewRequest(opts...)
	if req.Client.In == nil || req.Client.Out == nil || req.Agent == nil {
		if req.Client.Out != nil {
			close(req.Client.Out)
		}
		return errors.New("proxy: a client and an agent are required")
	}
	r := newRouter(req)
	err := r.run(ctx)
	return errors.Join(err, r.stop())
}
