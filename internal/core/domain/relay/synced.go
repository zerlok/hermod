package relay

import (
	"io"
	"os"
	"sync"
)

// synced is w safe for several remote commands to write at once: each writes
// what it gives from a goroutine of its own. An *os.File is returned as it is,
// since it is safe already and must stay a file.
func synced(w io.Writer) io.Writer {
	if _, ok := w.(*os.File); ok {
		return w
	}
	return &lockedWriter{w: w}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *lockedWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}
