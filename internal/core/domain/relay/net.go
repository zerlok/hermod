package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// Call is one HTTP call through a filtered Net relay.
type Call struct {
	Method string
	URI    string // the request URI: path and query
	Header http.Header
	Body   []byte
	// Answer rewrites the body of the local answer on its way back to the
	// remote; nil passes it as it is.
	Answer func([]byte) []byte
}

// Refusal is a call a Filter does not let through, answered with Status, or
// with 403 Forbidden when Status is no 4xx or 5xx.
type Refusal struct {
	Status int
	Reason string
}

func (r *Refusal) Error() string { return fmt.Sprintf("refused (%d): %s", r.Status, r.Reason) }

// Filter decides what a Net relay lets through: given a call that arrived on
// the remote port, it returns the call to make to the local address, or
// refuses it with a *Refusal; any other error refuses it as forbidden.
type Filter interface {
	Pass(Call) (Call, error)
}

// netTimeout bounds a call's round trip to the local address, and how long a
// call's header may take to arrive. The callers on the remote, such as an
// agent's hooks, give up within seconds; this only keeps a call from
// outliving them.
const netTimeout = 10 * time.Second

// maxBody bounds a call's body read into memory. An agent's hooks carry tool
// inputs and responses, so the bound is generous.
const maxBody = 64 << 20

// Forwards carry a port on the remote to this workstation.
type Forwards interface {
	// Forward binds remotePort on the remote's loopback to localPort on this
	// workstation's loopback, and returns once the remote port is bound, or
	// with why it is not, such as another process holding it. The forward
	// lasts until ctx ends or it stops on its own.
	Forward(ctx context.Context, remotePort, localPort int) (Forwarding, error)
}

// Forwarding is a bound forward.
type Forwarding interface {
	// Wait waits until the forward stopped and is why: nil for a remote side
	// that ended cleanly.
	Wait() error
}

// Net is a Net relay: a forward from a port on the remote to a listener in
// this process, which passes each call to a local address, through a Filter
// when it has one. Nothing outside this process can buffer for it, so it is
// never Disconnected: the last lease given up removes it, suspended or
// released.
type Net struct {
	forwards   Forwards
	remotePort int
	local      string // host:port
	filter     Filter
	leases     leases
}

// NewNet is the Net relay named name from remotePort on the remote forwards
// reach to the local address local (host:port), through filter unless it is
// nil; the lock files of its leases are in locks.
func NewNet(forwards Forwards, locks, name string, remotePort int, local string, filter Filter) *Net {
	r := &Net{forwards: forwards, remotePort: remotePort, local: local, filter: filter}
	r.leases = newLeases(name, locks, false)
	return r
}

// Connect leases the relay, starting its listener and its connection for the
// first lease this process takes. It fails when the remote port cannot be
// bound, such as when another process took it.
func (r *Net) Connect(ctx context.Context) (Lease, error) { return r.leases.connect(ctx, r) }

func (r *Net) make(context.Context) error { return nil }

// suspend and release have nothing to do: stopping what serves the relay, the
// listener and the forward, removed it.
func (r *Net) suspend(context.Context) error { return nil }

func (r *Net) release(context.Context) error { return nil }

func (r *Net) serve(ctx context.Context) (*serving, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("relay: listen: %w", err)
	}
	srv, sctx := newServing(ctx)
	if r.filter == nil {
		srv.run(func() error { return r.proxy(sctx, ln) })
	} else {
		r.serveHTTP(srv, ln)
	}
	// NOTE: a "tcp" listener's address is always a *net.TCPAddr.
	port := ln.Addr().(*net.TCPAddr).Port
	if err := r.forward(sctx, srv, port); err != nil {
		return nil, errors.Join(err, srv.stop(ctx))
	}
	return srv, nil
}

// forward starts the forward to port, which lasts as long as the serving of
// sctx, and has the serving wait on it.
func (r *Net) forward(sctx context.Context, srv *serving, port int) error {
	f, err := r.forwards.Forward(sctx, r.remotePort, port)
	if err != nil {
		return fmt.Errorf("relay: forward remote port %d: %w", r.remotePort, err)
	}
	srv.run(func() error { return ended(f.Wait()) })
	return nil
}

// proxy passes each connection to the listener on to the local address,
// byte for byte, until ctx ends.
func (r *Net) proxy(ctx context.Context, ln net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Go(func() { r.pipe(ctx, conn) })
	}
}

// pipe copies between one remote caller and the local address both ways.
func (r *Net) pipe(ctx context.Context, remote net.Conn) {
	defer remote.Close()
	var d net.Dialer
	local, err := d.DialContext(ctx, "tcp", r.local)
	if err != nil {
		return
	}
	defer local.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = remote.Close()
		_ = local.Close()
	})
	defer stop()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(local, remote)
		closeWrite(local)
		close(done)
	}()
	_, _ = io.Copy(remote, local)
	closeWrite(remote)
	<-done
}

func closeWrite(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
}

// serveHTTP serves each call to the listener through the filter until the
// serving stops.
func (r *Net) serveHTTP(srv *serving, ln net.Listener) {
	server := &http.Server{
		Handler:           filtered{filter: r.filter, local: r.local, client: &http.Client{Timeout: netTimeout}},
		ReadHeaderTimeout: netTimeout,
	}
	srv.shutdown = func(ctx context.Context) error {
		err := server.Shutdown(ctx)
		if err != nil {
			// The calls still running are cut, as the process's end would cut
			// them.
			err = errors.Join(err, server.Close())
		}
		return err
	}
	srv.run(func() error {
		err := server.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})
}

// filtered is the handler of a filtered Net relay.
type filtered struct {
	filter Filter
	local  string
	client *http.Client
}

func (h filtered) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(io.LimitReader(req.Body, maxBody))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	call, err := h.filter.Pass(Call{Method: req.Method, URI: req.URL.RequestURI(), Header: req.Header.Clone(), Body: body})
	if err != nil {
		var refusal *Refusal
		if errors.As(err, &refusal) {
			// A status that is no refusal would either let the call look
			// answered or, outside HTTP's range, make the server drop the
			// connection instead of answering.
			status := refusal.Status
			if status < 400 || status > 599 {
				status = http.StatusForbidden
			}
			http.Error(w, http.StatusText(status), status)
			return
		}
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	out, err := http.NewRequestWithContext(req.Context(), call.Method, "http://"+h.local+call.URI, bytes.NewReader(call.Body))
	if err != nil {
		http.Error(w, "bad call", http.StatusBadGateway)
		return
	}
	out.Header = call.Header.Clone()
	resp, err := h.client.Do(out)
	if err != nil {
		http.Error(w, "local endpoint unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		http.Error(w, "local endpoint answer", http.StatusBadGateway)
		return
	}
	if call.Answer != nil {
		answer = call.Answer(answer)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(answer)
}
