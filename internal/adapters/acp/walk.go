package acp

import (
	"reflect"
	"strings"

	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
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
	path, uri bool
}

// tagKey is the struct tag ACP's types declare their members' roles under.
const tagKey = "acp"

func fieldTagOf(f reflect.StructField) fieldTag {
	return fieldTag{path: serder.HasOption(f, tagKey, "path"), uri: serder.HasOption(f, tagKey, "uri")}
}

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
	case serder.Holder:
		if held := x.Held(); held.IsValid() {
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

// validate checks v, a value of one of ACP's types or a pointer to one, as it
// was read: every member tagged required is given, every union holds one
// variant, and every type's own rule holds, at any depth. An error names the
// member it is in.
func validate(v any) error { return serder.Validate(v, tagKey) }
