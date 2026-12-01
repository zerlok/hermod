// Package iosync makes a writer safe for several goroutines to write at once.
package iosync

import (
	"io"
	"os"
	"sync"
)

// Writer is w safe for several goroutines to write at once, each write
// reaching w whole. An *os.File is returned as it is, since it is safe already
// and must stay a file.
func Writer(w io.Writer) io.Writer {
	if _, ok := w.(*os.File); ok {
		return w
	}
	return &locked{w: w}
}

type locked struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *locked) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
