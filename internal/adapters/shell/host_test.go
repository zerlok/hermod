package shell_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/zerlok/hermod/internal/adapters/shell"
	"github.com/zerlok/hermod/internal/adapters/shell/shelltest"
	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// exitError is a command's failure with its exit status.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitError) ExitCode() int { return int(e) }

// TestHostRun checks where a run once runs, what it is given and sends back,
// and how its end is read.
func TestHostRun(t *testing.T) {
	errNoCode := errors.New("no such program")
	cases := []struct {
		name    string
		dir     string
		args    []string
		in      string
		fails   error
		want    workspace.Exit
		wantErr error
	}{
		{name: "in its directory, with its arguments and streams", dir: "/home/u/api", args: []string{"cat"}, in: "hi\n"},
		{name: "where the executor runs by default", args: []string{"cat"}, in: "hi\n"},
		{name: "a program that failed is its exit code", dir: "/tmp", args: []string{"false"}, fails: exitError(3), want: workspace.Exit{Code: 3}},
		{name: "a signal is no exit code", args: []string{"true"}, fails: exitError(-1), wantErr: exitError(-1)},
		{name: "a failure with no exit code", args: []string{"true"}, fails: errNoCode, wantErr: errNoCode},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dir string
			ex := shelltest.Func(func(_ context.Context, ec *shelltest.ExecCtx) error {
				dir = ec.Cmd.Dir
				in, _ := io.ReadAll(ec.Stdin)
				_, _ = ec.Stdout.Write(in)
				_, _ = io.WriteString(ec.Stderr, strings.Join(ec.Cmd.Args, " "))
				return tc.fails
			})
			var out, errOut bytes.Buffer
			got, err := shell.NewHost(ex).Run(context.Background(), tc.dir, tc.args,
				workspace.Streams{In: strings.NewReader(tc.in), Out: &out, Err: &errOut})
			if !errors.Is(err, tc.wantErr) || (err == nil) != (tc.wantErr == nil) {
				t.Fatalf("Run() error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("Run() = %+v, want %+v", got, tc.want)
			}
			if dir != tc.dir {
				t.Errorf("ran in %q, want %q", dir, tc.dir)
			}
			if args := ex.Snapshot().Args(); !reflect.DeepEqual(args, [][]string{tc.args}) {
				t.Errorf("ran %q, want %q", args, [][]string{tc.args})
			}
			if out.String() != tc.in || errOut.String() != strings.Join(tc.args, " ") {
				t.Errorf("streams out %q, err %q; want %q, %q", out.String(), errOut.String(), tc.in, strings.Join(tc.args, " "))
			}
		})
	}
}
