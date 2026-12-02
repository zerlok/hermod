package loglines

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

// TestPlain checks that a record at the handler's level or above is one line
// of its message and its own attributes, and that the attributes a logger
// carries from With are left out.
func TestPlain(t *testing.T) {
	cases := []struct {
		name  string
		level slog.Level
		log   func(l *slog.Logger)
		want  string
	}{
		{"a message", slog.LevelInfo, func(l *slog.Logger) { l.Info("worker api: attach") }, "worker api: attach\n"},
		{"its attributes", slog.LevelInfo, func(l *slog.Logger) { l.Warn("dropped", "chat", "c1") }, "dropped chat=c1\n"},
		{"the logger's attributes left out", slog.LevelInfo, func(l *slog.Logger) { l.With("pid", 7).Info("started") }, "started\n"},
		{"below the level", slog.LevelInfo, func(l *slog.Logger) { l.Debug("acp: sent") }, ""},
		{"at a lower level", slog.LevelDebug, func(l *slog.Logger) { l.Debug("acp: sent") }, "acp: sent\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			tc.log(slog.New(Plain(&b, tc.level)))
			if b.String() != tc.want {
				t.Errorf("wrote %q, want %q", b.String(), tc.want)
			}
		})
	}
}

// records is a slog.Handler keeping each record's level and message.
type records struct{ got *[]string }

func (r records) Enabled(context.Context, slog.Level) bool { return true }
func (r records) Handle(_ context.Context, rec slog.Record) error {
	*r.got = append(*r.got, rec.Level.String()+" "+rec.Message)
	return nil
}
func (r records) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r records) WithGroup(string) slog.Handler      { return r }

// TestWriter checks that every line written, however it is split into
// writes, is one record, and that a last line without its newline is logged
// at Close.
func TestWriter(t *testing.T) {
	cases := []struct {
		name   string
		level  slog.Level
		writes []string
		want   []string
	}{
		{"one line", slog.LevelInfo, []string{"started\n"}, []string{"INFO started"}},
		{"lines in one write", slog.LevelWarn, []string{"a\nb\n"}, []string{"WARN a", "WARN b"}},
		{"a line over writes", slog.LevelInfo, []string{"sta", "rt", "ed\nnext\n"}, []string{"INFO started", "INFO next"}},
		{"a carriage return dropped", slog.LevelInfo, []string{"a\r\n"}, []string{"INFO a"}},
		{"no newline at the end", slog.LevelInfo, []string{"a\nb"}, []string{"INFO a", "INFO b"}},
		{"nothing", slog.LevelInfo, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			w := New(slog.New(records{got: &got}), tc.level)
			for _, p := range tc.writes {
				if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
					t.Fatalf("Write(%q) = %d, %v", p, n, err)
				}
			}
			_ = w.Close()
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("records %q, want %q", got, tc.want)
			}
		})
	}
}
