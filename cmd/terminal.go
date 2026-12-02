package cmd

import (
	"os"
	"syscall"
	"unsafe"
)

// isTerminal reports whether f is a terminal: whether it has terminal
// attributes to read. A character device that is none, such as /dev/null,
// has none.
func isTerminal(f *os.File) bool {
	_, err := fileAttrs{f}.get()
	return err == nil
}

// keepTerminal saves the terminal attributes of attrs and returns what puts
// them back. It is the last guard for a join cut short: an ssh killed before
// it restored the tty leaves it in the raw mode it set. Only attributes that
// changed are put back, so a Hermod in a background job, which the terminal
// stops when it sets them, leaves an unchanged terminal alone. Input that is
// no terminal has nothing to keep.
func keepTerminal(attrs terminalAttrs) (restore func()) {
	saved, err := attrs.get()
	if err != nil {
		return func() {}
	}
	return func() {
		now, err := attrs.get()
		if err != nil || now == saved {
			return
		}
		// A terminal gone with a hangup cannot be restored, and needs no
		// restoring.
		_ = attrs.set(saved)
	}
}

// terminalAttrs reads and sets one terminal's attributes.
type terminalAttrs interface {
	get() (syscall.Termios, error)
	set(syscall.Termios) error
}

// fileAttrs are the attributes of the terminal f is.
type fileAttrs struct{ f *os.File }

func (a fileAttrs) get() (syscall.Termios, error) {
	var attrs syscall.Termios
	return attrs, a.ioctl(ioctlGetTermios, &attrs)
}

func (a fileAttrs) set(attrs syscall.Termios) error {
	return a.ioctl(ioctlSetTermios, &attrs)
}

func (a fileAttrs) ioctl(req uintptr, attrs *syscall.Termios) error {
	// NOTE: the ioctl reads or writes the Termios at attrs and keeps no
	// reference to it, so passing its address as a uintptr for the call's
	// duration is safe.
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, a.f.Fd(), req, uintptr(unsafe.Pointer(attrs)))
	if errno != 0 {
		return errno
	}
	return nil
}
