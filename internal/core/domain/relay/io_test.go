package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// syncBuffer is a stream a test reads while a relay may still write it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fifo plays a line stream's In command: what it reads is what reached the
// process's FIFO.
type fifo struct{ syncBuffer }

func (f *fifo) script(_ context.Context, in io.Reader, _, _ io.Writer) error {
	_, err := io.Copy(f, in)
	return err
}

// ends is a process that writes text to its stdout and ends with err.
func ends(text string, err error) script {
	return func(_ context.Context, _ io.Reader, out, _ io.Writer) error {
		_, _ = io.WriteString(out, text)
		return err
	}
}

// linesOf is a line stream whose commands ex plays.
func linesOf(ex *fakeExec) Lines {
	return Lines{In: ex.command("in"), Out: ex.command("out"), Err: ex.command("err")}
}

func TestLines(t *testing.T) {
	cases := []struct {
		name       string
		input      string
		inputOpen  bool // the local side stays, its input never ending
		out, errs  script
		wantFIFO   string
		wantOut    string
		wantErrOut string
		wantErr    error
		wantMsg    string // a part of the error's text, when it says more
	}{
		{
			name:  "complete lines reach the FIFO, and the local side leaves",
			input: "a\nb\n", out: writes("log\n"), errs: writes("warn\n"),
			wantFIFO: "a\nb\n", wantOut: "log\n", wantErrOut: "warn\n", wantErr: ErrLeft,
		},
		{
			name:  "a partial final line never reaches the FIFO",
			input: "a\n{\"half\":", out: untilDone, errs: untilDone,
			wantFIFO: "a\n", wantErr: ErrLeft, wantMsg: "8 bytes left out",
		},
		{
			name:  "no input at all",
			input: "", out: untilDone, errs: untilDone,
			wantErr: ErrLeft,
		},
		{
			name:      "the process ends while the local side stays",
			inputOpen: true, out: ends("bye\n", nil), errs: untilDone,
			wantOut: "bye\n", wantErr: ErrEnded,
		},
		{
			name:      "the log tail fails",
			inputOpen: true, out: ends("", errFake), errs: untilDone,
			wantErr: errFake,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fifo fifo
			ex := &fakeExec{answer: func(args []string) script {
				switch args[0] {
				case "in":
					return fifo.script
				case "out":
					return tc.out
				}
				return tc.errs
			}}
			var in io.Reader = strings.NewReader(tc.input)
			if tc.inputOpen {
				r, w := io.Pipe()
				t.Cleanup(func() { _ = w.Close() })
				in = r
			}
			var out, errOut syncBuffer
			l, err := NewIO(Locks{Dir: t.TempDir()}, "hermod-io", linesOf(ex), Streams{In: in, Out: &out, Err: &errOut}).Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect() error: %v", err)
			}
			<-l.Done()
			gotErr := l.Err()
			if err := l.Suspend(context.Background()); err != nil {
				t.Fatalf("Suspend() error: %v", err)
			}
			if !errors.Is(gotErr, tc.wantErr) || !strings.Contains(gotErr.Error(), tc.wantMsg) {
				t.Errorf("Err() = %v, want %v saying %q", gotErr, tc.wantErr, tc.wantMsg)
			}
			if got := fifo.String(); got != tc.wantFIFO {
				t.Errorf("FIFO got %q, want %q", got, tc.wantFIFO)
			}
			if got := out.String(); got != tc.wantOut {
				t.Errorf("stdout got %q, want %q", got, tc.wantOut)
			}
			if got := errOut.String(); got != tc.wantErrOut {
				t.Errorf("stderr got %q, want %q", got, tc.wantErrOut)
			}
		})
	}
}

func TestLinesSingleReader(t *testing.T) {
	cases := []struct {
		name      string
		giveUp    bool // the first reader gives its lease up before the second asks
		wantInUse bool
	}{
		{"a second reader while the first holds it is refused", false, true},
		{"a reader after the first left is granted", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := &fakeExec{answer: func([]string) script { return untilDone }}
			locks := t.TempDir()
			newRelay := func() *IO {
				r, w := io.Pipe()
				t.Cleanup(func() { _ = w.Close() })
				return NewIO(Locks{Dir: locks}, "hermod-io", linesOf(ex), Streams{In: r})
			}
			first, err := newRelay().Connect(context.Background())
			if err != nil {
				t.Fatalf("first Connect() error: %v", err)
			}
			defer first.Suspend(context.Background())
			if tc.giveUp {
				if err := first.Suspend(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			second, err := newRelay().Connect(context.Background())
			if errors.Is(err, ErrInUse) != tc.wantInUse {
				t.Fatalf("second Connect() error = %v, want refused as in use: %v", err, tc.wantInUse)
			}
			if second != nil {
				_ = second.Suspend(context.Background())
			}
		})
	}
}

func TestTerminal(t *testing.T) {
	// echo is a terminal that writes back what it is given and ends with err
	// when its input does.
	echo := func(err error) script {
		return func(_ context.Context, in io.Reader, out, _ io.Writer) error {
			if _, cerr := io.Copy(out, in); cerr != nil {
				return cerr
			}
			return err
		}
	}
	// fileEcho is echo for an attach whose stdin must be the local file
	// itself, as a terminal is handed to ssh.
	fileEcho := func(_ context.Context, in io.Reader, out, _ io.Writer) error {
		if _, ok := in.(*os.File); !ok {
			return fmt.Errorf("stdin is a %T, not the local file", in)
		}
		_, err := io.Copy(out, in)
		return err
	}
	cases := []struct {
		name      string
		input     string
		inputOpen bool // the local side stays, its input never ending
		inputFile bool // the local input is a file, as a terminal is
		attach    script
		wantOut   string
		wantErr   error
	}{
		{"copies both ways until the local side leaves", "ls\n", false, false, echo(nil), "ls\n", ErrLeft},
		{"the process ends while the local side stays", "", true, false, ends("bye\n", nil), "bye\n", ErrEnded},
		{"an attach that fails", "", true, false, ends("", errFake), "", errFake},
		{"a local file is the attach's own stdin, and its end the attach's", "ls\n", false, true, fileEcho, "ls\n", ErrEnded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := &fakeExec{answer: func([]string) script { return tc.attach }}
			var in io.Reader = strings.NewReader(tc.input)
			switch {
			case tc.inputOpen:
				r, w := io.Pipe()
				t.Cleanup(func() { _ = w.Close() })
				in = r
			case tc.inputFile:
				name := filepath.Join(t.TempDir(), "tty")
				if err := os.WriteFile(name, []byte(tc.input), 0o600); err != nil {
					t.Fatal(err)
				}
				f, err := os.Open(name)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = f.Close() })
				in = f
			}
			var out syncBuffer
			stdio := Terminal{Attach: ex.attach("tmux", "attach", "-t", "=hermod-w")}
			l, err := NewIO(Locks{Dir: t.TempDir()}, "hermod-io", stdio, Streams{In: in, Out: &out}).Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect() error: %v", err)
			}
			<-l.Done()
			if err := l.Err(); !errors.Is(err, tc.wantErr) {
				t.Errorf("Err() = %v, want %v", err, tc.wantErr)
			}
			if err := l.Release(context.Background()); err != nil {
				t.Fatalf("Release() error: %v", err)
			}
			if got := out.String(); got != tc.wantOut {
				t.Errorf("stdout got %q, want %q", got, tc.wantOut)
			}
			if got := ex.running(); got != 0 {
				t.Errorf("%d commands still running after Release", got)
			}
		})
	}
}

// TestTerminalLeave checks that a terminal's join outlives the context it was
// connected under, as a signal ends it, and that giving the lease up leaves
// the join rather than cutting it, so the caller's terminal is restored.
func TestTerminalLeave(t *testing.T) {
	cases := []struct {
		name        string
		inputFile   bool // the local input is a file, as a terminal is
		wantCut     bool // the connect's context ending cut the join
		wantLeaves  int
		wantRunning int // joins still running after the release
	}{
		{"a join on the caller's terminal", true, false, 1, 0},
		{"a join fed from the relay's reader", false, false, 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := &fakeExec{answer: func([]string) script { return untilDone }}
			var in io.Reader
			if tc.inputFile {
				f, err := os.Open(os.DevNull)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = f.Close() })
				in = f
			} else {
				r, w := io.Pipe()
				t.Cleanup(func() { _ = w.Close() })
				in = r
			}
			ctx, cancel := context.WithCancel(context.Background())
			l, err := NewIO(Locks{Dir: t.TempDir()}, "hermod-io", Terminal{Attach: ex.attach("tmux", "attach")}, Streams{In: in}).Connect(ctx)
			if err != nil {
				t.Fatalf("Connect() error: %v", err)
			}
			cancel()
			if cut := ex.lastJoin().Err() != nil; cut != tc.wantCut {
				t.Errorf("join cut by the connect's end: %v, want %v", cut, tc.wantCut)
			}
			if err := l.Suspend(context.Background()); err != nil {
				t.Fatalf("Suspend() error: %v", err)
			}
			if got := ex.leaves(); got != tc.wantLeaves {
				t.Errorf("joins left = %d, want %d", got, tc.wantLeaves)
			}
			if got := ex.running(); got != tc.wantRunning {
				t.Errorf("joins running = %d, want %d", got, tc.wantRunning)
			}
		})
	}
}

// longLine is one line longer than an operating system pipe holds.
var longLine = strings.Repeat("x", 2<<20) + "\n"

func TestLinesReconnect(t *testing.T) {
	// breaks is an In command that reads n bytes of a line and fails, never
	// passing the head on, since its line has no newline yet.
	breaks := func(n int) script {
		return func(_ context.Context, in io.Reader, _, _ io.Writer) error {
			_, _ = io.ReadFull(in, make([]byte, n))
			return errFake
		}
	}
	cases := []struct {
		name       string
		firstIn    script // the first serving's In command; nil reads into the FIFO
		firstOut   script // the first serving's log tail
		before     string // written while the first lease is held
		waitFirst  bool   // the first lease is given up once its relay stopped on its own
		wantFirst  error  // why the first serving stopped
		lines      string // written after the first lease was given up, then the input ends
		wantFIFO   string
		wantSecond error // why the second serving stopped
	}{
		{
			// Longer than a pipe holds, so the write is still under way when
			// the In command fails, and fails with it.
			name:    "a line whose write broke off reaches the next serving whole",
			firstIn: breaks(3), firstOut: untilDone, before: longLine, waitFirst: true, wantFirst: syscall.EPIPE,
			lines: "b\n", wantFIFO: longLine + "b\n", wantSecond: ErrLeft,
		},
		{
			name:    "an In command that ends while no line is on its way stops the serving",
			firstIn: ends("", errFake), firstOut: untilDone, waitFirst: true, wantFirst: errFake,
			lines: "a\n", wantFIFO: "a\n", wantSecond: ErrLeft,
		},
		{
			name:     "lines written while suspended reach the next serving",
			firstOut: untilDone, lines: "a\nb\n", wantFIFO: "a\nb\n", wantSecond: ErrLeft,
		},
		{
			name:     "lines written after the process ended reach the next serving",
			firstOut: ends("", nil), waitFirst: true, wantFirst: ErrEnded,
			lines: "a\nb\n", wantFIFO: "a\nb\n", wantSecond: ErrLeft,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fifo fifo
			var (
				mu        sync.Mutex
				outs, ins int
			)
			ex := &fakeExec{answer: func(args []string) script {
				switch args[0] {
				case "in":
					mu.Lock()
					defer mu.Unlock()
					ins++
					if ins == 1 && tc.firstIn != nil {
						return tc.firstIn
					}
					return fifo.script
				case "out":
					mu.Lock()
					defer mu.Unlock()
					outs++
					if outs == 1 {
						return tc.firstOut
					}
				}
				return untilDone
			}}
			r, w := io.Pipe()
			relay := NewIO(Locks{Dir: t.TempDir()}, "hermod-io", linesOf(ex), Streams{In: r})
			first, err := relay.Connect(context.Background())
			if err != nil {
				t.Fatalf("first Connect() error: %v", err)
			}
			if tc.before != "" {
				go func() { _, _ = io.WriteString(w, tc.before) }()
			}
			if tc.waitFirst {
				<-first.Done()
			}
			if err := first.Err(); !errors.Is(err, tc.wantFirst) {
				t.Errorf("first Err() = %v, want %v", err, tc.wantFirst)
			}
			if err := first.Suspend(context.Background()); err != nil {
				t.Fatalf("Suspend() error: %v", err)
			}
			go func() {
				_, _ = io.WriteString(w, tc.lines)
				_ = w.Close()
			}()
			second, err := relay.Connect(context.Background())
			if err != nil {
				t.Fatalf("second Connect() error: %v", err)
			}
			<-second.Done()
			if err := second.Err(); !errors.Is(err, tc.wantSecond) {
				t.Errorf("second Err() = %v, want %v", err, tc.wantSecond)
			}
			if err := second.Suspend(context.Background()); err != nil {
				t.Fatalf("second Suspend() error: %v", err)
			}
			if got := fifo.String(); got != tc.wantFIFO {
				t.Errorf("FIFO got %d bytes ending %q, want %d ending %q", len(got), tail(got), len(tc.wantFIFO), tail(tc.wantFIFO))
			}
		})
	}
}

// tail is the end of s, short enough to print.
func tail(s string) string { return s[max(0, len(s)-16):] }

// TestIOClose checks that a closed relay's reader of its local input ends,
// whether it waited to hand a line to a serving or was reading, once the
// input is closed too.
func TestIOClose(t *testing.T) {
	cases := []struct {
		name    string
		pending string // written while no serving takes it
	}{
		{name: "a line no serving takes is dropped", pending: "a\n"},
		{name: "a read under way ends with the input", pending: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := &fakeExec{answer: func([]string) script { return untilDone }}
			r, w := io.Pipe()
			relay := NewIO(Locks{Dir: t.TempDir()}, "hermod-io", linesOf(ex), Streams{In: r})
			l, err := relay.Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect() error: %v", err)
			}
			if err := l.Suspend(context.Background()); err != nil {
				t.Fatalf("Suspend() error: %v", err)
			}
			if tc.pending != "" {
				if _, err := io.WriteString(w, tc.pending); err != nil {
					t.Fatalf("write: %v", err)
				}
			}
			relay.Close()
			_ = r.Close()
			select {
			case <-relay.input.ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the reader of the input did not end")
			}
		})
	}
}
