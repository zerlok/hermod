package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zerlok/hermod/internal/adapters/acp"
	"github.com/zerlok/hermod/internal/adapters/air"
	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/domain/agent"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
)

// peer is one JSON-RPC end the test plays: Air, the home adapter, or a
// project's adapter. What reaches it is recorded, each frame as one line in
// canonical JSON; a request whose method has a handler is answered at once.
type peer struct {
	out io.Writer // to Hermod

	mu      sync.Mutex
	changed *sync.Cond
	got     []string
	waiting map[string]json.RawMessage // the ID of each request not yet answered, by method
	handle  map[string]string          // the result each method's request is answered with
	next    int
}

func newPeer(out io.Writer, handle map[string]string) *peer {
	p := &peer{out: out, waiting: map[string]json.RawMessage{}, handle: handle}
	p.changed = sync.NewCond(&p.mu)
	return p
}

// canonical is doc with its keys sorted and no space, "" for none.
func canonical(doc json.RawMessage) string {
	if len(doc) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		return string(doc)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

type rpcFrame struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error,omitempty"`
}

// read records every frame from Hermod until in ends.
func (p *peer) read(in io.Reader) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var f rpcFrame
		if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
			p.record("unreadable " + sc.Text())
			continue
		}
		switch {
		case f.Method != "" && len(f.ID) > 0:
			p.mu.Lock()
			result, ok := p.handle[f.Method]
			if !ok {
				p.waiting[f.Method] = f.ID
			}
			p.mu.Unlock()
			p.record("call " + f.Method + " " + canonical(f.Params))
			if ok {
				p.reply(f.ID, result)
			}
		case f.Method != "":
			p.record("note " + f.Method + " " + canonical(f.Params))
		case f.Error != nil:
			p.record(fmt.Sprintf("error %s %d", f.ID, f.Error.Code))
		default:
			p.record("return " + string(f.ID) + " " + canonical(f.Result))
		}
	}
}

func (p *peer) record(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, line)
	p.changed.Broadcast()
}

func (p *peer) recorded() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

// await waits until the peer has recorded each of lines.
func (p *peer) await(lines ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		missing := false
		for _, l := range lines {
			if !slices.Contains(p.got, l) {
				missing = true
			}
		}
		if !missing {
			return
		}
		p.changed.Wait()
	}
}

// has tells whether the peer got line.
func (p *peer) has(line string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.got, line)
}

func (p *peer) write(doc string) {
	_, _ = io.WriteString(p.out, doc+"\n")
}

func (p *peer) reply(id json.RawMessage, result string) {
	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result))
}

// answer answers the request of method that waits, once it arrived.
func (p *peer) answer(method, result string) {
	p.mu.Lock()
	for p.waiting[method] == nil {
		p.changed.Wait()
	}
	id := p.waiting[method]
	delete(p.waiting, method)
	p.mu.Unlock()
	p.reply(id, result)
}

// ask sends Hermod a request of method, numbered by the peer.
func (p *peer) ask(method, params string) int {
	p.mu.Lock()
	p.next++
	id := p.next
	p.mu.Unlock()
	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, id, method, params))
	return id
}

func (p *peer) note(method, params string) {
	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","method":%q,"params":%s}`, method, params))
}

// The answers the adapters give the initialize, and the capabilities Air is
// promised by the home one.
const (
	homeHello  = `{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{}}}}`
	shortHello = `{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}`
)

// world is a Server's fakes: the home adapter, every project attach and the
// adapter it hosts, by local directory.
type world struct {
	t        *testing.T
	running  map[string]bool   // directories whose adapter runs before the attach
	projects map[string]string // how each project's adapter answers the initialize
	conv     map[string]agent.Conversation
	runs     bool          // a conversation runs in the directory a closed project's adapter serves
	hold     chan struct{} // when set, an attach is ready only once it closes

	mu       sync.Mutex
	changed  *sync.Cond
	home     *peer
	adapters map[string]*peer
	attaches []string // what each attach did, in order: "attach DIR", "start", "detach DIR", "end DIR"
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, running: map[string]bool{}, projects: map[string]string{}, conv: map[string]agent.Conversation{}, adapters: map[string]*peer{}}
	w.changed = sync.NewCond(&w.mu)
	return w
}

func (w *world) note(line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.attaches = append(w.attaches, line)
	w.changed.Broadcast()
}

// awaitAttach waits until the attaches have done line n times.
func (w *world) awaitAttach(line string, n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for count(w.attaches, line) < n {
		w.changed.Wait()
	}
}

func count(lines []string, line string) int {
	n := 0
	for _, l := range lines {
		if l == line {
			n++
		}
	}
	return n
}

// adapter is the adapter of dir, once its attach made it.
func (w *world) adapter(dir string) *peer {
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.adapters[dir] == nil {
		w.changed.Wait()
	}
	return w.adapters[dir]
}

var testPaths = func() pathmap.Map {
	m, err := pathmap.New(pathmap.Place{Local: "/home/me", Remote: "/home/u"})
	if err != nil {
		panic(err)
	}
	return m
}()

func (w *world) server() Server {
	reg := acp.Standard()
	air.Register(reg)
	s := NewServer(New(Config{}), ServerConfig{
		ACP:    reg,
		Attach: []session.AttachOption{session.WithTeardown(func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) })},
	})
	s.deps = serverDeps{
		home: func(ctx context.Context) (io.WriteCloser, io.Reader, func() error, error) {
			fromHermod, toAdapter := io.Pipe()
			fromAdapter, toHermod := io.Pipe()
			h := newPeer(toHermod, map[string]string{"initialize": homeHello})
			w.mu.Lock()
			w.home = h
			w.changed.Broadcast()
			w.mu.Unlock()
			done := make(chan struct{})
			go func() { h.read(fromHermod); close(done) }()
			context.AfterFunc(ctx, func() { _ = toHermod.Close(); _ = fromHermod.Close() })
			return toAdapter, fromAdapter, func() error { <-done; return nil }, nil
		},
		serve: func(ctx context.Context, srv session.Server, opts ...session.AttachOption) error {
			req := session.NewAttachRequest(opts...)
			started := !w.running[req.Dir]
			hello := w.projects[req.Dir]
			if hello == "" {
				hello = homeHello
			}
			// The adapter is there before the attach is told of: a step that
			// awaits the attach then reads this attach's adapter.
			a := newPeer(req.Streams.Out, map[string]string{"initialize": hello})
			w.mu.Lock()
			w.adapters[req.Dir] = a
			w.changed.Broadcast()
			w.mu.Unlock()
			w.note("attach " + req.Dir)
			if started {
				w.note("start")
			}
			go a.read(req.Streams.In)
			if w.hold != nil {
				<-w.hold
			}
			srv.Ready <- session.Ready{Started: started}
			<-ctx.Done()
			if errors.Is(context.Cause(ctx), session.ErrServed) {
				w.note("end " + req.Dir)
			} else {
				w.note("detach " + req.Dir)
			}
			return nil
		},
		paths: func(context.Context, ...string) (pathmap.Map, error) { return testPaths, nil },
		locate: func(_ context.Context, id string) (agent.Conversation, error) {
			c, ok := w.conv[id]
			if !ok {
				return agent.Conversation{}, agent.ErrUnknown
			}
			return c, nil
		},
		runs: func(context.Context, string) (bool, error) { return w.runs, nil },
	}
	return s
}

// serve runs the proxy with w's Server for Air, the peer it returns, and
// stops it when the test ends.
func (w *world) serve() *peer {
	t := w.t
	fromAir, toHermod := io.Pipe()
	fromHermod, toAir := io.Pipe()
	a := newPeer(toHermod, nil)
	go a.read(fromHermod)
	reg := acp.Standard()
	air.Register(reg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		client := acp.NewConn(ctx, fromAir, toAir, reg, acp.Client, slog.New(slog.DiscardHandler))
		done <- proxy.Serve(ctx, proxy.WithClient(client.Channel()), proxy.WithAgent(w.server()))
		_ = toAir.Close()
	}()
	t.Cleanup(func() {
		_ = toHermod.Close()
		cancel()
		<-done
	})
	return a
}

const (
	airHello = `{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":true,"writeTextFile":true},"terminal":true}}`
	newChat  = `{"cwd":"/home/me/w","mcpServers":[]}`
)

// connect has Air connect, and waits for the answer.
func connect(a *peer) {
	a.ask("initialize", airHello)
	a.await(`return 1 {"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{}}},"protocolVersion":1}`)
}

// TestServerConnects checks that Air's hello reaches the home adapter without
// the capabilities of Air's own workstation, and that Air is answered with
// the home adapter's handshake.
func TestServerConnects(t *testing.T) {
	w := newWorld(t)
	a := w.serve()
	connect(a)
	w.mu.Lock()
	home := w.home
	w.mu.Unlock()
	want := []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`}
	if got := home.recorded(); !slices.Equal(got, want) {
		t.Errorf("home adapter got %q, want %q", got, want)
	}
}

// TestServerLists checks that a list reaches the home adapter with the
// directory mapped to the remote, and its chats come back mapped to Air's
// workstation, without attaching anything.
func TestServerLists(t *testing.T) {
	w := newWorld(t)
	a := w.serve()
	connect(a)
	a.ask("session/list", `{"cwd":"/home/me/w"}`)
	w.home.await(`call session/list {"cwd":"/home/u/w"}`)
	w.home.answer("session/list", `{"sessions":[{"sessionId":"s1","cwd":"/home/u/w"}]}`)
	a.await(`return 2 {"sessions":[{"cwd":"/home/me/w","sessionId":"s1"}]}`)
	if len(w.attaches) != 0 {
		t.Errorf("attached %q, want nothing", w.attaches)
	}
}

// TestServerChats runs the life of a project's chats: each step is what Air
// sends, and what the adapter, the attach and Air are then waited on for.
func TestServerChats(t *testing.T) {
	type step struct {
		air      func(a *peer)  // what Air does
		adapter  func(ad *peer) // or what the project's adapter does
		home     func(h *peer)  // or what the home adapter does
		attaches []string       // the attach lines then awaited, each once more than before
		gets     []string       // the adapter's lines then awaited
		notYet   []string       // the adapter's lines it must not have got before the step
		homeGets []string       // the home adapter's lines then awaited
		airGets  []string       // Air's lines then awaited
		release  bool           // or the held attaches go on
	}
	ask := func(method, params string) func(*peer) { return func(a *peer) { a.ask(method, params) } }
	answer := func(method, result string) func(*peer) { return func(p *peer) { p.answer(method, result) } }
	const load = `{"sessionId":"s5","cwd":"/home/me/w","mcpServers":[]}`
	loaded := []step{
		{air: ask("session/load", load), homeGets: []string{`call session/load {"cwd":"/home/u/w","mcpServers":[],"sessionId":"s5"}`}},
		{home: func(h *peer) {
			h.note("session/update", `{"sessionId":"s5","update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"edit","locations":[{"path":"/home/u/w/f.go"}]}}`)
		}, airGets: []string{`note session/update {"sessionId":"s5","update":{"locations":[{"path":"/home/me/w/f.go"}],"sessionUpdate":"tool_call","title":"edit","toolCallId":"t1"}}`}},
		{home: answer("session/load", `{}`), airGets: []string{`return 2 {}`}, homeGets: []string{`call session/close {"sessionId":"s5"}`}},
		{home: answer("session/close", `{}`)},
	}
	const prompt = `{"sessionId":"s5","prompt":[]}`
	resumed := []step{
		{air: ask("session/prompt", prompt), attaches: []string{"attach /home/me/w", "start"},
			gets: []string{`call session/resume {"cwd":"/home/u/w","mcpServers":[],"sessionId":"s5"}`}},
		{adapter: answer("session/resume", `{}`), notYet: []string{`call session/prompt {"prompt":[],"sessionId":"s5"}`},
			gets: []string{`call session/prompt {"prompt":[],"sessionId":"s5"}`}},
		{adapter: answer("session/prompt", `{"stopReason":"end_turn"}`), airGets: []string{`return 3 {"stopReason":"end_turn"}`}},
	}
	opened := []step{
		{air: ask("session/new", newChat), attaches: []string{"attach /home/me/w", "start"},
			gets: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`, `call session/new {"cwd":"/home/u/w","mcpServers":[]}`}},
		{adapter: answer("session/new", `{"sessionId":"s1"}`), airGets: []string{`return 2 {"sessionId":"s1"}`}},
	}
	cases := []struct {
		name        string
		running     bool   // the project's adapter runs before the attach
		hello       string // how the project's adapter answers the initialize
		runs        bool   // a conversation still runs once the last chat is closed
		hold        bool   // an attach is ready only once a step releases it
		anyOrder    bool   // the adapter's lines may come in any order
		conv        map[string]agent.Conversation
		steps       []step
		wantAttach  []string // every attach line, in order, once Air has gone
		wantAdapter []string // every line the project's adapter got
	}{
		{name: "an open attaches the project, greets its new adapter and opens the chat there", steps: opened,
			wantAttach:  []string{"attach /home/me/w", "start", "detach /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`, `call session/new {"cwd":"/home/u/w","mcpServers":[]}`}},
		{name: "an adapter that already ran is not greeted again", running: true, steps: []step{
			{air: ask("session/new", newChat), attaches: []string{"attach /home/me/w"}, gets: []string{`call session/new {"cwd":"/home/u/w","mcpServers":[]}`}},
			{adapter: answer("session/new", `{"sessionId":"s1"}`), airGets: []string{`return 2 {"sessionId":"s1"}`}},
		}, wantAttach: []string{"attach /home/me/w", "detach /home/me/w"},
			wantAdapter: []string{`call session/new {"cwd":"/home/u/w","mcpServers":[]}`}},
		{name: "an adapter that offers less than Air was told fails the open and is ended", hello: shortHello, steps: []step{
			{air: ask("session/new", newChat), attaches: []string{"attach /home/me/w", "start", "end /home/me/w"}, airGets: []string{"error 2 -32603"}},
		}, wantAttach: []string{"attach /home/me/w", "start", "end /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`}},
		{name: "a chat's prompt and the adapter's updates cross with their paths mapped", steps: append(append([]step(nil), opened...),
			step{air: ask("session/prompt", `{"sessionId":"s1","prompt":[{"type":"resource_link","name":"f","uri":"file:///home/me/w/f.go"}]}`),
				gets: []string{`call session/prompt {"prompt":[{"name":"f","type":"resource_link","uri":"file:///home/u/w/f.go"}],"sessionId":"s1"}`}},
			step{adapter: func(ad *peer) {
				ad.note("session/update", `{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"edit","locations":[{"path":"/home/u/w/f.go"}]}}`)
			}, airGets: []string{`note session/update {"sessionId":"s1","update":{"locations":[{"path":"/home/me/w/f.go"}],"sessionUpdate":"tool_call","title":"edit","toolCallId":"t1"}}`}},
			step{adapter: answer("session/prompt", `{"stopReason":"end_turn"}`), airGets: []string{`return 3 {"stopReason":"end_turn"}`}},
		), wantAttach: []string{"attach /home/me/w", "start", "detach /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`, `call session/new {"cwd":"/home/u/w","mcpServers":[]}`,
				`call session/prompt {"prompt":[{"name":"f","type":"resource_link","uri":"file:///home/u/w/f.go"}],"sessionId":"s1"}`}},
		{name: "a second chat of the project shares its adapter", steps: append(append([]step(nil), opened...),
			step{air: ask("session/new", newChat), gets: []string{`call session/new {"cwd":"/home/u/w","mcpServers":[]}`}},
			step{adapter: answer("session/new", `{"sessionId":"s2"}`), airGets: []string{`return 3 {"sessionId":"s2"}`}},
		), wantAttach: []string{"attach /home/me/w", "start", "detach /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`,
				`call session/new {"cwd":"/home/u/w","mcpServers":[]}`, `call session/new {"cwd":"/home/u/w","mcpServers":[]}`}},
		{name: "closing the last chat's tab detaches the project and leaves its adapter running", steps: append(append([]step(nil), opened...),
			step{air: ask("session/close", `{"sessionId":"s1"}`), airGets: []string{`return 3 {}`}, attaches: []string{"detach /home/me/w"}},
		), wantAttach: []string{"attach /home/me/w", "start", "detach /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`, `call session/new {"cwd":"/home/u/w","mcpServers":[]}`}},
		{name: "marking the last chat done ends its adapter once nothing runs", steps: append(append([]step(nil), opened...),
			step{air: ask("_session/archive", `{"sessionId":"s1"}`), gets: []string{`call _session/archive {"sessionId":"s1"}`}},
			step{adapter: answer("_session/archive", `{}`), airGets: []string{`return 3 {}`}, attaches: []string{"end /home/me/w"}},
		), wantAttach: []string{"attach /home/me/w", "start", "end /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`, `call session/new {"cwd":"/home/u/w","mcpServers":[]}`,
				`call _session/archive {"sessionId":"s1"}`}},
		{name: "marking the last chat done keeps an adapter that still runs a conversation", runs: true, steps: append(append([]step(nil), opened...),
			step{air: ask("_session/archive", `{"sessionId":"s1"}`), gets: []string{`call _session/archive {"sessionId":"s1"}`}},
			step{adapter: answer("_session/archive", `{}`), airGets: []string{`return 3 {}`}, attaches: []string{"detach /home/me/w"}},
		), wantAttach: []string{"attach /home/me/w", "start", "detach /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`, `call session/new {"cwd":"/home/u/w","mcpServers":[]}`,
				`call _session/archive {"sessionId":"s1"}`}},
		{name: "marking done a chat nobody opened attaches the project the program says it runs in",
			conv: map[string]agent.Conversation{"s9": {ID: "s9", Dir: "/home/u/w/sub"}}, running: true, steps: []step{
				{air: ask("_session/archive", `{"sessionId":"s9"}`), attaches: []string{"attach /home/me/w/sub"}, gets: []string{`call _session/archive {"sessionId":"s9"}`}},
				{adapter: answer("_session/archive", `{}`), airGets: []string{`return 2 {}`}, attaches: []string{"end /home/me/w/sub"}},
			}, wantAttach: []string{"attach /home/me/w/sub", "end /home/me/w/sub"},
			wantAdapter: []string{`call _session/archive {"sessionId":"s9"}`}},
		{name: "two chats opened at once in one directory attach it once", hold: true, anyOrder: true, steps: []step{
			{air: ask("session/new", newChat), attaches: []string{"attach /home/me/w", "start"}},
			{air: ask("session/resume", `{"sessionId":"s5","cwd":"/home/me/w"}`)},
			{release: true, gets: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`, `call session/new {"cwd":"/home/u/w","mcpServers":[]}`,
				`call session/resume {"cwd":"/home/u/w","sessionId":"s5"}`}},
			{adapter: answer("session/new", `{"sessionId":"s1"}`), airGets: []string{`return 2 {"sessionId":"s1"}`}},
			{adapter: answer("session/resume", `{}`), airGets: []string{`return 3 {}`}},
		}, wantAttach: []string{"attach /home/me/w", "start", "detach /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`,
				`call session/new {"cwd":"/home/u/w","mcpServers":[]}`, `call session/resume {"cwd":"/home/u/w","sessionId":"s5"}`}},
		{name: "a load is replayed by the home adapter, which then closes the chat, and attaches nothing", steps: append(append([]step(nil), loaded...),
			step{air: ask("session/close", `{"sessionId":"s5"}`), airGets: []string{`return 3 {}`}},
		)},
		{name: "a prompt to a loaded chat attaches the project and resumes the chat there first", steps: append(append([]step(nil), loaded...), resumed...),
			wantAttach: []string{"attach /home/me/w", "start", "detach /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`,
				`call session/resume {"cwd":"/home/u/w","mcpServers":[],"sessionId":"s5"}`, `call session/prompt {"prompt":[],"sessionId":"s5"}`}},
		{name: "a loaded chat its project let go attaches it again for the next prompt", steps: append(append(append(append([]step(nil), loaded...), resumed...),
			step{air: ask("session/close", `{"sessionId":"s5"}`), airGets: []string{`return 4 {}`}, attaches: []string{"detach /home/me/w"}},
			step{air: ask("session/prompt", prompt), attaches: []string{"attach /home/me/w", "start"},
				gets: []string{`call session/resume {"cwd":"/home/u/w","mcpServers":[],"sessionId":"s5"}`}}),
			step{adapter: answer("session/resume", `{}`), gets: []string{`call session/prompt {"prompt":[],"sessionId":"s5"}`}},
			step{adapter: answer("session/prompt", `{"stopReason":"end_turn"}`), airGets: []string{`return 5 {"stopReason":"end_turn"}`}},
		), wantAttach: []string{"attach /home/me/w", "start", "detach /home/me/w", "attach /home/me/w", "start", "detach /home/me/w"},
			wantAdapter: []string{`call initialize {"clientCapabilities":{},"protocolVersion":1}`,
				`call session/resume {"cwd":"/home/u/w","mcpServers":[],"sessionId":"s5"}`, `call session/prompt {"prompt":[],"sessionId":"s5"}`}},
		{name: "marking a loaded chat done reaches the home adapter, and attaches nothing", steps: append(append([]step(nil), loaded...),
			step{air: ask("_session/archive", `{"sessionId":"s5"}`), homeGets: []string{`call _session/archive {"sessionId":"s5"}`}},
			step{home: answer("_session/archive", `{}`), airGets: []string{`return 3 {}`}},
		)},
		{name: "a chat the program does not have fails", steps: []step{
			{air: ask("_session/archive", `{"sessionId":"s9"}`), airGets: []string{"error 2 -32603"}},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.runs = tc.runs
			if tc.hold {
				w.hold = make(chan struct{})
			}
			if tc.conv != nil {
				w.conv = tc.conv
			}
			for _, dir := range []string{"/home/me/w", "/home/me/w/sub"} {
				w.running[dir] = tc.running
				w.projects[dir] = tc.hello
			}
			a := w.serve()
			connect(a)
			var dir string
			seen := map[string]int{}
			for i, s := range tc.steps {
				for _, l := range s.notYet {
					if w.adapter(dir).has(l) {
						t.Errorf("step %d: the adapter got %s too early", i, l)
					}
				}
				switch {
				case s.air != nil:
					s.air(a)
				case s.adapter != nil:
					s.adapter(w.adapter(dir))
				case s.home != nil:
					s.home(w.home)
				case s.release:
					close(w.hold)
				}
				for _, l := range s.attaches {
					seen[l]++
					w.awaitAttach(l, seen[l])
					if d, ok := strings.CutPrefix(l, "attach "); ok {
						dir = d
					}
				}
				if len(s.gets) > 0 {
					w.adapter(dir).await(s.gets...)
				}
				w.home.await(s.homeGets...)
				a.await(s.airGets...)
			}
			// Air goes, which detaches whatever is still attached.
			_ = a.out.(io.Closer).Close()
			if n := len(tc.wantAttach); n > 0 {
				last := tc.wantAttach[n-1]
				w.awaitAttach(last, count(tc.wantAttach, last))
			}
			w.mu.Lock()
			got := slices.Clone(w.attaches)
			w.mu.Unlock()
			if !slices.Equal(got, tc.wantAttach) && !(len(got) == 0 && len(tc.wantAttach) == 0) {
				t.Errorf("attaches %q, want %q", got, tc.wantAttach)
			}
			if dir != "" {
				got, want := w.adapter(dir).recorded(), tc.wantAdapter
				if tc.anyOrder {
					got, want = sorted(got), sorted(want)
				}
				if !slices.Equal(got, want) {
					t.Errorf("adapter got\n%q\nwant\n%q", got, tc.wantAdapter)
				}
			}
		})
	}
}

func sorted(lines []string) []string {
	lines = slices.Clone(lines)
	slices.Sort(lines)
	return lines
}

// TestAdapterCapabilities offers an adapter none of the client's capabilities
// that act on the client's own workstation, and every other.
func TestAdapterCapabilities(t *testing.T) {
	yes := true
	session := &acp.ClientSessionCapabilities{}
	cases := []struct {
		name string
		caps acp.ClientCapabilities
		want acp.ClientCapabilities
	}{
		{"files and terminals", acp.ClientCapabilities{FS: &acp.FileSystemCapabilities{ReadTextFile: &yes}, Terminal: &yes}, acp.ClientCapabilities{}},
		{"the rest kept", acp.ClientCapabilities{Terminal: &yes, Session: session}, acp.ClientCapabilities{Session: session}},
		{"none", acp.ClientCapabilities{}, acp.ClientCapabilities{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := adapterCapabilities(tc.caps); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("adapterCapabilities() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
