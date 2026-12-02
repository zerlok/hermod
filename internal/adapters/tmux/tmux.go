// Package tmux runs workers on the remote as tmux sessions, reached over ssh:
// it is the worker.Remote of a remote with tmux. Every program it runs there
// is a script embedded here, so nothing of Hermod's is installed on the
// remote: write.sh, stream.sh and keep.sh start a worker, pane.sh is its
// session's process, and act.sh lists, closes, removes and joins one. Each
// takes its inputs as arguments, the tmux commands among them, and runs as it
// reads in the repository.
package tmux

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zerlok/hermod/internal/adapters/openssh"
	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/core/domain/worker"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

var (
	//go:embed write.sh
	writeScript []byte
	//go:embed stream.sh
	streamScript []byte
	//go:embed keep.sh
	keepScript []byte
	//go:embed pane.sh
	paneScript []byte
	//go:embed act.sh
	actScript []byte
)

// New is the tmux of the remote host, reached over ssh: exec runs what
// changes the remote, so a dry run prints it, and read what only reads a
// state, which always runs.
func New(exec, read shell.Executor, host string) worker.Remote {
	return remote{
		exec: openssh.NewSSH(exec, host),
		read: openssh.NewSSH(read, host),
		join: func(tty bool) shell.Executor {
			// A join carries its own connection: one multiplexed over a shared
			// master would outlive the join, and a terminal needs its pty.
			opts := []openssh.SSHOption{openssh.WithoutSharedMaster()}
			if tty {
				opts = append(opts, openssh.WithTty())
			}
			return openssh.NewSSH(exec, host, opts...)
		},
	}
}

// remote is the remote's tmux: exec and read run a command there, and join is
// where a worker's stdio is joined, on a tty or not.
type remote struct {
	exec shell.Executor
	read shell.Executor
	join func(tty bool) shell.Executor
}

// The worker's directory holds these besides its caller's files, each one of
// worker.Reserved.
const (
	envFile = "env"     // the variables, sourced by the process
	pidFile = "pid"     // a line stream's process ID, waited on by a close
	fifo    = "in.fifo" // a line stream's stdin
	outLog  = "out.log" // a line stream's stdout
	errLog  = "err.log" // a line stream's stderr

	// posSuffix names, after a log's name, the file where its reader records
	// how far it delivered, so the next attach resumes there.
	posSuffix = ".pos"
)

// The exit statuses the scripts end with, apart from ssh's 255 and tmux's 1.
// Each script is given them as arguments.
const (
	refusedStatus = 3 // the state refuses the operation, or there is nothing to join
	lingersStatus = 4 // a closed process outlived the wait
	readFailed    = 5 // tmux could not tell which sessions exist
)

// socketTables is where Linux lists the remote's TCP sockets, which FreePort
// reads for the ports in use.
const socketTables = "/proc/net"

// listEnd is the line act.sh's list ends a complete listing with.
const listEnd = "end\n"

// option is the tmux user option a tag is kept as: tmux names a user's own
// options with a leading '@'.
func option(t worker.Tag) string { return "@" + t.Name() }

// sessionOf is the tmux session of key.
func sessionOf(key worker.Key) session { return newSession(key.String()) }

// staging is a new directory name, relative to the remote user's home, for
// one start of key to write its files into. Its leading '.' keeps it apart
// from every key, and its random part from every other start's.
func staging(key worker.Key) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("tmux: name a staging directory: %w", err)
	}
	return path.Join(worker.DirsUnderHome, "."+key.String()+"."+hex.EncodeToString(b)), nil
}

// act is the command that runs one operation of act.sh. Its text is an
// argument, not stdin, since attaching and feeding the FIFO take the caller's
// stdin.
func act(op string, args ...string) shell.Command {
	return shell.Command{Args: append([]string{
		"sh", "-c", string(actScript), "act",
		strconv.Itoa(refusedStatus), strconv.Itoa(lingersStatus), strconv.Itoa(readFailed), strconv.Itoa(absentStatus), op,
	}, args...)}
}

// Start writes the worker's directory and starts spec's process in it. The
// directory, mode 0700, gets the variables and the files over ssh stdin, so no
// secret is on a command line; every other setup command runs with an empty
// stdin, which leaves the remote's stdin to the process.
//
// The files are written into a staging directory of this start's own, which
// replaces the worker's directory only once tmux made this start's session:
// another start that read Absent at the same moment cannot touch them, and no
// file of an earlier start is left beside them.
func (r remote) Start(ctx context.Context, spec worker.Spec) (worker.Worker, error) {
	if err := spec.Check(); err != nil {
		return nil, err
	}
	w := r.of(spec.Key)
	switch state, err := w.state(ctx); {
	case err != nil:
		return nil, err
	case state != worker.Absent:
		return nil, fmt.Errorf("start %s, %s: %w", spec.Key, state, worker.ErrPresent)
	}
	staging, err := staging(spec.Key)
	if err != nil {
		return nil, err
	}
	if err := w.writeDir(ctx, staging, spec); err != nil {
		return nil, err
	}
	if spec.Form == worker.LineStream {
		if err := w.exec(ctx, "make the line stream of", script(streamScript, staging, fifo, outLog, errLog)); err != nil {
			return nil, err
		}
	}
	s := sessionOf(spec.Key)
	options := make([]sessionOption, len(spec.Tags))
	for i, t := range spec.Tags {
		options[i] = sessionOption{Name: option(t), Value: t.Value()}
	}
	pane := append([]string{
		"sh", "-c", string(paneScript), "pane",
		spec.Key.UnderHome(), staging, spec.Process.Dir, worker.EnvDir, pidFile, envFile,
		spec.Form.String(), fifo, outLog, errLog, shell.JoinArgs(s.keepFailedPane()),
	}, spec.Process.Args...)
	made, err := handed(ctx, func(in shell.Executor) shell.Executor {
		return openssh.NewLogin(newWrapper(in, spec.Key.String(), detached(), withSessionOptions(options...)))
	}, pane)
	if err != nil {
		return nil, fmt.Errorf("start worker %s: %w", spec.Key, err)
	}
	keep := append([]string{spec.Key.UnderHome(), staging, strconv.Itoa(refusedStatus), shell.JoinArgs(s.has())}, made...)
	err = w.exec(ctx, "start", script(keepScript, keep...))
	if refused(err) {
		return nil, fmt.Errorf("start %s: %w", spec.Key, worker.ErrPresent)
	}
	if err != nil {
		return nil, err
	}
	return w, nil
}

// handed is args as the executors wrap makes hand them inward, run nowhere,
// for a script on the remote that decides whether to run them.
func handed(ctx context.Context, wrap func(shell.Executor) shell.Executor, args []string) ([]string, error) {
	var c capture
	if err := wrap(&c).Exec(ctx, shell.Command{Args: args}).Wait(); err != nil {
		return nil, err
	}
	return c.args, nil
}

// capture is an executor that records the arguments of the command it is
// handed and runs nothing.
type capture struct{ args []string }

func (c *capture) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	c.args = cmd.Args
	return shell.NewExecError(ctx, cmd, nil)
}

// envDocument renders the variables as the lines the process sources, each
// value revealed and quoted for the shell that sources them.
func envDocument(vars envs.Vars) []byte {
	var b bytes.Buffer
	render := func(v envs.Value) string {
		return shell.QuoteWord(v.Reveal())
	}
	for v := range vars.Items() {
		b.WriteString("export ")
		b.WriteString(v.Render(render))
		b.WriteString("\n")
	}
	return b.Bytes()
}

// complete is a listing without the line that ends it; ok is false when out
// lacks that line, as a listing cut short does.
func complete(out string) (sessions string, ok bool) {
	if out == listEnd {
		return "", true
	}
	sessions, ok = strings.CutSuffix(out, "\n"+listEnd)
	if !ok {
		return "", false
	}
	return sessions + "\n", true
}

// list reads every tmux session on the remote with the values of the options
// named.
func (r remote) list(ctx context.Context, options ...string) ([]listed, error) {
	l, err := newListing(options...)
	if err != nil {
		return nil, err
	}
	out, err := shell.RunText(ctx, r.read, act("list", shell.JoinArgs(l.command())))
	if err != nil {
		return nil, fmt.Errorf("list tmux sessions: %w%s", err, detail(out))
	}
	sessions, ended := complete(out.Stdout)
	if !ended {
		return nil, errors.New("list tmux sessions: incomplete output")
	}
	found, err := l.parse(sessions)
	if err != nil {
		return nil, fmt.Errorf("list tmux sessions: %w", err)
	}
	return found, nil
}

// stateOf is the state of a session a listing found.
func stateOf(s listed) worker.State {
	if s.Dead {
		return worker.Exited
	}
	return worker.Running
}

// List reads the workers on the remote that carry tag, in tmux's order, with
// the tags named in read, in one listing. A session whose name is no key is
// not a worker and is left out; tmux prints an option a session lacks as
// empty, and a tag is never empty, so an empty one is a tag it lacks.
func (r remote) List(ctx context.Context, tag worker.Tag, read ...string) ([]worker.Listed, error) {
	if tag.IsZero() {
		return nil, errors.New("worker: list needs a tag")
	}
	options := []string{option(tag)}
	for _, name := range read {
		options = append(options, "@"+name)
	}
	sessions, err := r.list(ctx, options...)
	if err != nil {
		return nil, err
	}
	var found []worker.Listed
	for _, s := range sessions {
		if s.Options[option(tag)] != tag.Value() {
			continue
		}
		key, err := worker.NewKey(s.Name)
		if err != nil {
			continue
		}
		tags := map[string]string{}
		for _, name := range read {
			if v := s.Options["@"+name]; v != "" {
				tags[name] = v
			}
		}
		found = append(found, worker.Listed{Worker: r.of(key), State: stateOf(s), Tags: tags})
	}
	return found, nil
}

// Of is the worker under key; it runs nothing.
func (r remote) Of(key worker.Key) worker.Worker { return r.of(key) }

func (r remote) of(key worker.Key) tmuxWorker { return tmuxWorker{r: r, key: key} }

// FreePort picks the first free port of candidates in one read of the remote.
func (r remote) FreePort(ctx context.Context, record string, candidates []int) (int, error) {
	if err := worker.CheckFileName(record); err != nil {
		return 0, err
	}
	args := []string{worker.DirsUnderHome, record, socketTables}
	for _, p := range candidates {
		args = append(args, strconv.Itoa(p))
	}
	out, err := shell.RunText(ctx, r.read, act("port", args...))
	if refused(err) {
		return 0, worker.ErrNoPort
	}
	if err != nil {
		return 0, fmt.Errorf("pick a port: %w%s", err, detail(out))
	}
	port, err := strconv.Atoi(strings.TrimSpace(out.Stdout))
	if err != nil || !slices.Contains(candidates, port) {
		return 0, fmt.Errorf("pick a port: unreadable answer %q", out.Stdout)
	}
	return port, nil
}

// state reads the worker's state from tmux's listing.
func (w tmuxWorker) state(ctx context.Context) (worker.State, error) {
	sessions, err := w.r.list(ctx)
	if err != nil {
		return worker.Absent, err
	}
	for _, s := range sessions {
		if s.Name == w.key.String() {
			return stateOf(s), nil
		}
	}
	return worker.Absent, nil
}

// tmuxWorker is one worker's tmux session.
type tmuxWorker struct {
	r   remote
	key worker.Key
}

func (w tmuxWorker) Key() worker.Key { return w.key }

// writeDir writes the variables and spec's files into staging, each name
// followed by its length in the arguments and the contents one after another
// on stdin.
func (w tmuxWorker) writeDir(ctx context.Context, staging string, spec worker.Spec) error {
	files := append([]worker.File{{Name: envFile, Content: envDocument(spec.Process.Vars)}}, spec.Files...)
	opts := []shell.CommandOption{shell.WithArgs("sh", "-c", string(writeScript), "write", staging)}
	var contents []byte
	for _, f := range files {
		opts = append(opts, shell.WithArgs(f.Name, strconv.Itoa(len(f.Content))))
		contents = append(contents, f.Content...)
	}
	opts = append(opts, shell.WithStdinEncoder(serder.Bytes, contents))
	return w.exec(ctx, "write the directory of", shell.NewCommand(opts...))
}

// Look reads the state and the files in one call on the remote. The files may
// hold a secret, so they travel on the command's output and print masked.
func (w tmuxWorker) Look(ctx context.Context, files ...string) (worker.Look, error) {
	for _, name := range files {
		if err := worker.CheckFileName(name); err != nil {
			return worker.Look{}, err
		}
	}
	args := []string{shell.JoinArgs(sessionOf(w.key).paneDead()), w.key.UnderHome()}
	out, err := shell.RunText(ctx, w.r.read, act("look", append(args, files...)...))
	if err != nil {
		return worker.Look{}, fmt.Errorf("look at worker %s: %w%s", w.key, err, detail(out))
	}
	look, err := parseLook(out.Stdout)
	if err != nil {
		return worker.Look{}, fmt.Errorf("look at worker %s: %w", w.key, err)
	}
	return look, nil
}

// parseLook reads look's output: the state line, each file's header and
// bytes, then `end`.
func parseLook(out string) (worker.Look, error) {
	head, rest, _ := strings.Cut(out, "\n")
	var look worker.Look
	switch head {
	case "state 0":
		look.State = worker.Running
	case "state 1":
		look.State = worker.Exited
	case "state absent":
		look.State = worker.Absent
	default:
		return worker.Look{}, fmt.Errorf("unreadable state %q", head)
	}
	for {
		line, after, found := strings.Cut(rest, "\n")
		if !found {
			return worker.Look{}, errors.New("incomplete output")
		}
		if line == "end" && after == "" {
			return look, nil
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "file" {
			return worker.Look{}, fmt.Errorf("unreadable line %q", line)
		}
		n, err := strconv.Atoi(fields[2])
		if err != nil || n < 0 || n > len(after) {
			return worker.Look{}, fmt.Errorf("unreadable length of file %s", fields[1])
		}
		look.Files = append(look.Files, worker.File{Name: fields[1], Content: []byte(after[:n])})
		rest = after[n:]
	}
}

// Close hangs up on the session's process, and for a line stream waits for
// the process to exit.
func (w tmuxWorker) Close(ctx context.Context) error {
	s := sessionOf(w.key)
	err := w.exec(ctx, "close", act("close",
		shell.JoinArgs(s.paneDead()), shell.JoinArgs(s.kill()),
		w.key.UnderHome(), pidFile, worker.EnvDir))
	switch code, _ := shell.ExitCode(err); {
	case err == nil:
		return nil
	case code == refusedStatus:
		return fmt.Errorf("close %s: %w", w.key, worker.ErrExited)
	case code == lingersStatus:
		return fmt.Errorf("close %s: %w", w.key, worker.ErrLingers)
	}
	return err
}

// Remove kills the session of an Exited worker.
func (w tmuxWorker) Remove(ctx context.Context) error {
	s := sessionOf(w.key)
	err := w.exec(ctx, "remove", act("remove", shell.JoinArgs(s.paneDead()), shell.JoinArgs(s.kill())))
	if refused(err) {
		return fmt.Errorf("remove %s: %w", w.key, worker.ErrRunning)
	}
	return err
}

// Stdio is the remote commands that join the worker's stdio in form: tmux's
// attach on a tty for a terminal, and for a line stream the feed of its FIFO
// and the reads of its logs.
func (w tmuxWorker) Stdio(form worker.Form) (worker.Stdio, error) {
	s := sessionOf(w.key)
	switch form {
	case worker.Terminal:
		return worker.Attach{Command: attachCommand{join: w.r.join(true), exec: w.r.exec, session: s}}, nil
	case worker.LineStream:
		dir := w.key.UnderHome()
		ex := w.r.join(false)
		logOf := func(log string) worker.Command {
			return command{ex: ex, cmd: act("log", shell.JoinArgs(s.paneDead()), path.Join(dir, log), path.Join(dir, log+posSuffix))}
		}
		return worker.Lines{
			In:  command{ex: ex, cmd: act("feed", path.Join(dir, fifo))},
			Out: logOf(outLog),
			Err: logOf(errLog),
		}, nil
	}
	return nil, worker.UnknownForm(form)
}

// command is one remote command of a worker's stdio, run on ex.
type command struct {
	ex  shell.Executor
	cmd shell.Command
}

func (c command) Start(ctx context.Context, tty *os.File, out, errOut io.Writer) worker.Started {
	in := shell.WithStdinPipe()
	if tty != nil {
		in = shell.WithStdinReader(tty)
	}
	return c.ex.Exec(ctx, shell.NewCommand(c.cmd, in, shell.WithStdoutWriter(out), shell.WithStderrWriter(errOut)))
}

// joinMark is the variable a join's tmux client carries, which tells it from
// the session's other clients, such as another terminal's join.
const joinMark = "HERMOD_JOIN"

// leaveTimeout bounds a leave's detach and the join's exit after it. Past it
// the join's ssh is sent SIGTERM, which restores the joiner's tty but not what
// tmux set on the terminal, such as mouse tracking.
const leaveTimeout = 5 * time.Second

// attachCommand joins a terminal worker's session on a tty over join, and
// leaves it by detaching its client over exec.
type attachCommand struct {
	join    shell.Executor
	exec    shell.Executor
	session session
}

// Start joins the session as a client marked as this join's own. Cut short,
// the join's ssh is sent SIGTERM rather than killed, since ssh handles it by
// restoring the joiner's tty, which a killed ssh leaves raw.
func (c attachCommand) Start(ctx context.Context, tty *os.File, out, errOut io.Writer) worker.Attached {
	mark := joinMark + "=" + rand.Text()
	ctx, cut := context.WithCancel(ctx)
	join := command{ex: c.join, cmd: shell.NewCommand(
		act("attach", shell.JoinArgs(c.session.has()), shell.JoinArgs(c.session.attach()), mark),
		shell.WithInterrupt(syscall.SIGTERM),
	)}
	ex := join.Start(ctx, tty, out, errOut)
	go func() {
		<-ex.Done()
		cut()
	}()
	return &attached{
		Started: ex, cut: cut, exec: c.exec,
		detach: act("detach", shell.JoinArgs(c.session.clients()), shell.JoinArgs(detachClient()), mark),
	}
}

// attached is a started join of a terminal worker.
type attached struct {
	worker.Started
	cut    context.CancelFunc
	exec   shell.Executor
	detach shell.Command
}

// Leave detaches the join's client, so tmux resets the joiner's terminal and
// the join's ssh exits on its own, and cuts the join once leaveTimeout or ctx
// ends first. What the detach says changes nothing: a join it did not end is
// cut all the same.
func (a *attached) Leave(ctx context.Context) {
	defer func() {
		a.cut()
		<-a.Done()
	}()
	select {
	case <-a.Done():
		return
	default:
	}
	ctx, cancel := context.WithTimeout(ctx, leaveTimeout)
	defer cancel()
	_, _ = shell.Run(ctx, a.exec, a.detach)
	select {
	case <-a.Done():
	case <-ctx.Done():
	}
}

// refused reports whether err is a script's refusal.
func refused(err error) bool {
	code, ok := shell.ExitCode(err)
	return ok && code == refusedStatus
}

// script is the command that runs a remote script: sh reads it from stdin and
// takes args as its positional parameters.
func script(text []byte, args ...string) shell.Command {
	return shell.NewCommand(
		shell.WithArgs("sh", "-s", "--"),
		shell.WithArgs(args...),
		shell.WithStdinEncoder(serder.Bytes, text),
	)
}

// exec runs one command that changes the remote, collecting its output so a
// failure names what tmux or the script said.
func (w tmuxWorker) exec(ctx context.Context, what string, cmd shell.Command) error {
	out, err := shell.RunText(ctx, w.r.exec, cmd)
	if err != nil {
		return fmt.Errorf("%s worker %s: %w%s", what, w.key, err, detail(out))
	}
	return nil
}

// detail is a command's stderr as the tail of an error message.
func detail(out shell.Text) string {
	if s := strings.TrimSpace(out.Stderr); s != "" {
		return ": " + s
	}
	return ""
}
