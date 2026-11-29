package claude

import (
	"sync"

	"github.com/zerlok/hermod/internal/proxy"
)

// inbox hands its reader what was pushed, in order: messages on out, and the
// returns of calls run between them, so a return keeps its place among the
// messages. A push never waits for the reader, so the adapter's connection,
// which several chats share, is never held by one of them.
type inbox struct {
	out chan proxy.Inbound

	mu      sync.Mutex
	items   []item
	more    chan struct{} // signalled once per push
	closing bool          // closed: what is queued is delivered, then out closes
	quit    chan struct{} // closed: nothing more is delivered
	quitted bool
}

// item is one thing an inbox delivers: a message, or a return to run.
type item struct {
	in  proxy.Inbound
	ret func()
}

func newInbox() *inbox {
	b := &inbox{out: make(chan proxy.Inbound), more: make(chan struct{}, 1), quit: make(chan struct{})}
	go b.deliver()
	return b
}

func (b *inbox) push(in proxy.Inbound) { b.add(item{in: in}) }

// pushReturn runs ret once everything pushed before it is delivered.
func (b *inbox) pushReturn(ret func()) { b.add(item{ret: ret}) }

func (b *inbox) add(it item) {
	b.mu.Lock()
	if b.closing {
		b.mu.Unlock()
		if it.ret != nil {
			// A return still answers its caller, after the chat has ended.
			go it.ret()
		}
		return
	}
	b.items = append(b.items, it)
	b.mu.Unlock()
	select {
	case b.more <- struct{}{}:
	default:
	}
}

// close delivers what is queued, and then closes out.
func (b *inbox) close() {
	b.mu.Lock()
	b.closing = true
	b.mu.Unlock()
	select {
	case b.more <- struct{}{}:
	default:
	}
}

// closeAfterReturns is close: what was queued, returns included, comes first.
func (b *inbox) closeAfterReturns() { b.close() }

// abort stops delivering at once, for a reader that has gone.
func (b *inbox) abort() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.quitted {
		b.quitted = true
		close(b.quit)
	}
}

func (b *inbox) deliver() {
	defer close(b.out)
	for {
		b.mu.Lock()
		if len(b.items) == 0 {
			closing := b.closing
			b.mu.Unlock()
			if closing {
				return
			}
			select {
			case <-b.more:
				continue
			case <-b.quit:
				return
			}
		}
		it := b.items[0]
		b.items = b.items[1:]
		b.mu.Unlock()
		if it.ret != nil {
			it.ret()
			continue
		}
		select {
		case b.out <- it.in:
		case <-b.quit:
			return
		}
	}
}
