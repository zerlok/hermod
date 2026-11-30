package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// TestOutputs asserts where each Output mode delivers what a process writes.
func TestOutputs(t *testing.T) {
	to := func(b *bytes.Buffer) Output { return Tee(b) }
	cases := []struct {
		name       string
		script     string
		stdout     func(*bytes.Buffer) Output
		stderr     func(*bytes.Buffer) Output
		wantStdout string // what reached the stdout buffer
		wantStderr string // what reached the stderr buffer
	}{
		{"to writers", "echo out; echo err >&2", to, to, "out\n", "err\n"},
		{"stderr to stdout", "echo out; echo err >&2; echo out2", to, func(*bytes.Buffer) Output { return ToStdout }, "out\nerr\nout2\n", ""},
		{"tee to two writers", "echo out", func(b *bytes.Buffer) Output { return Tee(b, b) }, to, "out\nout\n", ""},
		{"null device", "echo out; echo err >&2", func(*bytes.Buffer) Output { return nil }, func(*bytes.Buffer) Output { return nil }, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			cmd := Command{Args: []string{"sh", "-c", tc.script}, Stdout: tc.stdout(&stdout), Stderr: tc.stderr(&stderr)}
			if _, err := Run(context.Background(), NewLocal(), cmd); err != nil {
				t.Fatalf("Run() = %v", err)
			}
			if stdout.String() != tc.wantStdout || stderr.String() != tc.wantStderr {
				t.Errorf("stdout, stderr = %q, %q, want %q, %q", stdout.String(), stderr.String(), tc.wantStdout, tc.wantStderr)
			}
		})
	}
}

// TestLines asserts values cross a process as lines both ways, in order.
func TestLines(t *testing.T) {
	cases := []struct {
		name   string
		script string
		input  []string
		want   []string
	}{
		{"each line back", "cat", []string{"a", "b c", ""}, []string{"a", "b c", ""}},
		{"no input", "cat", nil, nil},
		{"a last line without its end", "printf 'x\\ny'", nil, []string{"x", "y"}},
		{"stderr lines", "cat >&2", []string{"e"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			if _, err := Run(context.Background(), NewLocal(),
				WithArgs("sh", "-c", tc.script), WithStdinStrings(tc.input...), WithStdoutStrings(&got)); err != nil {
				t.Fatalf("Run() = %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("lines = %q, want %q", got, tc.want)
			}
		})
	}
}

// intCodec is a Codec of a type of the caller's own.
type intCodec struct{}

func (intCodec) Encode(v int) ([]byte, error)    { return []byte(strconv.Itoa(v)), nil }
func (intCodec) Decode(line []byte) (int, error) { return strconv.Atoi(string(line)) }

// TestCodecs asserts a Codec of the caller's own carries its type, and that a
// value it cannot carry fails the run.
func TestCodecs(t *testing.T) {
	cases := []struct {
		name    string
		script  string
		want    []int
		wantErr bool
	}{
		{"values of the caller's type", "printf '1\\n2\\n3\\n'", []int{1, 2, 3}, false},
		{"a line that does not decode", "printf '1\\nx\\n'", []int{1}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := make(chan int)
			ex := NewLocal().Exec(context.Background(), Command{Args: []string{"sh", "-c", tc.script}, Stdout: OutputLines(serder.Decoder[int](intCodec{}), out)})
			var got []int
			for v := range out {
				got = append(got, v)
			}
			if err := ex.Wait(); (err != nil) != tc.wantErr {
				t.Errorf("Wait() = %v, want an error: %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("values = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestInputEnds asserts how a run treats its input around the process's end.
func TestInputEnds(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T) error
	}{
		{"strings are the whole input, each ended", func(t *testing.T) error {
			out, err := RunText(context.Background(), NewLocal(), NewCommand(WithArgs("cat"), WithStdinStrings("a", "b")))
			if out.Stdout != "a\nb\n" {
				t.Errorf("stdout = %q", out.Stdout)
			}
			return err
		}},
		{"a pipe written after the process ended fails", func(t *testing.T) error {
			ex := NewLocal().Exec(context.Background(), Command{Args: []string{"true"}, Stdin: Pipe})
			err := ex.Wait()
			if _, werr := ex.Stdin().Write([]byte("late")); werr == nil {
				t.Error("late write accepted")
			}
			return err
		}},
		{"lines sent after the process ended are dropped, not blocking", func(t *testing.T) error {
			in := make(chan string)
			ex := NewLocal().Exec(context.Background(), Command{Args: []string{"true"}, Stdin: InputLines(in, serder.Strings)})
			err := ex.Wait()
			sent := make(chan struct{})
			go func() {
				in <- "late"
				close(in)
				close(sent)
			}()
			select {
			case <-sent:
			case <-time.After(2 * time.Second):
				t.Error("send blocked on a process that ended")
			}
			return err
		}},
		{"a line holding a line end fails the run", func(t *testing.T) error {
			in := make(chan string, 1)
			in <- "a\nb"
			close(in)
			_, err := Run(context.Background(), NewLocal(), Command{Args: []string{"cat"}, Stdin: InputLines(in, serder.Strings)})
			if !errors.Is(err, errLineEnd) {
				t.Errorf("Run() = %v, want %v", err, errLineEnd)
			}
			return nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(t); err != nil {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// TestNeverRanEndsItsStreams asserts an execution that ran nothing gives empty
// pipes and closes its channels, so a reader never waits on it.
func TestNeverRanEndsItsStreams(t *testing.T) {
	errRefused := errors.New("refused")
	cases := []struct {
		name string
		ex   func(cmd Command) Execution
	}{
		{"refused", func(cmd Command) Execution { return NewExecError(context.Background(), cmd, errRefused) }},
		{"dry run", func(cmd Command) Execution { return NewDryRun(io.Discard).Exec(context.Background(), cmd) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := make(chan string)
			ex := tc.ex(Command{Args: []string{"x"}, Stdout: Pipe, Stderr: OutputLines(serder.Strings, lines)})
			if out, err := io.ReadAll(ex.Stdout()); len(out) != 0 || err != nil {
				t.Errorf("stdout = %q, %v, want empty", out, err)
			}
			select {
			case _, open := <-lines:
				if open {
					t.Error("a line from a command that ran nothing")
				}
			case <-time.After(2 * time.Second):
				t.Error("the channel stayed open")
			}
		})
	}
}

// TestSynced asserts writes from several goroutines reach a shared writer
// whole.
func TestSynced(t *testing.T) {
	cases := []struct {
		name    string
		writers int
		writes  int
	}{
		{"many writers", 8, 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := Synced(&buf)
			var wg sync.WaitGroup
			for i := range tc.writers {
				wg.Go(func() {
					for range tc.writes {
						_, _ = fmt.Fprintf(w, "%d\n", i)
					}
				})
			}
			wg.Wait()
			lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
			if len(lines) != tc.writers*tc.writes {
				t.Errorf("%d lines, want %d", len(lines), tc.writers*tc.writes)
			}
		})
	}
}

// TestWaitTimeout asserts the default a command's wait timeout takes.
func TestWaitTimeout(t *testing.T) {
	cases := []struct {
		name string
		cmd  Command
		want time.Duration
	}{
		{"default", Command{}, waitDelay},
		{"with an interrupt", Command{Interrupt: errSignal{}}, interruptGrace},
		{"given", Command{Interrupt: errSignal{}, WaitTimeout: time.Minute}, time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cmd.waitTimeout(); got != tc.want {
				t.Errorf("waitTimeout() = %v, want %v", got, tc.want)
			}
		})
	}
}

// errSignal is an os.Signal for a table.
type errSignal struct{}

func (errSignal) String() string { return "test" }
func (errSignal) Signal()        {}

// TestDecode asserts an output decoded whole sets its value once the run
// ended, and leaves it as it was when the output does not decode.
func TestDecode(t *testing.T) {
	cases := []struct {
		name    string
		script  string
		opt     func(*[]int) CommandOption
		want    []int
		wantErr bool
	}{
		{"stdout decoded", `echo '[1,2]'`, func(v *[]int) CommandOption { return WithStdoutDecode(serder.NewJsonDecoder[[]int](), v) }, []int{1, 2}, false},
		{"stderr decoded", `echo '[3]' >&2`, func(v *[]int) CommandOption { return WithStderrDecode(serder.NewJsonDecoder[[]int](), v) }, []int{3}, false},
		{"output that does not decode", `echo x`, func(v *[]int) CommandOption { return WithStdoutDecode(serder.NewJsonDecoder[[]int](), v) }, []int{0}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := []int{0}
			_, err := Run(context.Background(), NewLocal(), WithArgs("sh", "-c", tc.script), tc.opt(&got))
			if (err != nil) != tc.wantErr {
				t.Fatalf("Run() = %v, want an error: %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("value = %v, want %v", got, tc.want)
			}
		})
	}
}
