// Package cmd is the process's interface: the only package that reads the
// arguments, the environment, the process's streams and the name it was
// started under, and the one place every variable Hermod reads is named. It
// resolves each value once, an argument winning over its variable, builds
// what a command needs from the other adapters, and hands it into the core.
// It decides nothing from a state.
package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/zerlok/hermod/internal/adapters/air"
	"github.com/zerlok/hermod/internal/adapters/claude"
	"github.com/zerlok/hermod/internal/adapters/logfile"
	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// The variables Hermod reads. An argument always wins over its variable.
const (
	// envRemote is the remote when no REMOTE argument is given.
	envRemote = "HERMOD_REMOTE"
	// envOrigin is the name this machine is given on the remote. Unset, it is
	// the hostname; set to empty, nothing on the remote names the machine.
	envOrigin = "HERMOD_ORIGIN"
	// envRuntimeDir is the XDG base for the relays' lock files.
	envRuntimeDir = "XDG_RUNTIME_DIR"
	// envCacheHome is the XDG base for the logs, and for the lock files where
	// there is no runtime directory; ~/.cache when unset.
	envCacheHome = "XDG_CACHE_HOME"
	// envDataHome is the XDG base for the default stand-in link;
	// ~/.local/share when unset.
	envDataHome = "XDG_DATA_HOME"
	// envPath is where configure looks for the stand-in link.
	envPath = "PATH"
	// envTeardownTimeout is how long a command may take to give up what it
	// holds when --teardown-timeout is not given, as a Go duration.
	envTeardownTimeout = "HERMOD_TEARDOWN_TIMEOUT"
	// envLogDir is the directory of Hermod's own logs; hermod/log under the
	// XDG cache base when unset.
	envLogDir = "HERMOD_LOG_DIR"
	// envLogMaxSize is the size past which a log rotates: bytes, or a number
	// of KiB, MiB or GiB.
	envLogMaxSize = "HERMOD_LOG_MAX_SIZE"
	// envLogKeep is how many rotated files of a log are kept.
	envLogKeep = "HERMOD_LOG_KEEP"
	// envLogLevel is the lowest level a log file records: debug, info, warn
	// or error. debug records every ACP message of `air acp`.
	envLogLevel = "HERMOD_LOG_LEVEL"
)

// teardownTimeoutFlag is the flag every command takes its teardown's deadline
// from.
const teardownTimeoutFlag = "teardown-timeout"

// agentClaude is the one agent the `air` commands serve.
const agentClaude = "claude"

// The words of the `air` commands, which the stand-in's message and Air's entry
// repeat.
const (
	airCmd       = "air"
	acpCmd       = "acp"
	configureCmd = "configure"
)

// chatArgs is the command line that serves Air's chat: Air's entry runs it, and
// the stand-in names it to a program that asks for a conversation.
var chatArgs = []string{airCmd, acpCmd, agentClaude}

// app holds what the commands read of the process and the use cases they
// call, injected so a test runs no command and reads no real environment.
type app struct {
	attach func(context.Context, ...session.AttachOption) error
	run    func(context.Context, ...session.AttachOption) error // a call that runs once
	proxy  func(context.Context, ...proxy.Option) error
	// readFile reads a file of this workstation's that a command's arguments
	// name.
	readFile func(name string) ([]byte, error)
	// newServer builds the agent a chat client is served by.
	newServer func(a claude.Agent, cfg claude.ServerConfig) proxy.Agent
	configure func(air.Request) (air.Result, error)
	// teardown starts the contexts in which a command gives up what its run
	// holds, each bounded by timeout.
	teardown func(timeout time.Duration) workspace.Teardown

	// local runs every command on this workstation; a dry run plans the
	// commands that change a state with dryRun instead.
	local  shell.Executor
	dryRun func(plan io.Writer) shell.Executor

	cwd        func() (string, error)
	home       func() (string, error)
	hostname   func() (string, error)
	lookupEnv  func(key string) (string, bool)
	environ    func() []string
	executable func() (string, error)
	// newClaude builds the Claude that answers through runs.
	newClaude func(runs workspace.Runner) claude.Agent
	// terminal reports whether the caller is on a terminal.
	terminal func() bool
	// openLog opens a session's log for appending, creating it private.
	openLog func(name string) (io.WriteCloser, error)
	// openRotating opens one of Hermod's own logs, rotated by limits.
	openRotating func(path string, limits logfile.Limits) (io.WriteCloser, error)
	// pid is the process's ID, which every line of its log names.
	pid func() int
	// logs is the process's own log, which execute opens.
	logs *logs

	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

// Run runs this process's invocation and returns its exit code. The first
// SIGINT, SIGTERM or SIGHUP ends the command's run, so a session unwinds
// through its detach rather than leaving its relays leased; the detach is
// bounded by the teardown's deadline, and a second SIGINT or SIGTERM ends it
// at once.
//
// SIGHUP is what closing the terminal sends, so the detach runs with no
// terminal: a write to stderr fails with EIO, which costs only that line. The
// ssh that attached the terminal ends with the same hangup, and the detach
// reads which workers remain over connections of its own. A caller that
// started Hermod with SIGHUP ignored, as nohup does, keeps it ignored:
// catching it would undo the caller's choice.
//
// A signal ends an attach by detaching its tmux client, so tmux resets the
// terminal and ssh restores the tty, as a detach from the keyboard does. As a
// last guard, the attributes of a terminal on stdin are put back once the
// command is done, should the join have been cut before ssh restored them.
//
// SIGPIPE is caught too. A caller such as the Agent SDK may stop reading
// Hermod's stdout or stderr before Hermod is done, and Go kills a program that
// writes to a broken pipe on fd 1 or 2 unless it handles the signal; caught,
// the write fails with EPIPE and the run goes on to detach. It is caught rather
// than ignored because an ignored signal stays ignored in the programs Hermod
// starts, and a caught one does not.
func Run() int {
	signals := make(chan os.Signal, 2)
	stops := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		stops = append(stops, syscall.SIGHUP)
	}
	signal.Notify(signals, stops...)
	defer signal.Stop(signals)
	contexts, stop := newShutdown(signals, time.Now)
	defer stop()
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)

	a := app{
		attach: session.Attach, run: session.Run, proxy: proxy.Serve, configure: air.Configure,
		newServer: func(a claude.Agent, cfg claude.ServerConfig) proxy.Agent { return claude.NewServer(a, cfg) },
		teardown:  contexts.teardown,
		local:     shell.NewLocal(), dryRun: shell.NewDryRun,
		cwd: os.Getwd, home: os.UserHomeDir, hostname: os.Hostname,
		lookupEnv: os.LookupEnv, environ: os.Environ, executable: os.Executable,
		newClaude: claudeAgent, readFile: readOnce(os.ReadFile),
		terminal: func() bool { return isTerminal(os.Stdin) && isTerminal(os.Stdout) },
		openLog:  openLog, openRotating: openRotating, pid: os.Getpid,
		stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
	}
	restore := keepTerminal(fileAttrs{os.Stdin})
	err := execute(contexts.run, a, os.Args)
	// Before the error line, which a terminal left raw would print askew.
	restore()
	return exitCode(err, os.Stderr)
}

// readOnce is read with each file's first answer kept for the process. A
// session reads the caller's settings and MCP files more than once, finding
// the client's hook endpoint before the agent's start rewrites them; a file
// such as a pipe gives its bytes to one read only, and one the client rewrites
// in between would name another endpoint, so every read sees the first.
func readOnce(read func(name string) ([]byte, error)) func(name string) ([]byte, error) {
	type answer struct {
		content []byte
		err     error
	}
	var (
		mu      sync.Mutex
		answers = map[string]answer{}
	)
	return func(name string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		got, ok := answers[name]
		if !ok {
			got.content, got.err = read(name)
			answers[name] = got
		}
		// A copy, so a caller that changes its bytes changes no later read's.
		return bytes.Clone(got.content), got.err
	}
}

// execute dispatches on the program name in argv[0]: started under Claude's
// program name, the binary is the stand-in; under any other name it runs
// Hermod's command line. It opens the process's own log first, and records
// in it the command's start and how it ended.
func execute(ctx context.Context, a app, argv []string) (err error) {
	standIn := len(argv) > 0 && filepath.Base(argv[0]) == claude.Program
	// The command line is built again below, once it can hand the commands
	// the log.
	if a.logs, err = a.openLogs(commandName(newRootCmd(a), argv, standIn)); err != nil {
		return err
	}
	defer a.logs.close()
	log := a.logs.general(nil)
	log.Info("started")
	defer func() { logEnd(log, err) }()
	if standIn {
		return a.standIn(ctx, argv[1:])
	}
	cmd := newRootCmd(a)
	cmd.SetIn(a.stdin)
	cmd.SetOut(a.stdout)
	cmd.SetErr(a.stderr)
	if len(argv) > 0 {
		cmd.SetArgs(argv[1:])
	}
	return cmd.ExecuteContext(ctx)
}

// standInCommand is the command the stand-in's lines name.
const standInCommand = "stand-in"

// commandName is the command argv runs, as its lines name it: the subcommand's
// path under hermod, such as "air acp", or the stand-in.
func commandName(root *cobra.Command, argv []string, standIn bool) string {
	if standIn {
		return standInCommand
	}
	var args []string
	if len(argv) > 0 {
		args = argv[1:]
	}
	sub, _, err := root.Find(args)
	if err != nil || sub == root {
		return root.Name()
	}
	return strings.TrimPrefix(sub.CommandPath(), root.Name()+" ")
}

// openLogs opens the process's own log for command, as the environment says.
func (a app) openLogs(command string) (*logs, error) {
	home, _ := a.home()
	cfg, err := resolveLogConfig(home, a.lookupEnv)
	if err != nil {
		return nil, err
	}
	return newLogs(cfg, a.openRotating, a.pid(), command, a.stderr), nil
}

// logEnd records how a command ended: a program run in the caller's place
// passes its own exit code on.
func logEnd(log *slog.Logger, err error) {
	var status session.ExitStatus
	switch {
	case err == nil:
		log.Info("ended")
	case errors.As(err, &status):
		log.Info("ended", slog.Int("exit", int(status)))
	default:
		log.Error("ended", slog.Any("err", err))
	}
}

// exitCode maps a run's error to the process exit code, printing it to
// stderr. A program run in the caller's place passes its own code on, and
// Hermod adds no line: the caller reads that program's output as its own.
func exitCode(err error, stderr io.Writer) int {
	var status session.ExitStatus
	switch {
	case err == nil:
		return 0
	case errors.As(err, &status):
		return int(status)
	default:
		fmt.Fprintln(stderr, "hermod:", err)
		return 1
	}
}

func newRootCmd(a app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hermod",
		Short: "Attach a local client to a workspace on a remote",
		// The core reports its own errors; usage is printed only for argument
		// errors, and Run prints the error line itself.
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.PersistentFlags().Duration(teardownTimeoutFlag, defaultTeardownTimeout,
		"how long to give up what the command holds, from the first SIGINT, SIGTERM or SIGHUP or the start of its teardown ("+envTeardownTimeout+")")
	cmd.AddCommand(newAttachCmd(a), newAirCmd(a))
	return cmd
}

func newAttachCmd(a app) *cobra.Command {
	var (
		name     string
		dir      string
		forwards []string
		dryRun   bool
		strict   bool
	)
	cmd := &cobra.Command{
		Use:   "attach [REMOTE] [flags] [-- COMMAND...]",
		Short: "Attach to a worker running a command in this directory's workspace on a remote",
		Long: "Attach to a worker running a command in this directory's workspace on a remote.\n\n" +
			"REMOTE is an ~/.ssh/config host alias, " + envRemote + " when none is given. The worker runs\n" +
			"the command after --, else the remote user's login shell.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if numPositional(cmd, args) > 1 {
				_ = cmd.Usage()
				return errors.New("only one remote host alias may be given")
			}
			return nil
		},
		ValidArgsFunction: sshHostCompletions(a.home),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg, passthrough := splitDash(cmd, args)
			remote, err := resolveRemote(arg, a.lookupEnv)
			if err != nil {
				_ = cmd.Usage()
				return err
			}
			fwds, err := parseForwards(forwards)
			if err != nil {
				_ = cmd.Usage()
				return err
			}
			timeout, err := teardownTimeout(cmd, a.lookupEnv)
			if err != nil {
				return err
			}
			return a.runAttach(cmd.Context(), attachIntent{
				remote:   remote,
				dir:      dir,
				name:     name,
				args:     resolveCommand(passthrough),
				forwards: fwds,
				dryRun:   dryRun,
				strict:   strict,
				teardown: timeout,
			}, attachOutput{plan: a.stdout, logs: a.stderr})
		},
	}
	cmd.Flags().StringVarP(&name, "session", "s", "", "the worker's name, for a command that is no agent's conversation (default: the directory's slug)")
	cmd.Flags().StringVarP(&dir, "directory", "C", "", "the directory to work in (default: the current directory)")
	cmd.Flags().StringArrayVarP(&forwards, "relay", "R", nil, "relay calls to REMOTE_PORT on the remote to LOCAL_PORT on this machine's loopback, as REMOTE_PORT:LOCAL_PORT; repeatable")
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the commands that would change a state, and run none of them")
	cmd.Flags().BoolVar(&strict, "strict", false, "fail before joining the worker on a warning, such as a relay that could not be set up, rather than run without it")
	return cmd
}

func newAirCmd(a app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   airCmd,
		Short: "Serve a remote's agent to JetBrains Air",
		RunE: func(cmd *cobra.Command, args []string) error {
			_ = cmd.Usage()
			if len(args) > 0 {
				return fmt.Errorf("unknown command %q for %q", args[0], cmd.CommandPath())
			}
			return errors.New("name a subcommand: " + configureCmd + " or " + acpCmd)
		},
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newConfigureCmd(a), newACPCmd(a))
	return cmd
}

// agentArgs checks the arguments of an `air` subcommand: the agent, then at
// most one remote.
func agentArgs(cmd *cobra.Command, args []string) error {
	switch {
	case len(args) == 0:
		_ = cmd.Usage()
		return errors.New("name the agent: " + agentClaude)
	case args[0] != agentClaude:
		return fmt.Errorf("unknown agent %q: only %s is supported", args[0], agentClaude)
	case len(args) > 2:
		_ = cmd.Usage()
		return errors.New("only one remote host alias may be given")
	}
	return nil
}

// agentCompletions completes an `air` subcommand's agent, then its remote.
func agentCompletions(a app) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return []string{agentClaude}, cobra.ShellCompDirectiveNoFileComp
		}
		return sshHostCompletions(a.home)(cmd, args[1:], toComplete)
	}
}

// agentRemote resolves an `air` subcommand's remote: the argument after the
// agent, else the environment.
func agentRemote(cmd *cobra.Command, args []string, lookupEnv func(string) (string, bool)) (string, error) {
	arg := ""
	if len(args) > 1 {
		arg = args[1]
	}
	remote, err := resolveRemote(arg, lookupEnv)
	if err != nil {
		_ = cmd.Usage()
	}
	return remote, err
}

func newACPCmd(a app) *cobra.Command {
	return &cobra.Command{
		Use:   acpCmd + " " + agentClaude + " [REMOTE]",
		Short: "Serve Air's chats of every project from their workspaces on a remote",
		Long: "Serve Air's chats of every project from their workspaces on a remote.\n\n" +
			"This is what the entry `" + airCmd + " " + configureCmd + "` writes runs: it speaks ACP with Air on stdin and stdout,\n" +
			"and routes each chat to the adapter of its project's workspace. REMOTE is an ~/.ssh/config\n" +
			"host alias, " + envRemote + " when none is given.",
		SilenceUsage:      true,
		SilenceErrors:     true,
		Args:              agentArgs,
		ValidArgsFunction: agentCompletions(a),
		RunE: func(cmd *cobra.Command, args []string) error {
			remote, err := agentRemote(cmd, args, a.lookupEnv)
			if err != nil {
				return err
			}
			timeout, err := teardownTimeout(cmd, a.lookupEnv)
			if err != nil {
				return err
			}
			return a.runProxy(cmd.Context(), remote, timeout)
		},
	}
}

func newConfigureCmd(a app) *cobra.Command {
	var (
		name, origin string
		dryRun       bool
	)
	cmd := &cobra.Command{
		Use:   configureCmd + " " + agentClaude + " [REMOTE] [flags]",
		Short: "Make a remote an agent in Air's chat, and print what Air's terminal mode needs",
		Long: "Make a remote an agent in Air's chat, and print what Air's terminal mode needs.\n\n" +
			"Merges one entry into Air's acp.json, keeping every other entry. REMOTE is an ~/.ssh/config\n" +
			"host alias, " + envRemote + " when none is given.",
		SilenceUsage:      true,
		SilenceErrors:     true,
		Args:              agentArgs,
		ValidArgsFunction: agentCompletions(a),
		RunE: func(cmd *cobra.Command, args []string) error {
			remote, err := agentRemote(cmd, args, a.lookupEnv)
			if err != nil {
				return err
			}
			return a.runConfigure(configureIntent{
				remote: remote,
				name:   name,
				origin: resolveEntryOrigin(cmd.Flags().Changed("origin"), origin, a.lookupEnv),
				dryRun: dryRun,
			}, a.stdout)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "the agent's name in Air (default: Claude (<remote>))")
	cmd.Flags().StringVar(&origin, "origin", "", "the name the entry's chats give this machine on the remote ("+envOrigin+"); empty names none")
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the entry without changing anything")
	return cmd
}

// numPositional counts the arguments before a `--` separator; without one,
// all are positional.
func numPositional(cmd *cobra.Command, args []string) int {
	if n := cmd.ArgsLenAtDash(); n >= 0 {
		return n
	}
	return len(args)
}

// splitDash separates the optional remote alias from the command that
// follows `--`, kept word for word.
func splitDash(cmd *cobra.Command, args []string) (remote string, passthrough []string) {
	n := numPositional(cmd, args)
	if n > 0 {
		remote = args[0]
	}
	return remote, args[n:]
}
