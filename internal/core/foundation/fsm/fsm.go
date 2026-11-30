// Package fsm is the state pattern: a state is a type, an event is a method
// of it, and a state decides itself whether to switch and to which state. A
// Machine holds the current state and is the one place it changes.
package fsm

import "errors"

// Control is what a state is handed with every event: the machine it belongs
// to. The state switches by setting the state it moves to; an event that sets
// nothing leaves the machine where it was.
type Control[S any] interface {
	SetState(state S)
	// Abort marks the machine aborted: it takes no event any more. No state
	// calls it; whoever holds the machine does, when an event fails.
	Abort()
}

// Machine holds the current state of S.
type Machine[S any] struct {
	state   S
	aborted bool
}

var _ Control[any] = (*Machine[any])(nil)

// New is a machine in state initial.
func New[S any](initial S) Machine[S] { return Machine[S]{state: initial} }

// State is the current state.
func (m *Machine[S]) State() S { return m.state }

func (m *Machine[S]) SetState(state S) { m.state = state }

func (m *Machine[S]) Abort() { m.aborted = true }

// ErrAborted is an event handed to a machine an earlier event failed on. A
// failed event may have left the state's data half changed, so nothing more
// is decided from it.
var ErrAborted = errors.New("fsm: the machine was aborted by an earlier error")

// Fire hands an event to the current state, unless the machine was aborted,
// and aborts it when the event fails.
func Fire[S, R any](m *Machine[S], event func(S) (R, error)) (R, error) {
	var zero R
	if m.aborted {
		return zero, ErrAborted
	}
	r, err := event(m.state)
	if err != nil {
		m.Abort()
	}
	return r, err
}
