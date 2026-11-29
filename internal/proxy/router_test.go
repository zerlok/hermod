package proxy

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
)

// side names one end the proxy talks to in a table: the client, the agent's
// connection (what it sends of no chat), its log (what the proxy asked of it),
// or the n-th Chat it made.
type side string

const (
	sClient side = "client"
	sConn   side = "conn"
	sLog    side = "log"
	sChat1  side = "chat1"
	sChat2  side = "chat2"
)

// pstep is one thing that happens, and the lines it has each side record.
type pstep struct {
	from    side
	send    fakeMsg // arrives from the side
	ask     bool    // what arrives is a request
	answer  string  // or the side answers its call of this name
	result  fakeMsg // with this result
	fail    bool    // or with an error
	ends    bool    // or the side's connection ends
	release bool    // or the connection's Chat lookup goes on
	want    map[side][]string
}

func fromClient(m fakeMsg) pstep { return pstep{from: sClient, send: m, ask: true} }
func noteFrom(s side, m fakeMsg) pstep {
	return pstep{from: s, send: m}
}
func askFrom(s side, m fakeMsg) pstep { return pstep{from: s, send: m, ask: true} }
func answerOn(s side, name string, result fakeMsg) pstep {
	return pstep{from: s, answer: name, result: result}
}
func refuseOn(s side, name string) pstep { return pstep{from: s, answer: name, fail: true} }

func (p pstep) then(want map[side][]string) pstep { p.want = want; return p }

var (
	hello     = connectReq("c1")
	connected = fromClient(hello).then(map[side][]string{
		sLog:    {"connect c1"},
		sClient: {"return c1: handshake"},
	})
	opened = []pstep{
		fromClient(openIn("o1", "/w")).then(map[side][]string{sLog: {"chat o1 dir=/w"}, sChat1: {call(openIn("o1", "/w"))}}),
		answerOn(sChat1, "o1", msg("r", "c1")).then(map[side][]string{sClient: {returns("o1", msg("r", "c1"))}}),
	}
)

// with is the steps of setup followed by more.
func with(setup []pstep, more ...pstep) []pstep {
	return append(append([]pstep{connected}, setup...), more...)
}

// TestServe runs each table of steps through Serve with fake ends, and
// checks every line each side recorded, in order, and how Serve ended.
func TestServe(t *testing.T) {
	cases := []struct {
		name          string
		refuseConnect bool
		refuse        []string // what the connection refuses: list, chat
		gated         bool     // the connection's Chat lookup waits for a release
		steps         []pstep
		wantErr       bool // Serve ends with an error, as when the agent's connection ends
		wantLog       []string
	}{
		{name: "the client connects and gets the agent's handshake", steps: []pstep{connected}},
		{name: "a refused connection fails the client's hello", refuseConnect: true, steps: []pstep{
			fromClient(hello).then(map[side][]string{sLog: {"connect c1"}, sClient: {fails("c1")}}),
		}},
		{name: "a second hello is refused", steps: with(nil,
			fromClient(connectReq("c2")).then(map[side][]string{sClient: {fails("c2")}}),
		)},
		{name: "a request before the hello is refused", steps: []pstep{
			fromClient(listReq("l1", "/w")).then(map[side][]string{sClient: {fails("l1")}}),
		}},
		{name: "a list is the connection's answer", steps: with(nil,
			fromClient(listReq("l1", "/w")).then(map[side][]string{sLog: {"list l1 dir=/w"}, sClient: {returns("l1", msg("listed", ""))}}),
		)},
		{name: "a refused list fails the client's request", refuse: []string{"list"}, steps: with(nil,
			fromClient(listReq("l1", "/w")).then(map[side][]string{sLog: {"list l1 dir=/w"}, sClient: {fails("l1")}}),
		)},
		{name: "an open finds a chat, which the open and the chat's messages go through", steps: with(opened,
			fromClient(msg("p1", "c1")).then(map[side][]string{sChat1: {call(msg("p1", "c1"))}}),
			answerOn(sChat1, "p1", msg("done", "c1")).then(map[side][]string{sClient: {returns("p1", msg("done", "c1"))}}),
			noteFrom(sClient, msg("n1", "c1")).then(map[side][]string{sChat1: {notify(msg("n1", "c1"))}}),
		)},
		{name: "a refused chat fails the open", refuse: []string{"chat"}, steps: with(nil,
			fromClient(openIn("o1", "/w")).then(map[side][]string{sLog: {"chat o1 dir=/w"}, sClient: {fails("o1")}}),
		)},
		{name: "a failed open opens the chat all the same, with no ID it cannot be reached", steps: with(nil,
			fromClient(openIn("o1", "/w")).then(map[side][]string{sLog: {"chat o1 dir=/w"}, sChat1: {call(openIn("o1", "/w"))}}),
			refuseOn(sChat1, "o1").then(map[side][]string{sClient: {fails("o1")}, sChat1: {"leave"}}),
		), wantLog: []string{"the answer to an open names no chat; the chat cannot be reached"}},
		{name: "the agent's messages of an open chat reach the client, and its answers return", steps: with(opened,
			noteFrom(sChat1, msg("u", "c1")).then(map[side][]string{sClient: {notify(msg("u", "c1"))}}),
			askFrom(sChat1, msg("q", "c1")).then(map[side][]string{sClient: {call(msg("q", "c1"))}}),
			answerOn(sClient, "q", msg("a", "c1")).then(map[side][]string{sChat1: {returns("q", msg("a", "c1"))}}),
		)},
		{name: "a message for a chat nobody opened is refused", steps: with(nil,
			fromClient(msg("p1", "c9")).then(map[side][]string{sClient: {fails("p1")}}),
		)},
		// What a suspended chat holds, and when it reaches the client, is
		// TestChatStates': here the arrival of a question would race the
		// client's open.
		{name: "a suspend leaves the chat, and an open shows it again through the same chat", steps: with(opened,
			fromClient(suspendReq("s1", "c1")).then(map[side][]string{sChat1: {"leave"}, sClient: {replies("s1", "empty")}}),
			fromClient(reopen("o2", "c1")).then(map[side][]string{sChat1: {call(reopen("o2", "c1"))}}),
			answerOn(sChat1, "o2", msg("r2", "c1")).then(map[side][]string{sClient: {returns("o2", msg("r2", "c1"))}}),
		)},
		{name: "a suspend of a chat the client shows nothing of is answered without the agent", steps: with(nil,
			fromClient(suspendReq("s1", "c9")).then(map[side][]string{sClient: {replies("s1", "empty")}}),
		)},
		{name: "a close of a chat nobody opened finds it, and the chat is forgotten after", steps: with(nil,
			fromClient(closeReq("a1", "c9")).then(map[side][]string{sLog: {"chat a1 chat=c9"}, sChat1: {call(closeReq("a1", "c9"))}}),
			answerOn(sChat1, "a1", msg("ok", "")).then(map[side][]string{sClient: {returns("a1", msg("ok", ""))}}),
			fromClient(msg("p1", "c9")).then(map[side][]string{sClient: {fails("p1")}}),
		)},
		{name: "what a closed chat still sends reaches the client as of no chat", steps: with(opened,
			fromClient(closeReq("a1", "c1")).then(map[side][]string{sChat1: {call(closeReq("a1", "c1"))}}),
			noteFrom(sChat1, msg("late", "c1")).then(map[side][]string{sClient: {notify(msg("late", "c1"))}}),
		)},
		{name: "a resume of a chat nobody holds finds it, and its messages go to it", steps: with(nil,
			fromClient(reopen("o1", "c9")).then(map[side][]string{sLog: {"chat o1 chat=c9"}, sChat1: {call(reopen("o1", "c9"))}}),
			answerOn(sChat1, "o1", msg("r", "c9")).then(map[side][]string{sClient: {returns("o1", msg("r", "c9"))}}),
			fromClient(msg("p1", "c9")).then(map[side][]string{sChat1: {call(msg("p1", "c9"))}}),
		)},
		{name: "what the client sends of a chat being found follows the message that finds it", gated: true, steps: with(nil,
			fromClient(reopen("o1", "c9")).then(map[side][]string{sLog: {"chat o1 chat=c9"}}),
			noteFrom(sClient, msg("n1", "c9")).then(nil),
			pstep{release: true}.then(map[side][]string{sChat1: {call(reopen("o1", "c9")), notify(msg("n1", "c9"))}}),
		)},
		{name: "two opens of one directory are two chats", steps: with(opened,
			fromClient(openIn("o2", "/w")).then(map[side][]string{sLog: {"chat o2 dir=/w"}, sChat2: {call(openIn("o2", "/w"))}}),
			answerOn(sChat2, "o2", msg("r", "c2")).then(map[side][]string{sClient: {returns("o2", msg("r", "c2"))}}),
			fromClient(msg("p2", "c2")).then(map[side][]string{sChat2: {call(msg("p2", "c2"))}}),
		)},
		{name: "a chat that ended is forgotten", steps: with(opened,
			pstep{from: sChat1, ends: true}.then(nil),
			fromClient(msg("p1", "c1")).then(map[side][]string{sClient: {fails("p1")}}),
		)},
		{name: "what the agent sends of no chat reaches the client", steps: with(nil,
			noteFrom(sConn, msg("n", "")).then(map[side][]string{sClient: {notify(msg("n", ""))}}),
		)},
		{name: "the agent's connection ending ends the serving", steps: with(nil,
			pstep{from: sConn, ends: true}.then(nil),
		), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, conn := newFakeChannel(), newFakeConn()
			for _, r := range tc.refuse {
				conn.refuse[r] = true
			}
			conn.listed = msg("listed", "")
			if tc.gated {
				conn.gate = make(chan struct{})
			}
			var logged bytes.Buffer
			done := make(chan error, 1)
			go func() {
				done <- Serve(context.Background(),
					WithClient(client),
					WithAgent(fakeAgent{conn: conn, refuse: tc.refuseConnect, log: conn.log}),
					WithLog(log.New(&logged, "", 0)))
			}()
			sides := func(s side) *fakeChannel {
				switch s {
				case sClient:
					return client
				case sConn:
					return conn.fakeChannel
				case sLog:
					return conn.log
				case sChat1:
					return conn.chat(1).fakeChannel
				case sChat2:
					return conn.chat(2).fakeChannel
				}
				t.Fatalf("unknown side %s", s)
				return nil
			}
			want := map[side][]string{}
			for _, s := range tc.steps {
				switch {
				case s.release:
					close(conn.gate)
				case s.ends:
					sides(s.from).end(nil)
				case s.answer != "":
					var err error
					if s.fail {
						err = errors.New("refused")
					}
					var result Message
					if !s.fail {
						result = s.result
					}
					sides(s.from).answer(s.answer, result, err)
				default:
					sides(s.from).send(s.send, s.ask)
				}
				for sd, lines := range s.want {
					sides(sd).await(lines...)
					want[sd] = append(want[sd], lines...)
				}
			}
			ended := false
			for _, s := range tc.steps {
				ended = ended || (s.from == sConn && s.ends)
			}
			if !ended {
				client.end(nil)
			}
			err := <-done
			if (err != nil) != tc.wantErr {
				t.Errorf("Serve() = %v, want an error: %v", err, tc.wantErr)
			}
			for sd, lines := range want {
				got := sides(sd).recorded()
				if sd == sLog && len(got) > 0 && got[len(got)-1] == "close" {
					got = got[:len(got)-1]
				}
				if !sameLines(got, lines) {
					t.Errorf("%s recorded %q, want %q", sd, got, lines)
				}
			}
			if got := nonEmpty(logged.String()); !sameLines(got, tc.wantLog) {
				t.Errorf("logged %q, want %q", got, tc.wantLog)
			}
		})
	}
}

func nonEmpty(s string) []string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// TestServeClosesTheConnection checks that Serve closes the agent's
// connection when the client's ends, and only once it was made.
func TestServeClosesTheConnection(t *testing.T) {
	cases := []struct {
		name      string
		connect   bool
		wantClose bool
	}{
		{"connected", true, true},
		{"never connected", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, conn := newFakeChannel(), newFakeConn()
			done := make(chan error, 1)
			go func() {
				done <- Serve(context.Background(), WithClient(client), WithAgent(fakeAgent{conn: conn, log: conn.log}))
			}()
			if tc.connect {
				client.send(hello, true)
				client.await("return c1: handshake")
			}
			client.end(nil)
			mustNot(t, <-done)
			closed := false
			for _, l := range conn.log.recorded() {
				closed = closed || l == "close"
			}
			if closed != tc.wantClose {
				t.Errorf("closed %v, want %v", closed, tc.wantClose)
			}
		})
	}
}

func TestServeNeedsAClientAndAnAgent(t *testing.T) {
	cases := []struct {
		name string
		opts []Option
	}{
		{"none", nil},
		{"no agent", []Option{WithClient(newFakeChannel())}},
		{"no client", []Option{WithAgent(fakeAgent{})}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := Serve(context.Background(), tc.opts...); err == nil {
				t.Error("Serve() = nil, want an error")
			}
		})
	}
}
