// Package proxy serves a chat client's one connection to an agent program.
// It routes: each message goes where its chat runs, and what names no chat
// goes to the agent's connection. It reads no wire format, runs nothing and
// maps no path: a side's Channel classifies each message, and the agent
// decides where and how a chat runs.
package proxy

import (
	"context"
	"sync/atomic"
)

// Token names one request between the proxy and a side: whoever answers it
// answers under it. NewToken makes one no other request of the process has,
// so a request keeps its token across every hop that only passes it on.
type Token uint64

var lastToken atomic.Uint64

// NewToken is a Token no request has had.
func NewToken() Token { return Token(lastToken.Add(1)) }

// Inbound is what a side sends: a request, a notification, or an answer to a
// request it was sent.
type Inbound struct {
	Message Message
	// Context is a request's: it ends when the side cancels the request, or
	// ends itself.
	Context context.Context
	// Request is set for a request: the side waits for an answer under it.
	Request Token
	// Answers is set for an answer: it answers the side's request of that
	// token, with Message, or with Reply, a Result the side answers itself, or
	// with Err.
	Answers Token
	Reply   Result
	Err     error
}

// Outbound is what is sent to a side: a request, a notification, or an
// answer to one of the side's requests.
type Outbound struct {
	Message Message
	// Context is a request's: its end before the answer cancels the request.
	Context context.Context
	// Request is set for a request: its answer comes back under it.
	Request Token
	// Answers is set for an answer to the side's request of that token: with
	// Message, with Reply, a Result in place of a message, or with Err.
	Answers Token
	Reply   Result
	Err     error
}

// Channel is one side's connection: what the side sends arrives on In in the
// order it sent it, answers among them, and what is sent to it goes on Out.
type Channel struct {
	// In is closed once the side has ended; Err then says why.
	In <-chan Inbound
	// Out holds OutBuffer messages, so a sender rarely waits. The side takes
	// from it until it is closed, dropping what it can no longer send, so a
	// send never waits on a side that has ended. A loop that sends to several
	// sides holds what each has not taken, so it never waits on one.
	Out chan<- Outbound
	// Err is why In closed: nil when the side ended as it is meant to. A nil
	// Err says nothing.
	Err func() error
}

// OutBuffer is how many messages a side's Out holds before a send waits.
const OutBuffer = 64

// Ended is why the channel's side ended, once In is closed.
func (c Channel) Ended() error {
	if c.Err == nil {
		return nil
	}
	return c.Err()
}
