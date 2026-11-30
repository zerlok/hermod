package fsm

import (
	"errors"
	"testing"
)

// state is a state of the test's machine: what it switches to on an event,
// or the error it refuses it with.
type state struct {
	name string
	next string
	err  error
}

func TestFire(t *testing.T) {
	refused := errors.New("refused")
	cases := []struct {
		name      string
		events    []state // each event as the state the machine is in handles it
		wantState string
		wantErr   error // of the last event
	}{
		{"an event that switches", []state{{next: "b"}}, "b", nil},
		{"an event that stays", []state{{}}, "a", nil},
		{"a refused event", []state{{err: refused}}, "a", refused},
		{"an event after a refused one", []state{{err: refused}, {next: "b"}}, "a", ErrAborted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := New(state{name: "a"})
			var err error
			for _, ev := range tc.events {
				_, err = Fire(&m, func(s state) (struct{}, error) {
					if ev.err != nil {
						return struct{}{}, ev.err
					}
					if ev.next != "" {
						m.SetState(state{name: ev.next})
					}
					return struct{}{}, nil
				})
			}
			if !errors.Is(err, tc.wantErr) || m.State().name != tc.wantState {
				t.Errorf("state %q, error %v, want %q and %v", m.State().name, err, tc.wantState, tc.wantErr)
			}
		})
	}
}
