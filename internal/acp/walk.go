package acp

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/zerlok/hermod/internal/pathmap"
)

// A field of one of ACP's types says by its acp tag what the walkers here do
// with it, so that no type spells out its own:
//
//   - path: it holds an absolute path; a string, a *string, a []string, or a
//     Nullable of one.
//   - uri: it holds a URI, whose path is mapped when it is a file URI.
//   - required: ACP requires the member. encoding/json reads a missing member
//     as its zero value, which would let a message that lacks, say, its cwd
//     pass as one naming the empty directory; a member is missing when
//     omitzero would leave it out.
//
// A text that only mentions a path, such as a prompt or a title, says what its
// writer wrote and has no tag. A Meta and a Value are free-form: every string
// in them is mapped, at any depth, as an extension or a tool may name a path
// in any member. The walkers reach exported fields only, so a type embeds
// exported types alone: reflect cannot set what an unexported one holds.
type fieldTag struct {
	path, uri, required bool
}

func fieldTagOf(f reflect.StructField) fieldTag {
	var t fieldTag
	for opt := range strings.SplitSeq(f.Tag.Get("acp"), ",") {
		switch opt {
		case "path":
			t.path = true
		case "uri":
			t.uri = true
		case "required":
			t.required = true
		}
	}
	return t
}

// jsonName is the member f is written as; "" for a field with no name of its
// own, such as an embedded type or a union's variant.
func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	return name
}

// nullable is a Nullable, whose value the walkers reach through held.
type nullable interface{ held() reflect.Value }

// mapPaths maps the paths of the value v points to, a copy of a message: each
// pointer, slice and map it passes is replaced by a new one before what it
// holds is mapped, so the message it was copied from keeps its own.
func mapPaths(v any, path func(string) string) {
	mapValue(reflect.ValueOf(v).Elem(), fieldTag{}, path)
}

// mapValue maps v, which is addressable, as a field tagged tag.
func mapValue(v reflect.Value, tag fieldTag, path func(string) string) {
	switch x := v.Addr().Interface().(type) {
	case *Meta:
		if *x != nil {
			// NOTE: pathmap.Value returns a map[string]any for one, so the
			// assertion holds.
			*x = pathmap.Value(map[string]any(*x), freeString(path)).(map[string]any)
		}
		return
	case *Value:
		x.value = pathmap.Value(x.value, freeString(path))
		return
	case nullable:
		if held := x.held(); held.IsValid() {
			mapValue(held, tag, path)
		}
		return
	}
	switch v.Kind() {
	case reflect.String:
		switch {
		case tag.path:
			v.SetString(path(v.String()))
		case tag.uri:
			v.SetString(mapFileURI(v.String(), path))
		}
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		c := reflect.New(v.Type().Elem())
		c.Elem().Set(v.Elem())
		mapValue(c.Elem(), tag, path)
		v.Set(c)
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		c := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(c, v)
		for i := range c.Len() {
			mapValue(c.Index(i), tag, path)
		}
		v.Set(c)
	case reflect.Map:
		if v.IsNil() {
			return
		}
		c := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			item := reflect.New(v.Type().Elem()).Elem()
			item.Set(it.Value())
			mapValue(item, tag, path)
			c.SetMapIndex(it.Key(), item)
		}
		v.Set(c)
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.IsExported() {
				mapValue(v.Field(i), fieldTagOf(f), path)
			}
		}
	}
}

// freeString maps a string of a free-form value: a file URI as one, and any
// other string as a path, which the path map leaves as it is unless it lies
// under a root.
func freeString(path func(string) string) func(string) string {
	return func(s string) string {
		if strings.HasPrefix(s, fileScheme+"://") {
			return mapFileURI(s, path)
		}
		return path(s)
	}
}

// validator is a type of ACP's with a rule of its own that no tag says, such
// as which members go together; validate checks it after its members.
type validator interface{ validate() error }

// validate checks v, a value of one of ACP's types or a pointer to one, as it
// was read: every member tagged required is given, every union holds one
// variant, and every type's own rule holds, at any depth. An error names the
// member it is in.
func validate(v any) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		return validValue(rv.Elem())
	}
	c := reflect.New(rv.Type()).Elem()
	c.Set(rv)
	return validValue(c)
}

// validValue checks v, which is addressable.
func validValue(v reflect.Value) error {
	if n, ok := v.Addr().Interface().(nullable); ok {
		if held := n.held(); held.IsValid() {
			return validValue(held)
		}
		return nil
	}
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			return validValue(v.Elem())
		}
	case reflect.Slice:
		for i := range v.Len() {
			if err := in(fmt.Sprintf("[%d]", i), validValue(v.Index(i))); err != nil {
				return err
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			item := reflect.New(v.Type().Elem()).Elem()
			item.Set(it.Value())
			if err := in(fmt.Sprintf("[%v]", it.Key()), validValue(item)); err != nil {
				return err
			}
		}
	case reflect.Struct:
		return validStruct(v)
	}
	return nil
}

// validStruct checks the members of v, and then v's own rules.
func validStruct(v reflect.Value) error {
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if !f.IsExported() {
			continue
		}
		name := jsonName(f)
		if fieldTagOf(f).required && isZero(v.Field(i)) {
			return fmt.Errorf("%s is required", name)
		}
		if err := in(name, validValue(v.Field(i))); err != nil {
			return err
		}
	}
	if u, ok := v.Addr().Interface().(union); ok {
		if _, err := heldArm(u.arms()); err != nil {
			return err
		}
	}
	if x, ok := v.Addr().Interface().(validator); ok {
		return x.validate()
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
