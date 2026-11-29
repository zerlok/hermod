package serder

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// MarshalJSON writes v as JSON as it was given: a path or prose may hold '&',
// '<' or '>', which json.Marshal escapes for HTML, and a stream that is not
// HTML reads those escapes as they are.
func MarshalJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// UnmarshalJSONNumbers reads b, one JSON value, into v keeping each number's
// digits: a float64 would round a large integer, and whoever wrote it gets
// back what it wrote.
func UnmarshalJSONNumbers(b []byte, v any) error {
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

// UnmarshalEnum reads b as a JSON string that is one of known.
func UnmarshalEnum[T ~string](b []byte, v *T, known ...T) error {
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

// IsNull reports whether b is the JSON null.
func IsNull(b []byte) bool { return bytes.Equal(bytes.TrimSpace(b), []byte("null")) }
