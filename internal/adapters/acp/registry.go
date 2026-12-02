package acp

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"

	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// Peer is the side of a connection that sends a message: a chat client, or
// an agent's ACP adapter. ACP gives each side its own methods.
type Peer uint8

const (
	Client Peer = iota + 1
	Agent
)

func (p Peer) String() string {
	switch p {
	case Client:
		return "client"
	case Agent:
		return "agent"
	}
	return fmt.Sprintf("peer(%d)", uint8(p))
}

// Registry types every method a Conn carries: a typed handler for each, which
// reads its params into the method's Go type and checks them, and, for a
// request, reads its answer the same way. Each method's params are a Go type
// of their own, which names the method a message of that type is sent by. A
// type's fields say by their acp tags which hold paths and which ACP requires
// (fieldTag), for any package's types as for acp's own.
type Registry struct {
	methods  map[string]method
	byParams map[reflect.Type]string
}

type method struct {
	from       Peer // the side that sends it
	request    bool
	paramsType reflect.Type
	params     func(b []byte) (proxy.Message, error)
	resultType reflect.Type                          // a request's only
	result     func(b []byte) (proxy.Message, error) // a request's only
}

// NewRegistry is a registry of no method; Standard is ACP's own.
func NewRegistry() *Registry {
	return &Registry{methods: map[string]method{}, byParams: map[reflect.Type]string{}}
}

// Request registers the request name, which from sends with params P and is
// answered with a result R. A method of a name r already has replaces it. P
// must be the params of no other method: a message of it would not say which
// it is sent by.
func Request[P, R any](r *Registry, name string, from Peer) {
	r.add(name, method{from: from, request: true, paramsType: reflect.TypeFor[P](), params: reader[P](),
		resultType: reflect.TypeFor[R](), result: reader[R]()})
}

// Notification registers the notification name, which from sends with params
// P, as Request does.
func Notification[P any](r *Registry, name string, from Peer) {
	r.add(name, method{from: from, paramsType: reflect.TypeFor[P](), params: reader[P]()})
}

func (r *Registry) add(name string, m method) {
	if other, ok := r.byParams[m.paramsType]; ok && other != name {
		panic(fmt.Sprintf("acp: %v are the params of %q already, and cannot be %q's", m.paramsType, other, name))
	}
	if old, ok := r.methods[name]; ok {
		delete(r.byParams, old.paramsType)
	}
	r.methods[name] = m
	r.byParams[m.paramsType] = name
}

// reader reads a message as a T. JSON-RPC lets params be left out, and a type
// then reads as one with no members, which fails its check when it requires
// any.
func reader[T any]() func(b []byte) (proxy.Message, error) {
	return func(b []byte) (proxy.Message, error) {
		if b == nil {
			b = []byte("{}")
		}
		var v T
		if err := decode(b, &v); err != nil {
			return nil, err
		}
		return message[T]{value: v}, nil
	}
}

// message is one of the messages a registry reads: the params of a request or
// a notification, or the result of an answer, as their method's type.
type message[T any] struct{ value T }

// carried is what msg carries to the wire: a message a registry read carries
// its params or result, and any other message is itself the value to write.
func carried(msg proxy.Message) any {
	if m, ok := msg.(interface{ payload() any }); ok {
		return m.payload()
	}
	return msg
}

// The parts of a type that say something to a session. A type of ACP's has
// them when it means more than Pass, names a chat or a directory, or reads as
// a proxy.Result.
type (
	kinder   interface{ Kind() proxy.Kind }
	chatter  interface{ Chat() proxy.ChatID }
	dirNamer interface{ Dir() proxy.Path }
	resulter interface{ toSession() (proxy.Result, bool) }
)

func (m message[T]) payload() any { return m.value }

func (m message[T]) Kind() proxy.Kind {
	if k, ok := any(m.value).(kinder); ok {
		return k.Kind()
	}
	return proxy.Pass
}

func (m message[T]) Chat() proxy.ChatID {
	if c, ok := any(m.value).(chatter); ok {
		return c.Chat()
	}
	return ""
}

func (m message[T]) Dir() proxy.Path {
	if d, ok := any(m.value).(dirNamer); ok {
		return d.Dir()
	}
	return ""
}

func (m message[T]) Result() proxy.Result {
	if r, ok := any(m.value).(resulter); ok {
		if result, ok := r.toSession(); ok {
			return result
		}
	}
	return nil
}

func (m message[T]) Mapped(path func(proxy.Path) proxy.Path) proxy.Message {
	mapPaths(&m.value, mapperOf(path))
	return m
}

func mapperOf(path func(proxy.Path) proxy.Path) func(string) string {
	return func(s string) string { return string(path(proxy.Path(s))) }
}

// Error is a JSON-RPC error answer: what a Call returns when the other side
// answered with one, and what an Answer's Fail writes.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    Value  `json:"data,omitzero"`
}

func (e *Error) Error() string { return fmt.Sprintf("acp: %s (%d)", e.Message, e.Code) }

// Mapped is the error with the strings of its data taken through path: an
// error answer crosses to the other side mapped, as any answer does.
func (e *Error) Mapped(path func(proxy.Path) proxy.Path) error {
	mapped := *e
	mapPaths(&mapped, mapperOf(path))
	return &mapped
}

// JSON-RPC's error codes, and ACP's for a cancelled request.
const (
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
	codeCancelled      = -32800
)

// ID is a JSON-RPC request's ID: an integer or a string, as its sender wrote
// it. It is comparable, so that it keys the requests each side waits on, and
// the integer 7 and the string "7" are two IDs.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type ID struct {
	n    int64
	s    string
	text bool // the ID is the string s, not the integer n
}

func numberID(n int64) ID { return ID{n: n} }

// String is the ID as JSON writes it.
func (id ID) String() string {
	b, _ := id.MarshalJSON() // NOTE: an integer or a string always encodes.
	return string(b)
}

func (id ID) MarshalJSON() ([]byte, error) {
	if id.text {
		return serder.MarshalJSON(id.s)
	}
	return strconv.AppendInt(nil, id.n, 10), nil
}

func (id *ID) UnmarshalJSON(b []byte) error {
	var v any
	if err := serder.UnmarshalJSONNumbers(b, &v); err != nil {
		return err
	}
	switch v := v.(type) {
	case string:
		*id = ID{s: v, text: true}
		return nil
	case json.Number:
		if n, err := v.Int64(); err == nil {
			*id = numberID(n)
			return nil
		}
	}
	return fmt.Errorf("an ID is an integer or a string, not %s", b)
}

// frame is one JSON-RPC message as it is read and written. A request has a
// method and an ID, a notification a method and no ID, and an answer an ID and
// a result or an error. Its params and result are read in a second step, by
// the type its method gives them.
type frame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *ID             `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

const jsonrpcVersion = "2.0"
