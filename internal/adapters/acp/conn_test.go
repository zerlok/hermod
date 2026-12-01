package acp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/zerlok/hermod/internal/core/application/proxy"
)

// TestConnRejects reads lines that are no message the registry has, or whose
// params do not read: a request is answered with JSON-RPC's error under its
// ID, anything else only logged, and nothing is delivered.
func TestConnRejects(t *testing.T) {
	cases := []struct {
		name     string
		peer     Peer
		line     string
		wantID   string // the ID of the error answer; "" for none
		wantCode int
		wantLog  string
	}{
		{"an unknown request", Client, `{"jsonrpc":"2.0","id":1,"method":"session/fork","params":{"sessionId":"s1"}}`,
			"1", codeMethodNotFound, `no request "session/fork" from the client`},
		{"an unknown request under a string ID", Client, `{"jsonrpc":"2.0","id":"x","method":"_session/steering","params":{}}`,
			`"x"`, codeMethodNotFound, "method not found"},
		{"an unknown notification", Agent, `{"jsonrpc":"2.0","method":"_session/list/changes","params":{}}`,
			"", 0, `no notification "_session/list/changes" from the agent`},
		{"the agent's request from the client", Client, `{"jsonrpc":"2.0","id":2,"method":"fs/read_text_file","params":{"sessionId":"s1","path":"/p"}}`,
			"2", codeMethodNotFound, "method not found"},
		{"the client's request from the agent", Agent, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`,
			"2", codeMethodNotFound, "method not found"},
		{"a notification sent as a request", Client, `{"jsonrpc":"2.0","id":3,"method":"session/cancel","params":{"sessionId":"s1"}}`,
			"3", codeMethodNotFound, "method not found"},
		{"a cancel sent as a request", Client, `{"jsonrpc":"2.0","id":3,"method":"$/cancel_request","params":{"requestId":1}}`,
			"3", codeMethodNotFound, "method not found"},
		{"a request sent as a notification", Client, `{"jsonrpc":"2.0","method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`,
			"", 0, `no notification "session/new"`},
		{"a request under a null ID", Client, `{"jsonrpc":"2.0","id":null,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`,
			"", 0, `no notification "session/new"`},
		{"invalid params of a request", Client, `{"jsonrpc":"2.0","id":4,"method":"session/new","params":{"cwd":"/p"}}`,
			"4", codeInvalidParams, "mcpServers is required"},
		{"invalid params of a notification", Agent, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"cursor_update"}}}`,
			"", 0, "invalid params"},
		{"a cancel of no request", Agent, `{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":null}}`,
			"", 0, "a cancel from the agent of no request"},
		{"an answer to a request this side did not ask", Agent, `{"jsonrpc":"2.0","id":1,"result":{}}`,
			"", 0, "which this side does not wait for"},
		{"an ID that is no number or string", Client, `{"jsonrpc":"2.0","id":{"n":1},"method":"session/list","params":{}}`,
			"", 0, "an ID is an integer or a string"},
		{"an ID with a fraction", Client, `{"jsonrpc":"2.0","id":1.5,"method":"session/list","params":{}}`,
			"", 0, "an ID is an integer or a string"},
		{"another version of JSON-RPC", Client, `{"jsonrpc":"1.0","id":1,"method":"session/list","params":{}}`,
			"", 0, "no JSON-RPC 2.0 message"},
		{"no JSON", Client, `hello`, "", 0, "no JSON-RPC 2.0 message"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := dial(t, tc.peer)
			e.send(t, tc.line)
			if tc.wantID != "" {
				f := frameOf(t, e.next(t))
				if fmt.Sprint(f.ID) != tc.wantID || f.Error == nil || f.Error.Code != tc.wantCode {
					t.Errorf("answered %s with %+v, want %s with code %d", f.ID, f.Error, tc.wantID, tc.wantCode)
				}
			}
			_ = e.w.Close()
			for in := range e.conn.Channel().In {
				t.Errorf("delivered %v", in.Message)
			}
			if got := e.log.String(); !strings.Contains(got, tc.wantLog) {
				t.Errorf("logged %q, want a line with %q", got, tc.wantLog)
			}
		})
	}
}

// TestConnRequest writes a request under this connection's own ID, and
// delivers the answer under that ID as the answer under the request's token.
func TestConnRequest(t *testing.T) {
	errAny := errors.New("any")
	cases := []struct {
		name     string
		method   string
		params   string
		answer   string // the result or error members of the answer, %s its ID; "" for none
		cancel   bool   // the request's context ends before the answer
		ends     bool   // the connection ends, after the answer when there is one
		wantChat proxy.ChatID
		wantCode int   // the code of the error answered; 0 for none
		wantErr  error // any other error the answer carries
		wantNone bool  // nothing is delivered: the connection ended first
	}{
		{name: "a result read as the method's answer", method: "session/new", params: `{"cwd":"/p","mcpServers":[]}`,
			answer: `"result":{"sessionId":"s2"}`, wantChat: "s2"},
		{name: "an error answer", method: "session/prompt", params: `{"sessionId":"s1","prompt":[]}`,
			answer: `"error":{"code":-32603,"message":"no"}`, wantCode: -32603},
		{name: "an answer of the wrong type", method: "session/new", params: `{"cwd":"/p","mcpServers":[]}`,
			answer: `"result":{"stopReason":"end_turn"}`, wantErr: errAny},
		{name: "an answer with both a result and an error", method: "session/prompt", params: `{"sessionId":"s1","prompt":[]}`,
			answer: `"result":{"stopReason":"end_turn"},"error":{"code":1,"message":"m"}`, wantErr: errAny},
		{name: "a request whose context ends is cancelled on the wire, and its answer still delivered", method: "session/prompt", params: `{"sessionId":"s1","prompt":[]}`,
			answer: `"error":{"code":-32800,"message":"cancelled"}`, cancel: true, wantCode: -32800},
		{name: "a request whose connection ends", method: "session/prompt", params: `{"sessionId":"s1","prompt":[]}`,
			ends: true, wantNone: true},
		{name: "an answer the connection's end follows at once", method: "session/new", params: `{"cwd":"/p","mcpServers":[]}`,
			answer: `"result":{"sessionId":"s2"}`, ends: true, wantChat: "s2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := dial(t, Agent)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			token := e.ask(ctx, read(t, tc.method, false, tc.params))
			req := frameOf(t, e.next(t))
			if req.Method != tc.method || !sameJSON(t, string(req.Params), tc.params) {
				t.Errorf("wrote %s %s, want %s %s", req.Method, req.Params, tc.method, tc.params)
			}
			if tc.cancel {
				cancel()
				f := frameOf(t, e.next(t))
				if f.Method != cancelMethod || !sameJSON(t, string(f.Params), fmt.Sprintf(`{"requestId":%s}`, req.ID.String())) {
					t.Errorf("wrote %s %s, want a cancel of %s", f.Method, f.Params, req.ID.String())
				}
			}
			if tc.answer != "" {
				e.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,%s}`, req.ID.String(), tc.answer))
			}
			if tc.ends {
				_ = e.w.Close()
			}
			if tc.wantNone {
				for in := range e.conn.Channel().In {
					t.Errorf("delivered %+v after the connection ended", in)
				}
				return
			}
			got := e.inbound(t)
			if got.Answers != token {
				t.Fatalf("delivered %+v, want the answer under %d", got, token)
			}
			var answered *Error
			switch {
			case tc.wantCode != 0:
				if !errors.As(got.Err, &answered) || answered.Code != tc.wantCode {
					t.Errorf("answer: %v, want the error answer %d", got.Err, tc.wantCode)
				}
			case tc.wantErr != nil:
				if got.Err == nil {
					t.Errorf("answer: %v, want an error", got.Message)
				}
			default:
				if got.Err != nil || got.Message.Chat() != tc.wantChat {
					t.Errorf("answer: %v, %v, want an answer of chat %q", got.Message, got.Err, tc.wantChat)
				}
			}
		})
	}
}

// TestConnAnswerInOrder delivers an answer where it was read, among the
// messages read around it.
func TestConnAnswerInOrder(t *testing.T) {
	update := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"x"}}}}`
	cases := []struct {
		name   string
		before int // the updates written before the answer
		after  int // and after it
		want   string
	}{
		{"two updates before, one after", 2, 1, "update update answer update"},
		{"none before, one after", 0, 1, "answer update"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := dial(t, Agent)
			e.ask(context.Background(), read(t, "session/prompt", false, `{"sessionId":"s1","prompt":[]}`))
			req := frameOf(t, e.next(t))
			lines := slices.Repeat([]string{update}, tc.before)
			lines = append(lines, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, req.ID.String()))
			lines = append(lines, slices.Repeat([]string{update}, tc.after)...)
			go func() { _, _ = io.WriteString(e.w, strings.Join(lines, "\n")+"\n") }()
			var got []string
			for range tc.before + tc.after + 1 {
				if in := e.inbound(t); in.Answers != 0 {
					got = append(got, "answer")
				} else {
					got = append(got, "update")
				}
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("delivered %q, want %q", got, tc.want)
			}
		})
	}
}

// TestConnRequestNotWritten delivers, as its answer, why a request could not
// be written: its message is no request's params the registry carries.
func TestConnRequestNotWritten(t *testing.T) {
	cases := []struct {
		name string
		msg  string // the method whose params are sent, as a notification's
	}{
		{"a notification's params as a request", "session/cancel"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := dial(t, Agent)
			token := e.ask(context.Background(), read(t, tc.msg, false, `{"sessionId":"s1"}`))
			if in := e.inbound(t); in.Answers != token || in.Err == nil {
				t.Errorf("delivered %+v, want an error answer under %d", in, token)
			}
		})
	}
}

// TestConnServe delivers a request that arrives with its context and a token,
// and writes the answer put on Out under that token as the answer under the
// request's own ID, a number or a string as the other side wrote it.
func TestConnServe(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		cancel     bool           // the other side cancels the request before it is answered
		answer     proxy.Outbound // put on Out, under the request's token
		wantKind   proxy.Kind
		wantChat   proxy.ChatID
		wantAnswer string
	}{
		{"a reply under a number ID", `{"jsonrpc":"2.0","id":7,"method":"session/close","params":{"sessionId":"s1"}}`, false,
			proxy.Outbound{Reply: proxy.EmptyResult{}},
			proxy.Suspend, "s1", `{"jsonrpc":"2.0","id":7,"result":{}}`},
		{"a reply under a string ID", `{"jsonrpc":"2.0","id":"7","method":"session/close","params":{"sessionId":"s1"}}`, false,
			proxy.Outbound{Reply: proxy.EmptyResult{}},
			proxy.Suspend, "s1", `{"jsonrpc":"2.0","id":"7","result":{}}`},
		{"another side's answer passed on", `{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"s1","prompt":[]}}`, false,
			proxy.Outbound{Message: read(t, "session/prompt", true, `{"stopReason":"end_turn"}`)},
			proxy.Pass, "s1", `{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`},
		{"another side's error answer as it was", `{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"s1","prompt":[]}}`, false,
			proxy.Outbound{Err: &Error{Code: -32000, Message: "auth"}},
			proxy.Pass, "s1", `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"auth"}}`},
		{"a failure as an internal error", `{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"s1","prompt":[]}}`, false,
			proxy.Outbound{Err: errors.New("no chat")},
			proxy.Pass, "s1", `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"no chat"}}`},
		{"a cancelled request still answered, as cancelled", `{"jsonrpc":"2.0","id":"q","method":"session/prompt","params":{"sessionId":"s1","prompt":[]}}`, true,
			proxy.Outbound{Err: context.Canceled},
			proxy.Pass, "s1", `{"jsonrpc":"2.0","id":"q","error":{"code":-32800,"message":"request cancelled"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := dial(t, Client)
			e.send(t, tc.line)
			in := e.inbound(t)
			if in.Message.Kind() != tc.wantKind || in.Message.Chat() != tc.wantChat {
				t.Errorf("delivered %s of chat %q, want %s of chat %q", in.Message.Kind(), in.Message.Chat(), tc.wantKind, tc.wantChat)
			}
			if tc.cancel {
				e.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":%s}}`, frameOf(t, tc.line).ID))
				<-in.Context.Done()
			}
			if in.Request == 0 {
				t.Fatalf("delivered %+v, want a request", in)
			}
			answer := tc.answer
			answer.Answers = in.Request
			e.put(answer)
			if got := e.next(t); !sameJSON(t, got, tc.wantAnswer) {
				t.Errorf("wrote %s, want %s", got, tc.wantAnswer)
			}
			e.put(proxy.Outbound{Answers: in.Request, Err: errors.New("again")})
			e.put(proxy.Outbound{Message: read(t, "session/cancel", false, `{"sessionId":"s9"}`)})
			if got := e.next(t); !strings.Contains(got, `"s9"`) {
				t.Errorf("wrote %s after a second answer, want only the notification that followed", got)
			}
			if !strings.Contains(e.log.String(), "answered already") {
				t.Errorf("logged %q, want the second answer refused", e.log.String())
			}
		})
	}
}

// TestConnNotify delivers a notification without a context or a token, and
// writes one with no ID.
func TestConnNotify(t *testing.T) {
	cases := []struct {
		name string
		line string
	}{
		{"an update", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"x"}}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			from, to := dial(t, Agent), dial(t, Client)
			from.send(t, tc.line)
			in := from.inbound(t)
			if in.Request != 0 || in.Context != nil {
				t.Errorf("a notification arrived as a request, or with a context")
			}
			to.put(proxy.Outbound{Message: in.Message})
			if got := to.next(t); !sameJSON(t, got, tc.line) {
				t.Errorf("wrote %s, want %s", got, tc.line)
			}
		})
	}
}

// TestPerHopIDs passes the questions of two adapters, under the same ID, on
// as requests of the client's connection: each goes under an ID of its own
// there, and each answer returns to its adapter under that adapter's ID.
func TestPerHopIDs(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{"two questions under the ID 7", "7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := dial(t, Client)
			adapters := []*farEnd{dial(t, Agent), dial(t, Agent)}
			sent := map[ID]*farEnd{}
			type pass struct {
				adapter *farEnd
				token   proxy.Token
			}
			asked := map[proxy.Token]pass{}
			for i, a := range adapters {
				a.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"fs/read_text_file","params":{"sessionId":"s%d","path":"/p"}}`, tc.id, i))
				in := a.inbound(t)
				passed := client.ask(in.Context, in.Message)
				asked[passed] = pass{adapter: a, token: in.Request}
				req := frameOf(t, client.next(t))
				if _, taken := sent[*req.ID]; taken {
					t.Fatalf("the client's connection wrote a second request under %s", req.ID.String())
				}
				sent[*req.ID] = a
			}
			for id, a := range sent {
				client.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"content":"for %s"}}`, id.String(), id.String()))
				answer := client.inbound(t)
				p := asked[answer.Answers]
				if p.adapter != a {
					t.Fatalf("the answer under %s came back under no request of that adapter's", id.String())
				}
				a.put(proxy.Outbound{Answers: p.token, Message: answer.Message})
				want := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"content":"for %s"}}`, tc.id, id.String())
				if got := a.next(t); !sameJSON(t, got, want) {
					t.Errorf("adapter got %s, want %s", got, want)
				}
			}
		})
	}
}

// TestConnNumbersAClientsRequests numbers the requests written to a client
// from 1, as an adapter the client starts does.
func TestConnNumbersAClientsRequests(t *testing.T) {
	cases := []struct {
		name string
		asks int
		want []string
	}{
		{"the first request", 1, []string{"1"}},
		{"each after it", 3, []string{"1", "2", "3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, adapter := dial(t, Client), dial(t, Agent)
			var got []string
			for i := range tc.asks {
				adapter.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"fs/read_text_file","params":{"sessionId":"s1","path":"/p"}}`, i))
				in := adapter.inbound(t)
				client.ask(in.Context, in.Message)
				got = append(got, frameOf(t, client.next(t)).ID.String())
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("request IDs %q, want %q", got, tc.want)
			}
		})
	}
}

// TestConnWritesInitializeAsGiven writes an initialize as it is given, to an
// adapter as to a client: what it offers is its sender's to say.
func TestConnWritesInitializeAsGiven(t *testing.T) {
	params := `{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":true},"terminal":true,"session":{"notices":{}}},"_meta":{"k":"v"}}`
	cases := []struct {
		name string
		peer Peer
	}{
		{"to an adapter", Agent},
		{"to a client", Client},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := dial(t, tc.peer)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e.ask(ctx, read(t, "initialize", false, params))
			if got := frameOf(t, e.next(t)); !sameJSON(t, string(got.Params), params) {
				t.Errorf("wrote %s, want %s", got.Params, params)
			}
		})
	}
}

// TestWithClientCapabilities checks that a client's initialize gets the
// capabilities the change makes, keeping the rest of the message, and that
// any other message is left as it is.
func TestWithClientCapabilities(t *testing.T) {
	noTerminal := func(c ClientCapabilities) ClientCapabilities { c.Terminal = nil; return c }
	cases := []struct {
		name string
		msg  proxy.Message
		want string
	}{
		{"an initialize", read(t, "initialize", false, `{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":true},"terminal":true},"_meta":{"k":"v"}}`),
			`{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":true}},"_meta":{"k":"v"}}`},
		{"an initialize of no client capabilities", read(t, "initialize", false, `{"protocolVersion":1}`), `{"protocolVersion":1}`},
		{"another message", read(t, "session/cancel", false, `{"sessionId":"s1"}`), `{"sessionId":"s1"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := written(t, WithClientCapabilities(tc.msg, noTerminal)); !sameJSON(t, got, tc.want) {
				t.Errorf("WithClientCapabilities() = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestConnEnds reads to the end of the input: a cut last line is the error
// the connection ends with, and a whole one is delivered first.
func TestConnEnds(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantKinds []proxy.Kind
		wantErr   bool
	}{
		{"between messages", `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s1"}}` + "\n", []proxy.Kind{proxy.Pass}, false},
		{"a last line without its newline", `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s1"}}`, []proxy.Kind{proxy.Pass}, false},
		{"inside a message", `{"jsonrpc":"2.0","method":"session/can`, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewConn(context.Background(), strings.NewReader(tc.input), discardWriter{}, Standard(), Client, testLogger())
			var kinds []proxy.Kind
			for in := range c.Channel().In {
				kinds = append(kinds, in.Message.Kind())
			}
			if fmt.Sprint(kinds) != fmt.Sprint(tc.wantKinds) || (c.Err() != nil) != tc.wantErr {
				t.Errorf("delivered %v, ended with %v, want %v and an error: %v", kinds, c.Err(), tc.wantKinds, tc.wantErr)
			}
		})
	}
}

// foreignParams is a proxy.Message of a type of its own, as another
// package's may be, which a registry may register as a method's params.
type foreignParams struct {
	Title string `json:"title" acp:"required"`
}

func (foreignParams) Kind() proxy.Kind                                   { return proxy.Pass }
func (foreignParams) Chat() proxy.ChatID                                 { return "" }
func (foreignParams) Dir() proxy.Path                                    { return "" }
func (p foreignParams) Mapped(func(proxy.Path) proxy.Path) proxy.Message { return p }
func (foreignParams) Result() proxy.Result                               { return nil }

// unregisteredParams is a proxy.Message no registry registers.
type unregisteredParams struct{ foreignParams }

// TestConnSends encodes any proxy.Message whose Go type is the params of one
// of its registry's methods and passes the check a message read does, and
// refuses any other.
func TestConnSends(t *testing.T) {
	const foreignMethod = "_test/foreign"
	cases := []struct {
		name     string
		msg      func(t *testing.T) proxy.Message
		wantLine string // "" for none, and an error
	}{
		{"a message acp read", func(t *testing.T) proxy.Message { return read(t, "session/cancel", false, `{"sessionId":"s1"}`) },
			`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s1"}}`},
		{"a message of another type, registered", func(*testing.T) proxy.Message { return foreignParams{Title: "t"} },
			`{"jsonrpc":"2.0","method":"` + foreignMethod + `","params":{"title":"t"}}`},
		{"a message of another type, registered and invalid", func(*testing.T) proxy.Message { return foreignParams{} }, ""},
		{"a message of another type, unregistered", func(*testing.T) proxy.Message { return unregisteredParams{foreignParams{Title: "t"}} }, ""},
		{"a request's params", func(t *testing.T) proxy.Message {
			return read(t, "session/prompt", false, `{"sessionId":"s1","prompt":[]}`)
		}, ""},
		{"no message", func(*testing.T) proxy.Message { return nil }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := Standard()
			Notification[foreignParams](reg, foreignMethod, Client)
			c := NewConn(context.Background(), strings.NewReader(""), discardWriter{}, reg, Agent, testLogger())
			data, err := c.notification(tc.msg(t))
			if (err != nil) != (tc.wantLine == "") {
				t.Fatalf("notification: %v, want an error: %v", err, tc.wantLine == "")
			}
			if got := strings.TrimSpace(string(data)); tc.wantLine == "" && got != "" || tc.wantLine != "" && !sameJSON(t, got, tc.wantLine) {
				t.Errorf("wrote %q, want %q", got, tc.wantLine)
			}
		})
	}
}
