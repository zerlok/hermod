package logfile

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

// write is one line a writer of the test writes.
type write struct {
	by   int
	line string
}

// TestWriterRotates checks, write by write, which file each line ends in: a
// file past its limit is moved to name.1, the older ones shifted up and the
// oldest past Keep dropped, and a writer that finds the file rotated by
// another writes to the new one rather than to the rotated one.
func TestWriterRotates(t *testing.T) {
	cases := []struct {
		name    string
		limits  Limits
		writers int
		writes  []write
		// want is the lines of each file by its suffix, "" being the log itself;
		// a file not named is absent.
		want     map[string][]string
		wantMode fs.FileMode
	}{
		{
			name: "under the limit", limits: Limits{MaxSize: 64, Keep: 2}, writers: 1,
			writes:   []write{{0, "a1"}, {0, "a2"}},
			want:     map[string][]string{"": {"a1", "a2"}},
			wantMode: 0o600,
		},
		{
			name: "rotated twice", limits: Limits{MaxSize: 6, Keep: 2}, writers: 1,
			writes:   []write{{0, "a1"}, {0, "a2"}, {0, "a3"}, {0, "a4"}, {0, "a5"}},
			want:     map[string][]string{"": {"a5"}, ".1": {"a3", "a4"}, ".2": {"a1", "a2"}},
			wantMode: 0o600,
		},
		{
			name: "the oldest dropped", limits: Limits{MaxSize: 6, Keep: 1}, writers: 1,
			writes:   []write{{0, "a1"}, {0, "a2"}, {0, "a3"}, {0, "a4"}, {0, "a5"}},
			want:     map[string][]string{"": {"a5"}, ".1": {"a3", "a4"}},
			wantMode: 0o600,
		},
		{
			name: "none kept", limits: Limits{MaxSize: 6, Keep: 0}, writers: 1,
			writes:   []write{{0, "a1"}, {0, "a2"}, {0, "a3"}},
			want:     map[string][]string{"": {"a3"}},
			wantMode: 0o600,
		},
		{
			name: "a line is never split", limits: Limits{MaxSize: 4, Keep: 1}, writers: 1,
			writes:   []write{{0, "a-long-line"}, {0, "a2"}},
			want:     map[string][]string{"": {"a2"}, ".1": {"a-long-line"}},
			wantMode: 0o600,
		},
		{
			name: "two writers share a file across rotations", limits: Limits{MaxSize: 6, Keep: 2}, writers: 2,
			writes:   []write{{0, "a1"}, {1, "b1"}, {0, "a2"}, {1, "b2"}, {0, "a3"}},
			want:     map[string][]string{"": {"a3"}, ".1": {"a2", "b2"}, ".2": {"a1", "b1"}},
			wantMode: 0o600,
		},
		{
			name: "a writer that did not rotate follows the rotation", limits: Limits{MaxSize: 10, Keep: 2}, writers: 2,
			writes:   []write{{0, "a1"}, {0, "a2"}, {1, "b1-x"}, {0, "a3"}, {0, "a4"}, {1, "b2"}},
			want:     map[string][]string{"": {"a3", "a4", "b2"}, ".1": {"a1", "a2", "b1-x"}},
			wantMode: 0o600,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "logs", "p.log")
			ws := openWriters(t, path, tc.limits, tc.writers)
			for _, w := range tc.writes {
				if _, err := ws[w.by].Write([]byte(w.line + "\n")); err != nil {
					t.Fatalf("write %q: %v", w.line, err)
				}
			}
			if got := readAll(t, path); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("files %v, want %v", got, tc.want)
			}
			st, err := os.Stat(path)
			if err != nil || st.Mode().Perm() != tc.wantMode {
				t.Errorf("stat %v, %v, want mode %v", st, err, tc.wantMode)
			}
		})
	}
}

// TestWritersShareRotations checks writers that write at once: every line
// ends whole in exactly one file, no file holds more than its limit and a
// line from each writer, and no more files are kept than asked.
func TestWritersShareRotations(t *testing.T) {
	cases := []struct {
		name    string
		limits  Limits
		writers int
		lines   int // each writer's
	}{
		{"two writers", Limits{MaxSize: 512, Keep: 32}, 2, 200},
		{"eight writers", Limits{MaxSize: 1024, Keep: 32}, 8, 100},
		{"one big file", Limits{MaxSize: 1 << 20, Keep: 1}, 4, 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "p.log")
			ws := openWriters(t, path, tc.limits, tc.writers)
			var want []string
			var wg sync.WaitGroup
			for i, w := range ws {
				for n := range tc.lines {
					want = append(want, fmt.Sprintf("writer-%d-line-%04d", i, n))
				}
				wg.Go(func() {
					for n := range tc.lines {
						_, _ = fmt.Fprintf(w, "writer-%d-line-%04d\n", i, n)
					}
				})
			}
			wg.Wait()
			files := readAll(t, path)
			var got []string
			lineLen := int64(len(want[0]) + 1)
			for suffix, lines := range files {
				got = append(got, lines...)
				if size := int64(len(lines)) * lineLen; size >= tc.limits.MaxSize+int64(tc.writers)*lineLen {
					t.Errorf("file %q holds %d bytes, past %d and a line from each of %d writers", suffix, size, tc.limits.MaxSize, tc.writers)
				}
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("got %d lines, want each of %d once", len(got), len(want))
			}
			if len(files) > tc.limits.Keep+1 {
				t.Errorf("%d files, want at most %d", len(files), tc.limits.Keep+1)
			}
		})
	}
}

// TestOpenRefuses checks the limits a log cannot rotate by.
func TestOpenRefuses(t *testing.T) {
	cases := []struct {
		name   string
		limits Limits
	}{
		{"no size", Limits{MaxSize: 0, Keep: 1}},
		{"a negative size", Limits{MaxSize: -1, Keep: 1}},
		{"a negative count", Limits{MaxSize: 1, Keep: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "p.log")
			if w, err := Open(path, tc.limits); err == nil {
				_ = w.Close()
				t.Fatalf("Open(%+v) succeeded, want an error", tc.limits)
			}
			if _, err := os.Stat(path); err == nil {
				t.Errorf("%s exists, want nothing created", path)
			}
		})
	}
}

func openWriters(t *testing.T, path string, limits Limits, n int) []*Writer {
	t.Helper()
	ws := make([]*Writer, n)
	for i := range ws {
		w, err := Open(path, limits)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		ws[i] = w
	}
	return ws
}

// readAll is the lines of the log and of each rotated file, by suffix.
func readAll(t *testing.T, path string) map[string][]string {
	t.Helper()
	matches, err := filepath.Glob(path + "*")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]string{}
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		if len(b) > 0 {
			lines = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
		}
		files[strings.TrimPrefix(m, path)] = lines
	}
	return files
}
