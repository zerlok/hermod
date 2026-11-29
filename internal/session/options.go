package session

import (
	"io"
	"log"
	"net/url"

	"github.com/zerlok/hermod/internal/agent"
	"github.com/zerlok/hermod/internal/envs"
	"github.com/zerlok/hermod/internal/workspace"
)

// AttachOption builds an AttachRequest. An AttachRequest is one too, which
// replaces what was built before it.
type AttachOption interface {
	applyAttach(*AttachRequest)
}

type attachOptionFunc func(*AttachRequest)

func (fn attachOptionFunc) applyAttach(r *AttachRequest) { fn(r) }

func (r AttachRequest) applyAttach(req *AttachRequest) { *req = r }

// NewAttachRequest is the AttachRequest its options build, in order.
func NewAttachRequest(opts ...AttachOption) AttachRequest {
	var req AttachRequest
	for _, opt := range opts {
		opt.applyAttach(&req)
	}
	return req
}

// WithRemote is the remote the attach runs on.
func WithRemote(remote workspace.Remote) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Remote = remote })
}

// WithLocal is this workstation as the workspace needs it.
func WithLocal(local workspace.Local) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Local = local })
}

// WithDir is the local directory the session works in, and the linked git
// worktree it lies in, zero for none.
func WithDir(dir string, tree workspace.Worktree) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Dir, r.Tree = dir, tree })
}

// WithArgs is the command, program first.
func WithArgs(args ...string) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Args = args })
}

// WithServer runs the server s serves the caller with, instead of Args.
func WithServer(s Server) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Server = &s })
}

// WithName is the key of the worker of a command no agent runs.
func WithName(name string) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Name = name })
}

// WithConversation runs the agent's conversation id: the agent looks it up
// and starts it, and the worker is keyed by it.
func WithConversation(a agent.Agent, id string) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Conversation = &Conversation{Agent: a, ID: id} })
}

// WithPlaces adds FS relays a start needs besides the project's.
func WithPlaces(places ...Place) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Places = append(r.Places, places...) })
}

// WithRunOnce runs the command a single time on the remote with the caller's
// streams, with no worker and no relay.
func WithRunOnce() AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Once = true })
}

// WithHookClient aims the hooks whose URL isHook accepts at the client.
func WithHookClient(isHook func(u *url.URL) bool) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.IsHook = isHook })
}

// WithForwards adds the user's own Net relays.
func WithForwards(forwards ...Forward) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Forwards = append(r.Forwards, forwards...) })
}

// WithEnv is the caller's environment, of which a worker gets only what
// its agent declares.
func WithEnv(env envs.Vars) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Env = env })
}

// WithIdentity is the developer's git identity, which a worker commits as.
func WithIdentity(identity Identity) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Identity = identity })
}

// WithStreams are the caller's streams.
func WithStreams(streams workspace.Streams) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Streams = streams })
}

// WithTeardown starts the context of the detach that ends the session.
func WithTeardown(teardown workspace.Teardown) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Teardown = teardown })
}

// WithLog is where the session writes its log lines; nil discards.
func WithLog(l *log.Logger) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Log = l })
}

// WithRandom is the source of hook tokens and ports; nil is crypto/rand.
func WithRandom(random io.Reader) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Random = random })
}

// ChatOption builds a ChatRequest. A ChatRequest is one too, which replaces
// what was built before it.
type ChatOption interface {
	applyChat(*ChatRequest)
}

type chatOptionFunc func(*ChatRequest)

func (fn chatOptionFunc) applyChat(r *ChatRequest) { fn(r) }

func (r ChatRequest) applyChat(req *ChatRequest) { *req = r }

// NewChatRequest is the ChatRequest its options build, in order.
func NewChatRequest(opts ...ChatOption) ChatRequest {
	var req ChatRequest
	for _, opt := range opts {
		opt.applyChat(&req)
	}
	return req
}

// WithClient is the chat client's connection.
func WithClient(client Channel) ChatOption {
	return chatOptionFunc(func(r *ChatRequest) { r.Client = client })
}

// WithChatAgent is the agent that answers for the remote, and serves the
// client's connection start through its ACP adapter.
func WithChatAgent(a agent.Agent, chats ACP) ChatOption {
	return chatOptionFunc(func(r *ChatRequest) { r.Agent, r.ACP = a, chats })
}

// WithChatRemote is the remote the chats run on, and this workstation as the
// workspaces need it.
func WithChatRemote(remote workspace.Remote, local workspace.Local) ChatOption {
	return chatOptionFunc(func(r *ChatRequest) { r.Remote, r.Local = remote, local })
}

// WithChatAttach attaches a directory's workspace for its chats.
func WithChatAttach(attach AttachFunc) ChatOption {
	return chatOptionFunc(func(r *ChatRequest) { r.Attach = attach })
}

// WithChatTeardown starts the context of every detach.
func WithChatTeardown(teardown workspace.Teardown) ChatOption {
	return chatOptionFunc(func(r *ChatRequest) { r.Teardown = teardown })
}

// WithChatLog is where the chat writes its log lines; nil discards.
func WithChatLog(l *log.Logger) ChatOption {
	return chatOptionFunc(func(r *ChatRequest) { r.Log = l })
}
