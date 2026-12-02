// Package loglines carries a log between lines of text and log/slog records:
// a Writer turns each line a program writes into a record, for output that
// has no log of its own, such as an adapter's stderr, and Plain writes records
// as the bare lines a process's own stream shows.
package loglines

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
)

// Writer is an io.Writer whose every line becomes a record of its logger at
// its level. A line may come in several writes: it is logged once its newline
// arrives, and what is left without one is logged at Close.
type Writer struct {
	l     *slog.Logger
	level slog.Level

	mu      sync.Mutex
	partial []byte
}

// New is a Writer logging to l at level.
func New(l *slog.Logger, level slog.Level) *Writer { return &Writer{l: l, level: level} }

var _ io.WriteCloser = (*Writer)(nil)

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.partial = append(w.partial, p...)
			return n, nil
		}
		w.log(append(w.partial, p[:i]...))
		w.partial, p = nil, p[i+1:]
	}
}

// Close logs a last line written without its newline.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.partial) > 0 {
		w.log(w.partial)
		w.partial = nil
	}
	return nil
}

func (w *Writer) log(line []byte) {
	w.l.Log(context.Background(), w.level, strings.TrimSuffix(string(line), "\r"))
}

// Plain is a handler that writes each record of level or above as one line:
// its message, then its own attributes as key=value. The attributes a logger
// carries from With are left out, since they say which process and project
// wrote the line, which the reader of a process's own stream knows.
func Plain(w io.Writer, level slog.Leveler) slog.Handler {
	return plain{w: w, level: level, mu: &sync.Mutex{}}
}

type plain struct {
	w     io.Writer
	level slog.Leveler
	mu    *sync.Mutex // shared by the handlers With derives, which write to w alike
}

func (h plain) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }

func (h plain) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		b.WriteString(" " + a.String())
		return true
	})
	b.WriteByte('\n')
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

func (h plain) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h plain) WithGroup(string) slog.Handler      { return h }
