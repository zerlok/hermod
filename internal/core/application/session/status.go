package session

import (
	"context"
	"fmt"

	"github.com/zerlok/hermod/internal/core/domain/agent"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// WorkerKind is what a worker of a workspace runs, as its key tells.
type WorkerKind int

const (
	// KindCommand runs a command, or the login shell, as an attach runs one.
	KindCommand WorkerKind = iota + 1
	// KindConversation runs one of the agent's conversations on a terminal.
	KindConversation
	// KindAdapter runs the agent's ACP adapter, which runs the project's chats.
	KindAdapter
)

func (k WorkerKind) String() string {
	switch k {
	case KindCommand:
		return "command"
	case KindConversation:
		return "conversation"
	case KindAdapter:
		return "adapter"
	}
	return fmt.Sprintf("WorkerKind(%d)", int(k))
}

// Report is what Status found of the workspace the directory belongs to.
type Report struct {
	Remote    string
	Dir       string // the local directory asked about
	Workspace workspace.Inspection
	Workers   []WorkerReport // the workspace's workers, in the order Inspect read them
	// Agent is why the agent could not be asked which conversations run;
	// nil when it answered. A workspace's state does not depend on it.
	Agent error
}

// WorkerReport is one worker of the workspace and what it runs.
type WorkerReport struct {
	workspace.InspectedWorker
	Kind WorkerKind
	// Conversation is the conversation a KindConversation worker runs, as
	// the agent reports it; nil when the agent does not.
	Conversation *agent.Conversation
	// Chats are, for a KindAdapter worker, the conversations the agent runs
	// in the project that no worker of their own runs: the adapter's, or
	// ones run outside Hermod, which the agent cannot tell apart.
	Chats []agent.Conversation
	// HookPort is the remote port of the Net relay its agent's hooks call;
	// 0 when it records none.
	HookPort int
}

// Status reads every component of the workspace the request's directory
// belongs to, found as an attach finds it: its relays and their leases, its
// workers and, from a, the conversations they run. It only reads: no relay is
// made, connected or leased, and nothing is started, so it runs in a dry run
// as it does otherwise.
func Status(ctx context.Context, a agent.Agent, opts ...AttachOption) (Report, error) {
	req := NewAttachRequest(opts...)
	var unread error
	ws, err := workspace.Open(ctx, req.Remote, req.Local, req.Dir, req.Tree, req.Teardown,
		workspace.WithoutRelays(func(err error) { unread = err }))
	if err == nil {
		err = unread
	}
	if err != nil {
		return Report{}, err
	}
	in, err := ws.Inspect(ctx)
	if err != nil {
		return Report{}, err
	}
	adapter, err := ws.AdapterKey()
	if err != nil {
		return Report{}, err
	}
	r := Report{Remote: req.Remote.Host, Dir: req.Dir, Workspace: in}
	var convs []agent.Conversation
	if len(in.Workers) > 0 {
		convs, r.Agent = a.List(ctx, in.Root.Remote)
	}
	byID := map[string]agent.Conversation{}
	for _, c := range convs {
		byID[c.ID] = c
	}
	ownWorker := map[string]bool{}
	for _, w := range in.Workers {
		wr := WorkerReport{InspectedWorker: w, Kind: KindCommand}
		switch id, ok := workspace.ConversationOf(w.Key); {
		case w.Key == adapter:
			wr.Kind = KindAdapter
		case ok:
			wr.Kind = KindConversation
			ownWorker[id] = true
			if c, found := byID[id]; found {
				wr.Conversation = &c
			}
		}
		seen, err := ws.Look(ctx, w.Key, portFile, tokenFile, routesFile)
		if err != nil {
			return Report{}, err
		}
		if h, ok := readHook(seen); ok {
			wr.HookPort = h.port
		}
		r.Workers = append(r.Workers, wr)
	}
	for i := range r.Workers {
		if r.Workers[i].Kind != KindAdapter {
			continue
		}
		for _, c := range convs {
			if c.State == agent.Running && !ownWorker[c.ID] {
				r.Workers[i].Chats = append(r.Workers[i].Chats, c)
			}
		}
	}
	return r, nil
}
