package proxy

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
)

// Handshake is the answer to a client's connection start: the protocol
// version the program speaks and the capabilities it offers, a JSON object
// written in the protocol's own terms.
type Handshake struct {
	version      int
	capabilities json.RawMessage
}

// NewHandshake checks that the capabilities are a JSON object.
func NewHandshake(version int, capabilities []byte) (Handshake, error) {
	var object map[string]any
	if err := json.Unmarshal(capabilities, &object); err != nil || object == nil {
		return Handshake{}, fmt.Errorf("proxy: capabilities are not a JSON object: %q", capabilities)
	}
	return Handshake{version: version, capabilities: slices.Clone(capabilities)}, nil
}

// Version is the protocol version.
func (h Handshake) Version() int { return h.version }

// Capabilities is the capabilities object as it was given; the zero Handshake
// offers none, which is the empty object, so a client is never sent null.
func (h Handshake) Capabilities() json.RawMessage {
	if h.capabilities == nil {
		return json.RawMessage(noCapabilities)
	}
	return slices.Clone(h.capabilities)
}

const noCapabilities = `{}`

// Equal reports whether two handshakes give the same version and the same
// capabilities, however the objects are spaced or their keys ordered.
func (h Handshake) Equal(other Handshake) bool {
	return h.Covers(other) && other.Covers(h)
}

// Covers reports whether h offers at least what promised does: the same
// version, and every capability promised with the same value, an object's
// members compared one by one, so h may offer more. A client answered with
// promised can then use everything it was told of.
func (h Handshake) Covers(promised Handshake) bool {
	if h.version != promised.version {
		return false
	}
	var offered, told any
	if json.Unmarshal(h.Capabilities(), &offered) != nil || json.Unmarshal(promised.Capabilities(), &told) != nil {
		return false
	}
	return covers(offered, told)
}

// covers reports whether offered holds told: every member of an object told,
// at any depth, and any other value equal.
func covers(offered, told any) bool {
	t, isObject := told.(map[string]any)
	if !isObject {
		return reflect.DeepEqual(offered, told)
	}
	o, ok := offered.(map[string]any)
	if !ok {
		return false
	}
	for k, v := range t {
		if got, ok := o[k]; !ok || !covers(got, v) {
			return false
		}
	}
	return true
}
