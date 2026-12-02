package proxy

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/core/foundation/loglines"
)

// sideName names one end the proxy talks to in a table: the client, the
// agent's connection, its log (what the proxy asked of the agent), or the
// n-th chat the connection made.
type sideName string

const (
	sClient sideName = "client"
	sConn   sideName = "conn"
	sLog    sideName = "log"
	sChat1  sideName = "chat1"
	sChat2  sideName = "chat2"
)

// pstep is one thing that happens, and the lines it has each side record.
type pstep struct {
	from    sideName
	send    fakeMsg // arrives from the side
	ask     bool    // what arrives is a request
	answer  string  // or the side answers its request of this name
	result  fakeMsg // with this result
	fail    bool    // or with an error
	ends    bool    // or the side ends
	release bool    // or the connection's lookup of a chat goes on
	want    map[sideName][]string
}

func fromClient(m fakeMsg) pstep { return pstep{from: sClient, send: m, ask: true} }
func noteFrom(s sideName, m fakeMsg) pstep {
	return pstep{from: s, send: m}
}
func askFrom(s sideName, m fakeMsg) pstep { return pstep{from: s, send: m, ask: true} }
func answerOn(s sideName, name string, result fakeMsg) pstep {
	return pstep{from: s, answer: name, result: result}
}
func refuseOn(s sideName, name string) pstep { return pstep{from: s, answer: name, fail: true} }

func (p pstep) then(want map[sideName][]string) pstep { p.want = want; return p }

var (
	hello     = connectReq("c1")
	connected = []pstep{
		fromClient(hello).then(map[sideName][]string{sLog: {"connect"}, sConn: {call(hello)}}),
		answerOn(sConn, "c1", msg("handshake", "")).then(map[sideName][]string{sClient: {returns("c1", msg("handshake", ""))}}),
	}
	opened = []pstep{
		fromClient(openIn("o1", "/w")).then(map[sideName][]string{sLog: {"chat o1 dir=/w"}, sChat1: {call(openIn("o1", "/w"))}}),
		answerOn(sChat1, "o1", msg("r", "c1")).then(map[sideName][]string{sClient: {returns("o1", msg("r", "c1"))}}),
	}
)

// with is the client connected, then the steps of setup, then more.
func with(setup []pstep, more ...pstep) []pstep {
	return append(append(append([]pstep(nil), connected...), setup...), more...)
}

// TestServe runs each table of steps through Serve with fake sides, and
// checks every line each side recorded, in order, and how Serve ended.
func TestServe(t *testing.T) {
	cases := []struct {
		name          string
		refuseConnect bool
		refuseChat    bool
		gated         bool // the connection's lookup of a chat waits for a release
		steps         []pstep
		wantErr       bool // Serve ends with an error, as when the agent's connection ends
		wantLog       []string
	}{
		{name: "the client's hello opens the agent's connection, and its answer returns", steps: connected},
		{name: "a refused connection fails the client's hello", refuseConnect: true, steps: []pstep{
			fromClient(hello).then(map[sideName][]string{sLog: {"connect"}, sClient: {fails("c1")}}),
		}},
		{name: "a second hello is refused", steps: with(nil,
			fromClient(connectReq("c2")).then(map[sideName][]string{sClient: {fails("c2")}}),
		)},
		{name: "a request before the hello is refused", steps: []pstep{
			fromClient(listReq("l1", "/w")).then(map[sideName][]string{sClient: {fails("l1")}}),
		}},
		{name: "a list goes to the connection, and its answer returns", steps: with(nil,
			fromClient(listReq("l1", "/w")).then(map[sideName][]string{sConn: {call(listReq("l1", "/w"))}}),
			answerOn(sConn, "l1", msg("listed", "")).then(map[sideName][]string{sClient: {returns("l1", msg("listed", ""))}}),
		)},
		{name: "a refused answer fails the client's request", steps: with(nil,
			fromClient(listReq("l1", "/w")).then(map[sideName][]string{sConn: {call(listReq("l1", "/w"))}}),
			refuseOn(sConn, "l1").then(map[sideName][]string{sClient: {fails("l1")}}),
		)},
		{name: "an open finds a chat, which the open and the chat's messages go to", steps: with(opened,
			fromClient(msg("p1", "c1")).then(map[sideName][]string{sChat1: {call(msg("p1", "c1"))}}),
			answerOn(sChat1, "p1", msg("done", "c1")).then(map[sideName][]string{sClient: {returns("p1", msg("done", "c1"))}}),
			noteFrom(sClient, msg("n1", "c1")).then(map[sideName][]string{sChat1: {notify(msg("n1", "c1"))}}),
		)},
		{name: "a chat that cannot be found fails the open", refuseChat: true, steps: with(nil,
			fromClient(openIn("o1", "/w")).then(map[sideName][]string{sLog: {"chat o1 dir=/w"}, sClient: {fails("o1")}}),
		)},
		{name: "a failed open opens the chat all the same, and with no ID it is ended", steps: with(nil,
			fromClient(openIn("o1", "/w")).then(map[sideName][]string{sLog: {"chat o1 dir=/w"}, sChat1: {call(openIn("o1", "/w"))}}),
			refuseOn(sChat1, "o1").then(map[sideName][]string{sClient: {fails("o1")}}),
		), wantLog: []string{"the answer to an open names no chat; the chat cannot be reached"}},
		{name: "the agent's messages of an open chat reach the client, and its answers return", steps: with(opened,
			noteFrom(sChat1, msg("u", "c1")).then(map[sideName][]string{sClient: {notify(msg("u", "c1"))}}),
			askFrom(sChat1, msg("q", "c1")).then(map[sideName][]string{sClient: {call(msg("q", "c1"))}}),
			answerOn(sClient, "q", msg("a", "c1")).then(map[sideName][]string{sChat1: {returns("q", msg("a", "c1"))}}),
		)},
		{name: "a message for a chat nobody opened is refused", steps: with(nil,
			fromClient(msg("p1", "c9")).then(map[sideName][]string{sClient: {fails("p1")}}),
		)},
		// What a suspended chat holds, and when it reaches the client, is
		// TestChatStates': here the arrival of a question would race the
		// client's open.
		{name: "a suspend goes to its chat, which answers it, and an open shows the chat again", steps: with(opened,
			fromClient(suspendReq("s1", "c1")).then(map[sideName][]string{sChat1: {call(suspendReq("s1", "c1"))}}),
			answerOn(sChat1, "s1", msg("ok", "")).then(map[sideName][]string{sClient: {returns("s1", msg("ok", ""))}}),
			fromClient(reopen("o2", "c1")).then(map[sideName][]string{sChat1: {call(reopen("o2", "c1"))}}),
			answerOn(sChat1, "o2", msg("r2", "c1")).then(map[sideName][]string{sClient: {returns("o2", msg("r2", "c1"))}}),
		)},
		{name: "an open of a chat the client shows goes to its chat, and the chat stays served", steps: with(opened,
			fromClient(reopen("o2", "c1")).then(map[sideName][]string{sChat1: {call(reopen("o2", "c1"))}}),
			answerOn(sChat1, "o2", msg("r2", "c1")).then(map[sideName][]string{sClient: {returns("o2", msg("r2", "c1"))}}),
			fromClient(msg("p1", "c1")).then(map[sideName][]string{sChat1: {call(msg("p1", "c1"))}}),
		)},
		{name: "two opens of a chat being found both go to it, and each answer returns", gated: true, steps: with(nil,
			fromClient(reopen("o1", "c9")).then(map[sideName][]string{sLog: {"chat o1 chat=c9"}}),
			fromClient(reopen("o2", "c9")).then(nil),
			pstep{release: true}.then(map[sideName][]string{sChat1: {call(reopen("o1", "c9")), call(reopen("o2", "c9"))}}),
			answerOn(sChat1, "o1", msg("r1", "c9")).then(map[sideName][]string{sClient: {returns("o1", msg("r1", "c9"))}}),
			answerOn(sChat1, "o2", msg("r2", "c9")).then(map[sideName][]string{sClient: {returns("o2", msg("r2", "c9"))}}),
			fromClient(msg("p1", "c9")).then(map[sideName][]string{sChat1: {call(msg("p1", "c9"))}}),
		)},
		{name: "a suspend of a chat the client shows nothing of is answered without the agent", steps: with(nil,
			fromClient(suspendReq("s1", "c9")).then(map[sideName][]string{sClient: {replies("s1", "empty")}}),
		)},
		{name: "a close of a chat nobody opened finds it, and the chat is forgotten after", steps: with(nil,
			fromClient(closeReq("a1", "c9")).then(map[sideName][]string{sLog: {"chat a1 chat=c9"}, sChat1: {call(closeReq("a1", "c9"))}}),
			answerOn(sChat1, "a1", msg("ok", "")).then(map[sideName][]string{sClient: {returns("a1", msg("ok", ""))}}),
			fromClient(msg("p1", "c9")).then(map[sideName][]string{sClient: {fails("p1")}}),
		)},
		{name: "what a closed chat still sends reaches the client as of no chat", steps: with(opened,
			fromClient(closeReq("a1", "c1")).then(map[sideName][]string{sChat1: {call(closeReq("a1", "c1"))}}),
			noteFrom(sChat1, msg("late", "c1")).then(map[sideName][]string{sClient: {notify(msg("late", "c1"))}}),
		)},
		{name: "a resume of a chat nobody holds finds it, and its messages go to it", steps: with(nil,
			fromClient(reopen("o1", "c9")).then(map[sideName][]string{sLog: {"chat o1 chat=c9"}, sChat1: {call(reopen("o1", "c9"))}}),
			answerOn(sChat1, "o1", msg("r", "c9")).then(map[sideName][]string{sClient: {returns("o1", msg("r", "c9"))}}),
			fromClient(msg("p1", "c9")).then(map[sideName][]string{sChat1: {call(msg("p1", "c9"))}}),
		)},
		{name: "what the client sends of a chat being found follows the message that finds it", gated: true, steps: with(nil,
			fromClient(reopen("o1", "c9")).then(map[sideName][]string{sLog: {"chat o1 chat=c9"}}),
			noteFrom(sClient, msg("n1", "c9")).then(nil),
			pstep{release: true}.then(map[sideName][]string{sChat1: {call(reopen("o1", "c9")), notify(msg("n1", "c9"))}}),
		)},
		{name: "two opens of one directory are two chats", steps: with(opened,
			fromClient(openIn("o2", "/w")).then(map[sideName][]string{sLog: {"chat o2 dir=/w"}, sChat2: {call(openIn("o2", "/w"))}}),
			answerOn(sChat2, "o2", msg("r", "c2")).then(map[sideName][]string{sClient: {returns("o2", msg("r", "c2"))}}),
			fromClient(msg("p2", "c2")).then(map[sideName][]string{sChat2: {call(msg("p2", "c2"))}}),
		)},
		{name: "a chat that ended fails what it was asked, and is forgotten", steps: with(opened,
			fromClient(msg("p1", "c1")).then(map[sideName][]string{sChat1: {call(msg("p1", "c1"))}}),
			pstep{from: sChat1, ends: true}.then(map[sideName][]string{sClient: {fails("p1")}}),
			fromClient(msg("p2", "c1")).then(map[sideName][]string{sClient: {fails("p2")}}),
		)},
		{name: "a close whose chat ends before answering it finds the chat anew, and is answered there", steps: with(opened,
			fromClient(closeReq("a1", "c1")).then(map[sideName][]string{sChat1: {call(closeReq("a1", "c1"))}}),
			pstep{from: sChat1, ends: true}.then(map[sideName][]string{sLog: {"chat a1 chat=c1"}, sChat2: {call(closeReq("a1", "c1"))}}),
			answerOn(sChat2, "a1", msg("ok", "")).then(map[sideName][]string{sClient: {returns("a1", msg("ok", ""))}}),
		)},
		{name: "a close found anew fails once that chat ends before answering it too", steps: with(opened,
			fromClient(closeReq("a1", "c1")).then(map[sideName][]string{sChat1: {call(closeReq("a1", "c1"))}}),
			pstep{from: sChat1, ends: true}.then(map[sideName][]string{sLog: {"chat a1 chat=c1"}, sChat2: {call(closeReq("a1", "c1"))}}),
			pstep{from: sChat2, ends: true}.then(map[sideName][]string{sClient: {fails("a1")}}),
		)},
		{name: "what the agent sends of no chat reaches the client", steps: with(nil,
			noteFrom(sConn, msg("n", "")).then(map[sideName][]string{sClient: {notify(msg("n", ""))}}),
		)},
		{name: "the agent's connection ending ends the serving", steps: with(nil,
			pstep{from: sConn, ends: true}.then(nil),
		), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, conn := newFakeSide(), newFakeConn()
			conn.refuse["chat"] = tc.refuseChat
			if tc.gated {
				conn.gate = make(chan struct{})
			}
			var logged bytes.Buffer
			done := make(chan error, 1)
			go func() {
				done <- Serve(context.Background(),
					WithClient(client.channel()),
					WithAgent(fakeAgent{conn: conn, refuse: tc.refuseConnect}),
					WithLog(slog.New(loglines.Plain(&logged, slog.LevelDebug))))
			}()
			sides := func(s sideName) *fakeSide {
				switch s {
				case sClient:
					return client
				case sConn:
					return conn.fakeSide
				case sChat1:
					return conn.chat(1)
				case sChat2:
					return conn.chat(2)
				}
				t.Fatalf("unknown side %s", s)
				return nil
			}
			want := map[sideName][]string{}
			connEnded := false
			for _, s := range tc.steps {
				switch {
				case s.release:
					close(conn.gate)
				case s.ends:
					sides(s.from).end(nil)
					connEnded = connEnded || s.from == sConn
				case s.answer != "":
					sides(s.from).answer(s.answer, s.result, s.fail)
				default:
					sides(s.from).send(s.send, s.ask)
				}
				for sd, lines := range s.want {
					if sd == sLog {
						conn.log.await(lines...)
					} else {
						sides(sd).await(lines...)
					}
					want[sd] = append(want[sd], lines...)
				}
			}
			if !connEnded {
				client.end(nil)
			}
			err := <-done
			if (err != nil) != tc.wantErr {
				t.Errorf("Serve() = %v, want an error: %v", err, tc.wantErr)
			}
			for sd, lines := range want {
				var got []string
				if sd == sLog {
					got = conn.log.recorded()
					if n := len(got); n > 0 && got[n-1] == "close" {
						got = got[:n-1]
					}
				} else {
					got = sides(sd).recorded()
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

// TestServeWaitsOnNoSlowSide checks that a chat that takes nothing from its
// Out for a while holds up no other side: the client is still read, and the
// agent's connection still handed what is for it, and the chat is handed all
// that queued for it once it takes again.
func TestServeWaitsOnNoSlowSide(t *testing.T) {
	cases := []struct {
		name    string
		pending int // the messages for the chat while it takes nothing
	}{
		{name: "just more than its Out holds", pending: OutBuffer + 2},
		{name: "several times what its Out holds", pending: 3 * OutBuffer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, conn := newFakeSide(), newFakeConn()
			done := make(chan error, 1)
			go func() {
				done <- Serve(context.Background(), WithClient(client.channel()), WithAgent(fakeAgent{conn: conn}),
					WithLog(slog.New(slog.DiscardHandler)))
			}()
			client.send(hello, true)
			conn.answer("c1", msg("handshake", ""), false)
			client.send(openIn("o1", "/w"), true)
			chat := conn.chat(1)
			chat.answer("o1", msg("r", "c1"), false)
			client.await(returns("o1", msg("r", "c1")))

			resume := chat.pause()
			var want []string
			for i := range tc.pending {
				m := msg(fmt.Sprintf("n%d", i), "c1")
				want = append(want, notify(m))
			}
			go func() {
				for i := range tc.pending {
					client.send(msg(fmt.Sprintf("n%d", i), "c1"), false)
				}
				client.send(listReq("l1", "/w"), true)
			}()
			listed := make(chan struct{})
			go func() { conn.await(call(listReq("l1", "/w"))); close(listed) }()
			select {
			case <-listed:
			case <-time.After(5 * time.Second):
				t.Fatal("the connection was not handed the list while the chat took nothing")
			}
			resume()
			chat.await(want...)
			client.end(nil)
			if err := <-done; err != nil {
				t.Errorf("Serve() = %v", err)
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

// TestServeEndsTheConnection checks that Serve ends the agent's connection,
// and every chat, when the client's ends, and waits for them to end.
func TestServeEndsTheConnection(t *testing.T) {
	cases := []struct {
		name      string
		connect   bool
		open      bool
		wantClose bool
	}{
		{"connected", true, false, true},
		{"with a chat", true, true, true},
		{"never connected", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, conn := newFakeSide(), newFakeConn()
			done := make(chan error, 1)
			go func() {
				done <- Serve(context.Background(), WithClient(client.channel()), WithAgent(fakeAgent{conn: conn}))
			}()
			if tc.connect {
				client.send(hello, true)
				conn.await(call(hello))
			}
			if tc.open {
				client.send(openIn("o1", "/w"), true)
				conn.chat(1).await(call(openIn("o1", "/w")))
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
			if tc.open {
				// The side's drain notices the close once it has taken what
				// was left on Out.
				select {
				case <-conn.chat(1).outDone:
				case <-time.After(5 * time.Second):
					t.Error("the chat's Out was left open")
				}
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
		{"no agent", []Option{WithClient(newFakeSide().channel())}},
		{"no client", []Option{WithAgent(fakeAgent{conn: newFakeConn()})}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := Serve(context.Background(), tc.opts...); err == nil {
				t.Error("Serve() = nil, want an error")
			}
		})
	}
}
