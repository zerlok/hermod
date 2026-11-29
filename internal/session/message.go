package session

import (
	"github.com/zerlok/hermod/internal/pathmap"
	"github.com/zerlok/hermod/internal/proxy"
)

// The chat vocabulary is proxy's; the router below still speaks it by these
// names until it moves there.
type (
	Receiver[T any] = proxy.Receiver[T]
	Caller          = proxy.Caller
	Channel         = proxy.Channel
	Inbound         = proxy.Inbound
	Answer          = proxy.Answer
	Kind            = proxy.Kind
	ChatID          = proxy.ChatID
	Path            = proxy.Path
	Message         = proxy.Message
	Result          = proxy.Result
	EmptyResult     = proxy.EmptyResult
	HandshakeResult = proxy.HandshakeResult
	ListResult      = proxy.ListResult
)

const (
	Pass    = proxy.Pass
	Connect = proxy.Connect
	List    = proxy.List
	Open    = proxy.Open
	Suspend = proxy.Suspend
	Close   = proxy.Close
)

// PathMap maps paths between the two workstations.
type PathMap interface {
	ToRemote(p Path) Path
	ToLocal(p Path) Path
}

// NewPathMap is m as a PathMap.
func NewPathMap(m pathmap.Map) PathMap { return pathMap{m: m} }

type pathMap struct{ m pathmap.Map }

func (p pathMap) ToRemote(path Path) Path { return Path(p.m.ToRemote(string(path))) }
func (p pathMap) ToLocal(path Path) Path  { return Path(p.m.ToLocal(string(path))) }
