// Package env holds variables as key and value pairs, and is the one place
// that splits and joins KEY=VALUE. A value may be a secret.Token, which prints
// as a mask wherever the variables are formatted, so a dry-run plan, a log
// line or an error that shows them never shows a credential.
package envs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"slices"
	"strings"

	"github.com/zerlok/hermod/internal/secret"
)

// Value is one variable's value: plain text, or a token that prints masked.
type Value struct {
	text   string
	token  secret.Token
	secret bool
}

// IsSecret reports whether the value prints masked.
func (v Value) IsSecret() bool { return v.secret }

// Reveal returns the value as the program that runs with it reads it. Call it
// only where the value is handed to that program.
func (v Value) Reveal() string {
	if v.secret {
		return v.token.Reveal()
	}
	return v.text
}

// String is the plain text, or the token's mask.
func (v Value) String() string {
	if v.secret {
		return v.token.String()
	}
	return v.text
}

// GoString keeps a secret masked under %#v.
func (v Value) GoString() string { return fmt.Sprintf("%q", v.String()) }

// Format keeps a secret masked under every verb, %x and %q included, which
// would otherwise print the fields of the struct.
func (v Value) Format(f fmt.State, verb rune) {
	if verb == 'v' && f.Flag('#') {
		_, _ = io.WriteString(f, v.GoString())
		return
	}
	_, _ = fmt.Fprintf(f, fmt.FormatString(f, verb), v.String())
}

// MarshalText keeps a secret masked in a display encoding.
func (v Value) MarshalText() ([]byte, error) { return []byte(v.String()), nil }

// WorkerDir is the variable the worker sets to its own directory, an absolute
// path on the remote, for the process it starts.
const WorkerDir = "HERMOD_WORKER_DIR"

// Var is one variable.
type Var struct {
	Key   string
	Value Value
	unset bool
}

func (v Var) IsSet() bool { return !v.unset }

func (v Var) IsSecret() bool {
	return v.Value.IsSecret()
}

func (v Var) Render(render func(v Value) string) string {
	if v.unset {
		return ""
	}
	return fmt.Sprintf("%s=%s", v.Key, render(v.Value))
}

func (v Var) Reveal() string {
	return v.Render(Value.Reveal)
}

// String is the plain text, or the token's mask.
func (v Var) String() string {
	return v.Render(Value.String)
}

// GoString keeps a secret masked under %#v.
func (v Var) GoString() string { return fmt.Sprintf("%q", v.String()) }

// Format keeps a secret masked under every verb, %x and %q included, which
// would otherwise print the fields of the struct.
func (v Var) Format(f fmt.State, verb rune) {
	if verb == 'v' && f.Flag('#') {
		_, _ = io.WriteString(f, v.GoString())
		return
	}
	_, _ = fmt.Fprintf(f, fmt.FormatString(f, verb), v.String())
}

// MarshalText keeps a secret masked in a display encoding.
func (v Var) MarshalText() ([]byte, error) { return []byte(v.String()), nil }

func VarPlain(key, value string) Var {
	return Var{
		Key: key,
		Value: Value{
			text:   value,
			secret: false,
		},
		unset: len(key) == 0,
	}
}

func VarSecret(key, value string) Var {
	return Var{
		Key: key,
		Value: Value{
			token:  secret.FromString(value),
			secret: true,
		},
		unset: len(key) == 0,
	}
}

func VarUnset() Var { return Var{unset: true} }

func GetPlain(key string) Var { return VarPlain(key, os.Getenv(key)) }

func GetSecret(key string) Var { return VarSecret(key, os.Getenv(key)) }

func LookupPlain(key string) Var {
	value, ok := os.LookupEnv(key)
	if !ok {
		return VarUnset()
	}
	return VarPlain(key, value)
}

func LookupSecret(key string) Var {
	value, ok := os.LookupEnv(key)
	if !ok {
		return VarUnset()
	}
	return VarSecret(key, value)
}

// Vars is an ordered set of variables, each key at most once. Its zero value
// holds none. It is never changed in place: every operation returns new Vars.
type Vars struct {
	vars []Var
}

// New builds variables from pairs. A key given again takes the later value in
// the place of the first, as a process environment resolves a repeated key.
func New(vars ...Var) Vars { return Vars{}.Extend(vars...) }

func Process() Vars { return Parse(os.Environ()) }

// Parse builds variables from a process environment, as KEY=VALUE entries.
// Every value is a secret: the environment holds credentials such as
// ANTHROPIC_API_KEY beside everything else, and nothing tells them apart. An
// entry without a key is not a variable and is left out.
func Parse(entries []string) Vars {
	pairs := make([]Var, 0, len(entries))
	for _, e := range entries {
		if key, value, ok := strings.Cut(e, "="); ok {
			pairs = append(pairs, VarSecret(key, value))
		}
	}
	return New(pairs...)
}

// Merge is the variables with each of more after them, as Extend adds them.
func (vs Vars) Merge(more ...Vars) Vars {
	out := vs
	for _, m := range more {
		out = out.Extend(m.vars...)
	}
	return out
}

// Extend is the variables with more after them; a key already present takes the
// new value in its place.
func (vs Vars) Extend(more ...Var) Vars {
	out := slices.Clone(vs.vars)
	for _, v := range more {
		if !v.IsSet() {
			continue
		}
		if i := slices.IndexFunc(out, func(o Var) bool { return o.Key == v.Key }); i >= 0 {
			out[i] = v
		} else {
			out = append(out, v)
		}
	}
	return Vars{vars: out}
}

// Get reads one variable.
func (vs Vars) Get(key string) (Value, bool) {
	if i := slices.IndexFunc(vs.vars, func(v Var) bool { return v.Key == key }); i >= 0 {
		return vs.vars[i].Value, true
	}
	return Value{}, false
}

// Items are the variables, in order.
func (vs Vars) Items() iter.Seq[Var] { return slices.Values(vs.vars) }

// SelectKeys is the variables whose key keep accepts, in order.
func (vs Vars) SelectKeys(keep func(key string) bool) Vars {
	var out []Var
	for _, v := range vs.vars {
		if keep(v.Key) {
			out = append(out, v)
		}
	}
	return Vars{vars: out}
}

// DropKeys is the opposite to SelectKeys
func (vs Vars) DropKeys(drop func(key string) bool) Vars {
	return vs.SelectKeys(func(key string) bool { return !drop(key) })
}

func (vs Vars) Unset(keys ...string) Vars {
	return vs.SelectKeys(func(key string) bool { return !slices.Contains(keys, key) })
}

// Len is the number of variables.
func (vs Vars) Len() int { return len(vs.vars) }

func (vs Vars) Validate(fn func(Var) error) error {
	for _, v := range vs.vars {
		if err := fn(v); err != nil {
			return err
		}
	}
	return nil
}

func (vs Vars) ValidateAll(fn func(Var) error) error {
	var errs []error
	for _, v := range vs.vars {
		if err := fn(v); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (vs Vars) ToSlice(render func(Value) string) []string {
	out := make([]string, 0, len(vs.vars))
	for _, v := range vs.vars {
		out = append(out, v.Render(render))
	}
	return out
}

func (vs Vars) ToMap(render func(Value) string) map[string]string {
	out := make(map[string]string, len(vs.vars))
	for _, v := range vs.vars {
		out[v.Key] = render(v.Value)
	}
	return out
}

// String renders the variables as KEY=VALUE entries with every secret masked.
func (vs Vars) String() string {
	var buf bytes.Buffer
	buf.WriteString("env.Vars[")
	buf.WriteString(strings.Join(vs.ToSlice(Value.String), " "))
	buf.WriteString("]")
	return buf.String()
}

// GoString keeps every secret masked under %#v.
func (vs Vars) GoString() string { return vs.String() }

// Format keeps every secret masked under every verb.
func (vs Vars) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, vs.String()) }

// MarshalText keeps every secret masked in a display encoding.
func (vs Vars) MarshalText() ([]byte, error) { return []byte(vs.String()), nil }
