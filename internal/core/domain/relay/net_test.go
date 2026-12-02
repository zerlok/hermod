package relay

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeForwards plays a Net relay's forwards: each records the local port it
// points at, is bound as bind says, and then runs as run says.
type fakeForwards struct {
	// bind is the wait for the forward to be bound, nil for at once; an error
	// is a forward never bound.
	bind func(ctx context.Context) error
	// run is the bound forward until it stops, nil for until ctx ends.
	run func(ctx context.Context) error

	mu   sync.Mutex
	port string
	ran  [][]string
	live int // forwards started and not yet stopped
}

func (f *fakeForwards) Forward(ctx context.Context, remotePort, localPort int) (Forwarding, error) {
	f.mu.Lock()
	f.port = strconv.Itoa(localPort)
	f.ran = append(f.ran, []string{"forward", strconv.Itoa(remotePort)})
	f.live++
	f.mu.Unlock()
	stopped := func() {
		f.mu.Lock()
		f.live--
		f.mu.Unlock()
	}
	if f.bind != nil {
		if err := f.bind(ctx); err != nil {
			stopped()
			return nil, err
		}
	}
	fw := &fakeForwarding{done: make(chan struct{})}
	go func() {
		defer close(fw.done)
		defer stopped()
		if f.run != nil {
			fw.err = f.run(ctx)
			return
		}
		<-ctx.Done()
		fw.err = ctx.Err()
	}()
	return fw, nil
}

type fakeForwarding struct {
	done chan struct{}
	err  error
}

func (f *fakeForwarding) Wait() error {
	<-f.done
	return f.err
}

// address is where the last forward points.
func (f *fakeForwards) address() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return "127.0.0.1:" + f.port
}

// commands is what f forwarded since the last call, and forgets it.
func (f *fakeForwards) commands() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ran := f.ran
	f.ran = nil
	return ran
}

func (f *fakeForwards) running() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live
}

// filterFunc is a Filter made of a function.
type filterFunc func(Call) (Call, error)

func (f filterFunc) Pass(c Call) (Call, error) { return f(c) }

// seen is one call as the local endpoint got it.
type seen struct {
	method, uri, auth, body string
}

func TestNetFilter(t *testing.T) {
	upper := func(b []byte) []byte { return []byte(strings.ToUpper(string(b))) }
	cases := []struct {
		name       string
		filter     filterFunc
		unreached  bool // the local address listens to nothing
		send       string
		wantStatus int
		wantBody   string
		wantSeen   []seen
	}{
		{
			name: "a call passed as the filter rewrote it, and its answer",
			filter: func(c Call) (Call, error) {
				c.Header.Set("Authorization", "Bearer local")
				c.Body = []byte(strings.ReplaceAll(string(c.Body), "/home/u", "/home/me"))
				c.Answer = upper
				return c, nil
			},
			send:       `{"cwd":"/home/u/api"}`,
			wantStatus: http.StatusOK,
			wantBody:   `ANSWER`,
			wantSeen:   []seen{{http.MethodPost, "/hook?q=1", "Bearer local", `{"cwd":"/home/me/api"}`}},
		},
		{
			name:       "a call refused with a status",
			filter:     func(Call) (Call, error) { return Call{}, &Refusal{Status: http.StatusUnauthorized, Reason: "no token"} },
			send:       `{}`,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "a call refused without a status is forbidden",
			filter:     func(Call) (Call, error) { return Call{}, &Refusal{Reason: "no token"} },
			send:       `{}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "a call refused with a status that is no refusal is forbidden",
			filter:     func(Call) (Call, error) { return Call{}, &Refusal{Status: http.StatusOK, Reason: "no token"} },
			send:       `{}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "a call the filter fails on is forbidden",
			filter:     func(Call) (Call, error) { return Call{}, errFake },
			send:       `{}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "a local address that does not answer",
			filter:     func(c Call) (Call, error) { return c, nil },
			unreached:  true,
			send:       `{}`,
			wantStatus: http.StatusBadGateway,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu  sync.Mutex
				got []seen
			)
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				got = append(got, seen{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(body)})
				mu.Unlock()
				_, _ = io.WriteString(w, "answer")
			}))
			defer local.Close()
			address := strings.TrimPrefix(local.URL, "http://")
			if tc.unreached {
				local.Close()
			}
			var fwd fakeForwards
			l, err := NewNet(&fwd, Locks{Dir: t.TempDir()}, "hermod-net", 45001, address, tc.filter).Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect() error: %v", err)
			}
			defer l.Release(context.Background())

			resp, err := http.Post("http://"+fwd.address()+"/hook?q=1", "application/json", strings.NewReader(tc.send))
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if tc.wantBody != "" && string(body) != tc.wantBody {
				t.Errorf("body = %q, want %q", body, tc.wantBody)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(got) != len(tc.wantSeen) {
				t.Fatalf("local endpoint got %+v, want %+v", got, tc.wantSeen)
			}
			for i := range got {
				if got[i] != tc.wantSeen[i] {
					t.Errorf("local endpoint got %+v, want %+v", got[i], tc.wantSeen[i])
				}
			}
		})
	}
}

func TestNetWithoutFilter(t *testing.T) {
	cases := []struct {
		name string
		send string
		want string
	}{
		{"bytes pass both ways as they are", "ping\n", "pong: ping\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				_, _ = io.WriteString(conn, "pong: "+line)
			}()
			var fwd fakeForwards
			l, err := NewNet(&fwd, Locks{Dir: t.TempDir()}, "hermod-net", 45001, ln.Addr().String(), nil).Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect() error: %v", err)
			}
			defer l.Release(context.Background())

			conn, err := net.Dial("tcp", fwd.address())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			if _, err := io.WriteString(conn, tc.send); err != nil {
				t.Fatal(err)
			}
			got, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNetConnection(t *testing.T) {
	cases := []struct {
		name     string
		bind     func(ctx context.Context) error // the fake forward's, nil for at once
		run      func(ctx context.Context) error // the fake forward's, nil for until ctx ends
		timeout  bool                            // the Connect's ctx ends while it waits
		wantErr  bool
		wantMsg  string // a part of the Connect error
		wantDone error  // why Done closed on its own; nil when it stays open
	}{
		{
			name: "the remote port is taken",
			bind: func(context.Context) error {
				return errors.New("remote port forwarding failed for listen port 45001")
			},
			wantErr: true,
			wantMsg: "remote port forwarding failed",
		},
		{
			name:     "the connection drops",
			run:      func(context.Context) error { return errFake },
			wantDone: errFake,
		},
		{
			name:     "a forward that stops cleanly is the remote side ended",
			run:      func(context.Context) error { return nil },
			wantDone: ErrEnded,
		},
		{
			name: "the Connect gives up waiting for the forward",
			bind: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
			timeout: true,
			wantErr: true,
			wantMsg: context.DeadlineExceeded.Error(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fwd := &fakeForwards{bind: tc.bind, run: tc.run}
			locks := t.TempDir()
			ctx := context.Background()
			if tc.timeout {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			}
			l, err := NewNet(fwd, Locks{Dir: locks}, "hermod-net", 45001, "127.0.0.1:1", nil).Connect(ctx)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Connect() error = %v, want an error: %v", err, tc.wantErr)
			}
			if err != nil {
				if !strings.Contains(err.Error(), tc.wantMsg) {
					t.Errorf("Connect() error = %v, want it to say %q", err, tc.wantMsg)
				}
				if held, _ := leased(locks, "hermod-net"); held {
					t.Error("a relay that could not connect is still leased")
				}
				if got := fwd.running(); got != 0 {
					t.Errorf("%d forwards still running after a failed Connect", got)
				}
				return
			}
			if tc.wantDone == nil {
				if isDone(l) {
					t.Errorf("Done closed with %v, want it open", l.Err())
				}
			} else {
				<-l.Done()
				if err := l.Err(); !errors.Is(err, tc.wantDone) {
					t.Errorf("Err() = %v, want %v", err, tc.wantDone)
				}
			}
			if err := l.Release(context.Background()); err != nil {
				t.Errorf("Release() error: %v", err)
			}
		})
	}
}

// TestNetShutdown checks that a filtered Net relay's shutdown, at its last
// lease's release, waits for the calls it serves only within the context the
// release is handed.
func TestNetShutdown(t *testing.T) {
	cases := []struct {
		name    string
		calling bool // a call is still running at the release
		ended   bool // the release's context has ended
		wantErr error
	}{
		{"no call running", false, false, nil},
		{"no call running, past the deadline", false, true, nil},
		{"a running call cut at the context's end", true, true, context.Canceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entered, unblock := make(chan struct{}), make(chan struct{})
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				<-unblock
			}))
			defer local.Close()
			defer close(unblock)
			var fwd fakeForwards
			pass := filterFunc(func(c Call) (Call, error) { return c, nil })
			l, err := NewNet(&fwd, Locks{Dir: t.TempDir()}, "hermod-net", 45001, strings.TrimPrefix(local.URL, "http://"), pass).Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect() error: %v", err)
			}
			if tc.calling {
				go func() {
					if resp, err := http.Post("http://"+fwd.address()+"/hook", "application/json", strings.NewReader(`{}`)); err == nil {
						_ = resp.Body.Close()
					}
				}()
				<-entered
			}
			ctx, cancel := context.WithCancel(context.Background())
			if tc.ended {
				cancel()
			}
			defer cancel()
			if err := l.Release(ctx); !errors.Is(err, tc.wantErr) || (err == nil) != (tc.wantErr == nil) {
				t.Errorf("Release: %v, want %v", err, tc.wantErr)
			}
		})
	}
}
