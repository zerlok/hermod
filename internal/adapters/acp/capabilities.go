package acp

import (
	"encoding/json"
	"fmt"

	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// An empty capability is ACP's way to say a side supports something: {} offers
// it, and leaving it out, or null, does not.

// Capability is a capability ACP offers by an object of no members of its own.
type Capability struct {
	Extensible
}

// ClientCapabilities are what a client supports.
type ClientCapabilities struct {
	FS          *FileSystemCapabilities    `json:"fs,omitzero"`
	Terminal    *bool                      `json:"terminal,omitzero"`
	Session     *ClientSessionCapabilities `json:"session,omitzero"`
	Subagents   *Capability                `json:"subagents,omitzero"`
	Plan        *Capability                `json:"plan,omitzero"`
	Auth        *AuthCapabilities          `json:"auth,omitzero"`
	Elicitation *ElicitationCapabilities   `json:"elicitation,omitzero"`
	Extensible
}

// FileSystemCapabilities are the client's files the agent may ask for.
type FileSystemCapabilities struct {
	ReadTextFile  *bool `json:"readTextFile,omitzero"`
	WriteTextFile *bool `json:"writeTextFile,omitzero"`
	Extensible
}

// ClientSessionCapabilities are the session extensions a client supports.
type ClientSessionCapabilities struct {
	Compaction    *Capability                       `json:"compaction,omitzero"`
	ConfigOptions *SessionConfigOptionsCapabilities `json:"configOptions,omitzero"`
	Notices       *Capability                       `json:"notices,omitzero"`
	Extensible
}

// SessionConfigOptionsCapabilities are the kinds of config option a client
// supports beyond selects.
type SessionConfigOptionsCapabilities struct {
	Boolean *Capability `json:"boolean,omitzero"`
	Extensible
}

// AuthCapabilities are the ways of authenticating a client supports.
type AuthCapabilities struct {
	Terminal *bool `json:"terminal,omitzero"`
	Extensible
}

// ElicitationCapabilities are the modes of elicitation a client supports.
type ElicitationCapabilities struct {
	Form *Capability `json:"form,omitzero"`
	URL  *Capability `json:"url,omitzero"`
	Extensible
}

// AgentCapabilities are what an agent supports.
type AgentCapabilities struct {
	LoadSession         *bool                  `json:"loadSession,omitzero"`
	PromptCapabilities  *PromptCapabilities    `json:"promptCapabilities,omitzero"`
	MCPCapabilities     *MCPCapabilities       `json:"mcpCapabilities,omitzero"`
	SessionCapabilities *SessionCapabilities   `json:"sessionCapabilities,omitzero"`
	Auth                *AgentAuthCapabilities `json:"auth,omitzero"`
	Extensible
}

// PromptCapabilities are the content a prompt may hold beyond text.
type PromptCapabilities struct {
	Image           *bool `json:"image,omitzero"`
	Audio           *bool `json:"audio,omitzero"`
	EmbeddedContext *bool `json:"embeddedContext,omitzero"`
	Extensible
}

// MCPCapabilities are the MCP transports an agent connects over beyond stdio.
type MCPCapabilities struct {
	HTTP *bool `json:"http,omitzero"`
	SSE  *bool `json:"sse,omitzero"`
	Extensible
}

// SessionCapabilities are the session methods an agent supports.
type SessionCapabilities struct {
	List                  *Capability                      `json:"list,omitzero"`
	Delete                *Capability                      `json:"delete,omitzero"`
	AdditionalDirectories *Capability                      `json:"additionalDirectories,omitzero"`
	SystemPrompt          *SessionSystemPromptCapabilities `json:"systemPrompt,omitzero"`
	Resume                *Capability                      `json:"resume,omitzero"`
	Close                 *Capability                      `json:"close,omitzero"`
	Extensible
}

// SessionSystemPromptCapabilities are the ways an agent takes a client's
// system prompt beyond appending it.
type SessionSystemPromptCapabilities struct {
	Mode *SessionSystemPromptModeCapabilities `json:"mode,omitzero"`
	Extensible
}

// SessionSystemPromptModeCapabilities say whether an agent lets a client's
// system prompt replace its own.
type SessionSystemPromptModeCapabilities struct {
	Override *Capability `json:"override,omitzero"`
	Extensible
}

// AgentAuthCapabilities are the authentication methods an agent supports
// beyond authenticate.
type AgentAuthCapabilities struct {
	Logout *Capability `json:"logout,omitzero"`
	Extensible
}

// Implementation names a client's or an agent's program.
type Implementation struct {
	Name    string  `json:"name" acp:"required"`
	Title   *string `json:"title,omitzero"`
	Version string  `json:"version" acp:"required"`
	Extensible
}

// AuthMethod is a way an agent authenticates: in a terminal, or by the agent
// itself, which ACP writes with no type.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type AuthMethod struct {
	Terminal *AuthMethodTerminal
	Agent    *AuthMethodAgent
}

func (u *AuthMethod) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("terminal", &u.Terminal),
		serder.ArmOf("", &u.Agent),
	}
}

func (u *AuthMethod) UnmarshalJSON(b []byte) error {
	*u = AuthMethod{}
	return serder.DecodeUnion(b, "type", u.Arms())
}

func (u AuthMethod) MarshalJSON() ([]byte, error) { return serder.EncodeUnion("type", u.Arms()) }

// AuthMethodTerminal authenticates by running the agent in a terminal.
type AuthMethodTerminal struct {
	ID          string            `json:"id" acp:"required"`
	Name        string            `json:"name" acp:"required"`
	Description *string           `json:"description,omitzero"`
	Args        []string          `json:"args,omitzero"`
	Env         map[string]string `json:"env,omitzero" acp:"secret"`
	Extensible
}

// AuthMethodAgent authenticates by the agent itself.
type AuthMethodAgent struct {
	ID          string  `json:"id" acp:"required"`
	Name        string  `json:"name" acp:"required"`
	Description *string `json:"description,omitzero"`
	Extensible
}

// MCPServer is an MCP server the agent connects to: over HTTP or SSE, or a
// program it starts, which ACP writes with no type and Air with the type
// "stdio".
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type MCPServer struct {
	HTTP  *MCPServerHTTP
	SSE   *MCPServerHTTP
	Stdio *MCPServerStdio
}

func (u *MCPServer) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("http", &u.HTTP),
		serder.ArmOf("sse", &u.SSE),
		serder.ArmOf("", &u.Stdio),
	}
}

func (u *MCPServer) UnmarshalJSON(b []byte) error {
	*u = MCPServer{}
	// A program's server is read under the type "stdio" too, and keeps it in
	// its Type, so it is written as it was given.
	return serder.DecodeUnion(b, "type", append(u.Arms(), serder.ArmOf("stdio", &u.Stdio)))
}

func (u MCPServer) MarshalJSON() ([]byte, error) { return serder.EncodeUnion("type", u.Arms()) }

// MCPServerHTTP is an MCP server reached at a URL.
type MCPServerHTTP struct {
	Name    string       `json:"name" acp:"required"`
	URL     string       `json:"url" acp:"required"`
	Headers []HTTPHeader `json:"headers" acp:"required"`
	Extensible
}

// HTTPHeader is one header of a request to an MCP server.
type HTTPHeader struct {
	Name  string `json:"name" acp:"required"`
	Value string `json:"value" acp:"secret"`
	Extensible
}

// MCPServerStdio is an MCP server the agent starts. Its command lies on the
// agent's workstation; its arguments are left as written, as any text is.
type MCPServerStdio struct {
	Type    string        `json:"type,omitzero"` // "stdio" when the client wrote one
	Name    string        `json:"name" acp:"required"`
	Command string        `json:"command" acp:"path,required"`
	Args    []string      `json:"args" acp:"required"`
	Env     []EnvVariable `json:"env" acp:"required"`
	Extensible
}

// EnvVariable is one variable of a program's environment.
type EnvVariable struct {
	Name  string `json:"name" acp:"required"`
	Value string `json:"value" acp:"secret"`
	Extensible
}

// SystemPrompt is a client's instructions for a chat.
type SystemPrompt struct {
	Mode    string         `json:"mode" acp:"required"`
	Content []ContentBlock `json:"content" acp:"required"`
	Extensible
}

// SessionModeState is a chat's mode and the modes it may take.
type SessionModeState struct {
	CurrentModeID  string        `json:"currentModeId" acp:"required"`
	AvailableModes []SessionMode `json:"availableModes" acp:"required"`
	Extensible
}

// SessionMode is one mode a chat may take.
type SessionMode struct {
	ID          string  `json:"id" acp:"required"`
	Name        string  `json:"name" acp:"required"`
	Description *string `json:"description,omitzero"`
	Extensible
}

// SessionConfigOption is one of a chat's options: a select, whose value is
// one of its options' values, or a boolean.
type SessionConfigOption struct {
	ID          string  `json:"id" acp:"required"`
	Name        string  `json:"name" acp:"required"`
	Description *string `json:"description,omitzero"`
	// Category is the option's kind, such as its mode or model; ACP leaves the
	// set of them open.
	Category     *string                     `json:"category,omitzero"`
	Type         ConfigOptionType            `json:"type"`
	CurrentValue ConfigValue                 `json:"currentValue"`
	Options      *SessionConfigSelectOptions `json:"options,omitzero"`
	Extensible
}

// validate checks the value and the options against the option's type.
func (o SessionConfigOption) Validate() error {
	return check(o.Type.check("currentValue", o.CurrentValue),
		serder.Need((o.Type == ConfigSelect) == (o.Options != nil), "a select's options, and only a select's,"))
}

// ConfigOptionType is the type of a config option, which says what its values
// are.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type ConfigOptionType string

const (
	ConfigSelect  ConfigOptionType = "select"  // the ID of one of its options' values
	ConfigBoolean ConfigOptionType = "boolean" // a boolean
)

func (t *ConfigOptionType) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, t, ConfigSelect, ConfigBoolean)
}

// check rejects a value of member that is not of the type's values.
func (t ConfigOptionType) check(member string, v ConfigValue) error {
	var ok bool
	switch t {
	case ConfigSelect:
		_, ok = v.value.(string)
	case ConfigBoolean:
		_, ok = v.value.(bool)
	default:
		return fmt.Errorf("type %q is not one Hermod reads", t)
	}
	return serder.Need(ok, fmt.Sprintf("%s, a %s's value,", member, t))
}

// ConfigValue is a config option's value: the ID of one of a select's
// choices, or a boolean. An ID is no path, and is never mapped.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type ConfigValue struct{ value any }

// IsZero reports whether the value was left out.
func (v ConfigValue) IsZero() bool { return v.value == nil }

func (v *ConfigValue) UnmarshalJSON(b []byte) error {
	var value any
	if err := json.Unmarshal(b, &value); err != nil {
		return err
	}
	switch value.(type) {
	case string, bool:
	default:
		return fmt.Errorf("a config option's value is a string or a boolean, not %s", b)
	}
	v.value = value
	return nil
}

func (v ConfigValue) MarshalJSON() ([]byte, error) { return serder.MarshalJSON(v.value) }

// SessionConfigSelectOptions are a select's choices, in groups or not.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type SessionConfigSelectOptions struct {
	Ungrouped []SessionConfigSelectOption
	Grouped   []SessionConfigSelectGroup
}

// SessionConfigSelectOption is one choice of a select.
type SessionConfigSelectOption struct {
	Value       string  `json:"value" acp:"required"`
	Name        string  `json:"name" acp:"required"`
	Description *string `json:"description,omitzero"`
	Extensible
}

// SessionConfigSelectGroup is a group of a select's choices.
type SessionConfigSelectGroup struct {
	Group   string                      `json:"group" acp:"required"`
	Name    string                      `json:"name" acp:"required"`
	Options []SessionConfigSelectOption `json:"options" acp:"required"`
	Extensible
}

// UnmarshalJSON reads groups when the first choice is one: ACP writes the two
// lists alike, and only a group has a group ID. It reads the members of both
// at once, and then makes each item what the first is.
func (o *SessionConfigSelectOptions) UnmarshalJSON(b []byte) error {
	var items []struct {
		SessionConfigSelectOption
		Group   *string                     `json:"group"`
		Options []SessionConfigSelectOption `json:"options"`
	}
	if err := json.Unmarshal(b, &items); err != nil {
		return err
	}
	if len(items) == 0 || items[0].Group == nil {
		ungrouped := make([]SessionConfigSelectOption, len(items))
		for i, item := range items {
			ungrouped[i] = item.SessionConfigSelectOption
		}
		*o = SessionConfigSelectOptions{Ungrouped: ungrouped}
		return nil
	}
	grouped := make([]SessionConfigSelectGroup, len(items))
	for i, item := range items {
		g := SessionConfigSelectGroup{Name: item.Name, Options: item.Options, Extensible: item.Extensible}
		if item.Group != nil {
			g.Group = *item.Group
		}
		grouped[i] = g
	}
	*o = SessionConfigSelectOptions{Grouped: grouped}
	return nil
}

func (o SessionConfigSelectOptions) Validate() error {
	return serder.Need((o.Grouped != nil) != (o.Ungrouped != nil), "options, grouped or not,")
}

func (o SessionConfigSelectOptions) MarshalJSON() ([]byte, error) {
	if o.Grouped != nil {
		return serder.MarshalJSON(o.Grouped)
	}
	if o.Ungrouped == nil {
		return []byte("[]"), nil
	}
	return serder.MarshalJSON(o.Ungrouped)
}
