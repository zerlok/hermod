package claude

import (
	"context"
	"errors"
	"fmt"

	"github.com/zerlok/hermod/internal/adapters/acp"
	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
)

// replay is a chat the client loaded. A load asks for the chat's history,
// which the home adapter replays: nothing of the project's workspace is needed
// for it. Air loads a chat it imports, one started outside it, and drops it
// without a session/close once another chat takes its view; a load that
// attached the project would hold the project's workspace until the client
// went away.
//
// Once the replay is answered the home adapter is told to close the chat, and
// the chat waits, dormant, for what the agent must act on. That attaches the
// project: the chat is resumed in the project's adapter, without its history,
// and runs there as any other chat until the project lets it go, when it is
// dormant again.
type replay struct {
	conn  *connection
	ctx   context.Context // the chat lasts as long as it
	id    proxy.ChatID
	dir   proxy.Path
	paths pathmap.Map

	in       chan proxy.Inbound  // to the proxy
	out      chan proxy.Outbound // from the proxy
	fromHome chan proxy.Inbound  // what the connection's loop routes to it of the home adapter
	done     chan struct{}       // closed once run has returned

	// run's own.
	phase     replayPhase
	load      proxy.Message            // the client's last load, which a resume is made of
	home      map[proxy.Token]homeCall // the requests passed on to the home adapter
	toLoop    []replayCall             // what the connection's loop has not taken yet, in order
	toProxy   []proxy.Inbound          // what In has not taken yet, in order
	held      []proxy.Outbound         // what came while the chat was loading or being attached
	trigger   proxy.Outbound           // what the attach is for
	upgraded  chan upgrade             // the attach's outcome, while it runs
	project   proxy.Channel            // the chat in the project, while live
	toProject []proxy.Outbound         // what the project's chat has not taken yet, in order
	asked     map[proxy.Token]bool     // the requests passed on to the project, not answered yet
	resume    proxy.Token              // the resume the attach sent, until it is answered
	closing   proxy.Token              // the client's close passed on to the project
	ending    bool                     // the chat is over: In closes once what is held for it is taken
	inClosed  bool
	connGone  bool // the connection's loop has returned
}

// replayPhase is what runs the chat now.
type replayPhase int

const (
	dormant   replayPhase = iota // nothing: the client was answered all it asked
	loading                      // the home adapter replays the chat, or is closing it
	attaching                    // the project is being attached for it
	resuming                     // the project is attached, and resumes the chat
	live                         // the project's adapter runs it
	leaving                      // the client hid it, and the project lets it go
)

// homeCall is what a request passed on to the home adapter is for.
type homeCall int

const (
	homeLoad    homeCall = iota // the client's load
	homeEnd                     // the replay's own close, once the load is answered
	homeArchive                 // the client's close of the chat
)

// replayCall is what a replay asks of the connection's loop: to pass out on
// to the home adapter, when set, and to route the home adapter's
// notifications of the chat to it, from watch until unwatch.
type replayCall struct {
	replay  *replay
	out     *proxy.Outbound
	watch   bool
	unwatch bool
}

// upgrade is the outcome of attaching the project for a dormant chat.
type upgrade struct {
	ch  proxy.Channel
	err error
}

// errProjectLeft answers what a chat passed on to its project when the
// project let it go before answering.
var errProjectLeft = errors.New("claude: the project let the chat go before it answered")

// newReplay is the chat a load is for, in dir, whose paths it maps by paths.
func (c *connection) newReplay(ctx context.Context, id proxy.ChatID, dir proxy.Path, paths pathmap.Map) *replay {
	r := &replay{
		conn: c, ctx: ctx, id: id, dir: dir, paths: paths,
		in: make(chan proxy.Inbound), out: make(chan proxy.Outbound, proxy.OutBuffer),
		fromHome: make(chan proxy.Inbound), done: make(chan struct{}),
		home: map[proxy.Token]homeCall{}, asked: map[proxy.Token]bool{},
	}
	go r.run()
	return r
}

func (r *replay) channel() proxy.Channel {
	return proxy.Channel{In: r.in, Out: r.out, Err: func() error { return nil }}
}

// run is the chat's loop: it waits for whatever comes first of what the proxy
// sends, the home adapter's answers and notifications, the attach's outcome,
// what the project's chat sends, and each of those taking what is held for
// it. Nothing in it blocks: the connection's loop hands it the home adapter's
// messages and must never wait on it. It returns once In is closed and the
// proxy has closed Out.
func (r *replay) run() {
	defer close(r.done)
	out := (<-chan proxy.Outbound)(r.out)
	ctxDone := r.ctx.Done()
	connDone := (<-chan struct{})(r.conn.done)
	for {
		if (r.ending || r.phase == leaving) && r.project.Out != nil && len(r.toProject) == 0 {
			close(r.project.Out)
			r.project.Out = nil
		}
		if r.ending && !r.inClosed && r.phase == dormant && len(r.toProxy) == 0 {
			close(r.in)
			r.inClosed = true
		}
		if r.inClosed && out == nil {
			return
		}
		var (
			toProxy   chan<- proxy.Inbound
			next      proxy.Inbound
			toLoop    chan<- replayCall
			nextCall  replayCall
			toProject chan<- proxy.Outbound
			nextOut   proxy.Outbound
		)
		if len(r.toProxy) > 0 && !r.inClosed {
			toProxy, next = r.in, r.toProxy[0]
		}
		if len(r.toLoop) > 0 {
			toLoop, nextCall = r.conn.replayCalls, r.toLoop[0]
		}
		if len(r.toProject) > 0 && r.project.Out != nil {
			toProject, nextOut = r.project.Out, r.toProject[0]
		}
		select {
		case <-ctxDone:
			ctxDone = nil
			r.ending = true
		case <-connDone:
			connDone = nil
			r.homeGone()
		case o, ok := <-out:
			if !ok {
				out = nil
				r.ending = true
				continue
			}
			r.fromProxy(o)
		case toProxy <- next:
			r.toProxy = r.toProxy[1:]
		case toLoop <- nextCall:
			r.toLoop = r.toLoop[1:]
		case in := <-r.fromHome:
			r.fromHomeAdapter(in)
		case u := <-r.upgraded:
			r.upgraded = nil
			r.attached(u)
		case in, ok := <-r.project.In:
			if !ok {
				r.projectLeft()
				continue
			}
			r.fromProject(in)
		case toProject <- nextOut:
			r.toProject = r.toProject[1:]
		}
	}
}

// fromProxy routes what the proxy sent the chat, as its phase allows.
func (r *replay) fromProxy(o proxy.Outbound) {
	switch {
	case r.phase == live && o.Request != 0 && o.Message.Kind() == proxy.Suspend:
		// The chat leaves the project itself, rather than have the project
		// let it go: what comes after waits for the project's chat to end,
		// and is never passed to a chat the project dropped.
		r.toProxy = append(r.toProxy, proxy.Inbound{Answers: o.Request, Reply: proxy.EmptyResult{}})
		r.phase = leaving
	case r.phase == live:
		r.pass(o)
	case r.inClosed || r.ending:
		// Nobody answers it: the proxy fails what it asked once In has closed.
	case r.phase == loading || r.phase == attaching || r.phase == resuming || r.phase == leaving:
		r.held = append(r.held, o)
	default:
		r.fromProxyDormant(o)
	}
}

// fromProxyDormant handles what the proxy sent a chat nothing runs: a hide is
// answered here, a load replayed again and a close passed on to the home
// adapter, and anything else of a request attaches the project. A
// notification or an answer has nobody to take it.
func (r *replay) fromProxyDormant(o proxy.Outbound) {
	switch {
	case o.Request == 0:
	case o.Message.Kind() == proxy.Suspend:
		r.toProxy = append(r.toProxy, proxy.Inbound{Answers: o.Request, Reply: proxy.EmptyResult{}})
	case acp.Replays(o.Message):
		r.load = o.Message
		r.phase = loading
		r.callHome(o, homeLoad)
	case o.Message.Kind() == proxy.Close:
		r.callHome(o, homeArchive)
	default:
		r.attach(o)
	}
}

// callHome passes o on to the home adapter, its paths mapped to the remote.
func (r *replay) callHome(o proxy.Outbound, why homeCall) {
	if r.connGone {
		r.fail(o, errClosed)
		return
	}
	o.Message = o.Message.Mapped(toRemote(r.paths))
	r.home[o.Request] = why
	r.toLoop = append(r.toLoop, replayCall{replay: r, out: &o, watch: why == homeLoad})
}

// fromHomeAdapter handles what the home adapter sent of the chat: a
// notification for the client, and an answer to what the chat passed on.
// Once a load is answered the home adapter is told to close the chat, and the
// chat is dormant once that close is answered too: the chat is never run by
// both adapters at once.
func (r *replay) fromHomeAdapter(in proxy.Inbound) {
	if in.Answers == 0 {
		r.toProxy = append(r.toProxy, r.inbound(in))
		return
	}
	why, ok := r.home[in.Answers]
	if !ok {
		return
	}
	delete(r.home, in.Answers)
	switch why {
	case homeLoad:
		r.toProxy = append(r.toProxy, r.inbound(in))
		if in.Err != nil || r.connGone {
			r.toLoop = append(r.toLoop, replayCall{replay: r, unwatch: true})
			r.dormant()
			return
		}
		end := proxy.Outbound{Message: acp.CloseOf(r.id), Request: proxy.NewToken()}
		r.home[end.Request] = homeEnd
		r.toLoop = append(r.toLoop, replayCall{replay: r, out: &end})
	case homeEnd:
		if in.Err != nil {
			r.conn.server.log.Warn(fmt.Sprintf("chat %q: closing the replay in the remote's home: %v", r.id, in.Err))
		}
		r.toLoop = append(r.toLoop, replayCall{replay: r, unwatch: true})
		r.dormant()
	case homeArchive:
		r.toProxy = append(r.toProxy, r.inbound(in))
		r.ending = true
	}
}

// homeGone is the connection's loop returned: the home adapter answers
// nothing more.
func (r *replay) homeGone() {
	r.connGone = true
	r.toLoop = nil
	for t, why := range r.home {
		if why != homeEnd {
			r.toProxy = append(r.toProxy, proxy.Inbound{Answers: t, Err: errClosed})
		}
	}
	clear(r.home)
	if r.phase == loading {
		r.dormant()
	}
}

// dormant is the chat with nothing running it: what waited is handled now.
func (r *replay) dormant() {
	r.phase = dormant
	held := r.held
	r.held = nil
	for _, o := range held {
		r.fromProxy(o)
	}
}

// attach attaches the project for o, off the loop.
func (r *replay) attach(o proxy.Outbound) {
	r.phase = attaching
	r.trigger = o
	upgraded := make(chan upgrade, 1)
	r.upgraded = upgraded
	go func() {
		ch, err := r.conn.projectChat(r.ctx, r.dir, r.id)
		upgraded <- upgrade{ch: ch, err: err}
	}()
}

// attached is the attach's outcome. Attached, the chat is resumed in the
// project's adapter, unless what it was attached for opens it itself, and
// what waited is passed on once the resume is answered: the adapter knows the
// chat only then, and answers what comes before as of a chat it has not got.
// Failed, what it was attached for fails, as does every request that waited
// for it to run.
func (r *replay) attached(u upgrade) {
	if u.err != nil {
		r.phase = dormant
		r.fail(r.trigger, u.err)
		held := r.held
		r.held = nil
		for _, o := range held {
			if o.Request != 0 && o.Message.Kind() != proxy.Suspend && o.Message.Kind() != proxy.Close && !acp.Replays(o.Message) {
				r.fail(o, u.err)
				continue
			}
			r.fromProxy(o)
		}
		return
	}
	r.project = u.ch
	if r.ending {
		// Nobody waits for the chat any more: it is let go at once.
		r.phase = live
		r.held = nil
		return
	}
	if r.trigger.Message.Kind() != proxy.Open {
		if resume, ok := acp.ResumeOf(r.load); ok {
			r.phase = resuming
			r.resume = proxy.NewToken()
			r.toProject = append(r.toProject, proxy.Outbound{Message: resume, Context: r.ctx, Request: r.resume})
			return
		}
	}
	r.resumed()
}

// resumed is the chat running in the project: what it was attached for is
// passed on, and what waited is handled after.
func (r *replay) resumed() {
	r.phase = live
	r.pass(r.trigger)
	r.trigger = proxy.Outbound{}
	held := r.held
	r.held = nil
	for _, o := range held {
		r.fromProxy(o)
	}
}

// pass passes o on to the project's chat.
func (r *replay) pass(o proxy.Outbound) {
	r.toProject = append(r.toProject, o)
	if o.Request == 0 {
		return
	}
	r.asked[o.Request] = true
	if o.Message.Kind() == proxy.Close {
		r.closing = o.Request
	}
}

// fromProject passes on what the project's chat sent, but for the answer to
// the attach's own resume. A close's answer ends the chat.
func (r *replay) fromProject(in proxy.Inbound) {
	if in.Answers != 0 && in.Answers == r.resume {
		r.resume = 0
		if in.Err != nil {
			r.conn.server.log.Warn(fmt.Sprintf("chat %q: resuming it in its project: %v", r.id, in.Err))
		}
		r.resumed()
		return
	}
	if in.Answers != 0 {
		delete(r.asked, in.Answers)
		if in.Answers == r.closing {
			r.closing = 0
			r.ending = true
		}
	}
	r.toProxy = append(r.toProxy, in)
}

// projectLeft is the project's chat ended: the project let the chat go, and
// the chat is dormant again. What the project did not answer fails, as does
// what the attach was for when the chat was not resumed yet.
func (r *replay) projectLeft() {
	if r.phase == resuming {
		r.fail(r.trigger, errProjectLeft)
		r.trigger = proxy.Outbound{}
	}
	for t := range r.asked {
		r.toProxy = append(r.toProxy, proxy.Inbound{Answers: t, Err: errProjectLeft})
	}
	clear(r.asked)
	r.toProject = nil
	if r.project.Out != nil {
		close(r.project.Out)
	}
	r.project = proxy.Channel{}
	r.resume, r.closing = 0, 0
	r.dormant()
}

// fail answers o, when it is a request, with err.
func (r *replay) fail(o proxy.Outbound, err error) {
	if o.Request != 0 {
		r.toProxy = append(r.toProxy, proxy.Inbound{Answers: o.Request, Err: err})
	}
}

// inbound is what the home adapter sent, its paths mapped to this
// workstation.
func (r *replay) inbound(in proxy.Inbound) proxy.Inbound {
	if in.Message != nil {
		in.Message = in.Message.Mapped(toLocal(r.paths))
	}
	if in.Err != nil {
		in.Err = mapError(in.Err, toLocal(r.paths))
	}
	return in
}
