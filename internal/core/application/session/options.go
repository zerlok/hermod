package session

import (
	"io"
	"log/slog"
	"net/url"

	"github.com/zerlok/hermod/internal/core/domain/agent"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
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

// WithReadFile reads the caller's files a start's arguments may name.
func WithReadFile(read func(name string) ([]byte, error)) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.ReadFile = read })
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

// WithStrict stops an attach on a warning, before it joins the worker.
func WithStrict(strict bool) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Strict = strict })
}

// WithLog is where the session logs until it knows its workspace; nil
// discards.
func WithLog(l *slog.Logger) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Log = l })
}

// WithProjectLog is where the session logs once it knows its workspace, by the
// workspace's name.
func WithProjectLog(project func(workspace string) *slog.Logger) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.ProjectLog = project })
}

// WithRandom is the source of hook tokens and ports; nil is crypto/rand.
func WithRandom(random io.Reader) AttachOption {
	return attachOptionFunc(func(r *AttachRequest) { r.Random = random })
}
