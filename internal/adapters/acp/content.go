package acp

import (
	"encoding/json"

	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// ContentBlock is one block of a prompt or of an agent's output.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type ContentBlock struct {
	Text         *TextContent
	Image        *ImageContent
	Audio        *AudioContent
	ResourceLink *ResourceLink
	Resource     *EmbeddedResource
}

func (u *ContentBlock) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("text", &u.Text),
		serder.ArmOf("image", &u.Image),
		serder.ArmOf("audio", &u.Audio),
		serder.ArmOf("resource_link", &u.ResourceLink),
		serder.ArmOf("resource", &u.Resource),
	}
}

func (u *ContentBlock) UnmarshalJSON(b []byte) error {
	*u = ContentBlock{}
	return serder.DecodeUnion(b, "type", u.Arms())
}

func (u ContentBlock) MarshalJSON() ([]byte, error) { return serder.EncodeUnion("type", u.Arms()) }

// Annotations say whom content is for and how it matters.
type Annotations struct {
	Audience     []Role   `json:"audience,omitzero"`
	LastModified *string  `json:"lastModified,omitzero"`
	Priority     *float64 `json:"priority,omitzero"`
	Extensible
}

// Role is whom content is for.
type Role string

func (r *Role) UnmarshalJSON(b []byte) error { return serder.UnmarshalEnum(b, r, "assistant", "user") }

// TextContent is text.
type TextContent struct {
	Annotations *Annotations `json:"annotations,omitzero"`
	Text        string       `json:"text"`
	Extensible
}

// ImageContent is an image, its data in base64.
type ImageContent struct {
	Annotations *Annotations `json:"annotations,omitzero"`
	Data        string       `json:"data"`
	MimeType    string       `json:"mimeType" acp:"required"`
	URI         *string      `json:"uri,omitzero" acp:"uri"`
	Extensible
}

// AudioContent is audio, its data in base64.
type AudioContent struct {
	Annotations *Annotations `json:"annotations,omitzero"`
	Data        string       `json:"data"`
	MimeType    string       `json:"mimeType" acp:"required"`
	Extensible
}

// ResourceLink names a resource, such as a file, by its URI.
type ResourceLink struct {
	Annotations *Annotations `json:"annotations,omitzero"`
	Description *string      `json:"description,omitzero"`
	MimeType    *string      `json:"mimeType,omitzero"`
	Name        string       `json:"name" acp:"required"`
	Size        *int64       `json:"size,omitzero"`
	Title       *string      `json:"title,omitzero"`
	URI         string       `json:"uri" acp:"uri,required"`
	Extensible
}

// EmbeddedResource is a resource with its contents.
type EmbeddedResource struct {
	Annotations *Annotations             `json:"annotations,omitzero"`
	Resource    EmbeddedResourceContents `json:"resource"`
	Extensible
}

// EmbeddedResourceContents are a resource's contents, as text or as a blob.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type EmbeddedResourceContents struct {
	Text *TextResourceContents
	Blob *BlobResourceContents
}

// TextResourceContents are a resource's contents as text.
type TextResourceContents struct {
	MimeType *string `json:"mimeType,omitzero"`
	Text     string  `json:"text"`
	URI      string  `json:"uri" acp:"uri,required"`
	Extensible
}

// BlobResourceContents are a resource's contents in base64.
type BlobResourceContents struct {
	Blob     string  `json:"blob"`
	MimeType *string `json:"mimeType,omitzero"`
	URI      string  `json:"uri" acp:"uri,required"`
	Extensible
}

func (c *EmbeddedResourceContents) Arms() []serder.Arm {
	return []serder.Arm{serder.ArmOf("", &c.Text), serder.ArmOf("", &c.Blob)}
}

// UnmarshalJSON tells text from a blob by the member each has, as ACP names
// neither: it reads the members of both at once, and the contents are a blob
// when they have one.
func (c *EmbeddedResourceContents) UnmarshalJSON(b []byte) error {
	var all struct {
		TextResourceContents
		Blob *string `json:"blob"`
	}
	if err := json.Unmarshal(b, &all); err != nil {
		return err
	}
	text := all.TextResourceContents
	if all.Blob == nil {
		*c = EmbeddedResourceContents{Text: &text}
		return nil
	}
	*c = EmbeddedResourceContents{Blob: &BlobResourceContents{
		Blob: *all.Blob, MimeType: text.MimeType, URI: text.URI, Extensible: text.Extensible,
	}}
	return nil
}

func (c EmbeddedResourceContents) MarshalJSON() ([]byte, error) {
	b, err := serder.EncodeHeld(c.Arms())
	return b, err
}

// ToolCall is a tool call the agent reports.
type ToolCall struct {
	ToolCallID string             `json:"toolCallId" acp:"required"`
	Title      string             `json:"title"`
	Name       *string            `json:"name,omitzero"`
	Kind       *ToolKind          `json:"kind,omitzero"`
	Status     *ToolCallStatus    `json:"status,omitzero"`
	Content    []ToolCallContent  `json:"content,omitzero"`
	Locations  []ToolCallLocation `json:"locations,omitzero"`
	RawInput   Value              `json:"rawInput,omitzero"`
	RawOutput  Value              `json:"rawOutput,omitzero"`
	Extensible
}

// ToolCallUpdate changes the members of a tool call it gives.
type ToolCallUpdate struct {
	ToolCallID string             `json:"toolCallId" acp:"required"`
	Kind       *ToolKind          `json:"kind,omitzero"`
	Status     *ToolCallStatus    `json:"status,omitzero"`
	Title      *string            `json:"title,omitzero"`
	Name       *string            `json:"name,omitzero"`
	Content    []ToolCallContent  `json:"content,omitzero"`
	Locations  []ToolCallLocation `json:"locations,omitzero"`
	RawInput   Value              `json:"rawInput,omitzero"`
	RawOutput  Value              `json:"rawOutput,omitzero"`
	Extensible
}

// ToolKind is what a tool does.
type ToolKind string

func (k *ToolKind) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, k, "read", "edit", "delete", "move", "search", "execute", "think", "fetch", "switch_mode", "other")
}

// ToolCallStatus is how far a tool call is.
type ToolCallStatus string

func (s *ToolCallStatus) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, s, "pending", "in_progress", "completed", "failed")
}

// ToolCallContent is what a tool call produced: content, a diff of a file, a
// terminal, or another session.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type ToolCallContent struct {
	Content  *ToolCallContentBlock
	Diff     *Diff
	Terminal *TerminalRef
	Session  *SessionReference
}

func (u *ToolCallContent) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("content", &u.Content),
		serder.ArmOf("diff", &u.Diff),
		serder.ArmOf("terminal", &u.Terminal),
		serder.ArmOf("session", &u.Session),
	}
}

func (u *ToolCallContent) UnmarshalJSON(b []byte) error {
	*u = ToolCallContent{}
	return serder.DecodeUnion(b, "type", u.Arms())
}

func (u ToolCallContent) MarshalJSON() ([]byte, error) { return serder.EncodeUnion("type", u.Arms()) }

// ToolCallContentBlock is a block of content a tool call produced.
type ToolCallContentBlock struct {
	Content ContentBlock `json:"content"`
	Extensible
}

// Diff is a change to a file.
type Diff struct {
	Path    string  `json:"path" acp:"path,required"`
	OldText *string `json:"oldText,omitzero"`
	NewText string  `json:"newText"`
	Extensible
}

// TerminalRef names a terminal a tool call runs in.
type TerminalRef struct {
	TerminalID string `json:"terminalId" acp:"required"`
	Extensible
}

// SessionReference names another session.
type SessionReference struct {
	SessionID SessionID `json:"sessionId" acp:"required"`
	Extensible
}

// ToolCallLocation is a file a tool call reads or changes.
type ToolCallLocation struct {
	Path string `json:"path" acp:"path,required"`
	Line *int64 `json:"line,omitzero"`
	Extensible
}
