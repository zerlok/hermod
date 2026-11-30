// Package agent declares the contract of an agent program as behaviour: the
// operations the core asks of it, and the values they answer with. An agent
// performs every operation itself, through the shell.Executor it is built with
// or the one it is handed to start a conversation, so one agent may run
// commands while another reads a database. It is handed executors, and the
// paths and files of its caller through the Launch, and never learns which
// workstation an executor reaches, how a path is carried, or where the caller
// is.
package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
	"github.com/zerlok/hermod/internal/core/foundation/secret"
)

// Agent is one agent program's contract.
type Agent interface {
	// List is the conversations of a directory and of the directories under
	// it, as the program reports them.
	List(ctx context.Context, dir string) ([]Conversation, error)
	// Lookup is one conversation: its directory and state. A conversation
	// the program does not have is ErrUnknown.
	Lookup(ctx context.Context, id string) (Conversation, error)
	// Start starts or resumes the conversation the Launch's arguments name,
	// through ex, and returns once ex has started it.
	Start(ctx context.Context, ex shell.Executor, launch Launch) error
	// Hooks are the hooks of the Launch's settings, read without starting
	// anything, in the order a start hands them to the Launch's Hook.
	Hooks(launch Launch) ([]Hook, error)
}

// ErrUnknown is a conversation the agent program does not have.
var ErrUnknown = errors.New("agent: the program has no such conversation")

// Launch is what a start is given.
type Launch struct {
	// Args are the caller's arguments, program first, as the caller gave
	// them: only the agent knows which of them name paths.
	Args []string
	// Dir is the directory the start runs in, absolute: a relative path in
	// Args is relative to it, as it is to the caller's.
	Dir string
	// Path is where an absolute path of the caller's is, where the start
	// runs; any other word is returned as it is.
	Path func(p string) string
	// Read reads a file the caller's arguments name, as the caller sees it: a
	// relative name is under the caller's directory.
	Read func(name string) ([]byte, error)
	// Env is the caller's environment; the agent takes from it only the
	// variables it declares, so a local credential never travels by default.
	Env envs.Vars
	// Hook rewrites one hook of the agent's settings, or leaves it out when
	// ok is false. Nil keeps every hook as it is.
	Hook func(h Hook) (rewritten Hook, ok bool)
	// Place puts a file, private to the start, where the start runs, and
	// returns its path there, so a command names its files with every path
	// resolved and carries no secret on its command line.
	Place func(name string, content secret.Token) (path string)
}

// Hook is one hook of an agent's settings: a URL the program calls, and the
// headers it sends. A header may carry a credential, so each stays masked.
type Hook struct {
	URL     string
	Headers map[string]secret.Token
}

// State is what the agent program says of a conversation.
type State int

const (
	// Stopped was ended, or never ran: its transcript, if any, stays and can be
	// resumed. It is the zero value, as a conversation starts out.
	Stopped State = iota
	// Running is listed as running by the program: it works on the last
	// message or waits for the next one, whether or not anyone reads it.
	Running
)

func (s State) String() string {
	switch s {
	case Stopped:
		return "stopped"
	case Running:
		return "running"
	}
	return fmt.Sprintf("unknown state %d", int(s))
}

// Conversation is one conversation as the agent program reports it.
type Conversation struct {
	ID      string
	Dir     string // where it runs, absolute and clean, on the agent's workstation
	State   State
	Title   string
	Updated time.Time // its last update; zero when the program gives none
}
