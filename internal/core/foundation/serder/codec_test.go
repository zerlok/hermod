package serder

import (
	"errors"
	"reflect"
	"testing"
)

var lineEnd = []byte{'\n'}

func TestSliceDecoder(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    []string
		wantErr bool
	}{
		{"no bytes are no values", "", nil, false},
		{"each value ended", "a\nb\n", []string{"a", "b"}, false},
		{"a last value without its end", "a\nb", []string{"a", "b"}, false},
		{"an empty value kept", "a\n\n", []string{"a", ""}, false},
		{"a lone line end is one empty value", "\n", []string{""}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewSliceDecoder(Strings, lineEnd).Decode([]byte(tc.in))
			if (err != nil) != tc.wantErr {
				t.Fatalf("Decode() error = %v, want an error: %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Decode() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSliceEncoder(t *testing.T) {
	cases := []struct {
		name    string
		in      []string
		want    string
		wantErr error
	}{
		{"no values", nil, "", nil},
		{"each value ended", []string{"a", "b"}, "a\nb\n", nil},
		{"a value holding the separator refused", []string{"a\nb"}, "", ErrSeparator},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewSliceEncoder(Strings, lineEnd).Encode(tc.in)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Encode() error = %v, want %v", err, tc.wantErr)
			}
			if string(got) != tc.want {
				t.Errorf("Encode() = %q, want %q", got, tc.want)
			}
		})
	}
}

type item struct {
	Name string `json:"name"`
}

func TestJson(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    []item
		wantErr bool
	}{
		{"an array", `[{"name":"a"},{"name":"b"}]`, []item{{"a"}, {"b"}}, false},
		{"null is no values", `null`, nil, false},
		{"not json", `x`, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewJsonDecoder[[]item]().Decode([]byte(tc.in))
			if (err != nil) != tc.wantErr {
				t.Fatalf("Decode() error = %v, want an error: %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Decode() = %+v, want %+v", got, tc.want)
			}
			if tc.wantErr {
				return
			}
			b, err := NewJsonEncoder[[]item]().Encode(got)
			if err != nil {
				t.Fatalf("Encode() error = %v", err)
			}
			if back, _ := NewJsonDecoder[[]item]().Decode(b); !reflect.DeepEqual(back, got) {
				t.Errorf("round trip = %+v, want %+v", back, got)
			}
		})
	}
}
