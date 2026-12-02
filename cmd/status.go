package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/zerlok/hermod/internal/adapters/git"
	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/domain/agent"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// statusCmd is the word of the command that shows a workspace.
const statusCmd = "status"

func newStatusCmd(a app) *cobra.Command {
	var (
		dir    string
		asJSON bool
		dryRun bool
	)
	cmd := &cobra.Command{
		Use:   statusCmd + " [REMOTE] [flags]",
		Short: "Show every component of this directory's workspace on a remote",
		Long: "Show every component of this directory's workspace on a remote: its relays, the local\n" +
			"processes that lease them, and its workers on the remote.\n\n" +
			"The workspace is the one an attach from the directory would join. REMOTE is an ~/.ssh/config\n" +
			"host alias, " + envRemote + " when none is given. It only reads, and changes nothing.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				_ = cmd.Usage()
				return errors.New("only one remote host alias may be given")
			}
			return nil
		},
		ValidArgsFunction: sshHostCompletions(a.home),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}
			remote, err := resolveRemote(arg, a.lookupEnv)
			if err != nil {
				_ = cmd.Usage()
				return err
			}
			return a.runStatus(cmd.Context(), statusIntent{remote: remote, dir: dir, json: asJSON, dryRun: dryRun})
		},
	}
	cmd.Flags().StringVarP(&dir, "directory", "C", "", "the directory whose workspace to show (default: the current directory)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the status as JSON")
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "take the run as a dry run, as attach does; status only reads, so it runs the same")
	return cmd
}

// statusIntent is one `status`, as its command line resolved it.
type statusIntent struct {
	remote string
	dir    string // as given; "" is the working directory
	json   bool
	dryRun bool
}

// runStatus reads the workspace of the intent's directory, found as an attach
// from it finds it, and prints it to stdout.
func (a app) runStatus(ctx context.Context, in statusIntent) error {
	l, err := a.readLocal()
	if err != nil {
		return err
	}
	dir := localDir(in.dir, l.cwd, l.home)
	exec := a.local
	if in.dryRun {
		// stdout is the report, which a plan would garble for a script.
		exec = a.dryRun(a.stderr)
	}
	remote, err := a.readRemote(ctx, in.remote, exec, nil)
	if err != nil {
		return err
	}
	var tree workspace.Worktree
	if main, root, ok := git.MainWorktree(ctx, a.local, dir); ok {
		tree = workspace.Worktree{Main: main, Root: root}
	}
	report, err := a.status(ctx, a.remoteClaude(in.remote),
		session.WithRemote(remote),
		session.WithLocal(a.workspaceLocal(l.home)),
		session.WithDir(dir, tree),
	)
	if err != nil {
		return err
	}
	if in.json {
		return writeStatusJSON(a.stdout, report)
	}
	writeStatus(a.stdout, report)
	return nil
}

// writeStatus prints the report for a person to read.
func writeStatus(w io.Writer, r session.Report) {
	in := r.Workspace
	fmt.Fprintf(w, "Workspace %s on %s: %s\n", in.Name, r.Remote, in.State)
	fmt.Fprintf(w, "  %s -> %s:%s\n", in.Root.Local, r.Remote, in.Root.Remote)

	fmt.Fprintf(w, "\nFS relays (%d)\n", len(in.FS))
	for _, f := range in.FS {
		kind := "directory"
		if f.Project {
			kind = "project"
		}
		fmt.Fprintf(w, "  %s  %s  %s\n", f.Name, kind, fsState(f))
		fmt.Fprintf(w, "    %s -> %s\n", f.Roots.Local, f.Roots.Remote)
		writeHolders(w, "leased by", f.Holders)
	}

	hooks := map[int]string{}
	for _, wr := range r.Workers {
		if wr.HookPort != 0 {
			hooks[wr.HookPort] = wr.Key.String()
		}
	}
	fmt.Fprintf(w, "\nNet relays (%d)\n", len(in.Nets))
	for _, n := range in.Nets {
		what := "-R"
		if key, ok := hooks[n.Port]; ok {
			what = "hooks of " + key
		}
		fmt.Fprintf(w, "  port %d  %s\n", n.Port, what)
		writeHolders(w, "leased by", n.Holders)
	}

	fmt.Fprintf(w, "\nWorkers (%d)\n", len(r.Workers))
	for _, wr := range r.Workers {
		origin := "from an unnamed machine"
		if wr.Origin != "" {
			origin = "from " + wr.Origin
		}
		fmt.Fprintf(w, "  %s  %s  %s  %s\n", wr.Key, wr.Kind, wr.State, origin)
		if c := wr.Conversation; c != nil {
			fmt.Fprintf(w, "    conversation %s\n", conversationLine(*c))
		}
		for _, c := range wr.Chats {
			fmt.Fprintf(w, "    chat %s\n", conversationLine(c))
		}
		writeHolders(w, "joined by", wr.Holders)
	}
	if r.Agent != nil {
		fmt.Fprintf(w, "\nThe agent could not say which conversations run: %v\n", r.Agent)
	}
}

// fsState is an FS relay's state with what its sync reports.
func fsState(f workspace.FSRelay) string {
	// A paused sync does nothing, so what it says it does adds nothing.
	var notes []string
	switch {
	case f.Paused:
		notes = append(notes, "paused")
	case !f.Health.Connected:
		notes = append(notes, f.Health.Status, "an end not reached")
	default:
		notes = append(notes, f.Health.Status)
	}
	notes = slices.DeleteFunc(notes, func(s string) bool { return s == "" })
	if n := f.Health.Conflicts; n > 0 {
		notes = append(notes, plural(n, "conflict"))
	}
	if e := f.Health.Error; e != "" {
		notes = append(notes, "last error: "+e)
	}
	if len(notes) == 0 {
		return f.State.String()
	}
	return f.State.String() + " (" + strings.Join(notes, ", ") + ")"
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

// writeHolders prints the processes that hold a relay, one per line.
func writeHolders(w io.Writer, verb string, holders []workspace.Holder) {
	if len(holders) == 0 {
		fmt.Fprintf(w, "    %s no process\n", verb)
		return
	}
	for _, h := range holders {
		fmt.Fprintf(w, "    %s %d: %s\n", verb, h.PID, strings.Join(h.Command, " "))
	}
}

// conversationLine is a conversation as one line: its ID, state and title.
func conversationLine(c agent.Conversation) string {
	line := c.ID + "  " + c.State.String()
	if c.Title != "" {
		line += "  " + strconv.Quote(c.Title)
	}
	return line
}

// The report as JSON, its own model, so a script reads names that change only
// with this command.
type (
	statusJSON struct {
		Remote     string       `json:"remote"`
		Directory  string       `json:"directory"`
		Workspace  string       `json:"workspace"`
		State      string       `json:"state"`
		Root       placeJSON    `json:"root"`
		FSRelays   []fsJSON     `json:"fsRelays"`
		NetRelays  []netJSON    `json:"netRelays"`
		Workers    []workerJSON `json:"workers"`
		AgentError string       `json:"agentError,omitempty"`
	}
	placeJSON struct {
		Local  string `json:"local"`
		Remote string `json:"remote"`
	}
	fsJSON struct {
		Name      string       `json:"name"`
		Project   bool         `json:"project"`
		Ends      placeJSON    `json:"ends"`
		State     string       `json:"state"`
		Paused    bool         `json:"paused"`
		Status    string       `json:"status"`
		Connected bool         `json:"connected"`
		Conflicts int          `json:"conflicts"`
		LastError string       `json:"lastError,omitempty"`
		Holders   []holderJSON `json:"holders"`
	}
	netJSON struct {
		Port    int          `json:"port"`
		HooksOf string       `json:"hooksOf,omitempty"`
		Holders []holderJSON `json:"holders"`
	}
	workerJSON struct {
		Key          string             `json:"key"`
		Kind         string             `json:"kind"`
		State        string             `json:"state"`
		Origin       string             `json:"origin,omitempty"`
		Conversation *conversationJSON  `json:"conversation,omitempty"`
		Chats        []conversationJSON `json:"chats,omitempty"`
		HookPort     int                `json:"hookPort,omitempty"`
		Holders      []holderJSON       `json:"holders"`
	}
	holderJSON struct {
		PID     int      `json:"pid"`
		Command []string `json:"command"`
	}
	conversationJSON struct {
		ID      string     `json:"id"`
		State   string     `json:"state"`
		Title   string     `json:"title,omitempty"`
		Updated *time.Time `json:"updated,omitempty"`
	}
)

func writeStatusJSON(w io.Writer, r session.Report) error {
	in := r.Workspace
	out := statusJSON{
		Remote: r.Remote, Directory: r.Dir, Workspace: in.Name, State: in.State.String(),
		Root:     placeJSON{Local: in.Root.Local, Remote: in.Root.Remote},
		FSRelays: []fsJSON{}, NetRelays: []netJSON{}, Workers: []workerJSON{},
	}
	if r.Agent != nil {
		out.AgentError = r.Agent.Error()
	}
	hooks := map[int]string{}
	for _, wr := range r.Workers {
		wj := workerJSON{
			Key: wr.Key.String(), Kind: wr.Kind.String(), State: wr.State.String(), Origin: wr.Origin,
			HookPort: wr.HookPort, Holders: holdersJSON(wr.Holders),
		}
		if c := wr.Conversation; c != nil {
			cj := toConversationJSON(*c)
			wj.Conversation = &cj
		}
		for _, c := range wr.Chats {
			wj.Chats = append(wj.Chats, toConversationJSON(c))
		}
		if wr.HookPort != 0 {
			hooks[wr.HookPort] = wj.Key
		}
		out.Workers = append(out.Workers, wj)
	}
	for _, f := range in.FS {
		out.FSRelays = append(out.FSRelays, fsJSON{
			Name: f.Name, Project: f.Project,
			Ends:  placeJSON{Local: f.Roots.Local, Remote: f.Roots.Remote},
			State: f.State.String(), Paused: f.Paused,
			Status: f.Health.Status, Connected: f.Health.Connected, Conflicts: f.Health.Conflicts, LastError: f.Health.Error,
			Holders: holdersJSON(f.Holders),
		})
	}
	for _, n := range in.Nets {
		out.NetRelays = append(out.NetRelays, netJSON{Port: n.Port, HooksOf: hooks[n.Port], Holders: holdersJSON(n.Holders)})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func holdersJSON(hs []workspace.Holder) []holderJSON {
	out := make([]holderJSON, 0, len(hs))
	for _, h := range hs {
		out = append(out, holderJSON{PID: h.PID, Command: h.Command})
	}
	return out
}

func toConversationJSON(c agent.Conversation) conversationJSON {
	cj := conversationJSON{ID: c.ID, State: c.State.String(), Title: c.Title}
	if !c.Updated.IsZero() {
		u := c.Updated
		cj.Updated = &u
	}
	return cj
}
