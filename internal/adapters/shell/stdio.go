package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// Input is how a command's stdin is given: InputFrom a reader, a Pipe its caller
// writes to, or InputLines from a channel. A nil Input is the null device.
type Input interface {
	openInput(ctx context.Context, s *Stdio) error
}

type InputFunc func(context.Context, *Stdio) error

func (fn InputFunc) openInput(ctx context.Context, s *Stdio) error { return fn(ctx, s) }

// Output is how a command's stdout or stderr is given: OutputTo a writer, a Pipe its
// caller reads, OutputLines to a channel, or ToStdout for stderr. A nil Output
// is the null device.
type Output interface {
	openOutput(ctx context.Context, s *Stdio) (proc io.Writer, caller io.ReadCloser, err error)
}

type OutputFunc func(context.Context, *Stdio) (proc io.Writer, caller io.ReadCloser, err error)

func (fn OutputFunc) openOutput(ctx context.Context, s *Stdio) (proc io.Writer, caller io.ReadCloser, err error) {
	return fn(ctx, s)
}

// Tee gives the process an output that each of ws receives in full.
func Tee(ws ...io.Writer) Output {
	var w io.Writer
	switch len(ws) {
	case 0:
		return nil
	case 1:
		w = ws[0]
	default:
		w = io.MultiWriter(ws...)
	}
	return OutputFunc(func(ctx context.Context, stdio *Stdio) (proc io.Writer, caller io.ReadCloser, err error) {
		proc = w
		return
	})
}

// Pipe offers the stream on the Execution: the caller writes the input and
// closes it, or reads the output to its end, since the process blocks while
// its output is not read.
var Pipe pipe

type pipe struct{}

// openInput uses an operating system pipe: written to after the process
// ended, it fails instead of blocking.
func (pipe) openInput(_ context.Context, s *Stdio) error {
	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("shell: stdin pipe: %w", err)
	}
	// The caller closes its end: a write after the process ended fails with
	// a broken pipe, as it does to any process that stopped reading.
	s.Stdin, s.in = r, w
	s.inherited = append(s.inherited, r)
	return nil
}

// openOutput pumps the process's pipe into the caller's: the caller may read
// it after the process ended, and it ends once every writer closed it.
func (pipe) openOutput(ctx context.Context, s *Stdio) (io.Writer, io.ReadCloser, error) {
	r, w := io.Pipe()
	p, err := newPumped(w, func(err error) { _ = w.CloseWithError(err) })
	if err != nil {
		return nil, nil, fmt.Errorf("shell: output pipe: %w", err)
	}
	s.inherited = append(s.inherited, p.child)
	s.ends = append(s.ends, func() error {
		// The caller drains its pipe when it chooses, so the run does not wait
		// for it.
		p.cutAfter(ctx, s.delay, func(err error) { _ = w.CloseWithError(err) })
		return nil
	})
	return p.child, r, nil
}

// ToStdout sends stderr where stdout goes, as `2>&1` does. It is an Output for
// stderr only.
var ToStdout toStdout

type toStdout struct{}

func (toStdout) openOutput(_ context.Context, s *Stdio) (io.Writer, io.ReadCloser, error) {
	return s.Stdout, nil, nil
}

var errLineEnd = errors.New("shell: a line holds a line end")

// EncodeInput gives the process v, encoded by e, as its whole input. It is
// encoded as the streams open, so a value that fails to encode fails the run
// before the process starts.
func EncodeInput[T any](e serder.Encoder[T], v T) Input {
	return InputFunc(func(_ context.Context, s *Stdio) error {
		b, err := e.Encode(v)
		if err != nil {
			return fmt.Errorf("shell: can't encode input: %w", err)
		}
		s.Stdin = bytes.NewReader(b)
		return nil
	})
}

// InputLines gives the process each value received on ch as one line, until
// the caller closes ch: the process then reads the end of its input. Values
// sent after the process ended are received and dropped, so a sender never
// blocks on a process that is gone.
func InputLines[T any](ch <-chan T, e serder.Encoder[T]) Input { return inputLines[T]{ch, e} }

type inputLines[T any] struct {
	ch  <-chan T
	enc serder.Encoder[T]
}

func (l inputLines[T]) openInput(ctx context.Context, s *Stdio) error {
	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("shell: stdin pipe: %w", err)
	}
	s.Stdin = r
	s.inherited = append(s.inherited, r)
	pumped := make(chan error, 1)
	go func() { pumped <- l.pump(ctx, w) }()
	s.ends = append(s.ends, func() error {
		// The process is gone, so the pump's writes fail and it only drains;
		// its encoding error, if any, is already known.
		select {
		case err := <-pumped:
			return err
		default:
			return nil
		}
	})
	return nil
}

// pump writes each value until ch closes or the context ends, then closes w.
// After a failed write it keeps receiving, so the sender is not blocked.
func (l inputLines[T]) pump(ctx context.Context, w *os.File) error {
	var failed error
	writing := true
	stop := func() {
		if writing {
			writing = false
			_ = w.Close()
		}
	}
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return failed
		case v, ok := <-l.ch:
			if !ok {
				return failed
			}
			if !writing {
				continue
			}
			line, err := l.enc.Encode(v)
			if err == nil && bytes.IndexByte(line, '\n') >= 0 {
				err = errLineEnd
			}
			if err != nil {
				failed = err
				stop()
				continue
			}
			// A fresh buffer: appending to line could write into the sender's
			// own slice.
			if _, err := w.Write(append(append(make([]byte, 0, len(line)+1), line...), '\n')); err != nil {
				stop()
			}
		}
	}
}

func DecodeOutput[T any](d serder.Decoder[T], v *T) Output {
	return OutputFunc(func(_ context.Context, s *Stdio) (io.Writer, io.ReadCloser, error) {
		var buf bytes.Buffer
		s.ends = append(s.ends, func() error {
			got, err := d.Decode(buf.Bytes())
			if err != nil {
				return fmt.Errorf("shell: can't decode output: %w", err)
			}
			*v = got
			return nil
		})
		return &buf, nil, nil
	})
}

// OutputLines sends each line the process writes on ch as one value, and
// closes ch once the output ended; a last line without its line end is sent
// too. The run waits for its lines: the caller receives until ch closes.
func OutputLines[T any](d serder.Decoder[T], ch chan<- T) Output {
	return OutputFunc(func(ctx context.Context, s *Stdio) (io.Writer, io.ReadCloser, error) {
		w := &lineWriter[T]{ctx: ctx, ch: ch, dec: d}
		var failed error
		p, err := newPumped(w, func(err error) { failed = errors.Join(err, w.finish()) })
		if err != nil {
			return nil, nil, fmt.Errorf("shell: output pipe: %w", err)
		}
		s.inherited = append(s.inherited, p.child)
		s.ends = append(s.ends, func() error {
			// The run waits for its lines, so a line that fails to decode is its
			// error; a receiver that stops reading is given up on with ctx.
			p.cutAfter(ctx, s.delay, func(error) {})
			<-p.done
			return failed
		})
		return p.child, nil, nil
	})
}

// lineWriter turns what a pump copies into values sent on a channel. Only the
// pump calls it.
type lineWriter[T any] struct {
	ctx context.Context
	ch  chan<- T
	dec serder.Decoder[T]
	buf []byte
}

func (w *lineWriter[T]) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	start := 0
	defer func() { w.buf = w.buf[:copy(w.buf, w.buf[start:])] }()
	for {
		i := bytes.IndexByte(w.buf[start:], '\n')
		if i < 0 {
			return len(p), nil
		}
		line := w.buf[start : start+i]
		start += i + 1
		if err := w.send(line); err != nil {
			return len(p), err
		}
	}
}

func (w *lineWriter[T]) send(line []byte) error {
	v, err := w.dec.Decode(line)
	if err != nil {
		return err
	}
	select {
	case w.ch <- v:
		return nil
	case <-w.ctx.Done():
		return w.ctx.Err()
	}
}

// finish sends a last line the process did not end, and closes the channel.
func (w *lineWriter[T]) finish() error {
	defer close(w.ch)
	if len(w.buf) == 0 {
		return nil
	}
	return w.send(w.buf)
}

// Synced is w safe for several executions to write at once: a writer each
// gives as its output is written from one goroutine per execution. An *os.File
// is returned as it is, since it is safe already and must stay a file.
func Synced(w io.Writer) io.Writer {
	if _, ok := w.(*os.File); ok {
		return w
	}
	return &synced{w: w}
}

type synced struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *synced) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// Stdio is a command's streams opened for one run: what the process reads and
// writes, nil for the null device, and the caller's ends of the pipes it
// asked for. An Executor opens it before the process starts and closes it once
// the process and its copying ended.
type Stdio struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	in  io.WriteCloser
	out io.ReadCloser
	err io.ReadCloser

	delay     time.Duration  // how long a child left behind is waited for
	inherited []io.Closer    // process-side files, for the parent to close once the child holds them
	ends      []func() error // what ends each stream after the run

	closeOnce sync.Once
	closeErr  error
}

// OpenStdio opens cmd's streams. ctx bounds what a channel stream waits for.
func OpenStdio(ctx context.Context, cmd Command) (*Stdio, error) {
	s := &Stdio{delay: cmd.waitTimeout()}
	err := s.open(ctx, cmd)
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func (s *Stdio) open(ctx context.Context, cmd Command) error {
	var err error
	if cmd.Stdin != nil {
		if err = cmd.Stdin.openInput(ctx, s); err != nil {
			return err
		}
	}
	if s.Stdout, s.out, err = s.openOutput(ctx, cmd.Stdout); err != nil {
		return err
	}
	if s.Stderr, s.err, err = s.openOutput(ctx, cmd.Stderr); err != nil {
		return err
	}
	return nil
}

func (s *Stdio) openOutput(ctx context.Context, o Output) (io.Writer, io.ReadCloser, error) {
	if o == nil {
		return nil, nil, nil
	}
	return o.openOutput(ctx, s)
}

// notifyStarted closes this process's copies of the files the child now holds, so
// the child's exit is what ends them.
func (s *Stdio) notifyStarted() {
	for _, f := range s.inherited {
		_ = f.Close()
	}
}

// Close ends every stream of the run, once: the caller's reads end, writes
// to stdin fail, and channels close. It returns what failed in a stream.
func (s *Stdio) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		var errs []error
		for _, f := range s.inherited {
			errs = append(errs, ignoreClosed(f.Close()))
		}
		for _, end := range s.ends {
			errs = append(errs, end())
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

func ignoreClosed(err error) error {
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}
