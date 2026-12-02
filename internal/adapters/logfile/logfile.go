// Package logfile is Hermod's own log files on the local workstation: each one
// rotated by size and written by every Hermod process that logs there at once.
//
// Writers share a file without a lock per line: it is opened with O_APPEND and
// every line arrives in one write, which the kernel appends whole. A lock is
// taken only to rotate, by a writer that sees the file past its limit, and the
// size it sees is the file's own, read with fstat, so lines other processes
// wrote count too. A writer that finds the path naming another file than the
// one it holds, because another process rotated it, reopens the path before it
// writes.
package logfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
)

// Limits are when a log rotates and how much of it is kept.
type Limits struct {
	// MaxSize is the size in bytes past which the file rotates. A line is
	// never split, so the file may pass it by the last line written.
	MaxSize int64
	// Keep is how many rotated files are kept, as name.1 (the newest) up to
	// name.Keep; 0 keeps none.
	Keep int
}

// Writer appends to the log at its path, rotating it past its limit. It is
// safe for several goroutines, and every Write is written in one write: a
// caller that hands it whole lines gets whole lines in the file.
type Writer struct {
	path   string
	limits Limits

	mu sync.Mutex
	f  *os.File
	id fs.FileInfo // what f is, to tell whether path still names it
}

// Open opens the log at path for appending, creating it and its directory
// private to the user.
func Open(path string, limits Limits) (*Writer, error) {
	if limits.MaxSize <= 0 || limits.Keep < 0 {
		return nil, fmt.Errorf("log %s: a size limit of %d bytes keeping %d files", path, limits.MaxSize, limits.Keep)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("log %s: %w", path, err)
	}
	w := &Writer{path: path, limits: limits}
	if err := w.reopen(); err != nil {
		return nil, err
	}
	return w, nil
}

// Write appends p in one write, then rotates the file when it has passed its
// limit. A rotation that fails costs only the rotation: p is written.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return 0, os.ErrClosed
	}
	if !w.current() {
		if err := w.reopen(); err != nil {
			return 0, err
		}
	}
	n, err := w.f.Write(p)
	if err != nil {
		return n, err
	}
	if w.passed() {
		_ = w.rotate()
	}
	return n, nil
}

// Close closes the file.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// current reports whether the path still names the file the writer holds.
func (w *Writer) current() bool {
	st, err := os.Stat(w.path)
	return err == nil && os.SameFile(st, w.id)
}

// passed reports whether the file the writer holds has reached its limit.
func (w *Writer) passed() bool {
	st, err := w.f.Stat()
	return err == nil && st.Size() >= w.limits.MaxSize
}

// reopen opens the path, created when it is gone, in place of the file held.
func (w *Writer) reopen() error {
	f, err := os.OpenFile(w.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("log %s: %w", w.path, err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("log %s: %w", w.path, err)
	}
	if w.f != nil {
		_ = w.f.Close()
	}
	w.f, w.id = f, st
	return nil
}

// rotate shifts the rotated files up by one, the oldest dropped, moves the
// file, which has passed its limit, to name.1, and opens a new one. It holds
// an exclusive lock on the file it rotates, and rotates only when the path
// still names that file once it has the lock: a writer that waited while
// another rotated it only reopens.
func (w *Writer) rotate() error {
	fd := int(w.f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX); err != nil {
		return fmt.Errorf("log %s: lock to rotate: %w", w.path, err)
	}
	var err error
	if w.current() {
		err = w.shift()
	}
	_ = syscall.Flock(fd, syscall.LOCK_UN)
	if err != nil {
		return err
	}
	return w.reopen()
}

// shift moves name.i to name.i+1 from the oldest kept down, then the file to
// name.1; with none kept the file is removed.
func (w *Writer) shift() error {
	if w.limits.Keep == 0 {
		return w.remove(w.path)
	}
	if err := w.remove(w.rotated(w.limits.Keep)); err != nil {
		return err
	}
	for i := w.limits.Keep - 1; i >= 1; i-- {
		if err := os.Rename(w.rotated(i), w.rotated(i+1)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("log %s: rotate: %w", w.path, err)
		}
	}
	if err := os.Rename(w.path, w.rotated(1)); err != nil {
		return fmt.Errorf("log %s: rotate: %w", w.path, err)
	}
	return nil
}

func (w *Writer) remove(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("log %s: rotate: %w", w.path, err)
	}
	return nil
}

// rotated is the name of the i-th rotated file, the newest being 1.
func (w *Writer) rotated(i int) string { return w.path + "." + strconv.Itoa(i) }
