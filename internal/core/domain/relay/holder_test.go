package relay

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
)

// TestHolders checks that every lease records its holder for as long as it is
// held, and that a record no lock keeps alive, as a killed holder leaves, is
// never read as a holder.
func TestHolders(t *testing.T) {
	attach := Holder{PID: 101, Command: []string{"hermod", "attach", "prod-box"}}
	acp := Holder{PID: 202, Command: []string{"hermod", "air", "acp", "claude"}}
	standIn := Holder{PID: 303, Command: []string{"claude", "--resume", "a b"}}
	type take struct {
		relay  string
		holder Holder
		keep   bool // held when the holders are read; given up before otherwise
	}
	cases := []struct {
		name  string
		takes []take
		dead  map[string][]Holder // records written with no lock on them, by relay
		want  map[string][]Holder
	}{
		{name: "no lease ever taken", want: map[string][]Holder{}},
		{
			name: "holders by relay, in PID order",
			takes: []take{
				{testName, acp, true}, {testName, attach, true}, {"hermod-net-9000", attach, true},
			},
			want: map[string][]Holder{testName: {attach, acp}, "hermod-net-9000": {attach}},
		},
		{
			name:  "two leases of one process count twice",
			takes: []take{{testName, attach, true}, {testName, attach, true}},
			want:  map[string][]Holder{testName: {attach, attach}},
		},
		{
			name:  "a lease given up is no holder",
			takes: []take{{testName, attach, false}, {testName, standIn, true}, {"hermod-io-w", acp, false}},
			want:  map[string][]Holder{testName: {standIn}},
		},
		{
			name:  "a holder that died is skipped",
			takes: []take{{testName, standIn, true}},
			dead:  map[string][]Holder{testName: {attach}, "hermod-gone": {acp}},
			want:  map[string][]Holder{testName: {standIn}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for relay, hs := range tc.dead {
				for _, h := range hs {
					rec, err := writeRecord(dir, relay, h)
					if err != nil {
						t.Fatal(err)
					}
					// Its file stays, as a killed process leaves it, while the
					// kernel drops its lock.
					if err := rec.f.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, tk := range tc.takes {
				l, err := takeLock(context.Background(), Locks{Dir: dir, Holder: tk.holder}, tk.relay, false)
				if err != nil {
					t.Fatalf("takeLock(%s) error: %v", tk.relay, err)
				}
				if !tk.keep {
					if err := l.close(); err != nil {
						t.Fatal(err)
					}
					continue
				}
				t.Cleanup(func() { _ = l.close() })
			}
			got, err := Holders(dir)
			if err != nil {
				t.Fatalf("Holders() error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Holders() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestHoldersReads checks what a read makes of the files it finds: a
// directory no lease was taken in is no holder, a record still being written
// is skipped, and a live record that cannot be parsed fails the read.
func TestHoldersReads(t *testing.T) {
	cases := []struct {
		name    string
		write   map[string]string // files under the lock directory, by path, a record locked by the test
		want    map[string][]Holder
		wantErr bool
	}{
		{name: "no lock directory", want: map[string][]Holder{}},
		{name: "a lock file alone", write: map[string]string{testName: ""}, want: map[string][]Holder{}},
		{name: "a record being written is skipped", write: map[string]string{testName + recordsSuffix + "/.x": "{"}, want: map[string][]Holder{}},
		{name: "an unreadable live record", write: map[string]string{testName + recordsSuffix + "/x": "{"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "lease")
			for p, content := range tc.write {
				full := filepath.Join(dir, p)
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				if filepath.Dir(p) != "." {
					l := lockFile(t, full)
					t.Cleanup(func() { _ = l.Close() })
				}
			}
			got, err := Holders(dir)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Holders() error = %v, want an error: %v", err, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Holders() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// lockFile holds an exclusive lock on the file at p, as a live holder does.
func lockFile(t *testing.T, p string) *os.File {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return f
}
