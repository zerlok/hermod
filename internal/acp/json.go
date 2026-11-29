package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
)

// decode reads b into v, which points to a value of one of ACP's types, and
// then checks it whole.
func decode(b []byte, v any) error {
	if isNull(b) {
		return errors.New("null where a value is required")
	}
	if err := json.Unmarshal(b, v); err != nil {
		return err
	}
	return validate(v)
}

// check is the first of errs that is not nil.
func check(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// need rejects a required member, named member, that is missing.
func need(present bool, member string) error {
	if present {
		return nil
	}
	return fmt.Errorf("%s is required", member)
}

// in is err, from checking member, prefixed with its name: an item's index
// follows its list's name, as in locations[0], and any other member's name is
// set off by a colon. A member of no name of its own, "", adds none.
func in(member string, err error) error {
	if err == nil || member == "" {
		return err
	}
	if inner, ok := err.(*memberError); ok {
		if strings.HasPrefix(inner.member, "[") {
			return &memberError{member: member + inner.member, err: inner.err}
		}
		return &memberError{member: member + ": " + inner.member, err: inner.err}
	}
	return &memberError{member: member, err: err}
}

// memberError is err found in the member of the path member.
type memberError struct {
	member string
	err    error
}

func (e *memberError) Error() string { return e.member + ": " + e.err.Error() }
func (e *memberError) Unwrap() error { return e.err }

func isNull(b []byte) bool { return bytes.Equal(bytes.TrimSpace(b), []byte("null")) }

// marshal writes v as JSON as it was given: paths and prose may hold '&', '<'
// or '>', which json.Marshal escapes for HTML, and the stream is not HTML.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// decodeNumbers reads b into v keeping each number's digits: a float64 would
// round a large integer, and the other side gets back what it wrote.
func decodeNumbers(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one JSON value")
	}
	return nil
}

// decodeEnum reads b as one of the values ACP declares for T.
func decodeEnum[T ~string](b []byte, v *T, known ...T) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if !slices.Contains(known, T(s)) {
		return fmt.Errorf("%q is not one of %q", s, known)
	}
	*v = T(s)
	return nil
}

// A union of ACP's is an object one member of which, its key, names the
// variant it is; its Go type has a pointer field for each variant, one of them
// set, and lists its arms once for reading, writing and checking it.

// arm is one variant of a union: the tag that names it, "" for the variant
// ACP writes with no tag, how to read it into its field, and the field's
// value when the union holds it.
type arm struct {
	tag   string
	read  func(b []byte) error
	value any
}

// union is a type of ACP's that holds one of its arms; validate rejects one
// that holds none or more than one.
type union interface{ arms() []arm }

// armOf is the arm tag of the variant held in field.
func armOf[T any](tag string, field **T) arm {
	a := arm{tag: tag, read: func(b []byte) error {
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

// The keys of ACP's unions, each the one member that names a variant, so that
// encoding/json reads and writes a key as any other member.
type (
	typeKey struct {
		Tag *string `json:"type,omitzero"`
	}
	outcomeKey struct {
		Tag *string `json:"outcome,omitzero"`
	}
	sessionUpdateKey struct {
		Tag *string `json:"sessionUpdate,omitzero"`
	}
	stateKey struct {
		Tag *string `json:"state,omitzero"`
	}
)

type unionKey interface {
	typeKey | outcomeKey | sessionUpdateKey | stateKey
}

// keyTag is every unionKey without its member's name: Go converts between
// struct types that differ in their field tags only, so a key's tag is read
// and set through it.
type keyTag struct{ Tag *string }

// keyName is the member K names a variant by.
func keyName[K unionKey]() string { return jsonName(reflect.TypeFor[K]().Field(0)) }

// decodeUnion reads b into the arm its key names, or the arm of no tag when it
// has none, and rejects a variant the union does not have: ACP reserves other
// values for its future variants and for extensions, whose members no type
// here declares.
func decodeUnion[K unionKey](b []byte, arms []arm) error {
	var key K
	if err := json.Unmarshal(b, &key); err != nil {
		return err
	}
	var tag string
	given := keyTag(key).Tag
	if given != nil {
		tag = *given
	}
	for _, a := range arms {
		if a.tag == tag {
			return a.read(b)
		}
	}
	if given == nil {
		return fmt.Errorf("%s is required", keyName[K]())
	}
	return fmt.Errorf("%s %q is not one Hermod reads", keyName[K](), tag)
}

// heldArm is the one arm whose variant the union holds; a union that holds
// none, such as a required union member left out, or more than one is
// invalid.
func heldArm(arms []arm) (arm, error) {
	var found []arm
	for _, a := range arms {
		if a.value != nil {
			found = append(found, a)
		}
	}
	if len(found) != 1 {
		return arm{}, errors.New("a union holds no variant, or more than one")
	}
	return found[0], nil
}

// encodeHeld writes the variant the union holds, as it is.
func encodeHeld(arms []arm) (arm, []byte, error) {
	a, err := heldArm(arms)
	if err != nil {
		return arm{}, nil, err
	}
	body, err := marshal(a.value)
	return a, body, err
}

// encodeUnion writes the variant the union holds, with its key naming it
// first, unless it is the variant of no tag.
func encodeUnion[K unionKey](arms []arm) ([]byte, error) {
	a, body, err := encodeHeld(arms)
	if err != nil || a.tag == "" {
		return body, err
	}
	head, err := marshal(K(keyTag{Tag: &a.tag}))
	if err != nil {
		return nil, err
	}
	if bytes.Equal(body, []byte("{}")) {
		return head, nil
	}
	// NOTE: Go embeds no type parameter, so no generic struct holds a key
	// beside the members of any variant, and the two objects are joined:
	// head has one member and body at least one, so one pair of braces
	// around both is one object.
	return slices.Concat(head[:len(head)-1], []byte(","), body[1:]), nil
}

// Meta is ACP's _meta, which every type of ACP's declares: an object whose
// members ACP leaves to the two sides, such as Air's jetbrains.air. It is
// carried whole, every string in it mapped, since an extension may name a
// path in any member.
type Meta map[string]any

// Extensible is embedded by every type of ACP's, to declare its _meta: as an
// untagged embedded field, its _meta is a member of the type's own object.
type Extensible struct {
	Meta Meta `json:"_meta,omitzero"`
}

func (m *Meta) UnmarshalJSON(b []byte) error {
	var members map[string]any
	if err := decodeNumbers(b, &members); err != nil {
		return err
	}
	*m = members
	return nil
}

// Value is a JSON value whose shape ACP leaves open, such as a tool's raw
// input or an error's data. It is carried whole, every string in it mapped as
// in a Meta: a tool names its files in its input, as Air's plan file is.
type Value struct {
	value any
	set   bool
}

// IsZero reports whether the value was left out, which omitzero writes as no
// member at all, apart from a value written as null.
func (v Value) IsZero() bool { return !v.set }

func (v *Value) UnmarshalJSON(b []byte) error {
	v.set = true
	return decodeNumbers(b, &v.value)
}

func (v Value) MarshalJSON() ([]byte, error) { return marshal(v.value) }

// Nullable is a member ACP reads three ways: left out keeps what the other
// side holds, null clears it, and a value replaces it.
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

// IsZero reports whether the member was left out, which omitzero writes as no
// member at all.
func (n Nullable[T]) IsZero() bool { return n.state == leftOut }

// isGiven reports whether the member holds a value, neither left out nor null.
func (n Nullable[T]) isGiven() bool { return n.state == given }

// held is the value, for the walkers to reach into, when it is given; the
// zero reflect.Value otherwise.
func (n *Nullable[T]) held() reflect.Value {
	if n.state != given {
		return reflect.Value{}
	}
	return reflect.ValueOf(&n.value).Elem()
}

func (n *Nullable[T]) UnmarshalJSON(b []byte) error {
	if isNull(b) {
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
	return marshal(n.value)
}

const fileScheme = "file"

// mapFileURI maps the path of a file URI on this workstation; a URI of another
// scheme, one that does not parse, or one naming another host is left as
// written.
func mapFileURI(s string, path func(string) string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != fileScheme || (u.Host != "" && u.Host != "localhost") {
		return s
	}
	mapped := path(u.Path)
	if mapped == u.Path {
		return s
	}
	u.Path, u.RawPath = mapped, ""
	return u.String()
}
