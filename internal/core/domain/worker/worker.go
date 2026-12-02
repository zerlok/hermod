// Package worker is one process on the remote that outlives whoever started
// it, identified by a key and carrying tags, both its caller's to choose. It
// keeps the model of a worker and declares, as Remote and Worker, what the
// remote must do for one; an adapter runs them there. It knows nothing about
// what the process is or who it is for.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"unicode"

	"github.com/zerlok/hermod/internal/core/foundation/envs"
)

// Remote is the remote workstation as workers live on it.
type Remote interface {
	// Start writes the worker's directory and starts spec's process in it. A
	// worker that is not Absent is ErrPresent, and its directory is left as
	// it is. The variables and the files reach the remote on no command line.
	Start(ctx context.Context, spec Spec) (Worker, error)
	// List reads the workers that carry tag, in the remote's order. The zero
	// tag is refused: every untagged process would carry it.
	List(ctx context.Context, tag Tag) ([]Listed, error)
	// Of is the worker under key; it reads nothing.
	Of(key Key) Worker
	// FreePort picks the first of candidates that nothing on the remote uses
	// and no worker's directory records in its file record, since a worker
	// that listens on a port keeps it while nothing is bound to it. Every
	// candidate taken is ErrNoPort. It only reads a state, so it runs in a dry
	// run too.
	FreePort(ctx context.Context, record string, candidates []int) (int, error)
}

// Worker is one worker on the remote, by its key.
type Worker interface {
	Key() Key
	// Look reads in one read the worker's state and the named files of its
	// directory, which cannot fall apart between two reads. It only reads a
	// state, so it runs in a dry run too; failing to read is an error, not a
	// state.
	Look(ctx context.Context, files ...string) (Look, error)
	// Close ends a Running worker with SIGHUP; for a line stream it waits for
	// the process to exit, which is ErrLingers when it does not. An Exited
	// worker is ErrExited, since it is removed instead, and an Absent one has
	// nothing to close. The worker's directory stays.
	Close(ctx context.Context) error
	// Remove removes an Exited worker. A Running one is ErrRunning, and an
	// Absent one has nothing to remove.
	Remove(ctx context.Context) error
	// Stdio is how the worker's process's stdio is joined in form, which its
	// caller started it with; a form Start refuses is refused here too.
	// notices are shown on the joiner's screen once it joined, until a key is
	// pressed: only a terminal has a screen, so a line stream refuses them as
	// NoScreen.
	Stdio(form Form, notices ...string) (Stdio, error)
}

// Failures a worker reports as values a caller branches on.
var (
	// ErrPresent is a start under a key whose worker exists.
	ErrPresent = errors.New("worker: a worker exists under the key")
	// ErrRunning is a remove of a worker whose process is alive.
	ErrRunning = errors.New("worker: the process runs; close it instead")
	// ErrExited is a close of a worker whose process failed.
	ErrExited = errors.New("worker: the process exited; remove it instead")
	// ErrLingers is a close whose process did not exit after the hang-up: a
	// start now would run a second copy of it.
	ErrLingers = errors.New("worker: the process did not exit after its worker was closed")
	// ErrNoPort is a pick of a port in which every candidate is taken.
	ErrNoPort = errors.New("worker: every candidate port is taken on the remote")
)

// State is what the remote says of a worker.
type State int

const (
	// Absent has no worker under the key.
	Absent State = iota
	// Running has the process alive.
	Running
	// Exited has a process that failed; the worker is kept to show the error
	// and exit status.
	Exited
)

func (s State) String() string {
	switch s {
	case Absent:
		return "absent"
	case Running:
		return "running"
	case Exited:
		return "exited"
	}
	return "unknown"
}

// Form is how a worker offers its process's stdio, fixed when it starts.
type Form int

const (
	// Terminal is joined on a tty; the remote's screen buffers what nobody
	// reads.
	Terminal Form = iota
	// LineStream reads lines written to it and appends its output to logs,
	// which buffer what nobody reads.
	LineStream
)

func (f Form) String() string {
	switch f {
	case Terminal:
		return "terminal"
	case LineStream:
		return "stream"
	}
	return "unknown"
}

// Valid reports whether f is a form a worker starts in.
func (f Form) Valid() bool { return f == Terminal || f == LineStream }

// UnknownForm is the error of a form that is not Valid.
func UnknownForm(f Form) error { return fmt.Errorf("worker: unknown form %d", f) }

// NoScreen is the error of notices for a join in form f, which shows its
// joiner no screen of the worker's to show them on.
func NoScreen(f Form) error {
	return fmt.Errorf("worker: a %s join has no screen to show notices on", f)
}

// Key identifies a worker: it names the worker on the remote and its
// directory.
type Key struct{ name string }

// NewKey checks a worker's key. It is letters, digits, '-', '_', '@' and '+',
// not starting with '-': a remote that names sessions with it may replace '.'
// and ':', so a listing would not find the key again, a '/' would leave the
// worker's directory, and a leading '-' reads as an option.
func NewKey(name string) (Key, error) {
	if name == "" || name[0] == '-' {
		return Key{}, fmt.Errorf("worker: invalid key %q", name)
	}
	for _, r := range name {
		if !IsKeyRune(r) {
			return Key{}, fmt.Errorf("worker: invalid key %q", name)
		}
	}
	return Key{name: name}, nil
}

// IsKeyRune reports whether a key may hold r.
func IsKeyRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_@+", r)
}

func (k Key) String() string { return k.name }

// IsZero reports whether the key is the zero value, which names no worker.
func (k Key) IsZero() bool { return k.name == "" }

// DirsUnderHome holds every worker's directory, relative to the remote user's
// home.
const DirsUnderHome = ".hermod/s"

// UnderHome is the worker's directory relative to the remote user's home.
func (k Key) UnderHome() string { return path.Join(DirsUnderHome, k.name) }

// Dir is the worker's directory on a remote whose user's home is home.
func (k Key) Dir(home string) string { return path.Join(home, k.UnderHome()) }

// Tag is one name and value a worker carries, such as `hermod-workspace`, by
// which List finds it again.
type Tag struct{ name, value string }

// NewTag checks a tag: its name is letters, digits, '-' and '_', and its value
// is not empty and holds no control character, so a listing reads each
// worker's tags back on one line.
func NewTag(name, value string) (Tag, error) {
	if name == "" || strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) {
		return Tag{}, fmt.Errorf("worker: invalid tag name %q", name)
	}
	if value == "" {
		return Tag{}, fmt.Errorf("worker: tag %s has an empty value", name)
	}
	if strings.ContainsFunc(value, unicode.IsControl) {
		return Tag{}, fmt.Errorf("worker: the value %q of tag %s holds a control character", value, name)
	}
	return Tag{name: name, value: value}, nil
}

// IsZero reports whether the tag is the zero value, which every untagged
// worker would match.
func (t Tag) IsZero() bool { return t.name == "" }

// Name is the tag's name.
func (t Tag) Name() string { return t.name }

// Value is the tag's value.
func (t Tag) Value() string { return t.value }

// File is one file written into the worker's directory before it starts. Its
// content may hold a secret, such as a settings document carrying a token, so
// it prints as its name and size only.
type File struct {
	Name    string
	Content []byte
}

func (f File) String() string   { return fmt.Sprintf("%s (%d bytes)", f.Name, len(f.Content)) }
func (f File) GoString() string { return f.String() }

// Format prints the file masked under every verb.
func (f File) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, f.String()) }

// Reserved are the names in the worker's directory a caller's file may not
// take: the worker's own.
var Reserved = map[string]bool{
	"env": true, "pid": true, "in.fifo": true, "out.log": true, "err.log": true,
	"out.log.pos": true, "err.log.pos": true,
}

// CheckFileName checks the name of a file of the worker's directory.
func CheckFileName(name string) error {
	if name == "" || name[0] == '.' || Reserved[name] {
		return fmt.Errorf("worker: invalid file name %q", name)
	}
	for _, r := range name {
		if !(IsKeyRune(r) || r == '.') {
			return fmt.Errorf("worker: invalid file name %q", name)
		}
	}
	return nil
}

// EnvDir is the variable the worker sets to its own directory, an absolute
// path on the remote, for the process it starts.
const EnvDir = "HERMOD_WORKER_DIR"

// Process is what a worker runs.
type Process struct {
	Dir  string    // where it starts on the remote, absolute or under the remote user's home
	Args []string  // the program and its arguments; none runs the user's login shell
	Vars envs.Vars // given to it from a file in the worker's directory, never on a command line; EnvDir is the worker's own
}

// Spec says what to start.
type Spec struct {
	Key     Key
	Process Process
	Files   []File // written into the worker's directory
	Tags    []Tag
	Form    Form
}

// Check checks a spec before anything starts.
func (s Spec) Check() error {
	if s.Key.IsZero() {
		return errors.New("worker: a spec needs a key")
	}
	if !s.Form.Valid() {
		return UnknownForm(s.Form)
	}
	seen := map[string]bool{}
	for _, f := range s.Files {
		if err := CheckFileName(f.Name); err != nil {
			return err
		}
		if seen[f.Name] {
			return fmt.Errorf("worker: file %q given twice", f.Name)
		}
		seen[f.Name] = true
	}
	for v := range s.Process.Vars.Items() {
		if !isVarName(v.Key) {
			return fmt.Errorf("worker: variable %q is not a shell name", v)
		}
		// The process is given its directory under this name after the
		// variables, so a value of the caller's would never reach it.
		if v.Key == EnvDir {
			return fmt.Errorf("worker: variable %s is the worker's own", v)
		}
	}
	for _, t := range s.Tags {
		if t.IsZero() {
			return errors.New("worker: a tag needs a name")
		}
	}
	return nil
}

// isVarName reports whether key names a variable a POSIX shell sources:
// letters, digits and '_', not starting with a digit.
func isVarName(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		letter := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !letter && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// Listed is one worker List found, with its state.
type Listed struct {
	Worker Worker
	State  State
}

// Look is what one read of a worker found: its state, and the files asked for
// that its directory holds.
type Look struct {
	State State
	Files []File
}

// File is the file under name the look found in the worker's directory; ok is
// false when the directory holds none.
func (l Look) File(name string) (File, bool) {
	for _, f := range l.Files {
		if f.Name == name {
			return f, true
		}
	}
	return File{}, false
}

// Stdio is how a worker's process's stdio is joined: an Attach for a
// terminal, Lines for a line stream. Each Command ends nil when its remote
// side ended, and with an error when it failed, such as when there is nothing
// to join. How a command ended does not say whether the process is gone: a
// terminal also ends when its joiner detaches, so the caller reads the State
// afterwards.
type Stdio interface{ isStdio() }

// Attach joins a terminal worker on the joiner's tty. It ends when the joiner
// detaches, when the process does, or when the joiner's side leaves it.
type Attach struct{ Command AttachCommand }

// Lines are a line-stream worker's three streams, each its own command. In
// writes its stdin to the process's; Out and Err deliver their log from where
// the last reader stopped and end once the process is gone and all it wrote
// was delivered, or once their stdin ends: the reader holds it open, writing
// nothing, for as long as it reads, and its end, the connection's among them,
// is the reader gone.
type Lines struct{ In, Out, Err Command }

func (Attach) isStdio() {}
func (Lines) isStdio()  {}

// Command is one remote command that joins a worker's stdio.
type Command interface {
	// Start runs the command with its stdout and stderr written to out and
	// errOut, either of which may be nil to discard. Its stdin is tty when that
	// is set, the joiner's terminal, which then reaches the process as a
	// terminal; otherwise the Started's Stdin, which the caller writes and
	// closes.
	Start(ctx context.Context, tty *os.File, out, errOut io.Writer) Started
}

// Started is a started Command.
type Started interface {
	// Stdin is the command's input, nil when Start was given a tty.
	Stdin() io.WriteCloser
	// Done is closed once the command ended and its streams with it.
	Done() <-chan struct{}
	// Wait waits for Done and is nil when the command succeeded.
	Wait() error
}

// AttachCommand is the remote command that joins a terminal worker. Start is
// Command's, except that ctx ending cuts the join short, as a lost connection
// would: the joiner's terminal may be left as the join set it.
type AttachCommand interface {
	Start(ctx context.Context, tty *os.File, out, errOut io.Writer) Attached
}

// Attached is a started AttachCommand.
type Attached interface {
	Started
	// Leave ends the join as the joiner's own detach would, so the joiner's
	// terminal is as it was before the join, and cuts it short once ctx ends
	// first. It returns once the join ended; one that already ended has
	// nothing to leave.
	Leave(ctx context.Context)
}
