package acp

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// CreateElicitationParams asks the user for input: by a form the client
// shows, or at a URL. It is tied to a chat, and then perhaps to one of its
// tool calls, or to a request.
type CreateElicitationParams struct {
	Message string          `json:"message" acp:"required"`
	Mode    ElicitationMode `json:"mode" acp:"required"`
	// RequestedSchema is the form's, for the form mode.
	RequestedSchema *ElicitationSchema `json:"requestedSchema,omitzero"`
	// ElicitationID and URL are the URL mode's.
	ElicitationID *string             `json:"elicitationId,omitzero"`
	URL           *string             `json:"url,omitzero"`
	SessionID     *SessionID          `json:"sessionId,omitzero"`
	ToolCallID    *string             `json:"toolCallId,omitzero"`
	RequestID     serder.Nullable[ID] `json:"requestId,omitzero"`
	Extensible
}

func (p CreateElicitationParams) Chat() proxy.ChatID {
	if p.SessionID == nil {
		return ""
	}
	return p.SessionID.chat()
}

// ElicitationMode is how the user is asked.
type ElicitationMode string

func (m *ElicitationMode) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, m, "form", "url")
}

// validate checks that the params hold what their mode and their scope need,
// which ACP writes in one object.
func (p CreateElicitationParams) Validate() error {
	switch {
	case p.Mode == "form" && p.RequestedSchema == nil:
		return errors.New("a form elicitation has a requestedSchema")
	case p.Mode == "url" && (p.ElicitationID == nil || p.URL == nil):
		return errors.New("a URL elicitation has an elicitationId and a url")
	case (p.SessionID == nil) == !p.RequestID.IsGiven():
		return errors.New("an elicitation is tied to a sessionId or to a requestId")
	case p.ToolCallID != nil && p.SessionID == nil:
		return errors.New("an elicitation's toolCallId is in a sessionId")
	}
	return nil
}

// ElicitationSchema is a form: the properties it asks for.
type ElicitationSchema struct {
	Type        *string                              `json:"type,omitzero"`
	Title       *string                              `json:"title,omitzero"`
	Properties  map[string]ElicitationPropertySchema `json:"properties,omitzero"`
	Required    []string                             `json:"required,omitzero"`
	Description *string                              `json:"description,omitzero"`
	Extensible
}

// validate accepts only an object schema, the one ACP declares.
func (s ElicitationSchema) Validate() error {
	if s.Type != nil && *s.Type != "object" {
		return fmt.Errorf("an elicitation's schema is an object, not %q", *s.Type)
	}
	return nil
}

// ElicitationPropertySchema is one property of a form.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type ElicitationPropertySchema struct {
	String  *StringPropertySchema
	Number  *NumberPropertySchema
	Integer *IntegerPropertySchema
	Boolean *BooleanPropertySchema
	Array   *MultiSelectPropertySchema
}

func (u *ElicitationPropertySchema) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("string", &u.String),
		serder.ArmOf("number", &u.Number),
		serder.ArmOf("integer", &u.Integer),
		serder.ArmOf("boolean", &u.Boolean),
		serder.ArmOf("array", &u.Array),
	}
}

func (u *ElicitationPropertySchema) UnmarshalJSON(b []byte) error {
	*u = ElicitationPropertySchema{}
	return serder.DecodeUnion(b, "type", u.Arms())
}

func (u ElicitationPropertySchema) MarshalJSON() ([]byte, error) {
	return serder.EncodeUnion("type", u.Arms())
}

// StringPropertySchema is a text property, or a choice of one of its values.
type StringPropertySchema struct {
	Title       *string       `json:"title,omitzero"`
	Description *string       `json:"description,omitzero"`
	MinLength   *int64        `json:"minLength,omitzero"`
	MaxLength   *int64        `json:"maxLength,omitzero"`
	Pattern     *string       `json:"pattern,omitzero"`
	Format      *StringFormat `json:"format,omitzero"`
	Default     *string       `json:"default,omitzero"`
	Enum        []string      `json:"enum,omitzero"`
	OneOf       []EnumOption  `json:"oneOf,omitzero"`
	Extensible
}

// StringFormat is the format a text property's value takes.
type StringFormat string

func (f *StringFormat) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, f, "email", "uri", "date", "date-time")
}

// EnumOption is one titled value of a choice.
type EnumOption struct {
	Const       string  `json:"const" acp:"required"`
	Title       string  `json:"title" acp:"required"`
	Description *string `json:"description,omitzero"`
	Extensible
}

// NumberPropertySchema is a number property.
type NumberPropertySchema struct {
	Title       *string  `json:"title,omitzero"`
	Description *string  `json:"description,omitzero"`
	Minimum     *float64 `json:"minimum,omitzero"`
	Maximum     *float64 `json:"maximum,omitzero"`
	Default     *float64 `json:"default,omitzero"`
	Extensible
}

// IntegerPropertySchema is an integer property.
type IntegerPropertySchema struct {
	Title       *string `json:"title,omitzero"`
	Description *string `json:"description,omitzero"`
	Minimum     *int64  `json:"minimum,omitzero"`
	Maximum     *int64  `json:"maximum,omitzero"`
	Default     *int64  `json:"default,omitzero"`
	Extensible
}

// BooleanPropertySchema is a boolean property.
type BooleanPropertySchema struct {
	Title       *string `json:"title,omitzero"`
	Description *string `json:"description,omitzero"`
	Default     *bool   `json:"default,omitzero"`
	Extensible
}

// MultiSelectPropertySchema is a choice of several values.
type MultiSelectPropertySchema struct {
	Title       *string          `json:"title,omitzero"`
	Description *string          `json:"description,omitzero"`
	MinItems    *int64           `json:"minItems,omitzero"`
	MaxItems    *int64           `json:"maxItems,omitzero"`
	Items       MultiSelectItems `json:"items"`
	Default     []string         `json:"default,omitzero"`
	Extensible
}

// MultiSelectItems are the values of a choice of several: plain, or titled,
// which ACP writes with no type, as MCP does.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type MultiSelectItems struct {
	Plain  *StringMultiSelectItems
	Titled *TitledMultiSelectItems
}

func (u *MultiSelectItems) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("string", &u.Plain),
		serder.ArmOf("", &u.Titled),
	}
}

func (u *MultiSelectItems) UnmarshalJSON(b []byte) error {
	*u = MultiSelectItems{}
	return serder.DecodeUnion(b, "type", u.Arms())
}

func (u MultiSelectItems) MarshalJSON() ([]byte, error) { return serder.EncodeUnion("type", u.Arms()) }

// StringMultiSelectItems are plain values.
type StringMultiSelectItems struct {
	Enum []string `json:"enum" acp:"required"`
	Extensible
}

// TitledMultiSelectItems are titled values.
type TitledMultiSelectItems struct {
	AnyOf []EnumOption `json:"anyOf" acp:"required"`
	Extensible
}

// CreateElicitationResult is the user's answer: the form's content when they
// accepted, or that they declined or cancelled. The form's content is what
// the user typed, and is never mapped.
type CreateElicitationResult struct {
	Action  ElicitationAction           `json:"action" acp:"required"`
	Content map[string]ElicitationValue `json:"content,omitzero"`
	Extensible
}

// ElicitationAction is what the user did.
type ElicitationAction string

func (a *ElicitationAction) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, a, "accept", "decline", "cancel")
}

// validate accepts content only with an accept.
func (r CreateElicitationResult) Validate() error {
	if r.Content != nil && r.Action != "accept" {
		return fmt.Errorf("an elicitation the user did not accept has no content, and %q does", r.Action)
	}
	return nil
}

// ElicitationValue is one value of a form's content: a string, a number, a
// boolean, or a list of strings.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type ElicitationValue struct{ value any }

func (v *ElicitationValue) UnmarshalJSON(b []byte) error {
	var value any
	if err := serder.UnmarshalJSONNumbers(b, &value); err != nil {
		return err
	}
	switch x := value.(type) {
	case string, json.Number, bool:
	case []any:
		for _, item := range x {
			if _, ok := item.(string); !ok {
				return fmt.Errorf("a form's list value holds strings only, not %s", b)
			}
		}
	default:
		return fmt.Errorf("a form's value is a string, a number, a boolean or a list of strings, not %s", b)
	}
	v.value = value
	return nil
}

func (v ElicitationValue) MarshalJSON() ([]byte, error) { return serder.MarshalJSON(v.value) }

// CompleteElicitationParams says a URL elicitation is done.
type CompleteElicitationParams struct {
	ElicitationID string `json:"elicitationId" acp:"required"`
	Extensible
}
