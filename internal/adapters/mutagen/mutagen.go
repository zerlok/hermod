// Package mutagen keeps FS relays as Mutagen sessions: it is the relay.Syncs
// of the local Mutagen daemon. A sync's remote end is an ssh host, which
// Mutagen reaches itself; a remote root is made over ssh before its session.
package mutagen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/zerlok/hermod/internal/adapters/openssh"
	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/core/domain/relay"
	"github.com/zerlok/hermod/internal/core/foundation/iosync"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// New is the local Mutagen. Commands that change a state, and the watch a dry
// run must only plan, run on exec; commands that read one run on probe. What
// the commands that change a state print goes to output as well, which may be
// nil.
func New(exec, probe shell.Executor, output io.Writer) relay.Syncs {
	if output != nil {
		// Mutagen writes stdout and stderr at once, and output receives both.
		output = iosync.Writer(output)
	}
	return syncs{exec: exec, probe: probe, output: output}
}

type syncs struct {
	exec   shell.Executor // changes a state, or watches one a dry run only plans; the dry-run leaf in a dry run
	probe  shell.Executor // only reads a state; always a real leaf
	output io.Writer      // nil when Mutagen's output is kept only for a failure's message
}

// endpointOf is a relay's remote end as Mutagen writes it in a URL.
func endpointOf(r relay.Roots) string { return r.Host + ":" + r.Remote }

// Find is the session under name, not found when Mutagen reports none. Any
// other failure is returned, so an ambiguous reading stops a connect rather
// than creating a second session over an existing one.
func (m syncs) Find(ctx context.Context, name string) (relay.Sync, bool, error) {
	sessions, stderr, err := list(ctx, m.probe, name)
	if strings.Contains(stderr, notFoundMarker) {
		return relay.Sync{}, false, nil
	}
	if err != nil {
		return relay.Sync{}, false, err
	}
	for _, s := range sessions {
		if s.Name == name {
			return s.sync(), true, nil
		}
	}
	// A listing of the name always holds that session; one that does not is
	// no proof of absence.
	return relay.Sync{}, false, fmt.Errorf("mutagen sync list %s: the session is not in its output", name)
}

// List reads the sessions that carry label.
func (m syncs) List(ctx context.Context, label relay.Label) ([]relay.Sync, error) {
	sessions, _, err := list(ctx, m.probe, "--label-selector", label.String())
	if err != nil {
		return nil, err
	}
	found := make([]relay.Sync, len(sessions))
	for i, s := range sessions {
		found[i] = s.sync()
	}
	return found, nil
}

// Create makes both roots and the Mutagen session between them. Mutagen
// creates a sync root but not its parents, and a root with an absent parent
// stalls the sync.
func (m syncs) Create(ctx context.Context, name string, roots relay.Roots, labels []relay.Label) error {
	// Through openssh's ssh, which quotes the path for the remote's shell: ssh
	// joins its arguments for that shell to parse again.
	if err := run(ctx, openssh.NewSSH(m.exec, roots.Host), shell.WithArgs("mkdir", "-p", "--", roots.Remote)); err != nil {
		return err
	}
	if err := run(ctx, m.exec, shell.WithArgs("mkdir", "-p", "--", roots.Local)); err != nil {
		return err
	}
	opts := []shell.CommandOption{shell.WithArgs("mutagen", "sync", "create", "--name", name)}
	for _, l := range labels {
		opts = append(opts, shell.WithArgs("--label", l.String()))
	}
	opts = append(opts, shell.WithArgs("--mode", "two-way-safe", roots.Local, endpointOf(roots)))
	return m.mutagen(ctx, opts...)
}

func (m syncs) Resume(ctx context.Context, name string) error { return m.verb(ctx, "resume", name) }
func (m syncs) Pause(ctx context.Context, name string) error  { return m.verb(ctx, "pause", name) }
func (m syncs) Flush(ctx context.Context, name string) error  { return m.verb(ctx, "flush", name) }
func (m syncs) Terminate(ctx context.Context, name string) error {
	return m.verb(ctx, "terminate", name)
}

// Watch runs `mutagen sync monitor`, which ends with an error once the
// session it locked on to is no longer listed or its daemon cannot be
// reached; given a --template it watches a selection instead and never ends
// on its own, so none is given. Its status lines are of no use here and are
// dropped. The watch runs on exec: a dry run made no session to watch, and
// plans the watch instead, which ends at once.
func (m syncs) Watch(ctx context.Context, name string) error {
	return run(ctx, m.exec, shell.WithArgs("mutagen", "sync", "monitor", name))
}

func (m syncs) verb(ctx context.Context, verb, name string) error {
	return m.mutagen(ctx, shell.WithArgs("mutagen", "sync", verb, name))
}

// run runs one command to its end, its stdout dropped and its stderr kept
// for its error. It reads no input: this process's stdin belongs to what
// Hermod attaches, and an ssh would otherwise consume it.
func run(ctx context.Context, ex shell.Executor, opts ...shell.CommandOption) error {
	var stderr string
	cmd, err := shell.Run(ctx, ex, append(opts, shell.WithStderrDecode(serder.Strings, &stderr))...)
	return failed(cmd, stderr, err)
}

// mutagen runs a Mutagen command that changes a state, as run does, and
// hands what it prints to the output too.
func (m syncs) mutagen(ctx context.Context, opts ...shell.CommandOption) error {
	if m.output == nil {
		return run(ctx, m.exec, opts...)
	}
	var stderr bytes.Buffer
	cmd, err := shell.Run(ctx, m.exec, append(opts, shell.WithStdoutWriter(m.output), shell.WithStderrWriter(&stderr, m.output))...)
	return failed(cmd, stderr.String(), err)
}

// failed is a command's error with what it wrote to stderr, nil when it
// succeeded.
func failed(cmd shell.Command, logText string, err error) error {
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(logText); msg != "" {
		return fmt.Errorf("%s: %w: %s", cmd, err, msg)
	}
	return fmt.Errorf("%s: %w", cmd, err)
}

// notFoundMarker is what `mutagen sync list <name>` reports when no session
// matches the name: the positive signal that the relay is Absent, read from
// the output rather than inferred from the exit status.
const notFoundMarker = "unable to locate requested sessions"

// listTemplate has Mutagen print its sessions as one JSON array of its own
// session model; the session type declares the part of it Hermod reads.
const listTemplate = "{{json .}}"

// list runs `mutagen sync list` for selection on probe and reads its
// sessions. What it wrote to stderr is returned beside them for a caller that
// reads a failure's message; output that is not its JSON array is an error,
// not an empty listing.
func list(ctx context.Context, probe shell.Executor, selection ...string) ([]session, string, error) {
	var (
		sessions []session
		stderr   string
	)
	cmd, err := shell.Run(ctx, probe,
		shell.WithArgs("mutagen", "sync", "list"),
		shell.WithArgs(selection...),
		shell.WithArgs("--template", listTemplate),
		shell.WithStdoutDecode(serder.NewJsonDecoder[[]session](), &sessions),
		shell.WithStderrDecode(serder.Strings, &stderr),
	)
	if err := failed(cmd, stderr, err); err != nil {
		return nil, stderr, err
	}
	return sessions, stderr, nil
}

// session is one Mutagen session, the fields of Mutagen's model that Hermod
// reads.
type session struct {
	Name   string            `json:"name"` // "" when it was made with no name
	Alpha  endpoint          `json:"alpha"`
	Beta   endpoint          `json:"beta"`
	Labels map[string]string `json:"labels"` // nil when it has none
	Paused bool              `json:"paused"`
	Status string            `json:"status"`    // what it does, such as "watching"
	Error  string            `json:"lastError"` // "" when it met none
	// Conflicts are the conflicts Mutagen reports in full, and Excluded how
	// many more it counts without reporting them; each is only counted here.
	Conflicts []json.RawMessage `json:"conflicts"`
	Excluded  int               `json:"excludedConflicts"`
}

// endpoint is one end of a Mutagen session, as Mutagen's model splits its
// URL, and whether Mutagen reaches it.
type endpoint struct {
	Protocol  string `json:"protocol"`
	User      string `json:"user"`
	Host      string `json:"host"`
	Port      uint16 `json:"port"`
	Path      string `json:"path"`
	Connected bool   `json:"connected"`
}

const (
	protocolLocal = "local"
	protocolSSH   = "ssh"
)

// host is the part of the end's URL before its path, as Mutagen writes it:
// "" for a local end and `[user@]host[:port]` for an ssh one. Any other
// protocol keeps its scheme, so its end matches no root of Hermod's.
func (e endpoint) host() string {
	switch e.Protocol {
	case protocolLocal:
		return ""
	case protocolSSH:
		h := e.Host
		if e.User != "" {
			h = e.User + "@" + h
		}
		if e.Port != 0 {
			h = fmt.Sprintf("%s:%d", h, e.Port)
		}
		return h
	}
	return e.Protocol + "://" + e.Host
}

// sync is the session as a relay's sync. An alpha end that is not local keeps
// its host in its root, so it matches no local root; a beta end with no host
// matches no relay's remote end.
func (s session) sync() relay.Sync {
	return relay.Sync{Name: s.Name, Roots: s.roots(), Labels: s.Labels, Paused: s.Paused, Health: s.health()}
}

// health is what the session reports of its work.
func (s session) health() relay.Health {
	return relay.Health{
		Status:    s.Status,
		Connected: s.Alpha.Connected && s.Beta.Connected,
		Conflicts: len(s.Conflicts) + s.Excluded,
		Error:     s.Error,
	}
}

func (s session) roots() relay.Roots {
	local := s.Alpha.Path
	if h := s.Alpha.host(); h != "" {
		local = h + ":" + local
	}
	return relay.Roots{Local: local, Host: s.Beta.host(), Remote: s.Beta.Path}
}
