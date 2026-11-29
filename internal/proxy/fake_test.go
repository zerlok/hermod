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

// fakeMsg is a message as a side would give it. name tells a table's messages
// apart: a request's answers are written under it.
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

// The lines a side records of what it was sent.
func call(m fakeMsg) string                 { return "call " + m.String() }
func notify(m fakeMsg) string               { return "notify " + m.String() }
func returns(name string, m fakeMsg) string { return "return " + name + ": " + m.String() }
func replies(name, result string) string    { return "reply " + name + ": " + result }
func fails(name string) string              { return "fail " + name }

// fakeSide is one side's Channel: the test sends what the side sends, and a
// goroutine records what the proxy sends it, each line in the terms of the
// table, until the proxy closes its Out.
type fakeSide struct {
	in  chan Inbound
	out chan Outbound
	err error // why the side ended

	mu       sync.Mutex
	changed  *sync.Cond
	got      []string
	asked    map[string]Token // the token of each request it was sent, by the message's name
	own      map[Token]string // the name of each request it sent, by its token
	outDone  chan struct{}
	inClosed bool
	paused   chan struct{} // while set, the side takes nothing from Out
}

func newFakeSide() *fakeSide {
	s := &fakeSide{in: make(chan Inbound), out: make(chan Outbound, OutBuffer), asked: map[string]Token{}, own: map[Token]string{}, outDone: make(chan struct{})}
	s.changed = sync.NewCond(&s.mu)
	go s.drain()
	return s
}

func (s *fakeSide) channel() Channel {
	return Channel{In: s.in, Out: s.out, Err: func() error { return s.err }}
}

func (s *fakeSide) drain() {
	defer close(s.outDone)
	for {
		s.mu.Lock()
		paused := s.paused
		s.mu.Unlock()
		if paused != nil {
			<-paused
		}
		out, ok := <-s.out
		if !ok {
			return
		}
		s.mu.Lock()
		switch {
		case out.Answers != 0:
			name := s.own[out.Answers]
			switch {
			case out.Err != nil:
				s.recordLocked(fails(name))
			case out.Reply != nil:
				s.recordLocked(replies(name, describe(out.Reply)))
			default:
				s.recordLocked(returns(name, out.Message.(fakeMsg)))
			}
		case out.Request != 0:
			m := out.Message.(fakeMsg)
			s.asked[m.name] = out.Request
			s.recordLocked(call(m))
		default:
			s.recordLocked(notify(out.Message.(fakeMsg)))
		}
		s.mu.Unlock()
	}
}

// pause stops the side taking from Out, after at most the message it is
// taking, until resume is called.
func (s *fakeSide) pause() (resume func()) {
	paused := make(chan struct{})
	s.mu.Lock()
	s.paused = paused
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.paused = nil
		s.mu.Unlock()
		close(paused)
	}
}

func (s *fakeSide) recordLocked(line string) {
	s.got = append(s.got, line)
	s.changed.Broadcast()
}

func (s *fakeSide) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

// await waits until the side has recorded each of lines, in any order.
func (s *fakeSide) await(lines ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		missing := false
		for _, l := range lines {
			if !slices.Contains(s.got, l) {
				missing = true
			}
		}
		if !missing {
			return
		}
		s.changed.Wait()
	}
}

// send hands the proxy m from this side: a request when ask.
func (s *fakeSide) send(m fakeMsg, ask bool) {
	in := Inbound{Message: m}
	if ask {
		in.Request, in.Context = NewToken(), context.Background()
		s.mu.Lock()
		s.own[in.Request] = m.name
		s.mu.Unlock()
	}
	s.in <- in
}

// answer answers the request of name the side was sent, once it was: with m,
// or with an error when fail.
func (s *fakeSide) answer(name string, m Message, fail bool) {
	s.mu.Lock()
	for s.asked[name] == 0 {
		s.changed.Wait()
	}
	t := s.asked[name]
	delete(s.asked, name)
	s.mu.Unlock()
	in := Inbound{Answers: t, Message: m}
	if fail {
		in = Inbound{Answers: t, Err: errors.New("refused")}
	}
	s.in <- in
}

// end ends the side: its In closes.
func (s *fakeSide) end(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inClosed {
		return
	}
	s.inClosed, s.err = true, err
	close(s.in)
}

// fakeConn is the agent's connection: its own side, what the proxy asks of it
// recorded in its log, and each chat side it makes kept in order. A chat's
// side ends when the chat's context does.
type fakeConn struct {
	*fakeSide
	log    *logSide
	refuse map[string]bool
	gate   chan struct{} // when set, Chat waits for it to close

	mu       sync.Mutex
	madeCond *sync.Cond
	made     []*fakeSide
}

// logSide records lines a test reads in order.
type logSide struct {
	mu      sync.Mutex
	changed *sync.Cond
	got     []string
}

func newLogSide() *logSide {
	l := &logSide{}
	l.changed = sync.NewCond(&l.mu)
	return l
}

func (l *logSide) record(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.got = append(l.got, line)
	l.changed.Broadcast()
}

func (l *logSide) recorded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.got)
}

func (l *logSide) await(lines ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for {
		missing := false
		for _, line := range lines {
			if !slices.Contains(l.got, line) {
				missing = true
			}
		}
		if !missing {
			return
		}
		l.changed.Wait()
	}
}

func newFakeConn() *fakeConn {
	c := &fakeConn{fakeSide: newFakeSide(), log: newLogSide(), refuse: map[string]bool{}}
	c.madeCond = sync.NewCond(&c.mu)
	return c
}

func (c *fakeConn) Channel() Channel { return c.fakeSide.channel() }

func (c *fakeConn) Chat(ctx context.Context, m Message) (Channel, error) {
	c.log.record("chat " + m.(fakeMsg).String())
	if c.gate != nil {
		<-c.gate
	}
	if c.refuse["chat"] {
		return Channel{}, errors.New("chat refused")
	}
	s := newFakeSide()
	context.AfterFunc(ctx, func() { s.end(nil) })
	c.mu.Lock()
	c.made = append(c.made, s)
	c.madeCond.Broadcast()
	c.mu.Unlock()
	return s.channel(), nil
}

// chat is the n-th chat side made, from 1, once it is made.
func (c *fakeConn) chat(n int) *fakeSide {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.made) < n {
		c.madeCond.Wait()
	}
	return c.made[n-1]
}

// fakeAgent connects with conn, or refuses; its connection's side ends when
// the connection's context does.
type fakeAgent struct {
	conn   *fakeConn
	refuse bool
}

func (a fakeAgent) Connect(ctx context.Context) (Connection, error) {
	a.conn.log.record("connect")
	if a.refuse {
		return nil, errors.New("connect refused")
	}
	context.AfterFunc(ctx, func() {
		a.conn.log.record("close")
		a.conn.end(nil)
	})
	return a.conn, nil
}

// sameLines reports whether got and want hold the same lines, none counting
// as empty.
func sameLines(got, want []string) bool {
	return len(got) == 0 && len(want) == 0 || slices.Equal(got, want)
}

func mustNot(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
