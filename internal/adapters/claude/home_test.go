package claude

import (
	"bufio"
	"context"
	"io"
	"reflect"
	"testing"

	"github.com/zerlok/hermod/internal/core/domain/workspace"
)

// echoRunner is a workspace.Runner whose program sends back each line it reads
// until its input ends, then exits with code.
type echoRunner struct {
	code int
	args chan []string
}

func (r echoRunner) Run(_ context.Context, dir string, args []string, s workspace.Streams) (workspace.Exit, error) {
	r.args <- append([]string{dir}, args...)
	_, _ = io.Copy(s.Out, s.In)
	return workspace.Exit{Code: r.code}, nil
}

// TestStartHome checks the home adapter runs adapterScript in the home over
// its Runner, its input and output reach the caller, and its end is its wait's.
func TestStartHome(t *testing.T) {
	cases := []struct {
		name    string
		code    int
		line    string
		wantErr bool
	}{
		{name: "an adapter that ends well", line: "{\"jsonrpc\":\"2.0\"}\n"},
		{name: "an adapter that fails", code: 2, line: "{}\n", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runs := echoRunner{code: tc.code, args: make(chan []string, 1)}
			s := NewServer(New(Config{Runner: runs}), ServerConfig{})
			in, out, wait, err := s.startHome(context.Background())
			if err != nil {
				t.Fatalf("startHome() error = %v", err)
			}
			if want := []string{"", "sh", "-c", adapterScript, "adapter"}; !reflect.DeepEqual(<-runs.args, want) {
				t.Errorf("ran something other than the adapter script in the home")
			}
			go func() {
				_, _ = io.WriteString(in, tc.line)
				_ = in.Close()
			}()
			got, err := bufio.NewReader(out).ReadString('\n')
			if err != nil || got != tc.line {
				t.Errorf("read %q, %v; want %q", got, err, tc.line)
			}
			if _, err := out.Read(make([]byte, 1)); err == nil {
				t.Errorf("the output did not end with the adapter")
			}
			if err := wait(); (err != nil) != tc.wantErr {
				t.Errorf("wait() = %v, want an error: %v", err, tc.wantErr)
			}
		})
	}
}
