package serder

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// A union is a JSON object one member of which, its key, names the variant it
// is. Its Go type has a pointer field for each variant, one of them set, and
// lists its arms once for reading, writing and checking it.

// Arm is one variant of a union: the tag that names it, "" for the variant
// written with no tag, how to read it into its field, and the field's value
// when the union holds it.
type Arm struct {
	tag   string
	read  func(b []byte) error
	value any
}

// Union is a type that holds one of its arms; Validate rejects one that holds
// none or more than one.
type Union interface{ Arms() []Arm }

// ArmOf is the arm tag of the variant held in field.
func ArmOf[T any](tag string, field **T) Arm {
	a := Arm{tag: tag, read: func(b []byte) error {
		v := new(T)
		if err := json.Unmarshal(b, v); err != nil {
			return err
		}
		*field = v
		return nil
	}}
	if *field != nil {
		a.value = *field
	}
	return a
}

// DecodeUnion reads b into the arm its key member names, or the arm of no tag
// when it has none, and rejects a variant the union does not have.
func DecodeUnion(b []byte, key string, arms []Arm) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(b, &members); err != nil {
		return err
	}
	var tag string
	raw, given := members[key]
	if given && IsNull(raw) {
		given = false
	}
	if given {
		if err := json.Unmarshal(raw, &tag); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	for _, a := range arms {
		if a.tag == tag {
			return a.read(b)
		}
	}
	if !given {
		return fmt.Errorf("%s is required", key)
	}
	return fmt.Errorf("%s %q is not a variant read here", key, tag)
}

// HeldArm is the one arm whose variant the union holds; a union that holds
// none, such as a required union member left out, or more than one is
// invalid.
func HeldArm(arms []Arm) (Arm, error) {
	var found []Arm
	for _, a := range arms {
		if a.value != nil {
			found = append(found, a)
		}
	}
	if len(found) != 1 {
		return Arm{}, errors.New("a union holds no variant, or more than one")
	}
	return found[0], nil
}

// EncodeHeld writes the variant the union holds, as it is, without its key.
func EncodeHeld(arms []Arm) ([]byte, error) {
	_, body, err := encodeHeld(arms)
	return body, err
}

func encodeHeld(arms []Arm) (Arm, []byte, error) {
	a, err := HeldArm(arms)
	if err != nil {
		return Arm{}, nil, err
	}
	body, err := MarshalJSON(a.value)
	return a, body, err
}

// EncodeUnion writes the variant the union holds, with its key member naming
// it first, unless it is the variant of no tag.
func EncodeUnion(key string, arms []Arm) ([]byte, error) {
	a, body, err := encodeHeld(arms)
	if err != nil || a.tag == "" {
		return body, err
	}
	head, err := MarshalJSON(map[string]string{key: a.tag})
	if err != nil {
		return nil, err
	}
	if bytes.Equal(body, []byte("{}")) {
		return head, nil
	}
	// NOTE: head has one member and body at least one, so one pair of braces
	// around both is one object.
	return slices.Concat(head[:len(head)-1], []byte(","), body[1:]), nil
}
