package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Locks is where the leases of relays are kept on this workstation, and the
// process that takes them.
type Locks struct {
	Dir    string // the directory of the lock files
	Holder Holder // this process, as every lease it takes records it
}

// Holder is a process that holds a lease, as the lease's record names it.
type Holder struct {
	PID     int
	Command []string // its command line, program first
}

// recordsSuffix names, after a relay's name, the directory of its holders'
// records. A relay's name holds no '.', so no relay is named like one.
const recordsSuffix = ".holders"

// newPrefix starts the name of a record being written; a reader skips it.
const newPrefix = "."

// recordFile is a record as it is written: JSON, so a command line holding any
// character is read back word for word.
type recordFile struct {
	PID     int      `json:"pid"`
	Command []string `json:"command"`
}

// record is one lease's record of its holder: a file in the relay's records
// directory, locked exclusively for as long as the lease is held. The lock,
// not the file, says the holder is alive: the kernel drops it with a process
// that dies, so a killed process's record is never read as a holder.
type record struct {
	f *os.File
}

// writeRecord records holder as the holder of one lease on name in dir. The
// record is written and locked under a name readers skip, then renamed into
// place, so no reader finds it unlocked or half written. Records whose
// holders died are removed first, as no one else would.
func writeRecord(dir, name string, holder Holder) (*record, error) {
	recs := filepath.Join(dir, name+recordsSuffix)
	if err := os.MkdirAll(recs, 0o700); err != nil {
		return nil, err
	}
	sweep(recs)
	f, err := os.CreateTemp(recs, newPrefix+"*")
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*record, error) {
		_ = os.Remove(f.Name())
		_ = f.Close()
		return nil, fmt.Errorf("record the holder: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fail(err)
	}
	if err := json.NewEncoder(f).Encode(recordFile(holder)); err != nil {
		return fail(err)
	}
	placed := filepath.Join(recs, strings.TrimPrefix(filepath.Base(f.Name()), newPrefix))
	if err := os.Rename(f.Name(), placed); err != nil {
		return fail(err)
	}
	return &record{f: f}, nil
}

// drop removes the record and gives up its lock; a nil record has nothing to
// drop.
func (r *record) drop() error {
	if r == nil {
		return nil
	}
	// The file was renamed after it was opened, so its name is the one it
	// was placed under.
	placed := filepath.Join(filepath.Dir(r.f.Name()), strings.TrimPrefix(filepath.Base(r.f.Name()), newPrefix))
	err := os.Remove(placed)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return errors.Join(err, r.f.Close())
}

// sweep removes the records in recs whose holders died. Removing them is
// best effort: one left is skipped by every reader all the same.
func sweep(recs string) {
	entries, err := os.ReadDir(recs)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), newPrefix) {
			continue
		}
		p := filepath.Join(recs, e.Name())
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			_ = os.Remove(p)
		}
		_ = f.Close()
	}
}

// Holders reads, from the lock files in dir, the processes that hold a lease
// on each relay, by the relay's name. A relay no live process holds is left
// out. It only reads: a record whose holder died is skipped, not removed.
func Holders(dir string) (map[string][]Holder, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string][]Holder{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the leases: %w", err)
	}
	all := map[string][]Holder{}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), recordsSuffix)
		if !ok || !e.IsDir() {
			continue
		}
		held, err := holdersOf(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read the leases of %s: %w", name, err)
		}
		if len(held) > 0 {
			all[name] = held
		}
	}
	return all, nil
}

// holdersOf reads the live records in recs, ordered by PID.
func holdersOf(recs string) ([]Holder, error) {
	entries, err := os.ReadDir(recs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var held []Holder
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), newPrefix) {
			continue
		}
		h, alive, err := readRecord(filepath.Join(recs, e.Name()))
		if err != nil {
			return nil, err
		}
		if alive {
			held = append(held, h)
		}
	}
	sort.SliceStable(held, func(i, j int) bool { return held[i].PID < held[j].PID })
	return held, nil
}

// readRecord reads the record at p; alive is false for a record whose holder
// died or that was removed meanwhile.
func readRecord(p string) (h Holder, alive bool, err error) {
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Holder{}, false, nil
	}
	if err != nil {
		return Holder{}, false, err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	switch {
	case err == nil:
		return Holder{}, false, nil
	case !errors.Is(err, syscall.EWOULDBLOCK):
		return Holder{}, false, err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return Holder{}, false, err
	}
	var rec recordFile
	if err := json.Unmarshal(b, &rec); err != nil {
		return Holder{}, false, fmt.Errorf("record %s: %w", filepath.Base(p), err)
	}
	return Holder(rec), true, nil
}
