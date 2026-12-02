package shelltest

import (
	"context"
	"errors"
	"io"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

var errExit = errors.New("exit status 1")

// errAny stands for any error in a table's expectations.
var errAny = errors.New("any error")

func checkErr(t *testing.T, got, want error) {
	t.Helper()
	switch {
	case want == errAny && got == nil:
		t.Errorf("err = nil, want an error")
	case want != errAny && !errors.Is(got, want):
		t.Errorf("err = %v, want %v", got, want)
	}
}

func TestResults(t *testing.T) {
	m := New(WithResults(
		Result{Args: []string{"git", "config", "user.name"}, Stdout: []string{"Jane Doe"}},
		Result{Args: []string{"mutagen", "list"}, Stdout: []string{"a", "b"}, Stderr: []string{"warn"}},
		Result{Args: []string{"false"}, Stdout: []string{"partial"}, Err: errExit},
	))
	cases := []struct {
		name       string
		args       []string
		wantStdout string
		wantStderr string
		wantErr    error
	}{
		{"one line", []string{"git", "config", "user.name"}, "Jane Doe\n", "", nil},
		{"lines on both streams", []string{"mutagen", "list"}, "a\nb\n", "warn\n", nil},
		{"output with an error", []string{"false"}, "partial\n", "", errExit},
		{"unknown command", []string{"git", "status"}, "", "", errAny},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := shell.RunText(context.Background(), m, shell.Command{Args: tc.args})
			checkErr(t, err, tc.wantErr)
			if out.Stdout != tc.wantStdout || out.Stderr != tc.wantStderr {
				t.Errorf("output = %q / %q, want %q / %q", out.Stdout, out.Stderr, tc.wantStdout, tc.wantStderr)
			}
		})
	}
}

func TestPlans(t *testing.T) {
	cases := []struct {
		name       string
		plans      []Plan
		runs       int
		wantStdout []string
		wantErr    []error
	}{
		{
			name:       "each command its own plan",
			plans:      []Plan{{WithStepWriteStdoutTextLines("first")}, {WithStepWriteStdoutTextLines("second")}},
			runs:       2,
			wantStdout: []string{"first\n", "second\n"},
			wantErr:    []error{nil, nil},
		},
		{
			name:       "a command past the last fails",
			plans:      []Plan{{WithStepWriteStdoutTextLines("only")}},
			runs:       2,
			wantStdout: []string{"only\n", ""},
			wantErr:    []error{nil, errAny},
		},
		{
			name: "steps stop at the first failure",
			plans: []Plan{{
				StepFunc(func(context.Context, *ExecCtx) error { return errExit }),
				WithStepWriteStdoutTextLines("never"),
			}},
			runs:       1,
			wantStdout: []string{""},
			wantErr:    []error{errExit},
		},
		{
			name:       "no lines write nothing",
			plans:      []Plan{{WithStepWriteStdoutTextLines(), WithStepWriteStderrTextLines()}},
			runs:       1,
			wantStdout: []string{""},
			wantErr:    []error{nil},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := New(WithPlans(tc.plans...))
			for i := range tc.runs {
				out, err := shell.RunText(context.Background(), m, shell.Command{Args: []string{"cmd"}})
				checkErr(t, err, tc.wantErr[i])
				if out.Stdout != tc.wantStdout[i] {
					t.Errorf("run %d: stdout = %q, want %q", i, out.Stdout, tc.wantStdout[i])
				}
			}
		})
	}
}

// TestStreams asserts a Mock gives its caller the pipes it asked for, with the
// side effect on their other ends.
func TestStreams(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		readLines int
		wantLines []string
		wantOut   string
	}{
		{"lines read up to n", "a\nb\nc\n", 2, []string{"a", "b"}, "done\n"},
		{"a last line without its end", "a\nb", 5, []string{"a", "b"}, "done\n"},
		{"empty input", "", 3, nil, "done\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := make(chan string)
			m := New(WithPlans(Plan{
				WithStepReadStdinTextLines(lines, tc.readLines),
				WithStepWriteStdoutTextLines("done"),
			}))
			ex := m.Exec(context.Background(), shell.Command{Args: []string{"cat"}, Stdin: shell.Pipe, Stdout: shell.Pipe})
			go func() {
				_, _ = io.WriteString(ex.Stdin(), tc.input)
				_ = ex.Stdin().Close()
			}()
			var got []string
			for l := range lines {
				got = append(got, l)
			}
			out, err := io.ReadAll(ex.Stdout())
			if err != nil {
				t.Fatalf("read stdout: %v", err)
			}
			if err := ex.Wait(); err != nil {
				t.Fatalf("Wait() = %v", err)
			}
			if !reflect.DeepEqual(got, tc.wantLines) || string(out) != tc.wantOut {
				t.Errorf("lines %q, stdout %q; want %q, %q", got, out, tc.wantLines, tc.wantOut)
			}
		})
	}
}

// TestLineChannels asserts a caller's channels reach the side effect as lines
// and come back as values.
func TestLineChannels(t *testing.T) {
	cases := []struct {
		name  string
		input []string
		want  []string
	}{
		{"lines echoed", []string{"a", "b"}, []string{"a", "b"}},
		{"no lines", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := Func(func(_ context.Context, ec *ExecCtx) error {
				_, err := io.Copy(ec.Stdout, ec.Stdin)
				return err
			})
			in, out := make(chan string), make(chan string)
			ex := m.Exec(context.Background(), shell.NewCommand(shell.WithArgs("cat"), shell.WithStdinLines(in, serder.Strings), shell.WithStdoutLines(serder.Strings, out)))
			go func() {
				for _, v := range tc.input {
					in <- v
				}
				close(in)
			}()
			var got []string
			for v := range out {
				got = append(got, v)
			}
			if err := ex.Wait(); err != nil {
				t.Fatalf("Wait() = %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("lines = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStepsHonourTheContext(t *testing.T) {
	cases := []struct {
		name string
		step func() StepRunner
	}{
		{"a wait", func() StepRunner { return WithStepWait(time.Hour) }},
		{"a send nobody reads", func() StepRunner { return WithStepReadAllStdinText(make(chan string)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			m := New(WithPlans(Plan{tc.step()}))
			ex := m.Exec(ctx, shell.Command{Args: []string{"x"}})
			cancel()
			select {
			case <-ex.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the step outlived its context")
			}
			if err := ex.Wait(); !errors.Is(err, context.Canceled) {
				t.Errorf("Wait() = %v, want %v", err, context.Canceled)
			}
		})
	}
}

func TestSnapshot(t *testing.T) {
	cmds := []shell.Command{
		{Args: []string{"git", "status"}, Dir: "/p"},
		{Args: []string{"ls"}},
	}
	m := New(WithResults(Result{Args: []string{"ls"}}))
	for _, c := range cmds {
		_ = m.Exec(context.Background(), c).Wait()
	}
	s := m.Snapshot()
	cases := []struct {
		name string
		got  any
		want any
	}{
		{"count", s.Len(), len(cmds)},
		{"all done", s.CountDone(), len(cmds)},
		{"none live", s.CountLive(), 0},
		{"commands in order", s.Commands(), cmds},
		{"args in order", s.Args(), [][]string{{"git", "status"}, {"ls"}}},
		{"has args", s.HasArgs("git", "status"), true},
		{"has no other args", s.HasArgs("git"), false},
		{"has the command", s.HasCommand(cmds[0]), true},
		{"differs in its directory", s.HasCommand(shell.Command{Args: []string{"git", "status"}}), false},
		{"result of an unknown command recorded", s[0].Err != nil, true},
		{"result of a known command recorded", s[1].Err, error(nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !reflect.DeepEqual(tc.got, tc.want) {
				t.Errorf("got %v, want %v", tc.got, tc.want)
			}
		})
	}
}

func TestLive(t *testing.T) {
	cases := []struct {
		name       string
		wantBefore int
		wantAfter  int
	}{
		{"a running command is live until it ends", 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			m := Func(func(context.Context, *ExecCtx) error {
				<-release
				return nil
			})
			ex := m.Exec(context.Background(), shell.Command{Args: []string{"x"}})
			if got := m.Snapshot().CountLive(); got != tc.wantBefore {
				t.Errorf("live before = %d, want %d", got, tc.wantBefore)
			}
			close(release)
			_ = ex.Wait()
			if got := m.Snapshot().CountLive(); got != tc.wantAfter {
				t.Errorf("live after = %d, want %d", got, tc.wantAfter)
			}
		})
	}
}

func TestNoEffect(t *testing.T) {
	cases := []struct {
		name string
		opts []Option
	}{
		{"no option fails every command", nil},
		{"the last effect is used", []Option{WithResults(Result{Args: []string{"x"}}), WithPlans()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := New(tc.opts...).Exec(context.Background(), shell.Command{Args: []string{"x"}}).Wait(); err == nil {
				t.Errorf("Wait() = nil, want an error")
			}
		})
	}
}

func TestConcurrentUse(t *testing.T) {
	cases := []struct {
		name string
		runs int
	}{
		{"many commands at once", 64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := New(WithResults(Result{Args: []string{"echo"}, Stdout: []string{"hi"}}))
			var wg sync.WaitGroup
			for range tc.runs {
				wg.Go(func() {
					out, err := shell.RunText(context.Background(), m, shell.Command{Args: []string{"echo"}})
					if err != nil || out.Stdout != "hi\n" {
						t.Errorf("RunText() = %q, %v", out.Stdout, err)
					}
				})
			}
			wg.Wait()
			if got := m.Snapshot().Len(); got != tc.runs {
				t.Errorf("Len() = %d, want %d", got, tc.runs)
			}
		})
	}
}
