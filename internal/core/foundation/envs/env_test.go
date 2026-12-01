package envs

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestEnvironSplits(t *testing.T) {
	cases := []struct {
		name       string
		entries    []string
		wantKeys   []string
		wantReveal []string
	}{
		{"pairs in order", []string{"A=1", "B=2"}, []string{"A", "B"}, []string{"A=1", "B=2"}},
		{"value holding '='", []string{"OPTS=a=b"}, []string{"OPTS"}, []string{"OPTS=a=b"}},
		{"empty value", []string{"EMPTY="}, []string{"EMPTY"}, []string{"EMPTY="}},
		{"entry without '=' left out", []string{"noequals", "A=1"}, []string{"A"}, []string{"A=1"}},
		{"entry without a key left out", []string{"=C:", "A=1"}, []string{"A"}, []string{"A=1"}},
		{"repeated key takes the later value in the first place", []string{"A=1", "B=2", "A=3"}, []string{"A", "B"}, []string{"A=3", "B=2"}},
		{"none", nil, []string{}, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Parse(tc.entries)
			keys := []string{}
			for e := range v.Items() {
				keys = append(keys, e.Key)
			}
			if got := keys; !reflect.DeepEqual(got, tc.wantKeys) {
				t.Errorf("Keys() = %q, want %q", got, tc.wantKeys)
			}
			if got := v.ToSlice(Value.Reveal); !reflect.DeepEqual(got, tc.wantReveal) {
				t.Errorf("Reveal() = %q, want %q", got, tc.wantReveal)
			}
		})
	}
}

func TestOperations(t *testing.T) {
	base := New(VarPlain("A", "1"), VarSecret("KEY", "k"), VarPlain("B", "2"))
	cases := []struct {
		name       string
		vars       Vars
		wantReveal []string
	}{
		{"new", base, []string{"A=1", "KEY=k", "B=2"}},
		{"with appends", base.Extend(VarPlain("C", "3")), []string{"A=1", "KEY=k", "B=2", "C=3"}},
		{"with replaces in place", base.Extend(VarPlain("A", "9")), []string{"A=9", "KEY=k", "B=2"}},
		{"merge replaces in place and appends", base.Merge(New(VarPlain("C", "3"), VarPlain("A", "9"))), []string{"A=9", "KEY=k", "B=2", "C=3"}},
		{"merge in order of more", base.Merge(New(VarPlain("A", "8")), New(VarPlain("A", "9"))), []string{"A=9", "KEY=k", "B=2"}},
		{"merge into zero", Vars{}.Merge(base), []string{"A=1", "KEY=k", "B=2"}},
		{"select by key", base.SelectKeys(func(k string) bool { return k != "A" }), []string{"KEY=k", "B=2"}},
		{"select none", base.SelectKeys(func(string) bool { return false }), []string{}},
		{"new leaves unset out", New(VarPlain("A", "1"), VarUnset(), VarSecret("", "k")), []string{"A=1"}},
		{"extend leaves unset out", base.Extend(VarUnset(), VarPlain("", "9")), []string{"A=1", "KEY=k", "B=2"}},
		{"merge leaves unset out", base.Merge(New(VarUnset())), []string{"A=1", "KEY=k", "B=2"}},
		{"unset removes keys", base.Unset("A", "B"), []string{"KEY=k"}},
		{"unset of an absent key", base.Unset("NONE"), []string{"A=1", "KEY=k", "B=2"}},
		{"unset of nothing", base.Unset(), []string{"A=1", "KEY=k", "B=2"}},
		{"base unchanged by with", func() Vars { base.Extend(VarPlain("A", "9")); return base }(), []string{"A=1", "KEY=k", "B=2"}},
		{"zero", Vars{}, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.vars.ToSlice(Value.Reveal); !reflect.DeepEqual(got, tc.wantReveal) {
				t.Errorf("Reveal() = %q, want %q", got, tc.wantReveal)
			}
			if got := tc.vars.Len(); got != len(tc.wantReveal) {
				t.Errorf("Len() = %d, want %d", got, len(tc.wantReveal))
			}
		})
	}
}

func TestToSlice(t *testing.T) {
	vars := New(VarPlain("A", "x y"), VarSecret("KEY", "k"))
	cases := []struct {
		name   string
		vars   Vars
		render func(Value) string
		want   []string
	}{
		{"masked", vars, Value.String, []string{"A=x y", "KEY=secret.Token(redacted)"}},
		{"revealed", vars, Value.Reveal, []string{"A=x y", "KEY=k"}},
		{"custom renderer", vars, func(v Value) string { return "<" + v.String() + ">" }, []string{"A=<x y>", "KEY=<secret.Token(redacted)>"}},
		{"zero", Vars{}, Value.String, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.vars.ToSlice(tc.render); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ToSlice() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestProcessLookup reads one variable of the process environment: set,
// set empty, or unset, which leaves it out of any Vars it is added to.
func TestProcessLookup(t *testing.T) {
	const key = "HERMOD_ENVS_TEST"
	set := func(value string) *string { return &value }
	cases := []struct {
		name       string
		value      *string // nil leaves the key unset
		read       func(key string) Var
		wantReveal string
		wantSecret bool
		wantLen    int // of New(the variable)
	}{
		{"lookup plain, set", set("v"), LookupPlain, key + "=v", false, 1},
		{"lookup plain, set empty", set(""), LookupPlain, key + "=", false, 1},
		{"lookup plain, unset", nil, LookupPlain, "", false, 0},
		{"lookup secret, set", set("v"), LookupSecret, key + "=v", true, 1},
		{"lookup secret, set empty", set(""), LookupSecret, key + "=", true, 1},
		{"lookup secret, unset", nil, LookupSecret, "", false, 0},
		{"get plain, set", set("v"), GetPlain, key + "=v", false, 1},
		{"get plain, unset reads empty", nil, GetPlain, key + "=", false, 1},
		{"get secret, set", set("v"), GetSecret, key + "=v", true, 1},
		{"get secret, unset reads empty", nil, GetSecret, key + "=", true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, "") // restores the key after the test
			if tc.value == nil {
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv(key, *tc.value)
			}
			v := tc.read(key)
			if got := v.Reveal(); got != tc.wantReveal {
				t.Errorf("Reveal() = %q, want %q", got, tc.wantReveal)
			}
			if got := v.IsSecret(); got != tc.wantSecret {
				t.Errorf("IsSecret() = %v, want %v", got, tc.wantSecret)
			}
			if got := New(v).Len(); got != tc.wantLen {
				t.Errorf("New(v).Len() = %d, want %d", got, tc.wantLen)
			}
		})
	}
}

func TestGet(t *testing.T) {
	vars := New(VarPlain("A", "1"), VarSecret("KEY", "k"))
	cases := []struct {
		name       string
		key        string
		wantOK     bool
		wantReveal string
		wantSecret bool
	}{
		{"plain", "A", true, "1", false},
		{"secret", "KEY", true, "k", true},
		{"absent", "NONE", false, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := vars.Get(tc.key)
			if ok != tc.wantOK || got.Reveal() != tc.wantReveal || got.IsSecret() != tc.wantSecret {
				t.Errorf("Get(%q) = %q (secret %v), %v, want %q (secret %v), %v",
					tc.key, got.Reveal(), got.IsSecret(), ok, tc.wantReveal, tc.wantSecret, tc.wantOK)
			}
		})
	}
}

func TestSecretsPrintMasked(t *testing.T) {
	const credential = "sk-ant-secret"
	vars := New(VarSecret("ANTHROPIC_API_KEY", credential), VarPlain("A", "1"))
	value, _ := vars.Get("ANTHROPIC_API_KEY")
	plain, _ := vars.Get("A")
	cases := []struct {
		name   string
		render func() string
		hidden string // "" when nothing must be hidden
		want   string
	}{
		{"vars %v", func() string { return fmt.Sprintf("%v", vars) }, credential, "envs.Vars[ANTHROPIC_API_KEY=secret.Token(redacted) A=1]"},
		{"vars %#v", func() string { return fmt.Sprintf("%#v", vars) }, credential, "envs.Vars[ANTHROPIC_API_KEY=secret.Token(redacted) A=1]"},
		{"vars %q", func() string { return fmt.Sprintf("%q", vars) }, credential, "envs.Vars[ANTHROPIC_API_KEY=secret.Token(redacted) A=1]"},
		{"vars in a struct %+v", func() string { return fmt.Sprintf("%+v", struct{ E Vars }{vars}) }, credential, "{E:envs.Vars[ANTHROPIC_API_KEY=secret.Token(redacted) A=1]}"},
		{"vars JSON", func() string { b, _ := json.Marshal(struct{ E Vars }{vars}); return string(b) }, credential, `{"E":"envs.Vars[ANTHROPIC_API_KEY=secret.Token(redacted) A=1]"}`},
		{"items %v", func() string { return fmt.Sprintf("%v", slices.Collect(vars.Items())) }, credential, "[ANTHROPIC_API_KEY=secret.Token(redacted) A=1]"},
		{"items %#v", func() string { return fmt.Sprintf("%#v", slices.Collect(vars.Items())) }, credential, `[]envs.Var{"ANTHROPIC_API_KEY=secret.Token(redacted)", "A=1"}`},
		{"items JSON", func() string { b, _ := json.Marshal(slices.Collect(vars.Items())); return string(b) }, credential, `["ANTHROPIC_API_KEY=secret.Token(redacted)","A=1"]`},
		{"secret %s", func() string { return fmt.Sprintf("%s", value) }, credential, "secret.Token(redacted)"},
		{"secret %q", func() string { return fmt.Sprintf("%q", value) }, credential, `"secret.Token(redacted)"`},
		{"secret %x", func() string { return fmt.Sprintf("%x", value) }, fmt.Sprintf("%x", credential), fmt.Sprintf("%x", "secret.Token(redacted)")},
		{"secret JSON", func() string { b, _ := json.Marshal(value); return string(b) }, credential, `"secret.Token(redacted)"`},
		{"plain %q", func() string { return fmt.Sprintf("%q", plain) }, "", `"1"`},
		{"plain %5s", func() string { return fmt.Sprintf("%5s", plain) }, "", "    1"},
		{"environ masks every value", func() string { return Parse([]string{"HOME=/home/u"}).String() }, "/home/u", "envs.Vars[HOME=secret.Token(redacted)]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.render()
			if tc.hidden != "" && strings.Contains(got, tc.hidden) {
				t.Errorf("rendered %q reveals %q", got, tc.hidden)
			}
			if got != tc.want {
				t.Errorf("rendered %q, want %q", got, tc.want)
			}
		})
	}
}
