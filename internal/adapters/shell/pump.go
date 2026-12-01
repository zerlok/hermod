package shell

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"time"
)

// pumped is an output the process writes to an operating system pipe of its
// own, which a pump copies to a sink in this process: the caller's pipe or a
// channel. The process holds a file, so nothing it writes waits on the caller
// and Wait never does; each output ends when its writers close it, whatever
// the other output and Wait are doing.
type pumped struct {
	child  *os.File // the write end the process is given
	parent *os.File // the read end the pump copies from
	sink   io.Writer
	done   chan struct{}
}

// newPumped starts the pump into sink; end is called with the copy's error
// once the pump stopped.
func newPumped(sink io.Writer, end func(error)) (*pumped, error) {
	parent, child, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p := &pumped{child: child, parent: parent, sink: sink, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		err := p.copy()
		_ = p.parent.Close()
		end(err)
	}()
	return p, nil
}

func (p *pumped) copy() error {
	buf := make([]byte, 32*1024)
	for {
		n, err := p.parent.Read(buf)
		if n > 0 {
			if _, werr := p.sink.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case errors.Is(err, os.ErrDeadlineExceeded):
			return p.drain(buf)
		case err != nil:
			return err
		}
	}
}

// drain copies what the pipe already holds, without waiting for more. The
// deadline that cut set fails a read even while data is waiting, so what the
// process wrote before it exited is read here rather than lost.
func (p *pumped) drain(buf []byte) error {
	if err := p.parent.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	raw, err := p.parent.SyscallConn()
	if err != nil {
		return err
	}
	for {
		var n int
		var rerr error
		// Returning true reads once without waiting, since the pipe is
		// non-blocking: an empty pipe gives EAGAIN instead of blocking.
		if err := raw.Read(func(fd uintptr) bool {
			n, rerr = syscall.Read(int(fd), buf)
			return true
		}); err != nil {
			return err
		}
		if errors.Is(rerr, syscall.EINTR) {
			continue
		}
		if n <= 0 || rerr != nil {
			return nil
		}
		if _, err := p.sink.Write(buf[:n]); err != nil {
			return err
		}
	}
}

// cutAfter stops waiting, d after the process ended, for a child it left
// behind that holds the pipe open: what is in the pipe is still delivered, and
// nothing after it. When ctx is done, unblock gives up on a sink nobody drains,
// so the pump ends.
func (p *pumped) cutAfter(ctx context.Context, d time.Duration, unblock func(error)) {
	time.AfterFunc(d, func() {
		_ = p.parent.SetReadDeadline(time.Now())
		if err := ctx.Err(); err != nil {
			unblock(err)
		}
	})
}
