package acp

import (
	"reflect"
	"strings"

	"github.com/zerlok/hermod/internal/core/foundation/pathmap"
	"github.com/zerlok/hermod/internal/core/foundation/secret"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// A field of one of ACP's types says by its acp tag what the walkers here do
// with it, so that no type spells out its own:
//
//   - path: it holds an absolute path; a string, a *string, a []string, or a
//     Nullable of one.
//   - uri: it holds a URI, whose path is mapped when it is a file URI.
//   - secret: it may hold a credential, such as an environment variable's or
//     a header's value; a string, or the values of a slice or map of them. A
//     message shown in a log shows it masked.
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
	path, uri, secret bool
}

// tagKey is the struct tag ACP's types declare their members' roles under.
const tagKey = "acp"

func fieldTagOf(f reflect.StructField) fieldTag {
	return fieldTag{
		path:   serder.HasOption(f, tagKey, "path"),
		uri:    serder.HasOption(f, tagKey, "uri"),
		secret: serder.HasOption(f, tagKey, "secret"),
	}
}

// rewriter is what a walk does with what it reaches: each string, by its
// field's tag, and the content of a Meta or a Value, which is free-form.
type rewriter struct {
	text func(tag fieldTag, s string) string
	free func(v any) any
}

// mapPaths maps the paths of the value v points to, a copy of a message: each
// pointer, slice and map it passes is replaced by a new one before what it
// holds is mapped, so the message it was copied from keeps its own.
func mapPaths(v any, path func(string) string) {
	rewrite(reflect.ValueOf(v).Elem(), fieldTag{}, rewriter{
		text: func(tag fieldTag, s string) string {
			switch {
			case tag.path:
				return path(s)
			case tag.uri:
				return mapFileURI(s, path)
			}
			return s
		},
		free: func(v any) any { return pathmap.Value(v, freeString(path)) },
	})
}

// masked is a copy of v, a value of one of ACP's types, with every string
// tagged secret masked as a secret.Token prints, for a log to show.
func masked(v any) any {
	if v == nil {
		return nil
	}
	c := reflect.New(reflect.TypeOf(v))
	c.Elem().Set(reflect.ValueOf(v))
	rewrite(c.Elem(), fieldTag{}, rewriter{
		text: func(tag fieldTag, s string) string {
			if tag.secret {
				return secret.FromString(s).String()
			}
			return s
		},
		free: func(v any) any { return v },
	})
	return c.Elem().Interface()
}

// rewrite rewrites v, which is addressable, as a field tagged tag. Each
// pointer, slice and map it passes is replaced by a new one before what it
// holds is rewritten, so the value v was copied from keeps its own.
func rewrite(v reflect.Value, tag fieldTag, rw rewriter) {
	switch x := v.Addr().Interface().(type) {
	case *Meta:
		if *x != nil {
			// NOTE: both of a rewriter's free functions return a
			// map[string]any for one, so the assertion holds.
			*x = rw.free(map[string]any(*x)).(map[string]any)
		}
		return
	case *Value:
		x.value = rw.free(x.value)
		return
	case serder.Holder:
		if held := x.Held(); held.IsValid() {
			rewrite(held, tag, rw)
		}
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(rw.text(tag, v.String()))
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		c := reflect.New(v.Type().Elem())
		c.Elem().Set(v.Elem())
		rewrite(c.Elem(), tag, rw)
		v.Set(c)
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		c := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(c, v)
		for i := range c.Len() {
			rewrite(c.Index(i), tag, rw)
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
			rewrite(item, tag, rw)
			c.SetMapIndex(it.Key(), item)
		}
		v.Set(c)
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.IsExported() {
				rewrite(v.Field(i), fieldTagOf(f), rw)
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
