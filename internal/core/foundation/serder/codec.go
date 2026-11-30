// Package serder turns values into bytes and back: an Encoder writes a value,
// a Decoder reads one, and a Codec does both. A stream that carries values
// one per line, as the shell's line streams do, gives each value's bytes
// without the line end. For JSON it also holds what a protocol built on it
// needs beyond encoding/json: writing without HTML escapes, numbers read
// with their digits, enums, unions named by a key member, members that may
// be null, and checking the members a struct tag requires.
package serder

import (
	"bytes"
	"encoding/json"
	"errors"
)

type Encoder[T any] interface {
	Encode(v T) ([]byte, error)
}

type Decoder[T any] interface {
	Decode(b []byte) (T, error)
}

// Codec turns a value into bytes and back.
type Codec[T any] interface {
	Encoder[T]
	Decoder[T]
}

func NewCodec[T any](enc Encoder[T], dec Decoder[T]) Codec[T] {
	return codec[T]{enc, dec}
}

type codec[T any] struct {
	enc Encoder[T]
	dec Decoder[T]
}

func (c codec[T]) Encode(v T) ([]byte, error) { return c.enc.Encode(v) }

func (c codec[T]) Decode(b []byte) (T, error) { return c.dec.Decode(b) }

type EncoderFunc[T any] func(T) ([]byte, error)

func (fn EncoderFunc[T]) Encode(v T) ([]byte, error) { return fn(v) }

type DecoderFunc[T any] func([]byte) (T, error)

func (fn DecoderFunc[T]) Decode(b []byte) (T, error) { return fn(b) }

// Bytes is the Codec of raw bytes. A decoded value is a copy the receiver
// owns.
var Bytes Codec[[]byte] = bytesCodec{}

type bytesCodec struct{}

func (bytesCodec) Encode(v []byte) ([]byte, error) { return v, nil }

func (bytesCodec) Decode(b []byte) ([]byte, error) { return bytes.Clone(b), nil }

// Strings is the Codec of text.
var Strings Codec[string] = stringCodec{}

type stringCodec struct{}

func (stringCodec) Encode(v string) ([]byte, error) { return []byte(v), nil }

func (stringCodec) Decode(b []byte) (string, error) { return string(b), nil }

// ErrSeparator is the error of a value whose encoding holds the separator,
// which would read back as more than one value.
var ErrSeparator = errors.New("serder: a value holds the separator")

// NewSliceEncoder encodes each value with e, each ended by sep.
func NewSliceEncoder[T any](e Encoder[T], sep []byte) Encoder[[]T] {
	return EncoderFunc[[]T](func(vs []T) ([]byte, error) {
		var buf bytes.Buffer
		for _, v := range vs {
			b, err := e.Encode(v)
			if err != nil {
				return nil, err
			}
			if bytes.Contains(b, sep) {
				return nil, ErrSeparator
			}
			buf.Write(b)
			buf.Write(sep)
		}
		return buf.Bytes(), nil
	})
}

// NewSliceDecoder decodes each value that sep ends with d. A last value without
// its sep is decoded too, and no bytes are no values.
func NewSliceDecoder[T any](d Decoder[T], sep []byte) Decoder[[]T] {
	return DecoderFunc[[]T](func(b []byte) ([]T, error) {
		if len(b) == 0 {
			return nil, nil
		}
		var vs []T
		for chunk := range bytes.SplitSeq(bytes.TrimSuffix(b, sep), sep) {
			v, err := d.Decode(chunk)
			if err != nil {
				return vs, err
			}
			vs = append(vs, v)
		}
		return vs, nil
	})
}

func NewSliceCodec[T any](c Codec[T], sep []byte) Codec[[]T] {
	return NewCodec(NewSliceEncoder(c, sep), NewSliceDecoder(c, sep))
}

// NewJsonEncoder encodes a value as one JSON document, which holds no line end.
func NewJsonEncoder[T any]() Encoder[T] {
	return EncoderFunc[T](func(v T) ([]byte, error) { return json.Marshal(v) })
}

// NewJsonDecoder decodes one JSON document into a new T.
func NewJsonDecoder[T any]() Decoder[T] {
	return DecoderFunc[T](func(b []byte) (v T, err error) {
		err = json.Unmarshal(b, &v)
		return v, err
	})
}
