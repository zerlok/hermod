package relay

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// TestSynced asserts writes from several goroutines reach a shared writer
// whole.
func TestSynced(t *testing.T) {
	cases := []struct {
		name    string
		writers int
		writes  int
	}{
		{"many writers", 8, 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := synced(&buf)
			var wg sync.WaitGroup
			for i := range tc.writers {
				wg.Go(func() {
					for range tc.writes {
						_, _ = fmt.Fprintf(w, "%d\n", i)
					}
				})
			}
			wg.Wait()
			lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
			if len(lines) != tc.writers*tc.writes {
				t.Errorf("%d lines, want %d", len(lines), tc.writers*tc.writes)
			}
		})
	}
}
