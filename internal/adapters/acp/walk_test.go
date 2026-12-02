package acp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// walked is a type of every kind of field the path walker reaches.
type walked struct {
	Path    string                    `json:"path,omitzero" acp:"path"`
	OptPath *string                   `json:"optPath,omitzero" acp:"path"`
	Paths   []string                  `json:"paths,omitzero" acp:"path"`
	URI     string                    `json:"uri,omitzero" acp:"uri"`
	Text    string                    `json:"text,omitzero"`
	Cwd     serder.Nullable[string]   `json:"cwd,omitzero" acp:"path"`
	Dirs    serder.Nullable[[]string] `json:"dirs,omitzero" acp:"path"`
	Inner   *walked                   `json:"inner,omitzero"`
	Items   []walked                  `json:"items,omitzero"`
	ByKey   map[string]walked         `json:"byKey,omitzero"`
	Block   *ContentBlock             `json:"block,omitzero"`
	Raw     Value                     `json:"raw,omitzero"`
	Extensible
}

// TestMapPaths maps every tagged field, and every string of a Meta and a
// Value, at any depth, and leaves the value it was copied from as it was.
func TestMapPaths(t *testing.T) {
	toRemote := func(s string) string {
		if rest, ok := strings.CutPrefix(s, "/l"); ok {
			return "/r" + rest
		}
		return s
	}
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{"a path, an optional path and a list of paths",
			`{"path":"/l/a","optPath":"/l/b","paths":["/l/c","/x"]}`,
			`{"path":"/r/a","optPath":"/r/b","paths":["/r/c","/x"]}`},
		{"a file URI, its text left as written",
			`{"uri":"file:///l/a","text":"/l/a"}`,
			`{"uri":"file:///r/a","text":"/l/a"}`},
		{"a URI of another scheme",
			`{"uri":"https://h/l/a"}`,
			`{"uri":"https://h/l/a"}`},
		{"a nullable path and list given",
			`{"cwd":"/l/a","dirs":["/l/b"]}`,
			`{"cwd":"/r/a","dirs":["/r/b"]}`},
		{"a nullable path and list cleared",
			`{"cwd":null,"dirs":null}`,
			`{"cwd":null,"dirs":null}`},
		{"nested by a pointer, a list and a map",
			`{"inner":{"path":"/l/a"},"items":[{"path":"/l/b"},{"text":"/l/c"}],"byKey":{"k":{"paths":["/l/d"]}}}`,
			`{"inner":{"path":"/r/a"},"items":[{"path":"/r/b"},{"text":"/l/c"}],"byKey":{"k":{"paths":["/r/d"]}}}`},
		{"a union's variant",
			`{"block":{"type":"resource_link","name":"/l/n","uri":"file:///l/a"}}`,
			`{"block":{"type":"resource_link","name":"/l/n","uri":"file:///r/a"}}`},
		{"every string of a Meta and a Value",
			`{"raw":["/l/a",{"k":"file:///l/b"},1],"_meta":{"x":{"y":"/l/c"},"/l/key":"v"}}`,
			`{"raw":["/r/a",{"k":"file:///r/b"},1],"_meta":{"x":{"y":"/r/c"},"/l/key":"v"}}`},
		{"nothing to map",
			`{}`,
			`{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var orig walked
			if err := json.Unmarshal([]byte(tc.doc), &orig); err != nil {
				t.Fatal(err)
			}
			mapped := orig
			mapPaths(&mapped, toRemote)
			if got, err := serder.MarshalJSON(mapped); err != nil || !sameJSON(t, string(got), tc.want) {
				t.Errorf("mapped to %s, %v, want %s", got, err, tc.want)
			}
			if got, err := serder.MarshalJSON(orig); err != nil || !sameJSON(t, string(got), tc.doc) {
				t.Errorf("the original changed: wrote %s, %v, want %s", got, err, tc.doc)
			}
		})
	}
}

// leaf is a type that requires one member.
type leaf struct {
	Name string `json:"name" acp:"required"`
}

// checked is a type of every kind of member the validator reaches.
type checked struct {
	Name  string                `json:"name" acp:"required"`
	List  []string              `json:"list" acp:"required"`
	Raw   Value                 `json:"raw,omitzero" acp:"required"`
	Opt   *leaf                 `json:"opt,omitzero"`
	Items []leaf                `json:"items,omitzero"`
	ByKey map[string]leaf       `json:"byKey,omitzero"`
	Later serder.Nullable[leaf] `json:"later,omitzero"`
	Block *ContentBlock         `json:"block,omitzero"`
	Outer []checkedContainer    `json:"outer,omitzero"`
}

type checkedContainer struct {
	Inner leaf `json:"inner"`
}

// TestValidate checks the members a type's tags require, the variant a union
// holds and each type's own rule, at any depth, and names the member an error
// is in.
func TestValidate(t *testing.T) {
	valid := `"name":"n","list":[],"raw":null`
	cases := []struct {
		name string
		doc  string
		want string // the error; "" for none
	}{
		{"every required member", `{` + valid + `}`, ""},
		{"a string left out", `{"list":[],"raw":1}`, "name is required"},
		{"a string of null", `{"name":null,"list":[],"raw":1}`, "name is required"},
		{"a list left out", `{"name":"n","raw":1}`, "list is required"},
		{"a free-form value left out", `{"name":"n","list":[]}`, "raw is required"},
		{"in an optional member", `{` + valid + `,"opt":{}}`, "opt: name is required"},
		{"an optional member left out", `{` + valid + `,"opt":null}`, ""},
		{"in an item of a list", `{` + valid + `,"items":[{"name":"a"},{}]}`, "items[1]: name is required"},
		{"in a member of a map", `{` + valid + `,"byKey":{"k":{}}}`, "byKey[k]: name is required"},
		{"in a nullable member given", `{` + valid + `,"later":{}}`, "later: name is required"},
		{"a nullable member cleared", `{` + valid + `,"later":null}`, ""},
		{"in a union's variant", `{` + valid + `,"block":{"type":"image","data":"x"}}`, "block: mimeType is required"},
		{"deep in a list of structs", `{` + valid + `,"outer":[{"inner":{"name":"a"}},{"inner":{}}]}`, "outer[1]: inner: name is required"},
		{"deep in a union's variant", `{` + valid + `,"block":{"type":"resource","resource":{"text":"t"}}}`, "block: resource: uri is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var v checked
			if got := errText(decode([]byte(tc.doc), &v)); got != tc.want {
				t.Errorf("decode: %q, want %q", got, tc.want)
			}
		})
	}
}

// TestValidateHeld checks the rules no tag says, on values a sender built
// rather than read.
func TestValidateHeld(t *testing.T) {
	text := "x"
	cases := []struct {
		name string
		v    any
		want string // the error; "" for none
	}{
		{"a union of one variant", ContentChunk{Content: ContentBlock{Text: &TextContent{Text: text}}}, ""},
		{"a union of no variant", ContentChunk{}, "content: a union holds no variant, or more than one"},
		{"a union of two variants", ContentChunk{Content: ContentBlock{Text: &TextContent{}, Audio: &AudioContent{MimeType: text}}},
			"content: a union holds no variant, or more than one"},
		{"a protocol version of 0", InitializeParams{}, "protocolVersion is required"},
		{"a select with no options", SessionConfigOption{ID: text, Name: text, Type: ConfigSelect, CurrentValue: ConfigValue{value: text}},
			"a select's options, and only a select's, is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errText(validate(tc.v)); got != tc.want {
				t.Errorf("validate: %q, want %q", got, tc.want)
			}
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestID reads a JSON-RPC ID, an integer or a string, writes it back as it
// was, and tells IDs apart as their sender did.
func TestID(t *testing.T) {
	cases := []struct {
		name    string
		doc     string
		wantErr bool
		sameAs  string // another ID that is the same one; "" for none
		otherTo string // another ID that is not; "" for none
	}{
		{"an integer", `7`, false, `7`, `"7"`},
		{"a negative integer", `-3`, false, `-3`, `3`},
		{"the largest integer", `9223372036854775807`, false, ``, `9223372036854775806`},
		{"a string", `"7"`, false, `"7"`, `7`},
		{"a string with a quote", `"a\"b"`, false, ``, `"ab"`},
		{"an integer too large", `9223372036854775808`, true, ``, ``},
		{"a fraction", `1.5`, true, ``, ``},
		{"an object", `{"n":1}`, true, ``, ``},
		{"a boolean", `true`, true, ``, ``},
		{"null", `null`, true, ``, ``},
	}
	read := func(t *testing.T, doc string) ID {
		t.Helper()
		var id ID
		if err := id.UnmarshalJSON([]byte(doc)); err != nil {
			t.Fatalf("read %s: %v", doc, err)
		}
		return id
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var id ID
			err := id.UnmarshalJSON([]byte(tc.doc))
			if (err != nil) != tc.wantErr {
				t.Fatalf("read %s: %v, want an error: %v", tc.doc, err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if got, err := json.Marshal(id); err != nil || string(got) != tc.doc || id.String() != tc.doc {
				t.Errorf("wrote %s, %v, and %s, want %s", got, err, id, tc.doc)
			}
			if tc.sameAs != "" && read(t, tc.sameAs) != id {
				t.Errorf("%s is not the same ID as %s", tc.sameAs, tc.doc)
			}
			if tc.otherTo != "" && read(t, tc.otherTo) == id {
				t.Errorf("%s is the same ID as %s", tc.otherTo, tc.doc)
			}
		})
	}
}

// TestEmbeddedResourceContents reads a resource's contents as text or as a
// blob, by the member each has, and writes it back as it was.
func TestEmbeddedResourceContents(t *testing.T) {
	cases := []struct {
		name     string
		doc      string
		wantBlob bool
		want     string // what it writes; the doc itself when ""
	}{
		{"text", `{"uri":"file:///a","text":"t","mimeType":"text/plain","_meta":{"k":"v"}}`, false, ""},
		{"empty text", `{"uri":"file:///a","text":""}`, false, ""},
		{"text left out", `{"uri":"file:///a"}`, false, `{"uri":"file:///a","text":""}`},
		{"a blob", `{"uri":"file:///a","blob":"YQ==","mimeType":"application/octet-stream","_meta":{"k":"v"}}`, true, ""},
		{"a blob with text, which is no member of it", `{"uri":"file:///a","blob":"YQ==","text":"t"}`, true, `{"uri":"file:///a","blob":"YQ=="}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c EmbeddedResourceContents
			if err := decode([]byte(tc.doc), &c); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if (c.Blob != nil) != tc.wantBlob || (c.Text != nil) == tc.wantBlob {
				t.Errorf("read %+v, want a blob: %v", c, tc.wantBlob)
			}
			want := tc.want
			if want == "" {
				want = tc.doc
			}
			if got, err := serder.MarshalJSON(c); err != nil || !sameJSON(t, string(got), want) {
				t.Errorf("wrote %s, %v, want %s", got, err, want)
			}
		})
	}
}

// TestSessionConfigSelectOptions reads a select's choices in groups when the
// first is a group, and as plain choices otherwise, and checks each item as
// what the first is.
func TestSessionConfigSelectOptions(t *testing.T) {
	cases := []struct {
		name        string
		doc         string
		wantGrouped bool
		wantErr     string // the error; "" for none
	}{
		{"no choices", `[]`, false, ""},
		{"plain choices", `[{"value":"a","name":"A","description":"d","_meta":{"k":"v"}},{"value":"b","name":"B"}]`, false, ""},
		{"groups", `[{"group":"g","name":"G","options":[{"value":"a","name":"A"}],"_meta":{"k":"v"}}]`, true, ""},
		{"a group after a plain choice", `[{"value":"a","name":"A"},{"group":"g","name":"G","options":[]}]`, false, "[1]: value is required"},
		{"a plain choice after a group", `[{"group":"g","name":"G","options":[]},{"value":"a","name":"A"}]`, true, "[1]: group is required"},
		{"a group without its choices", `[{"group":"g","name":"G"}]`, true, "[0]: options is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var o SessionConfigSelectOptions
			if err := json.Unmarshal([]byte(tc.doc), &o); err != nil {
				t.Fatalf("read: %v", err)
			}
			if (o.Grouped != nil) != tc.wantGrouped || (o.Ungrouped != nil) == tc.wantGrouped {
				t.Errorf("read %+v, want groups: %v", o, tc.wantGrouped)
			}
			if got := errText(validate(&o)); got != tc.wantErr {
				t.Fatalf("validate: %q, want %q", got, tc.wantErr)
			}
			if tc.wantErr != "" {
				return
			}
			if got, err := serder.MarshalJSON(o); err != nil || !sameJSON(t, string(got), tc.doc) {
				t.Errorf("wrote %s, %v, want %s", got, err, tc.doc)
			}
		})
	}
}
