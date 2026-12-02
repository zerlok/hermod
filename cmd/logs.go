package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/zerlok/hermod/internal/adapters/logfile"
	"github.com/zerlok/hermod/internal/core/foundation/loglines"
)

// The defaults of Hermod's own log, each overridden by its variable.
const (
	defaultLogMaxSize = 10 << 20 // bytes
	defaultLogKeep    = 3
	defaultLogLevel   = slog.LevelInfo
)

// generalLog is the name of the log of what concerns no single project; a
// project's log is named after its workspace, which starts with "hermod-", so
// the two never meet.
const generalLog = "hermod"

// logExt is the extension of every log file.
const logExt = ".log"

// logConfig is where Hermod's own logs go and how much of them is kept.
type logConfig struct {
	dir    string // "" keeps no file
	limits logfile.Limits
	level  slog.Level
}

// resolveLogConfig reads the log's variables: each one set and not blank wins
// over its default, and one that cannot be read fails the command, as
// HERMOD_TEARDOWN_TIMEOUT does. With no home and no HERMOD_LOG_DIR there is
// nowhere to keep a file.
func resolveLogConfig(home string, lookupEnv func(string) (string, bool)) (logConfig, error) {
	cfg := logConfig{limits: logfile.Limits{MaxSize: defaultLogMaxSize, Keep: defaultLogKeep}, level: defaultLogLevel}
	if filepath.IsAbs(home) {
		cfg.dir = filepath.Join(xdgHome(envCacheHome, ".cache", home, lookupEnv), "hermod", "log")
	}
	if v, ok := setVar(envLogDir, lookupEnv); ok {
		if !filepath.IsAbs(v) {
			return logConfig{}, fmt.Errorf("%s: %q is no absolute path", envLogDir, v)
		}
		cfg.dir = filepath.Clean(v)
	}
	if v, ok := setVar(envLogMaxSize, lookupEnv); ok {
		n, err := parseSize(v)
		if err != nil {
			return logConfig{}, fmt.Errorf("%s: %w", envLogMaxSize, err)
		}
		cfg.limits.MaxSize = n
	}
	if v, ok := setVar(envLogKeep, lookupEnv); ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return logConfig{}, fmt.Errorf("%s: %q is no count of files", envLogKeep, v)
		}
		cfg.limits.Keep = n
	}
	if v, ok := setVar(envLogLevel, lookupEnv); ok {
		if err := cfg.level.UnmarshalText([]byte(v)); err != nil {
			return logConfig{}, fmt.Errorf("%s: %q is no level: want debug, info, warn or error", envLogLevel, v)
		}
	}
	return cfg, nil
}

// setVar is the variable key, trimmed, when it is set and not blank.
func setVar(key string, lookupEnv func(string) (string, bool)) (string, bool) {
	v, _ := lookupEnv(key)
	v = strings.TrimSpace(v)
	return v, v != ""
}

// sizeUnits are the units a size may be given in, by suffix.
var sizeUnits = []struct {
	suffix string
	bytes  int64
}{
	{"KiB", 1 << 10},
	{"MiB", 1 << 20},
	{"GiB", 1 << 30},
}

// parseSize reads a size in bytes: a positive whole number, alone or followed
// by KiB, MiB or GiB.
func parseSize(s string) (int64, error) {
	number, unit := s, int64(1)
	for _, u := range sizeUnits {
		if strings.HasSuffix(s, u.suffix) {
			number, unit = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.bytes
			break
		}
	}
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil || n <= 0 || n > (1<<62)/unit {
		return 0, fmt.Errorf("%q is no size: want a positive number of bytes, or of KiB, MiB or GiB", s)
	}
	return n * unit, nil
}

// logs is the process's own log: the general log and one per project, in one
// directory and shared with every other Hermod process. Every line names the
// process that wrote it, and each logger also writes what it logs at the info
// level and above to the stream the command reports on, as it always has. A
// nil *logs keeps no file.
type logs struct {
	cfg  logConfig
	open func(path string, limits logfile.Limits) (io.WriteCloser, error)
	// attrs are what every line carries: the process and its command.
	attrs []slog.Attr
	// report is where a log that cannot be opened is said, once.
	report io.Writer

	mu    sync.Mutex
	files map[string]*logFile // by name
}

// logFile is one log the process opened, or failed to: h is nil then.
type logFile struct {
	h slog.Handler
	c io.Closer
}

// newLogs is the process's log, by cfg, for the process pid running command.
func newLogs(cfg logConfig, open func(string, logfile.Limits) (io.WriteCloser, error), pid int, command string, report io.Writer) *logs {
	return &logs{
		cfg: cfg, open: open, report: report, files: map[string]*logFile{},
		attrs: []slog.Attr{slog.Int("pid", pid), slog.String("command", command)},
	}
}

// general is the logger of what concerns no single project, which also
// writes to sink; nil writes to the file alone.
func (l *logs) general(sink io.Writer) *slog.Logger {
	return l.logger(sink, generalLog)
}

// project is the logger of each project by its workspace's name, which also
// writes to sink.
func (l *logs) project(sink io.Writer) func(workspace string) *slog.Logger {
	return func(workspace string) *slog.Logger {
		return l.logger(sink, workspace).With(slog.String("project", workspace))
	}
}

func (l *logs) logger(sink io.Writer, name string) *slog.Logger {
	var hs fanout
	if sink != nil {
		hs = append(hs, loglines.Plain(sink, slog.LevelInfo))
	}
	if l == nil {
		return slog.New(hs)
	}
	if h := l.file(name); h != nil {
		hs = append(hs, h)
	}
	return slog.New(hs).With(attrsAny(l.attrs)...)
}

// file is the handler of the log name, opened on first use. A log that
// cannot be opened is said once on the report stream, and costs only itself.
func (l *logs) file(name string) slog.Handler {
	if l.cfg.dir == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if f, ok := l.files[name]; ok {
		return f.h
	}
	f := &logFile{}
	l.files[name] = f
	w, err := l.open(filepath.Join(l.cfg.dir, name+logExt), l.cfg.limits)
	if err != nil {
		fmt.Fprintf(l.report, "hermod: %v\n", err)
		return nil
	}
	f.h, f.c = slog.NewTextHandler(w, &slog.HandlerOptions{Level: l.cfg.level}), w
	return f.h
}

// close closes every log the process opened.
func (l *logs) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, f := range l.files {
		if f.c != nil {
			_ = f.c.Close()
		}
	}
	l.files = map[string]*logFile{}
}

func attrsAny(attrs []slog.Attr) []any {
	out := make([]any, len(attrs))
	for i, a := range attrs {
		out[i] = a
	}
	return out
}

// fanout hands each record to every handler that takes its level.
type fanout []slog.Handler

func (f fanout) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range f {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (f fanout) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range f {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (f fanout) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(fanout, len(f))
	for i, h := range f {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (f fanout) WithGroup(name string) slog.Handler {
	out := make(fanout, len(f))
	for i, h := range f {
		out[i] = h.WithGroup(name)
	}
	return out
}

// openRotating opens a log file of Hermod's own, rotated by limits.
func openRotating(path string, limits logfile.Limits) (io.WriteCloser, error) {
	w, err := logfile.Open(path, limits)
	if err != nil {
		return nil, err
	}
	return w, nil
}
