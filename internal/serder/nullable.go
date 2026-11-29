package serder

import (
	"encoding/json"
	"reflect"
)

// Nullable is a JSON member read three ways: left out keeps what the other
// side holds, null clears it, and a value replaces it.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type Nullable[T any] struct {
	value T
	state nullState
}

type nullState uint8

const (
	leftOut nullState = iota
	null
	given
)

// Holder is a value that holds another one for a walker to reach into, such
// as a Nullable.
type Holder interface {
	// Held is the value held, addressable; the zero reflect.Value for none.
	Held() reflect.Value
}

// IsZero reports whether the member was left out, which omitzero writes as no
// member at all.
func (n Nullable[T]) IsZero() bool { return n.state == leftOut }

// IsGiven reports whether the member holds a value, neither left out nor null.
func (n Nullable[T]) IsGiven() bool { return n.state == given }

// Held is the value when it is given.
func (n *Nullable[T]) Held() reflect.Value {
	if n.state != given {
		return reflect.Value{}
	}
	return reflect.ValueOf(&n.value).Elem()
}

func (n *Nullable[T]) UnmarshalJSON(b []byte) error {
	if IsNull(b) {
		*n = Nullable[T]{state: null}
		return nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*n = Nullable[T]{value: v, state: given}
	return nil
}

func (n Nullable[T]) MarshalJSON() ([]byte, error) {
	if n.state != given {
		return []byte("null"), nil
	}
	return MarshalJSON(n.value)
}
