package acp

import (
	"encoding/json"
	"errors"
	"net/url"

	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// decode reads b into v, which points to a value of one of ACP's types, and
// then checks it whole.
func decode(b []byte, v any) error {
	if serder.IsNull(b) {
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
	if err := serder.UnmarshalJSONNumbers(b, &members); err != nil {
		return err
	}
	*m = members
	return nil
}

// Value is a JSON value whose shape ACP leaves open, such as a tool's raw
// input or an error's data. It is carried whole, every string in it mapped as
// in a Meta: a tool names its files in its input, as Air's plan file is.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type Value struct {
	value any
	set   bool
}

// IsZero reports whether the value was left out, which omitzero writes as no
// member at all, apart from a value written as null.
func (v Value) IsZero() bool { return !v.set }

func (v *Value) UnmarshalJSON(b []byte) error {
	v.set = true
	return serder.UnmarshalJSONNumbers(b, &v.value)
}

func (v Value) MarshalJSON() ([]byte, error) { return serder.MarshalJSON(v.value) }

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
