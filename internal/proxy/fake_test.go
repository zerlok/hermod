package proxy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeMsg is a message as a Channel would give it. name tells a table's
// messages apart: a request's answers and calls are written under it.
type fakeMsg struct {
	name string
	kind Kind
	chat ChatID
	dir  Path
}

func (m fakeMsg) Kind() Kind   { return m.kind }
func (m fakeMsg) Chat() ChatID { return m.chat }
func (m fakeMsg) Dir() Path    { return m.dir }

func (m fakeMsg) Mapped(path func(Path) Path) Message {
	if m.dir != "" {
		m.dir = path(m.dir)
	}
	return m
}

func (m fakeMsg) Result() Result { return nil }

// String writes a message as a table states it: its name, its chat and its
// directory.
func (m fakeMsg) String() string {
	parts := []string{m.name}
	if m.chat != "" {
		parts = append(parts, "chat="+string(m.chat))
	}
	if m.dir != "" {
		parts = append(parts, "dir="+string(m.dir))
	}
	return strings.Join(parts, " ")
}

// describe writes a result as a table states it.
func describe(r Result) string {
	switch r := r.(type) {
	case EmptyResult:
		return "empty"
	case HandshakeResult:
		return fmt.Sprintf("v%d %s", r.Handshake.Version(), r.Handshake.Capabilities())
	}
	return fmt.Sprintf("unknown result %T", r)
}

// The messages of the tables, by what they are.
func connectReq(name string) fakeMsg { return fakeMsg{name: name, kind: Connect} }
func listReq(name, dir string) fakeMsg {
	return fakeMsg{name: name, kind: List, dir: Path(dir)}
}
func openIn(name, dir string) fakeMsg         { return fakeMsg{name: name, kind: Open, dir: Path(dir)} }
func reopen(name string, chat ChatID) fakeMsg { return fakeMsg{name: name, kind: Open, chat: chat} }
func suspendReq(name string, chat ChatID) fakeMsg {
	return fakeMsg{name: name, kind: Suspend, chat: chat}
}
func closeReq(name string, chat ChatID) fakeMsg { return fakeMsg{name: name, kind: Close, chat: chat} }

// msg is a message of a chat, or of none, that the proxy only passes.
func msg(name string, chat ChatID) fakeMsg { return fakeMsg{name: name, chat: chat} }

// The lines a side records.
func call(m fakeMsg) string                 { return "call " + m.String() }
func notify(m fakeMsg) string               { return "notify " + m.String() }
func returns(name string, m fakeMsg) string { return "return " + name + ": " + m.String() }
func replies(name, result string) string    { return "reply " + name + ": " + result }
func fails(name string) string              { return "fail " + name }

// fakeAnswer answers one request, written to what its side received.
type fakeAnswer struct {
	side *fakeChannel
	name string
}

func (a fakeAnswer) Return(m Message) error {
	return a.side.record(fmt.Sprintf("return %s: %v", a.name, m))
}
func (a fakeAnswer) Reply(r Result) error {
	return a.side.record(fmt.Sprintf("reply %s: %s", a.name, describe(r)))
}
func (a fakeAnswer) Fail(error) error { return a.side.record("fail " + a.name) }

// fakeCall is a call waiting on a fake connection for the test to answer it.
type fakeCall struct{ returned func(Message, error) }

// fakeChannel is one side's connection. What the proxy sends it, and how the
// proxy answers what it sent, is recorded in order; a call waits until the
// test answers it, its context ends, or the connection does.
type fakeChannel struct {
	in    chan Inbound
	done  chan struct{}
	err   error // why the connection ended
	fails bool  // every send and answer fails

	mu      sync.Mutex
	changed *sync.Cond // broadcast on every line recorded
	got     []string
	calls   map[string]*fakeCall // waiting, by the name of their message
	ended   bool
}

func newFakeChannel() *fakeChannel {
	c := &fakeChannel{in: make(chan Inbound), done: make(chan struct{}), calls: map[string]*fakeCall{}}
	c.changed = sync.NewCond(&c.mu)
	return c
}

var errSend = errors.New("send failed")

func (c *fakeChannel) record(line string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recordLocked(line)
	if c.fails {
		return errSend
	}
	return nil
}

func (c *fakeChannel) recordLocked(line string) {
	c.got = append(c.got, line)
	c.changed.Broadcast()
}

func (c *fakeChannel) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.got...)
}

// await waits until the side has recorded each of lines, in any order.
func (c *fakeChannel) await(lines ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		missing := false
		for _, l := range lines {
			if !slices.Contains(c.got, l) {
				missing = true
			}
		}
		if !missing {
			return
		}
		c.changed.Wait()
	}
}

func (c *fakeChannel) Receive() <-chan Inbound { return c.in }
func (c *fakeChannel) Err() error              { return c.err }

func (c *fakeChannel) Notify(m Message) error { return c.record(fmt.Sprintf("notify %v", m)) }

// Call records the call and keeps it until the test answers it, its context
// ends, or the connection ends.
func (c *fakeChannel) Call(ctx context.Context, m Message, returned func(Message, error)) error {
	name := m.(fakeMsg).name
	call := &fakeCall{returned: returned}
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return errors.New("connection ended")
	}
	c.recordLocked(fmt.Sprintf("call %v", m))
	c.calls[name] = call
	c.mu.Unlock()
	context.AfterFunc(ctx, func() {
		c.mu.Lock()
		waiting := c.calls[name] == call
		if waiting {
			delete(c.calls, name)
		}
		c.mu.Unlock()
		if waiting {
			returned(nil, ctx.Err())
		}
	})
	return nil
}

// answer hands the call of name its result, once it was made. The return
// goes on to the proxy's loop, so it is handed over in a goroutine.
func (c *fakeChannel) answer(name string, m Message, err error) {
	c.mu.Lock()
	for c.calls[name] == nil {
		c.changed.Wait()
	}
	call := c.calls[name]
	delete(c.calls, name)
	c.mu.Unlock()
	go call.returned(m, err)
}

// send hands the proxy m from this side: a request when ask.
func (c *fakeChannel) send(m fakeMsg, ask bool) {
	in := Inbound{Message: m}
	if ask {
		in.Context = context.Background()
		in.Answer = fakeAnswer{side: c, name: m.name}
	}
	c.in <- in
}

// end ends the connection: its calls fail, and its Receiver closes.
func (c *fakeChannel) end(err error) {
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	c.ended, c.err = true, err
	calls := c.calls
	c.calls = map[string]*fakeCall{}
	c.mu.Unlock()
	for _, call := range calls {
		go call.returned(nil, errors.New("connection ended"))
	}
	close(c.in)
}

// fakeChat is a Chat the fake connection made for one message.
type fakeChat struct {
	*fakeChannel
}

func (c fakeChat) Leave() { _ = c.record("leave") }

// fakeConn is the agent's connection: what the proxy asks of it is recorded
// in its log, each Chat it makes is kept in order, and a message of no chat
// arrives on its own channel.
type fakeConn struct {
	*fakeChannel
	log       *fakeChannel // connect, list, chat and close, in order
	refuse    map[string]bool
	listed    fakeMsg       // what List answers
	gate      chan struct{} // when set, Chat waits for it to close
	mu        sync.Mutex
	made      []fakeChat
	madeCond  *sync.Cond
	closeOnce sync.Once
}

func newFakeConn() *fakeConn {
	c := &fakeConn{fakeChannel: newFakeChannel(), log: newFakeChannel(), refuse: map[string]bool{}}
	c.madeCond = sync.NewCond(&c.mu)
	return c
}

func (c *fakeConn) Handshake() Message { return fakeMsg{name: "handshake"} }

func (c *fakeConn) List(_ context.Context, req Message) (Message, error) {
	_ = c.log.record("list " + req.(fakeMsg).String())
	if c.refuse["list"] {
		return nil, errors.New("list refused")
	}
	return c.listed, nil
}

func (c *fakeConn) Chat(_ context.Context, m Message) (Chat, error) {
	_ = c.log.record("chat " + m.(fakeMsg).String())
	if c.gate != nil {
		<-c.gate
	}
	if c.refuse["chat"] {
		return nil, errors.New("chat refused")
	}
	ch := fakeChat{newFakeChannel()}
	c.mu.Lock()
	c.made = append(c.made, ch)
	c.madeCond.Broadcast()
	c.mu.Unlock()
	return ch, nil
}

// chat is the n-th Chat made, from 1, once it is made.
func (c *fakeConn) chat(n int) fakeChat {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.made) < n {
		c.madeCond.Wait()
	}
	return c.made[n-1]
}

func (c *fakeConn) Close() error {
	_ = c.log.record("close")
	c.closeOnce.Do(func() {
		c.mu.Lock()
		made := slices.Clone(c.made)
		c.mu.Unlock()
		for _, ch := range made {
			ch.end(nil)
		}
		c.end(nil)
	})
	return nil
}

// fakeAgent connects with conn, or refuses.
type fakeAgent struct {
	conn   *fakeConn
	refuse bool
	log    *fakeChannel
}

func (a fakeAgent) Connect(_ context.Context, hello Message) (Connection, error) {
	_ = a.log.record("connect " + hello.(fakeMsg).String())
	if a.refuse {
		return nil, errors.New("connect refused")
	}
	return a.conn, nil
}

// sameLines reports whether got and want hold the same lines, none counting
// as empty.
func sameLines(got, want []string) bool {
	return len(got) == 0 && len(want) == 0 || slices.Equal(got, want)
}

// mustNot fails the test when err is not nil.
func mustNot(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
