package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zerlok/hermod/internal/adapters/acp"
	"github.com/zerlok/hermod/internal/adapters/air"
	"github.com/zerlok/hermod/internal/adapters/claude"
	"github.com/zerlok/hermod/internal/adapters/git"
	"github.com/zerlok/hermod/internal/adapters/mutagen"
	"github.com/zerlok/hermod/internal/adapters/openssh"
	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/tmux"
	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// attachIntent is one attach, as its command line resolved it.
type attachIntent struct {
	remote   string
	dir      string // as given; "" is the working directory
	name     string // the worker's name; "" is the directory's slug
	args     []string
	forwards []session.Forward
	dryRun   bool
	strict   bool          // fail on a warning rather than run without what it is about
	teardown time.Duration // bounds the detach
	once     bool          // a call that ends by itself: run once, with no worker and no relay
}

// local is what a command reads of this workstation, resolved once.
type local struct {
	cwd  string
	home string
}

func (a app) readLocal() (local, error) {
	cwd, err := a.cwd()
	if err != nil {
		return local{}, fmt.Errorf("resolve the working directory: %w", err)
	}
	home, err := a.home()
	if err != nil || !filepath.IsAbs(home) {
		return local{}, errors.New("resolve the home directory, which the workspaces are placed by")
	}
	return local{cwd: cwd, home: home}, nil
}

// attachOutput is where an attach writes Hermod's own output.
type attachOutput struct {
	plan io.Writer // a dry run's plan
	logs io.Writer // Hermod's log lines
	// setup also gets what the Mutagen commands that change a state print;
	// nil keeps it only for a failure's message.
	setup io.Writer
}

// runAttach builds the session's request and runs it, writing Hermod's own
// output to out: attached, or run once when the intent says so. The request
// is that of a long-running process, with more after it, such as those of the
// command line of an agent the stand-in runs.
func (a app) runAttach(ctx context.Context, in attachIntent, out attachOutput, more ...session.AttachOption) error {
	l, err := a.readLocal()
	if err != nil {
		return err
	}
	dir := localDir(in.dir, l.cwd, l.home)
	name := in.name
	if name == "" {
		name = workerName(dir, l.home)
	}
	exec, setup := a.local, out.setup
	if in.dryRun {
		exec, setup = a.dryRun(out.plan), nil
	}
	remote, err := a.readRemote(ctx, in.remote, exec, setup)
	if err != nil {
		return err
	}
	identity := git.Read(ctx, a.local, dir)
	var tree workspace.Worktree
	if main, root, ok := git.MainWorktree(ctx, a.local, dir); ok {
		tree = workspace.Worktree{Main: main, Root: root}
	}
	start := a.attach
	if in.once {
		start = a.run
	}
	return start(ctx, append([]session.AttachOption{
		session.WithRemote(remote),
		session.WithLocal(a.workspaceLocal(l.home)),
		session.WithDir(dir, tree),
		session.WithHookClient(air.IsHook),
		session.WithArgs(in.args...),
		session.WithName(name),
		session.WithForwards(in.forwards...),
		session.WithEnv(envs.Parse(a.environ())),
		session.WithReadFile(a.readFile),
		session.WithIdentity(session.Identity{Name: identity.Name, Email: identity.Email}),
		session.WithStreams(workspace.Streams{In: a.stdin, Out: a.stdout, Err: a.stderr}),
		session.WithTeardown(a.teardown(in.teardown)),
		session.WithStrict(in.strict),
		session.WithLog(a.logs.general(out.logs)),
		session.WithProjectLog(a.logs.project(out.logs)),
	}, more...)...)
}

// runProxy proxies Air's one ACP connection, on stdin and stdout, to Claude on
// the remote. stdout is the connection, so Hermod's own lines go to stderr.
// Each detach is bounded by teardown.
func (a app) runProxy(ctx context.Context, host string, teardown time.Duration) error {
	l, err := a.readLocal()
	if err != nil {
		return err
	}
	remote, err := a.readRemote(ctx, host, a.local, nil)
	if err != nil {
		return err
	}
	logger := a.logs.general(a.stderr)
	tearDown := a.teardown(teardown)
	registry := acp.Standard()
	air.Register(registry)
	server := a.newServer(a.remoteClaude(host), claude.ServerConfig{
		ACP: registry,
		Attach: []session.AttachOption{
			session.WithRemote(remote),
			session.WithLocal(a.workspaceLocal(l.home)),
			session.WithEnv(envs.Parse(a.environ())),
			session.WithTeardown(tearDown),
			session.WithLog(logger),
			session.WithProjectLog(a.logs.project(a.stderr)),
		},
		Identity: func(ctx context.Context, dir string) session.Identity {
			id := git.Read(ctx, a.local, dir)
			return session.Identity{Name: id.Name, Email: id.Email}
		},
		MainWorktree: func(ctx context.Context, dir string) (string, string, bool) {
			return git.MainWorktree(ctx, a.local, dir)
		},
		Errors: a.adapterLog(l.home),
		Log:    logger,
	})
	client := acp.NewConn(ctx, a.stdin, a.stdout, registry, acp.Client, logger)
	err = a.proxy(ctx,
		proxy.WithClient(client.Channel()),
		proxy.WithAgent(server),
		proxy.WithLog(logger),
	)
	// What was answered last is still written, within the teardown: a client
	// that stopped reading must not keep the process.
	td, cancel := tearDown()
	defer cancel()
	select {
	case <-client.Done():
	case <-td.Done():
	}
	return err
}

// adapterLog opens the log of an adapter's stderr, by the adapter's key, as
// the stand-in's session is logged by its worker: the process's stderr is
// Air's, and serves every adapter at once.
func (a app) adapterLog(home string) func(key workspace.Key) (io.WriteCloser, error) {
	return func(key workspace.Key) (io.WriteCloser, error) {
		f, err := a.openLog(filepath.Join(logDir(home, a.lookupEnv), key.String()+".log"))
		if err != nil {
			return nil, err
		}
		return stampedLog{timestamped: &timestamped{w: f}, Closer: f}, nil
	}
}

// configureIntent is one `air configure`, as its command line resolved it.
type configureIntent struct {
	remote string
	name   string
	origin *string // HERMOD_ORIGIN for the entry; nil writes none
	dryRun bool
}

// runConfigure registers the remote with Air and prints what terminal mode
// needs besides, which Air keeps in its own settings and environment.
func (a app) runConfigure(in configureIntent, out io.Writer) error {
	home, err := a.home()
	if err != nil || !filepath.IsAbs(home) {
		return errors.New("resolve the home directory, where Air keeps acp.json")
	}
	hermod, err := a.executable()
	if err != nil {
		return fmt.Errorf("resolve the hermod binary: %w", err)
	}
	var entryEnv envs.Vars
	if in.origin != nil {
		entryEnv = envs.New(envs.VarPlain(envOrigin, *in.origin))
	}
	var searchPath []string
	if p, _ := a.lookupEnv(envPath); p != "" {
		searchPath = filepath.SplitList(p)
	}
	res, err := a.configure(air.Request{
		Home:           home,
		DataHome:       xdgHome(envDataHome, filepath.Join(".local", "share"), home, a.lookupEnv),
		Remote:         in.remote,
		Name:           in.name,
		Hermod:         hermod,
		ChatArgs:       slices.Clone(chatArgs),
		StandInName:    claude.Program,
		Env:            entryEnv,
		SearchPath:     searchPath,
		DryRun:         in.dryRun,
		RemoteVariable: envRemote,
	})
	if err != nil {
		return err
	}
	if in.dryRun {
		doc, err := res.Entry.JSON()
		if err != nil {
			return fmt.Errorf("encode the Air entry: %w", err)
		}
		fmt.Fprintf(out, "Dry run: %s is left as it is. The entry:\n%s", air.ACPPath(home), doc)
	} else {
		a.logs.general(nil).Info(fmt.Sprintf("wrote the Air agent %q to %s", res.Entry.Name(), air.ACPPath(home)))
		fmt.Fprintf(out, "Air agent %q written to %s\n", res.Entry.Name(), air.ACPPath(home))
	}
	standIn := res.StandIn
	if standIn == "" {
		standIn = "(none found: `make install` creates it)"
	}
	fmt.Fprintf(out, "\nFor Air's terminal mode, enter this as Air's Claude executable:\n  %s\n"+
		"and put this line in the environment Air starts with:\n", standIn)
	for v := range res.Env.Items() {
		fmt.Fprintf(out, "  %s\n", v)
	}
	return nil
}

// remoteReader runs the commands that read the remote host's state, under the
// remote user's login shell, where a profile sets the home and puts Claude on
// PATH. They only read, so they run in a dry run too; the remote's commands
// that change a state run on the executor the command line chose.
func (a app) remoteReader(host string) shell.Executor {
	return openssh.NewLogin(openssh.NewSSH(a.local, host))
}

// claudeAgent builds Claude answering through runs.
func claudeAgent(runs workspace.Runner) claude.Agent { return claude.New(claude.Config{Runner: runs}) }

// remoteClaude is Claude answering for the remote host, asked under the remote
// user's login shell. It only reads, or runs the adapter that serves no
// project, so it runs in a dry run too.
func (a app) remoteClaude(host string) claude.Agent {
	return a.newClaude(openssh.New(a.local, a.local, host))
}

// localClaude is Claude answering for this workstation.
func (a app) localClaude() claude.Agent { return a.newClaude(shell.NewHost(a.local)) }

// workspaceLocal is this workstation as a workspace needs it.
func (a app) workspaceLocal(home string) workspace.Local {
	return workspace.Local{
		Home:   home,
		Locks:  lockDir(home, a.lookupEnv),
		Origin: resolveOrigin(a.lookupEnv, a.hostname),
	}
}

// remoteHome prints the remote user's home.
const remoteHome = `printf '%s\n' "$HOME"`

// readRemote reads the remote user's home through the remote's reader. The
// remote's commands that change a state run on exec, and what Mutagen prints
// as it changes the FS relays goes to setup as well when it is not nil.
func (a app) readRemote(ctx context.Context, host string, exec shell.Executor, setup io.Writer) (workspace.Remote, error) {
	var lines []string
	var stderr string
	_, err := shell.Run(ctx, a.remoteReader(host),
		shell.WithArgs("sh", "-c", remoteHome),
		shell.WithStdoutStrings(&lines),
		shell.WithStderrDecode(serder.Strings, &stderr))
	if err != nil {
		if detail := strings.TrimSpace(stderr); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		return workspace.Remote{}, fmt.Errorf("read the home on %s: %w", host, err)
	}
	// A login profile may print lines of its own first, so the answer is the
	// last line.
	var home string
	if len(lines) > 0 {
		home = lines[len(lines)-1]
	}
	if !path.IsAbs(home) {
		return workspace.Remote{}, fmt.Errorf("read the home on %s: unexpected answer %q", host, lines)
	}
	ssh := openssh.New(exec, a.local, host)
	return workspace.Remote{
		Host: host, Home: home,
		Workers:  tmux.New(exec, a.local, host),
		Syncs:    mutagen.New(exec, a.local, setup),
		Forwards: ssh,
		Runner:   ssh,
	}, nil
}
