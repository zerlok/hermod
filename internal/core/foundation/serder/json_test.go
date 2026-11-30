package serder

import (
	"encoding/json"
	"errors"
	"testing"
)

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestMarshalJSON(t *testing.T) {
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"html characters kept", map[string]string{"p": "a&b<c>"}, `{"p":"a&b<c>"}`},
		{"no line end", []int{1}, `[1]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MarshalJSON(tc.v)
			if err != nil || string(got) != tc.want {
				t.Errorf("MarshalJSON() = %s, %v, want %s", got, err, tc.want)
			}
		})
	}
}

func TestUnmarshalJSONNumbers(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string // the value written back
		wantErr bool
	}{
		{"a large integer keeps its digits", `{"n":12345678901234567890}`, `{"n":12345678901234567890}`, false},
		{"a fraction keeps its digits", `[0.10]`, `[0.10]`, false},
		{"two values", `1 2`, "", true},
		{"not JSON", `{`, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var v any
			err := UnmarshalJSONNumbers([]byte(tc.in), &v)
			if (err != nil) != tc.wantErr {
				t.Fatalf("UnmarshalJSONNumbers() error = %v, want an error: %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if got, _ := MarshalJSON(v); string(got) != tc.want {
				t.Errorf("written back %s, want %s", got, tc.want)
			}
		})
	}
}

type color string

func TestUnmarshalEnum(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    color
		wantErr string
	}{
		{"known", `"red"`, "red", ""},
		{"unknown", `"blue"`, "", `"blue" is not one of ["red" "green"]`},
		{"not a string", `1`, "", "json: cannot unmarshal number into Go value of type string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got color
			err := UnmarshalEnum([]byte(tc.in), &got, "red", "green")
			if errText(err) != tc.wantErr || got != tc.want {
				t.Errorf("UnmarshalEnum() = %q, %v, want %q, %q", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestNullable(t *testing.T) {
	type doc struct {
		N Nullable[string] `json:"n,omitzero"`
	}
	cases := []struct {
		name      string
		in        string
		wantZero  bool
		wantGiven bool
		wantOut   string
	}{
		{"left out", `{}`, true, false, `{}`},
		{"null", `{"n":null}`, false, false, `{"n":null}`},
		{"given", `{"n":"v"}`, false, true, `{"n":"v"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d doc
			if err := json.Unmarshal([]byte(tc.in), &d); err != nil {
				t.Fatal(err)
			}
			if d.N.IsZero() != tc.wantZero || d.N.IsGiven() != tc.wantGiven || d.N.Held().IsValid() != tc.wantGiven {
				t.Errorf("zero %v given %v held %v, want zero %v given %v", d.N.IsZero(), d.N.IsGiven(), d.N.Held().IsValid(), tc.wantZero, tc.wantGiven)
			}
			if got, _ := MarshalJSON(d); string(got) != tc.wantOut {
				t.Errorf("written back %s, want %s", got, tc.wantOut)
			}
		})
	}
}

type (
	circle struct {
		R int `json:"r"`
	}
	dot   struct{}
	plain struct {
		Text string `json:"text"`
	}
	shape struct {
		Circle *circle
		Dot    *dot
		Plain  *plain
	}
)

func (s *shape) Arms() []Arm {
	return []Arm{ArmOf("circle", &s.Circle), ArmOf("dot", &s.Dot), ArmOf("", &s.Plain)}
}

func (s shape) MarshalJSON() ([]byte, error)  { return EncodeUnion("kind", s.Arms()) }
func (s *shape) UnmarshalJSON(b []byte) error { return DecodeUnion(b, "kind", s.Arms()) }

func TestUnion(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantOut string // the union written back
		wantErr string
	}{
		{"a tagged variant", `{"kind":"circle","r":2}`, `{"kind":"circle","r":2}`, ""},
		{"a variant of no members", `{"kind":"dot"}`, `{"kind":"dot"}`, ""},
		{"the variant of no tag", `{"text":"t"}`, `{"text":"t"}`, ""},
		{"a null key is no tag", `{"kind":null,"text":"t"}`, `{"text":"t"}`, ""},
		{"an unknown variant", `{"kind":"square"}`, "", `kind "square" is not a variant read here`},
		{"a key that is no string", `{"kind":1}`, "", "kind: json: cannot unmarshal number into Go value of type string"},
		{"not an object", `[]`, "", "json: cannot unmarshal array into Go value of type map[string]json.RawMessage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s shape
			err := json.Unmarshal([]byte(tc.in), &s)
			if errText(err) != tc.wantErr {
				t.Fatalf("Unmarshal() error = %v, want %q", err, tc.wantErr)
			}
			if tc.wantErr != "" {
				return
			}
			if got, err := MarshalJSON(s); err != nil || string(got) != tc.wantOut {
				t.Errorf("written back %s, %v, want %s", got, err, tc.wantOut)
			}
		})
	}
}

func TestUnionRequiresItsKeyWithoutAnUntaggedArm(t *testing.T) {
	var c *circle
	err := DecodeUnion([]byte(`{}`), "kind", []Arm{ArmOf("circle", &c)})
	if want := "kind is required"; errText(err) != want {
		t.Errorf("DecodeUnion() error = %v, want %q", err, want)
	}
}

type (
	entry struct {
		Name string `json:"name" t:"required"`
	}
	pair struct {
		A *int `json:"a,omitzero"`
		B *int `json:"b,omitzero"`
	}
	record struct {
		Name   string           `json:"name" t:"required"`
		Items  []entry          `json:"items,omitzero"`
		ByKey  map[string]entry `json:"byKey,omitzero"`
		Later  Nullable[entry]  `json:"later,omitzero"`
		Shape  *shape           `json:"shape,omitzero"`
		Pair   *pair            `json:"pair,omitzero"`
		Ignore string           `json:"ignore" other:"required"`
		hidden string           `t:"required"` // NOTE: unexported, so never checked.
		Extra  Nullable[string] `json:"extra,omitzero" t:"required"`
	}
)

// Validate is pair's own rule: exactly one of its members.
func (p pair) Validate() error { return Need((p.A == nil) != (p.B == nil), "a or b, not both,") }

func TestValidate(t *testing.T) {
	one := 1
	valid := record{Name: "n", Extra: given1()}
	with := func(f func(r *record)) record { r := valid; f(&r); return r }
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"valid", valid, ""},
		{"a pointer to a valid value", &valid, ""},
		{"a nil pointer", (*record)(nil), ""},
		{"a required string left out", with(func(r *record) { r.Name = "" }), "name is required"},
		{"a required nullable left out", with(func(r *record) { r.Extra = Nullable[string]{} }), "extra is required"},
		{"in an entry of a list", with(func(r *record) { r.Items = []entry{{"a"}, {}} }), "items[1]: name is required"},
		{"in a member of a map", with(func(r *record) { r.ByKey = map[string]entry{"k": {}} }), "byKey[k]: name is required"},
		{"in a nullable given", with(func(r *record) { _ = json.Unmarshal([]byte(`{}`), &r.Later) }), "later: name is required"},
		{"a union of no variant", with(func(r *record) { r.Shape = &shape{} }), "shape: a union holds no variant, or more than one"},
		{"a type's own rule", with(func(r *record) { r.Pair = &pair{A: &one, B: &one} }), "pair: a or b, not both, is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errText(Validate(tc.v, "t")); got != tc.want {
				t.Errorf("Validate() = %q, want %q", got, tc.want)
			}
		})
	}
}

func given1() Nullable[string] {
	var n Nullable[string]
	_ = json.Unmarshal([]byte(`"x"`), &n)
	return n
}

func TestIn(t *testing.T) {
	base := errors.New("bad")
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"a member", In("a", base), "a: bad"},
		{"an index after its list", In("list", In("[0]", base)), "list[0]: bad"},
		{"nested members", In("a", In("b", base)), "a: b: bad"},
		{"no name adds none", In("", base), "bad"},
		{"no error", In("a", nil), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errText(tc.err); got != tc.want {
				t.Errorf("error %q, want %q", got, tc.want)
			}
			if tc.err != nil && !errors.Is(tc.err, base) {
				t.Errorf("error %v does not wrap the cause", tc.err)
			}
		})
	}
}
