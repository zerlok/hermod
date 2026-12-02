package serder

import (
	"fmt"
	"reflect"
	"strings"
)

// Validator is a type with a rule of its own that no tag says, such as which
// members go together; Validate checks it after its members.
type Validator interface{ Validate() error }

// Validate checks v, a value or a pointer to one, as JSON read it: every
// exported field whose tag under key has the option "required" is given, as
// encoding/json reads a missing member as its zero value; every Union holds
// one variant; and every Validator's rule holds, at any depth. A member is
// missing when omitzero would leave it out. An error names the member it is
// in, as in items[1]: name.
func Validate(v any, key string) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		return validValue(rv.Elem(), key)
	}
	c := reflect.New(rv.Type()).Elem()
	c.Set(rv)
	return validValue(c, key)
}

// Need rejects a required member, named member, that is missing.
func Need(present bool, member string) error {
	if present {
		return nil
	}
	return fmt.Errorf("%s is required", member)
}

// In is err, from checking member, prefixed with its name: an item's index
// follows its list's name, as in locations[0], and any other member's name is
// set off by a colon. A member of no name of its own, "", adds none.
func In(member string, err error) error {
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

// JSONName is the member f is written as; "" for a field with no name of its
// own, such as an embedded type or a union's variant.
func JSONName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	return name
}

// HasOption reports whether f's tag under key lists opt.
func HasOption(f reflect.StructField, key, opt string) bool {
	for o := range strings.SplitSeq(f.Tag.Get(key), ",") {
		if o == opt {
			return true
		}
	}
	return false
}

// validValue checks v, which is addressable.
func validValue(v reflect.Value, key string) error {
	if h, ok := v.Addr().Interface().(Holder); ok {
		if held := h.Held(); held.IsValid() {
			return validValue(held, key)
		}
		return nil
	}
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			return validValue(v.Elem(), key)
		}
	case reflect.Slice:
		for i := range v.Len() {
			if err := In(fmt.Sprintf("[%d]", i), validValue(v.Index(i), key)); err != nil {
				return err
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			item := reflect.New(v.Type().Elem()).Elem()
			item.Set(it.Value())
			if err := In(fmt.Sprintf("[%v]", it.Key()), validValue(item, key)); err != nil {
				return err
			}
		}
	case reflect.Struct:
		return validStruct(v, key)
	}
	return nil
}

// validStruct checks the members of v, and then v's own rules.
func validStruct(v reflect.Value, key string) error {
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if !f.IsExported() {
			continue
		}
		name := JSONName(f)
		if HasOption(f, key, "required") && isZero(v.Field(i)) {
			return fmt.Errorf("%s is required", name)
		}
		if err := In(name, validValue(v.Field(i), key)); err != nil {
			return err
		}
	}
	if u, ok := v.Addr().Interface().(Union); ok {
		if _, err := HeldArm(u.Arms()); err != nil {
			return err
		}
	}
	if x, ok := v.Addr().Interface().(Validator); ok {
		return x.Validate()
	}
	return nil
}

// isZero reports whether v is what omitzero leaves out: by v's own IsZero,
// when its type has one, such as a Nullable's.
func isZero(v reflect.Value) bool {
	if z, ok := v.Interface().(interface{ IsZero() bool }); ok {
		return z.IsZero()
	}
	return v.IsZero()
}
