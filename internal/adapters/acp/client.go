package acp

import (
	"fmt"

	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// SessionID is ACP's ID of a session, which session calls a chat.
type SessionID string

func (id SessionID) chat() proxy.ChatID { return proxy.ChatID(id) }

// Standard is a registry of ACP's own methods.
func Standard() *Registry {
	r := NewRegistry()
	Request[InitializeParams, InitializeResult](r, "initialize", Client)
	Request[AuthenticateParams, AuthenticateResult](r, "authenticate", Client)
	Request[LogoutParams, LogoutResult](r, "logout", Client)
	Request[NewSessionParams, NewSessionResult](r, "session/new", Client)
	Request[LoadSessionParams, LoadSessionResult](r, "session/load", Client)
	Request[ResumeSessionParams, ResumeSessionResult](r, "session/resume", Client)
	Request[ListSessionsParams, ListSessionsResult](r, "session/list", Client)
	Request[DeleteSessionParams, DeleteSessionResult](r, "session/delete", Client)
	Request[CloseSessionParams, CloseSessionResult](r, "session/close", Client)
	Request[SetSessionModeParams, SetSessionModeResult](r, "session/set_mode", Client)
	Request[SetSessionConfigOptionParams, SetSessionConfigOptionResult](r, "session/set_config_option", Client)
	Request[PromptParams, PromptResult](r, "session/prompt", Client)
	Notification[CancelParams](r, "session/cancel", Client)

	Request[ReadTextFileParams, ReadTextFileResult](r, "fs/read_text_file", Agent)
	Request[WriteTextFileParams, WriteTextFileResult](r, "fs/write_text_file", Agent)
	Request[RequestPermissionParams, RequestPermissionResult](r, "session/request_permission", Agent)
	Request[CreateTerminalParams, CreateTerminalResult](r, "terminal/create", Agent)
	Request[TerminalOutputParams, TerminalOutputResult](r, "terminal/output", Agent)
	Request[ReleaseTerminalParams, ReleaseTerminalResult](r, "terminal/release", Agent)
	Request[WaitForTerminalExitParams, WaitForTerminalExitResult](r, "terminal/wait_for_exit", Agent)
	Request[KillTerminalParams, KillTerminalResult](r, "terminal/kill", Agent)
	Request[CreateElicitationParams, CreateElicitationResult](r, "elicitation/create", Agent)
	Notification[SessionNotification](r, "session/update", Agent)
	Notification[CompleteElicitationParams](r, "elicitation/complete", Agent)
	return r
}

// fromSession is a proxy Result in ACP's terms: what a request the proxy
// answers itself is answered with.
func fromSession(r proxy.Result) (any, error) {
	switch r := r.(type) {
	case proxy.EmptyResult:
		return struct{}{}, nil
	case proxy.HandshakeResult:
		var caps AgentCapabilities
		if err := decode(r.Handshake.Capabilities(), &caps); err != nil {
			return nil, fmt.Errorf("hermod: the agent's capabilities: %w", err)
		}
		return InitializeResult{ProtocolVersion: r.Handshake.Version(), AgentCapabilities: &caps, AuthMethods: []AuthMethod{}}, nil
	}
	return nil, fmt.Errorf("hermod: no answer of ACP's is a %T", r)
}

// InitializeParams starts a client's connection.
type InitializeParams struct {
	ProtocolVersion    int                 `json:"protocolVersion"`
	ClientCapabilities *ClientCapabilities `json:"clientCapabilities,omitzero"`
	ClientInfo         *Implementation     `json:"clientInfo,omitzero"`
	Extensible
}

func (InitializeParams) Kind() proxy.Kind { return proxy.Connect }

// validate requires a protocol version, which ACP counts from 1.
func (p InitializeParams) Validate() error {
	return serder.Need(p.ProtocolVersion > 0, "protocolVersion")
}

// WithClientCapabilities is hello, a client's initialize, with its client
// capabilities as change makes them: whoever passes the hello on decides
// what of the client it offers. An initialize of no client capabilities, and
// any other message, is returned as it is.
func WithClientCapabilities(hello proxy.Message, change func(ClientCapabilities) ClientCapabilities) proxy.Message {
	m, ok := hello.(message[InitializeParams])
	if !ok || m.value.ClientCapabilities == nil {
		return hello
	}
	caps := change(*m.value.ClientCapabilities)
	m.value.ClientCapabilities = &caps
	return m
}

// InitializeResult answers an initialize. Hermod asks for no authentication of
// its own: an adapter that needs one is started on the remote, where its
// credentials are.
type InitializeResult struct {
	ProtocolVersion   int                `json:"protocolVersion"`
	AgentCapabilities *AgentCapabilities `json:"agentCapabilities,omitzero"`
	AuthMethods       []AuthMethod       `json:"authMethods,omitzero"`
	AgentInfo         *Implementation    `json:"agentInfo,omitzero"`
	Extensible
}

// validate requires a protocol version, which ACP counts from 1.
func (r InitializeResult) Validate() error {
	return serder.Need(r.ProtocolVersion > 0, "protocolVersion")
}

// toSession reads the answer as a handshake. ACP lets an agent leave out its
// capabilities, which then offer nothing.
func (r InitializeResult) toSession() (proxy.Result, bool) {
	caps := []byte("{}")
	if r.AgentCapabilities != nil {
		b, err := serder.MarshalJSON(r.AgentCapabilities)
		if err != nil {
			return nil, false
		}
		caps = b
	}
	h, err := proxy.NewHandshake(r.ProtocolVersion, caps)
	if err != nil {
		return nil, false
	}
	return proxy.HandshakeResult{Handshake: h}, true
}

// AuthenticateParams authenticates the client with one of the agent's methods.
type AuthenticateParams struct {
	MethodID string `json:"methodId" acp:"required"`
	Extensible
}

// AuthenticateResult answers an authenticate.
type AuthenticateResult struct{ EmptyResult }

// LogoutParams ends the client's authentication.
type LogoutParams struct {
	Extensible
}

// LogoutResult answers a logout.
type LogoutResult struct{ EmptyResult }

// NewSessionParams opens a new chat in a directory.
type NewSessionParams struct {
	Cwd                   string        `json:"cwd" acp:"path,required"`
	AdditionalDirectories []string      `json:"additionalDirectories,omitzero" acp:"path"`
	MCPServers            []MCPServer   `json:"mcpServers" acp:"required"`
	SystemPrompt          *SystemPrompt `json:"systemPrompt,omitzero"`
	Extensible
}

func (NewSessionParams) Kind() proxy.Kind  { return proxy.Open }
func (p NewSessionParams) Dir() proxy.Path { return proxy.Path(p.Cwd) }

// NewSessionResult answers a session/new with the chat it made.
type NewSessionResult struct {
	SessionID     SessionID             `json:"sessionId" acp:"required"`
	Modes         *SessionModeState     `json:"modes,omitzero"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitzero"`
	Extensible
}

func (r NewSessionResult) Chat() proxy.ChatID { return r.SessionID.chat() }

// LoadSessionParams opens a chat again, its history replayed.
type LoadSessionParams struct {
	SessionID             SessionID     `json:"sessionId" acp:"required"`
	Cwd                   string        `json:"cwd" acp:"path,required"`
	AdditionalDirectories []string      `json:"additionalDirectories,omitzero" acp:"path"`
	MCPServers            []MCPServer   `json:"mcpServers" acp:"required"`
	SystemPrompt          *SystemPrompt `json:"systemPrompt,omitzero"`
	Extensible
}

func (LoadSessionParams) Kind() proxy.Kind     { return proxy.Open }
func (p LoadSessionParams) Chat() proxy.ChatID { return p.SessionID.chat() }
func (p LoadSessionParams) Dir() proxy.Path    { return proxy.Path(p.Cwd) }

// Replays reports whether msg is a session/load: an open that replays the
// chat's history first.
func Replays(msg proxy.Message) bool {
	_, ok := msg.(message[LoadSessionParams])
	return ok
}

// ResumeOf is the session/resume that opens the chat a session/load opened,
// with the same directories and servers and no history replayed; ok is false
// for any other message.
func ResumeOf(load proxy.Message) (proxy.Message, bool) {
	m, ok := load.(message[LoadSessionParams])
	if !ok {
		return nil, false
	}
	p := m.value
	return message[ResumeSessionParams]{value: ResumeSessionParams{
		SessionID: p.SessionID, Cwd: p.Cwd, AdditionalDirectories: p.AdditionalDirectories,
		MCPServers: p.MCPServers, SystemPrompt: p.SystemPrompt, Extensible: p.Extensible,
	}}, true
}

// CloseOf is the session/close that has the agent end the chat id.
func CloseOf(id proxy.ChatID) proxy.Message {
	return message[CloseSessionParams]{value: CloseSessionParams{ChatParams{SessionID: SessionID(id)}}}
}

// OpenedSession is what the answer to a session/load or a session/resume
// holds: the chat's modes and options.
type OpenedSession struct {
	Modes         *SessionModeState     `json:"modes,omitzero"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitzero"`
	Extensible
}

// LoadSessionResult answers a session/load.
type LoadSessionResult struct{ OpenedSession }

// ResumeSessionParams opens a chat again without replaying its history.
type ResumeSessionParams struct {
	SessionID             SessionID     `json:"sessionId" acp:"required"`
	Cwd                   string        `json:"cwd" acp:"path,required"`
	AdditionalDirectories []string      `json:"additionalDirectories,omitzero" acp:"path"`
	MCPServers            []MCPServer   `json:"mcpServers,omitzero"`
	SystemPrompt          *SystemPrompt `json:"systemPrompt,omitzero"`
	Extensible
}

func (ResumeSessionParams) Kind() proxy.Kind     { return proxy.Open }
func (p ResumeSessionParams) Chat() proxy.ChatID { return p.SessionID.chat() }
func (p ResumeSessionParams) Dir() proxy.Path    { return proxy.Path(p.Cwd) }

// ResumeSessionResult answers a session/resume.
type ResumeSessionResult struct{ OpenedSession }

// ListSessionsParams asks for the chats of a directory.
type ListSessionsParams struct {
	Cwd    *string `json:"cwd,omitzero" acp:"path"`
	Cursor *string `json:"cursor,omitzero"`
	Extensible
}

func (ListSessionsParams) Kind() proxy.Kind { return proxy.List }

func (p ListSessionsParams) Dir() proxy.Path {
	if p.Cwd == nil {
		return ""
	}
	return proxy.Path(*p.Cwd)
}

// ListSessionsResult answers a session/list.
type ListSessionsResult struct {
	Sessions   []SessionInfo `json:"sessions" acp:"required"`
	NextCursor *string       `json:"nextCursor,omitzero"`
	Extensible
}

// SessionInfo is one chat a session/list answers with.
type SessionInfo struct {
	SessionID             SessionID `json:"sessionId" acp:"required"`
	Cwd                   string    `json:"cwd" acp:"path,required"`
	AdditionalDirectories []string  `json:"additionalDirectories,omitzero" acp:"path"`
	Title                 *string   `json:"title,omitzero"`
	UpdatedAt             *string   `json:"updatedAt,omitzero"`
	Extensible
}

// ChatParams are what the params of a message that names a chat and nothing
// else hold, such as session/delete's.
type ChatParams struct {
	SessionID SessionID `json:"sessionId" acp:"required"`
	Extensible
}

func (p ChatParams) Chat() proxy.ChatID { return p.SessionID.chat() }

// EmptyResult is what the result of an answer that returns nothing but its
// _meta holds.
type EmptyResult struct {
	Extensible
}

// DeleteSessionParams deletes a chat.
type DeleteSessionParams struct{ ChatParams }

// DeleteSessionResult answers a session/delete.
type DeleteSessionResult struct{ EmptyResult }

// CloseSessionParams closes a chat: ACP's agent then ends it.
type CloseSessionParams struct{ ChatParams }

// Kind is Suspend: a client such as Air sends session/close for every tab it
// closes and at an IDE quit, so it only hides the chat, and an adapter never
// receives it.
func (CloseSessionParams) Kind() proxy.Kind { return proxy.Suspend }

// CloseSessionResult answers a session/close.
type CloseSessionResult struct{ EmptyResult }

// CancelParams cancels the turn under way in a chat.
type CancelParams struct{ ChatParams }

// SetSessionModeParams sets a chat's mode.
type SetSessionModeParams struct {
	SessionID SessionID `json:"sessionId" acp:"required"`
	ModeID    string    `json:"modeId" acp:"required"`
	Extensible
}

func (p SetSessionModeParams) Chat() proxy.ChatID { return p.SessionID.chat() }

// SetSessionModeResult answers a session/set_mode.
type SetSessionModeResult struct{ EmptyResult }

// SetSessionConfigOptionParams sets one of a chat's options to a value its
// type allows. ACP leaves out the type of a select's.
type SetSessionConfigOptionParams struct {
	SessionID SessionID         `json:"sessionId" acp:"required"`
	ConfigID  string            `json:"configId" acp:"required"`
	Type      *ConfigOptionType `json:"type,omitzero"`
	Value     ConfigValue       `json:"value" acp:"required"`
	Extensible
}

func (p SetSessionConfigOptionParams) Chat() proxy.ChatID { return p.SessionID.chat() }

// validate checks the value against the option's type.
func (p SetSessionConfigOptionParams) Validate() error {
	t := ConfigSelect
	if p.Type != nil {
		t = *p.Type
	}
	return t.check("value", p.Value)
}

// SetSessionConfigOptionResult answers a session/set_config_option with every
// option of the chat.
type SetSessionConfigOptionResult struct {
	ConfigOptions []SessionConfigOption `json:"configOptions" acp:"required"`
	Extensible
}

// PromptParams is the client's prompt in a chat.
type PromptParams struct {
	SessionID SessionID      `json:"sessionId" acp:"required"`
	Prompt    []ContentBlock `json:"prompt" acp:"required"`
	Extensible
}

func (p PromptParams) Chat() proxy.ChatID { return p.SessionID.chat() }

// PromptResult answers a prompt once its turn ends.
type PromptResult struct {
	StopReason StopReason `json:"stopReason" acp:"required"`
	Extensible
}

// StopReason is why a prompt's turn ended.
type StopReason string

func (r *StopReason) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, r, "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled")
}
