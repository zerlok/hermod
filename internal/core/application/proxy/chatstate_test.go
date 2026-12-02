package proxy

import (
	"cmp"
	"errors"
	"fmt"
	"testing"

	"github.com/zerlok/hermod/internal/core/foundation/fsm"
)

// chatEvent is one event handed to a chat.
type chatEvent int

const (
	evOpen chatEvent = iota
	evAnswered
	evFailed
	evOutput
	evQuestion
	evSuspend
	evClose
)

// chatStep is an event with its message: the answer for Answered, the
// adapter's message for Output, or its question. req names the client's
// request an Open is for and an answer returns to; "open" when empty.
type chatStep struct {
	event chatEvent
	msg   fakeMsg
	req   string
}

func (s chatStep) fire(c *ChatControl, client *chatClient) (bool, error) {
	req := client.token(cmp.Or(s.req, "open"))
	switch s.event {
	case evOpen:
		return false, c.Open(req)
	case evAnswered:
		return c.Answered(req, s.msg, nil, nil)
	case evFailed:
		return c.Answered(req, nil, nil, errors.New("refused"))
	case evOutput:
		return false, c.Output(Inbound{Message: s.msg})
	case evQuestion:
		return false, c.Output(Inbound{Message: s.msg, Request: NewToken()})
	case evSuspend:
		return c.Suspend()
	case evClose:
		return c.Close()
	}
	panic(fmt.Sprintf("unknown chat event %d", s.event))
}

// chatClient is the client a chat's states hand messages and answers to in a
// test: it records each as a line, and names the client's requests by
// tokens.
type chatClient struct {
	got    []string
	tokens map[string]Token
	names  map[Token]string
	fails  bool // every hand-over fails
}

func newChatClient() *chatClient {
	return &chatClient{tokens: map[string]Token{}, names: map[Token]string{}}
}

// token is the token of the client's request of name.
func (c *chatClient) token(name string) Token {
	if t, ok := c.tokens[name]; ok {
		return t
	}
	t := NewToken()
	c.tokens[name], c.names[t] = t, name
	return t
}

func (c *chatClient) record(line string) error {
	c.got = append(c.got, line)
	if c.fails {
		return errSend
	}
	return nil
}

var errSend = errors.New("send failed")

// chat is a new chat that hands what it sends the client to c.
func (c *chatClient) chat() *ChatControl {
	return newChat("", func(in Inbound) error {
		if in.Request == 0 {
			return c.record(notify(in.Message.(fakeMsg)))
		}
		return c.record(call(in.Message.(fakeMsg)))
	}, func(request Token, msg Message, _ Result, err error) error {
		if err != nil {
			return c.record(fails(c.names[request]))
		}
		return c.record(returns(c.names[request], msg.(fakeMsg)))
	})
}

// chatStateName names a chat's state as the Chat states table does.
func chatStateName(s ChatState) string {
	switch s.(type) {
	case chatUnopened:
		return "unopened"
	case chatOpening:
		return "opening"
	case chatOpen:
		return "open"
	case chatSuspended:
		return "suspended"
	case chatClosed:
		return "closed"
	}
	return fmt.Sprintf("%T", s)
}

var (
	toOpening = []chatStep{{event: evOpen}}
	toOpen    = []chatStep{{event: evOpen}, {event: evAnswered, msg: msg("r", "c1")}}
	toClosed  = []chatStep{{event: evClose}}
	// toSuspended is a chat the client opened and no longer shows, which runs
	// on with the agent.
	toSuspended = []chatStep{{event: evOpen}, {event: evAnswered, msg: msg("r0", "c9")}, {event: evSuspend}}
)

// after is the steps of setup followed by more.
func after(setup []chatStep, more ...chatStep) []chatStep {
	return append(append([]chatStep(nil), setup...), more...)
}

// TestChatStates runs every transition of the chat diagram and every refused
// event: a chat reached its state by the setup steps, and is handed the last
// event. The messages it sent the client during that event, the bool the
// event reports, its error and the state it is left in are checked.
func TestChatStates(t *testing.T) {
	cases := []struct {
		name      string
		setup     []chatStep
		event     chatStep
		wantOK    bool
		wantErr   bool
		wantState string
		wantSent  []string
	}{
		{name: "a new chat is unopened, and an open makes it opening", event: chatStep{event: evOpen}, wantState: "opening"},
		{name: "unopened: an answer opens nothing", event: chatStep{event: evAnswered, msg: msg("r", "")}, wantState: "unopened"},
		{name: "unopened: output is dropped", event: chatStep{event: evOutput, msg: msg("u", "c1")}, wantState: "unopened"},
		{name: "unopened: a suspend keeps it, nobody waited", event: chatStep{event: evSuspend}, wantState: "unopened"},
		{name: "unopened: a close closes it, nobody waited", event: chatStep{event: evClose}, wantState: "closed"},

		{name: "opening: the answer opens it and returns to the client's request", setup: toOpening,
			event: chatStep{event: evAnswered, msg: msg("r", "c1")}, wantOK: true, wantState: "open", wantSent: []string{returns("open", msg("r", "c1"))}},
		{name: "opening: a failed answer opens it all the same and fails the client's request", setup: toOpening,
			event: chatStep{event: evFailed}, wantOK: true, wantState: "open", wantSent: []string{fails("open")}},
		{name: "opening: output goes to the client", setup: toOpening,
			event: chatStep{event: evQuestion, msg: msg("q", "c1")}, wantState: "opening", wantSent: []string{call(msg("q", "c1"))}},
		{name: "opening: a suspend suspends it, the client waited", setup: toOpening,
			event: chatStep{event: evSuspend}, wantOK: true, wantState: "suspended"},
		{name: "opening: a close closes it, the client waited", setup: toOpening,
			event: chatStep{event: evClose}, wantOK: true, wantState: "closed"},
		{name: "opening: an open keeps it opening", setup: toOpening,
			event: chatStep{event: evOpen}, wantState: "opening"},

		{name: "open: output goes to the client", setup: toOpen,
			event: chatStep{event: evOutput, msg: msg("u", "c1")}, wantState: "open", wantSent: []string{notify(msg("u", "c1"))}},
		{name: "open: an answer opens nothing", setup: toOpen,
			event: chatStep{event: evAnswered, msg: msg("r", "")}, wantState: "open"},
		{name: "open: a suspend suspends it, the client waited", setup: toOpen,
			event: chatStep{event: evSuspend}, wantOK: true, wantState: "suspended"},
		{name: "open: a close closes it, the client waited", setup: toOpen,
			event: chatStep{event: evClose}, wantOK: true, wantState: "closed"},
		{name: "open: an open makes it opening", setup: toOpen,
			event: chatStep{event: evOpen}, wantState: "opening"},

		{name: "suspended: an open makes it opening", setup: toSuspended,
			event: chatStep{event: evOpen}, wantState: "opening"},
		{name: "suspended: a question is held", setup: toSuspended,
			event: chatStep{event: evQuestion, msg: msg("q", "c9")}, wantState: "suspended"},
		{name: "suspended: a notification is dropped", setup: toSuspended,
			event: chatStep{event: evOutput, msg: msg("u", "c9")}, wantState: "suspended"},
		{name: "suspended: an answer opens nothing", setup: toSuspended,
			event: chatStep{event: evAnswered, msg: msg("r", "")}, wantState: "suspended"},
		{name: "suspended: a suspend keeps it, nobody waited", setup: toSuspended,
			event: chatStep{event: evSuspend}, wantState: "suspended"},
		{name: "suspended: a close closes it, nobody waited", setup: toSuspended,
			event: chatStep{event: evClose}, wantState: "closed"},

		{name: "closed: an open is refused", setup: toClosed, event: chatStep{event: evOpen}, wantErr: true, wantState: "closed"},
		{name: "closed: output is refused", setup: toClosed, event: chatStep{event: evOutput, msg: msg("u", "c1")}, wantErr: true, wantState: "closed"},
		{name: "closed: a suspend is refused", setup: toClosed, event: chatStep{event: evSuspend}, wantErr: true, wantState: "closed"},
		{name: "closed: a close is refused", setup: toClosed, event: chatStep{event: evClose}, wantErr: true, wantState: "closed"},
		{name: "closed: an answer opens nothing", setup: toClosed, event: chatStep{event: evAnswered, msg: msg("r", "")}, wantState: "closed"},

		{name: "a question held while suspended is called after the answer that opens the chat again", setup: after(toSuspended, chatStep{event: evQuestion, msg: msg("q", "c9")}, chatStep{event: evOpen}),
			event: chatStep{event: evAnswered, msg: msg("r", "")}, wantOK: true, wantState: "open",
			wantSent: []string{returns("open", msg("r", "")), call(msg("q", "c9"))}},
		{name: "opening: the answer to an earlier open, which a suspend left behind, opens nothing", setup: after(toSuspended, chatStep{event: evOpen, req: "o1"}, chatStep{event: evSuspend}, chatStep{event: evOpen, req: "o2"}),
			event: chatStep{event: evAnswered, msg: msg("r1", ""), req: "o1"}, wantState: "opening"},
		{name: "opening: the answer to the open it opens for opens it after an earlier one's", setup: after(toSuspended, chatStep{event: evOpen, req: "o1"}, chatStep{event: evSuspend}, chatStep{event: evOpen, req: "o2"},
			chatStep{event: evAnswered, msg: msg("r1", ""), req: "o1"}),
			event: chatStep{event: evAnswered, msg: msg("r2", ""), req: "o2"}, wantOK: true, wantState: "open",
			wantSent: []string{returns("o2", msg("r2", ""))}},
		{name: "opening again: the answer to the earlier open opens nothing", setup: after(toOpening, chatStep{event: evOpen, req: "o2"}),
			event: chatStep{event: evAnswered, msg: msg("r1", "c1")}, wantState: "opening"},
		{name: "opening again: the answer to the later open opens it", setup: after(toOpening, chatStep{event: evOpen, req: "o2"},
			chatStep{event: evAnswered, msg: msg("r1", "c1")}),
			event: chatStep{event: evAnswered, msg: msg("r2", "c1"), req: "o2"}, wantOK: true, wantState: "open",
			wantSent: []string{returns("o2", msg("r2", "c1"))}},
		{name: "open again: the answer to the later open opens it", setup: after(toOpen, chatStep{event: evOpen, req: "o2"}),
			event: chatStep{event: evAnswered, msg: msg("r2", "c1"), req: "o2"}, wantOK: true, wantState: "open",
			wantSent: []string{returns("o2", msg("r2", "c1"))}},
		{name: "questions held while suspended stay held when the opening opens again", setup: after(toSuspended, chatStep{event: evQuestion, msg: msg("q", "c9")},
			chatStep{event: evOpen}, chatStep{event: evOpen, req: "o2"}),
			event: chatStep{event: evAnswered, msg: msg("r", ""), req: "o2"}, wantOK: true, wantState: "open",
			wantSent: []string{returns("o2", msg("r", "")), call(msg("q", "c9"))}},
		{name: "questions held across a suspend while opening are all called after the answer", setup: after(toSuspended, chatStep{event: evQuestion, msg: msg("q5", "c9")}, chatStep{event: evOpen}, chatStep{event: evSuspend},
			chatStep{event: evQuestion, msg: msg("q6", "c9")}, chatStep{event: evOpen}),
			event: chatStep{event: evAnswered, msg: msg("r", "")}, wantOK: true, wantState: "open",
			wantSent: []string{returns("open", msg("r", "")), call(msg("q5", "c9")), call(msg("q6", "c9"))}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newChatClient()
			c := client.chat()
			for _, s := range tc.setup {
				if _, err := s.fire(c, client); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			before := len(client.got)
			ok, err := tc.event.fire(c, client)
			if ok != tc.wantOK || (err != nil) != tc.wantErr {
				t.Errorf("event: %v, %v, want %v and an error: %v", ok, err, tc.wantOK, tc.wantErr)
			}
			if got := chatStateName(c.sm.State()); got != tc.wantState {
				t.Errorf("state %s, want %s", got, tc.wantState)
			}
			if sent := client.got[before:]; !sameLines(sent, tc.wantSent) {
				t.Errorf("sent %q, want %q", sent, tc.wantSent)
			}
		})
	}
}

// TestChatControlAborts checks that an event that failed leaves the chat
// taking nothing more.
func TestChatControlAborts(t *testing.T) {
	cases := []struct {
		name    string
		steps   []chatStep
		wantErr error
	}{
		{"an event after a refused one", []chatStep{{event: evClose}, {event: evOpen}, {event: evSuspend}}, fsm.ErrAborted},
		{"an event after a failed send", []chatStep{{event: evOpen}, {event: evOutput, msg: msg("u", "c1")}, {event: evSuspend}}, fsm.ErrAborted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newChatClient()
			client.fails = true
			c := client.chat()
			var err error
			for _, s := range tc.steps {
				_, err = s.fire(c, client)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("last event: %v, want %v", err, tc.wantErr)
			}
		})
	}
}
