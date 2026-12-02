package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/adapters/air"
	"github.com/zerlok/hermod/internal/adapters/claude"
	"github.com/zerlok/hermod/internal/adapters/logfile"
	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/application/session"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
	"github.com/zerlok/hermod/internal/core/foundation/envs"
)

const (
	testPid        = 4242
	testWorkspace  = "hermod-api-1e5fdea7"
	testCwd        = "/home/me/dev/api"
	testHome       = "/home/me"
	testHostname   = "laptop"
	testHermod     = "/home/me/go/bin/hermod"
	testRemoteHome = "/home/u"
)

// vars is a fixed environment; a key that is absent is unset.
type vars map[string]string

func (v vars) lookup(key string) (string, bool) {
	value, ok := v[key]
	return value, ok
}

func (v vars) environ() []string {
	var out []string
	for k, value := range v {
		out = append(out, k+"="+value)
	}
	sort.Strings(out)
	return out
}

var errNoRepo = errors.New("exit status 128")

// workstation plays the local leaf: the remote's answer to the read of its
// home over ssh, what another command prints by its command line, and a
// failure for any other, as git fails outside a repository. It records every
// command it runs.
type workstation struct {
	remoteOut string
	remoteErr error
	// remoteEnv, when set, plays the remote by a real sh in that environment:
	// it runs the command line ssh hands the remote, so the answer is what
	// the command prints there rather than remoteOut.
	remoteEnv envs.Vars
	answers   map[string]string
	ran       []string
}

func (w *workstation) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	line := strings.Join(cmd.Args, " ")
	w.ran = append(w.ran, line)
	out, err := "", errNoRepo
	if answer, ok := w.answers[line]; ok {
		out, err = answer, nil
	}
	if len(cmd.Args) > 0 && cmd.Args[0] == "ssh" {
		out, err = w.remoteOut, w.remoteErr
		if w.remoteEnv.Len() > 0 {
			out, err = runRemote(cmd.Args[len(cmd.Args)-1], w.remoteEnv)
		}
	}
	return shelltest.Func(func(_ context.Context, ec *shelltest.ExecCtx) error {
		_, _ = io.WriteString(ec.Stdout, out)
		return err
	}).Exec(ctx, cmd)
}

// runRemote runs line as ssh has the remote run it: by the user's shell, as
// one command line.
func runRemote(line string, env envs.Vars) (string, error) {
	c := exec.Command("sh", "-c", line)
	c.Env = env.ToSlice(envs.Value.Reveal)
	out, err := c.Output()
	return string(out), err
}

// planner is the dry-run leaf: it runs nothing, and tells the recorder the
// plan it was built with each time a command reaches it.
type planner struct {
	plan io.Writer
	r    *recorder
}

func (p planner) Exec(ctx context.Context, cmd shell.Command) shell.Execution {
	p.r.planned = append(p.r.planned, p.plan)
	return shell.NewExecError(ctx, cmd, nil)
}

// planOf is the plan remote's commands that change a state go to, ok false
// when they run: a command run once through it is planned or run.
func (r *recorder) planOf(remote workspace.Remote) (plan io.Writer, ok bool) {
	before := len(r.planned)
	_, _ = remote.Runner.Run(context.Background(), "/", []string{"true"}, workspace.Streams{})
	if len(r.planned) == before {
		return nil, false
	}
	return r.planned[len(r.planned)-1], true
}

// goneWriter is a stream whose reader has gone.
type goneWriter struct{}

func (goneWriter) Write([]byte) (int, error) { return 0, syscall.EPIPE }

// memLog is a log file in memory.
type memLog struct {
	bytes.Buffer
	closed bool
}

func (m *memLog) Close() error { m.closed = true; return nil }

// recorder records what the commands handed into the core, and what the
// process wrote.
type recorder struct {
	attached []session.AttachRequest
	// planned is the plan of each command a dry-run leaf was handed.
	planned []io.Writer
	// once is, for each of attached, whether it was run once rather than
	// attached.
	once  []bool
	chats []proxy.Request
	// servers are the agents a chat was served by: the Claude each answers
	// for and what it was built with.
	servers []builtServer
	// received are the kinds of the messages the chat's client connection
	// delivered while the core served it.
	received   []proxy.Kind
	configured []air.Request
	// teardowns are the deadlines each command's teardown was built with.
	teardowns []time.Duration
	logs      map[string]*memLog
	// rotating are Hermod's own logs by path, and the limits each was opened
	// with.
	rotating map[string]*memLog
	limits   map[string]logfile.Limits
	stdout   bytes.Buffer
	stderr   bytes.Buffer
	local    *workstation
	stdin    io.Reader
}

// builtServer is one Server a command built for a chat.
type builtServer struct {
	agent claude.Agent
	cfg   claude.ServerConfig
}

// streamName names which of the process's streams s is, "" for none and
// "other" for one that is none of them.
func (r *recorder) streamName(s any) string {
	switch {
	case s == nil:
		return ""
	case s == r.stdin:
		return "stdin"
	case s == io.Writer(&r.stdout):
		return "stdout"
	case s == io.Writer(&r.stderr):
		return "stderr"
	}
	return "other"
}

// setup is what a test changes of the process.
type setup struct {
	env      vars
	terminal bool
	// say is written by the core, through the request's log, when a command
	// hands it a request.
	say string
	// logFails makes the stand-in's log impossible to open.
	logFails bool
	// ownLogFails makes Hermod's own logs impossible to open.
	ownLogFails bool
	// projectSay is written by the core to the log of the project
	// testWorkspace when a command hands it a request.
	projectSay string
	// stderrGone makes every write to stderr fail, as when its reader has
	// gone.
	stderrGone bool
	// answers is what the workstation prints for a command line.
	answers map[string]string
	// mutagenSays is what Mutagen prints as a session flushes an FS relay
	// through the request's syncs.
	mutagenSays string
	// stdin is what the process reads; a chat's core reads every message of
	// it from the client's connection before it returns.
	stdin string
}

func newApp(t *testing.T, s setup) (app, *recorder) {
	t.Helper()
	r := &recorder{
		logs:     map[string]*memLog{},
		rotating: map[string]*memLog{},
		limits:   map[string]logfile.Limits{},
		local:    &workstation{remoteOut: testRemoteHome + "\n", answers: withMutagen(s.answers, s.mutagenSays)},
		stdin:    strings.NewReader(s.stdin),
	}
	a := app{
		attach: r.session(s, false),
		run:    r.session(s, true),
		newServer: func(ag claude.Agent, cfg claude.ServerConfig) proxy.Agent {
			r.servers = append(r.servers, builtServer{agent: ag, cfg: cfg})
			return claude.NewServer(ag, cfg)
		},
		proxy: func(_ context.Context, opts ...proxy.Option) error {
			req := proxy.NewRequest(opts...)
			r.chats = append(r.chats, req)
			for in := range req.Client.In {
				r.received = append(r.received, in.Message.Kind())
			}
			close(req.Client.Out) // as Serve does once it returns
			return nil
		},
		configure: func(req air.Request) (air.Result, error) {
			r.configured = append(r.configured, req)
			entry, err := air.NewEntry(req.Name, req.Remote, req.Hermod, req.ChatArgs, req.Env)
			return air.Result{Entry: entry, Env: envs.New(envs.VarPlain(req.RemoteVariable, req.Remote))}, err
		},
		teardown: func(timeout time.Duration) workspace.Teardown {
			r.teardowns = append(r.teardowns, timeout)
			return func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), timeout)
			}
		},
		local:      r.local,
		dryRun:     func(plan io.Writer) shell.Executor { return planner{plan: plan, r: r} },
		cwd:        func() (string, error) { return testCwd, nil },
		home:       func() (string, error) { return testHome, nil },
		hostname:   func() (string, error) { return testHostname, nil },
		lookupEnv:  s.env.lookup,
		environ:    s.env.environ,
		executable: func() (string, error) { return testHermod, nil },
		newClaude:  claudeAgent,
		readFile:   func(string) ([]byte, error) { return nil, errors.New("no file") },
		terminal:   func() bool { return s.terminal },
		openLog: func(name string) (io.WriteCloser, error) {
			if s.logFails {
				return nil, errors.New("session log: read-only file system")
			}
			l := &memLog{}
			r.logs[name] = l
			return l, nil
		},
		openRotating: func(path string, limits logfile.Limits) (io.WriteCloser, error) {
			if s.ownLogFails {
				return nil, errors.New("log " + path + ": read-only file system")
			}
			l := &memLog{}
			r.rotating[path], r.limits[path] = l, limits
			return l, nil
		},
		pid: func() int { return testPid },
	}
	a.stdin, a.stdout, a.stderr = r.stdin, &r.stdout, &r.stderr
	if s.stderrGone {
		a.stderr = goneWriter{}
	}
	return a, r
}

// called is how many requests the commands handed into the core.
// session is the core's Attach, or its Run when once: it records the request
// logs what s says the session prints, and has Mutagen print what s says.
func (r *recorder) session(s setup, once bool) func(context.Context, ...session.AttachOption) error {
	return func(ctx context.Context, opts ...session.AttachOption) error {
		req := session.NewAttachRequest(opts...)
		r.attached = append(r.attached, req)
		r.once = append(r.once, once)
		if s.say != "" {
			req.Log.Info(s.say)
		}
		if s.projectSay != "" && req.ProjectLog != nil {
			req.ProjectLog(testWorkspace).Info(s.projectSay)
		}
		if s.mutagenSays != "" {
			// A flush through the remote's syncs, which the workstation
			// answers with what Mutagen says.
			_ = req.Remote.Syncs.Flush(ctx, mutagenProbe)
		}
		return nil
	}
}

func (r *recorder) called() int { return len(r.attached) + len(r.chats) + len(r.configured) }

// mutagenProbe is the sync a fake session flushes, for its Mutagen output.
const mutagenProbe = "hermod-probe"

// withMutagen is answers with what Mutagen says to a flush of the probe.
func withMutagen(answers map[string]string, says string) map[string]string {
	if says == "" {
		return answers
	}
	all := map[string]string{"mutagen sync flush " + mutagenProbe: says}
	for line, out := range answers {
		all[line] = out
	}
	return all
}
