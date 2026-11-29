package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"

	"github.com/zerlok/hermod/internal/agent"
	"github.com/zerlok/hermod/internal/envs"
	"github.com/zerlok/hermod/internal/proxy"
	"github.com/zerlok/hermod/internal/shell"
	"github.com/zerlok/hermod/internal/workspace"
)

// ACP is an agent that serves a chat client through the program's ACP
// adapter.
type ACP interface {
	// Adapter starts the program's ACP adapter for the Launch, through ex.
	Adapter(ctx context.Context, ex shell.Executor, launch agent.Launch) error
	// Connect is the answer to a client's connection start.
	Connect() proxy.Handshake
}

// Adapters attaches a chat client to the workspaces its directories belong
// to, each through the workspace's one adapter of the agent program. Its
// Attach is Chat's AttachFunc; the command line fills it in.
type Adapters struct {
	Remote workspace.Remote
	Local  workspace.Local
	// Agent starts the agent program's adapter, answering for the remote.
	Agent ACP

	Env envs.Vars // the caller's environment, of which the adapter gets only what the agent declares
	// Identity is the developer's git identity in a local directory, which
	// an adapter started there commits as.
	Identity func(ctx context.Context, dir string) Identity
	// MainWorktree is the main working tree of the linked git worktree that
	// holds a local directory, with that worktree's root; ok is false for a
	// directory in no linked worktree.
	MainWorktree func(ctx context.Context, dir string) (main, root string, ok bool)
	// Connect is the connection to an adapter, over its output and its input.
	Connect func(fromAdapter io.Reader, toAdapter io.Writer) Channel

	// Errors opens the log of what the adapter of key writes to its stderr.
	// nil, or a log that cannot be opened, leaves those lines to Log.
	Errors func(key workspace.Key) (io.WriteCloser, error)

	Log *log.Logger // nil discards
}

// Attach attaches the workspace dir belongs to and its adapter, a line-stream
// worker it starts when none runs: an Exited one is removed and started
// again. The adapter's connection ends when the workspace is detached, or
// when the relay that carries it stops serving. A failed attach gives up what
// it leased within a context teardown starts.
func (a Adapters) Attach(ctx context.Context, dir Path, teardown workspace.Teardown) (Attachment, error) {
	local := string(dir)
	var tree workspace.Worktree
	if main, root, ok := a.MainWorktree(ctx, local); ok {
		tree = workspace.Worktree{Main: main, Root: root}
	}
	ws, err := workspace.Open(ctx, a.Remote, a.Local, local, tree, teardown)
	if err != nil {
		return Attachment{}, err
	}
	att, err := a.attach(ctx, ws, local)
	if err != nil {
		return Attachment{}, errors.Join(err, teardown.Detach(ws))
	}
	return att, nil
}

func (a Adapters) attach(ctx context.Context, ws *workspace.Workspace, dir string) (Attachment, error) {
	logger := orDiscardLog(a.Log)
	for _, p := range ws.Nested() {
		logger.Printf("workspace %s holds the workspace of %s, whose files are now carried twice", ws.Root(), p.Local)
	}
	key, err := ws.AdapterKey()
	if err != nil {
		return Attachment{}, err
	}
	seen, err := ws.Look(ctx, key)
	if err != nil {
		return Attachment{}, err
	}
	act, err := decide(states{worker: seen.State})
	if err != nil {
		return Attachment{}, fmt.Errorf("%s: %w", key, err)
	}
	logger.Printf("adapter %s: %s", key, act)
	err = carryOut(ctx, ws, key, act, func() error {
		host := ws.Host(key, workspace.LineStream, identityRecord(a.Identity(ctx, dir)))
		launch := agent.Launch{Dir: ws.Root(), Paths: ws.PathMap(), Env: a.Env}
		return a.Agent.Adapter(ctx, host, launch)
	})
	if err != nil {
		return Attachment{}, err
	}

	errs, closeErrs := a.errors(key, logger)
	toAdapter, input := io.Pipe()
	output, fromAdapter := io.Pipe()
	wait, err := ws.Join(ctx, key, workspace.LineStream, workspace.Streams{In: toAdapter, Out: fromAdapter, Err: errs})
	if err != nil {
		closeErrs()
		return Attachment{}, err
	}
	go func() {
		err := left(ctx, wait())
		closeErrs()
		_ = fromAdapter.CloseWithError(err)
		_ = toAdapter.CloseWithError(err)
	}()
	root, started := Path(ws.Root()), act != join
	return Attachment{
		Workspace: ws,
		Root:      root,
		Paths:     NewPathMap(ws.PathMap()),
		Adapter:   a.Connect(output, input),
		Started:   started,
	}, nil
}

// errors is where the adapter of key writes its stderr, and how to close it
// once its relay has stopped. A log that cannot be opened costs only itself:
// the lines go to logger instead.
func (a Adapters) errors(key workspace.Key, logger *log.Logger) (io.Writer, func()) {
	if a.Errors == nil {
		return logger.Writer(), func() {}
	}
	f, err := a.Errors(key)
	if err != nil {
		logger.Printf("adapter %s: %v", key, err)
		return logger.Writer(), func() {}
	}
	return f, func() { _ = f.Close() }
}
