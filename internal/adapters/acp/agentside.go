package acp

import (
	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// The agent's requests to the client, and its updates of a chat. A required
// text that may be empty, such as a file's content, is not checked: the empty
// text and a text left out read alike.

// ReadTextFileParams asks the client for a file's text.
type ReadTextFileParams struct {
	SessionID SessionID `json:"sessionId" acp:"required"`
	Path      string    `json:"path" acp:"path,required"`
	Line      *int64    `json:"line,omitzero"`
	Limit     *int64    `json:"limit,omitzero"`
	Extensible
}

func (p ReadTextFileParams) Chat() proxy.ChatID { return p.SessionID.chat() }

// ReadTextFileResult answers with the file's text.
type ReadTextFileResult struct {
	Content string `json:"content"`
	Extensible
}

// WriteTextFileParams asks the client to write a file.
type WriteTextFileParams struct {
	SessionID SessionID `json:"sessionId" acp:"required"`
	Path      string    `json:"path" acp:"path,required"`
	Content   string    `json:"content"`
	Extensible
}

func (p WriteTextFileParams) Chat() proxy.ChatID { return p.SessionID.chat() }

// WriteTextFileResult answers that the file is written.
type WriteTextFileResult struct{ EmptyResult }

// RequestPermissionParams asks the user to allow a tool call.
type RequestPermissionParams struct {
	SessionID SessionID          `json:"sessionId" acp:"required"`
	ToolCall  ToolCallUpdate     `json:"toolCall"`
	Options   []PermissionOption `json:"options" acp:"required"`
	Extensible
}

func (p RequestPermissionParams) Chat() proxy.ChatID { return p.SessionID.chat() }

// PermissionOption is one answer the user may give.
type PermissionOption struct {
	OptionID string               `json:"optionId" acp:"required"`
	Name     string               `json:"name" acp:"required"`
	Kind     PermissionOptionKind `json:"kind" acp:"required"`
	Extensible
}

// PermissionOptionKind is what an answer allows.
type PermissionOptionKind string

func (k *PermissionOptionKind) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, k, "allow_once", "allow_always", "reject_once", "reject_always")
}

// RequestPermissionResult is the user's answer.
type RequestPermissionResult struct {
	Outcome RequestPermissionOutcome `json:"outcome"`
	Extensible
}

// RequestPermissionOutcome is the answer: cancelled, or one option selected.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type RequestPermissionOutcome struct {
	Cancelled *Cancelled
	Selected  *SelectedPermissionOutcome
}

func (u *RequestPermissionOutcome) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("cancelled", &u.Cancelled),
		serder.ArmOf("selected", &u.Selected),
	}
}

func (u *RequestPermissionOutcome) UnmarshalJSON(b []byte) error {
	*u = RequestPermissionOutcome{}
	return serder.DecodeUnion(b, "outcome", u.Arms())
}

func (u RequestPermissionOutcome) MarshalJSON() ([]byte, error) {
	return serder.EncodeUnion("outcome", u.Arms())
}

// Cancelled is the outcome of a request its prompt's cancel ended.
type Cancelled struct{}

// SelectedPermissionOutcome is the option the user selected.
type SelectedPermissionOutcome struct {
	OptionID string `json:"optionId" acp:"required"`
	Extensible
}

// CreateTerminalParams asks the client to run a command in a terminal. Its
// command is left as written: a program name is looked up on the PATH of the
// workstation that runs it.
type CreateTerminalParams struct {
	SessionID       SessionID     `json:"sessionId" acp:"required"`
	Command         string        `json:"command" acp:"required"`
	Args            []string      `json:"args,omitzero"`
	Env             []EnvVariable `json:"env,omitzero"`
	Cwd             *string       `json:"cwd,omitzero" acp:"path"`
	OutputByteLimit *int64        `json:"outputByteLimit,omitzero"`
	Extensible
}

func (p CreateTerminalParams) Chat() proxy.ChatID { return p.SessionID.chat() }

// CreateTerminalResult names the terminal made.
type CreateTerminalResult struct {
	TerminalID string `json:"terminalId" acp:"required"`
	Extensible
}

// TerminalParams are what the params of a message that names a terminal of a
// chat hold, such as terminal/output's.
type TerminalParams struct {
	SessionID  SessionID `json:"sessionId" acp:"required"`
	TerminalID string    `json:"terminalId" acp:"required"`
	Extensible
}

func (p TerminalParams) Chat() proxy.ChatID { return p.SessionID.chat() }

// TerminalOutputParams asks for a terminal's output.
type TerminalOutputParams struct{ TerminalParams }

// ReleaseTerminalParams lets a terminal go.
type ReleaseTerminalParams struct{ TerminalParams }

// ReleaseTerminalResult answers a terminal/release.
type ReleaseTerminalResult struct{ EmptyResult }

// WaitForTerminalExitParams waits for a terminal's command to end.
type WaitForTerminalExitParams struct{ TerminalParams }

// KillTerminalParams kills a terminal's command.
type KillTerminalParams struct{ TerminalParams }

// KillTerminalResult answers a terminal/kill.
type KillTerminalResult struct{ EmptyResult }

// TerminalOutputResult is a terminal's output so far.
type TerminalOutputResult struct {
	Output     string              `json:"output"`
	Truncated  bool                `json:"truncated"`
	ExitStatus *TerminalExitStatus `json:"exitStatus,omitzero"`
	Extensible
}

// TerminalExitStatus is how a terminal's command ended.
type TerminalExitStatus struct {
	ExitCode *int64  `json:"exitCode,omitzero"`
	Signal   *string `json:"signal,omitzero"`
	Extensible
}

// WaitForTerminalExitResult is how the command ended.
type WaitForTerminalExitResult struct{ TerminalExitStatus }

// SessionNotification is an update of a chat the agent reports.
type SessionNotification struct {
	SessionID SessionID     `json:"sessionId" acp:"required"`
	Update    SessionUpdate `json:"update"`
	Extensible
}

func (p SessionNotification) Chat() proxy.ChatID { return p.SessionID.chat() }

// SessionUpdate is what changed in a chat.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type SessionUpdate struct {
	UserMessageChunk        *ContentChunk
	AgentMessageChunk       *ContentChunk
	AgentThoughtChunk       *ContentChunk
	ToolCall                *ToolCall
	ToolCallUpdate          *ToolCallUpdate
	Plan                    *Plan
	PlanUpdate              *PlanUpdate
	PlanRemoved             *PlanRemoved
	AvailableCommandsUpdate *AvailableCommandsUpdate
	CurrentModeUpdate       *CurrentModeUpdate
	ConfigOptionUpdate      *ConfigOptionUpdate
	SessionInfoUpdate       *SessionInfoUpdate
	UsageUpdate             *UsageUpdate
	Notice                  *Notice
	CompactionUpdate        *CompactionUpdate
	CompactionSummaryChunk  *CompactionSummaryChunk
	SubagentUpdate          *SubagentUpdate
	SessionMessage          *SessionMessage
	SessionMessageChunk     *SessionMessageChunk
}

func (u *SessionUpdate) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("user_message_chunk", &u.UserMessageChunk),
		serder.ArmOf("agent_message_chunk", &u.AgentMessageChunk),
		serder.ArmOf("agent_thought_chunk", &u.AgentThoughtChunk),
		serder.ArmOf("tool_call", &u.ToolCall),
		serder.ArmOf("tool_call_update", &u.ToolCallUpdate),
		serder.ArmOf("plan", &u.Plan),
		serder.ArmOf("plan_update", &u.PlanUpdate),
		serder.ArmOf("plan_removed", &u.PlanRemoved),
		serder.ArmOf("available_commands_update", &u.AvailableCommandsUpdate),
		serder.ArmOf("current_mode_update", &u.CurrentModeUpdate),
		serder.ArmOf("config_option_update", &u.ConfigOptionUpdate),
		serder.ArmOf("session_info_update", &u.SessionInfoUpdate),
		serder.ArmOf("usage_update", &u.UsageUpdate),
		serder.ArmOf("notice", &u.Notice),
		serder.ArmOf("compaction_update", &u.CompactionUpdate),
		serder.ArmOf("compaction_summary_chunk", &u.CompactionSummaryChunk),
		serder.ArmOf("subagent_update", &u.SubagentUpdate),
		serder.ArmOf("session_message", &u.SessionMessage),
		serder.ArmOf("session_message_chunk", &u.SessionMessageChunk),
	}
}

func (u *SessionUpdate) UnmarshalJSON(b []byte) error {
	*u = SessionUpdate{}
	return serder.DecodeUnion(b, "sessionUpdate", u.Arms())
}

func (u SessionUpdate) MarshalJSON() ([]byte, error) {
	return serder.EncodeUnion("sessionUpdate", u.Arms())
}

// ContentChunk is a part of a message of the user's or the agent's.
type ContentChunk struct {
	Content   ContentBlock `json:"content"`
	MessageID *string      `json:"messageId,omitzero"`
	Extensible
}

// Plan is the agent's plan, every entry of it.
type Plan struct {
	Entries []PlanEntry `json:"entries" acp:"required"`
	Extensible
}

// PlanEntry is one step of a plan.
type PlanEntry struct {
	Content  string            `json:"content"`
	Priority PlanEntryPriority `json:"priority" acp:"required"`
	Status   PlanEntryStatus   `json:"status" acp:"required"`
	Extensible
}

// PlanEntryPriority is how much a step matters.
type PlanEntryPriority string

func (p *PlanEntryPriority) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, p, "high", "medium", "low")
}

// PlanEntryStatus is how far a step is.
type PlanEntryStatus string

func (s *PlanEntryStatus) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, s, "pending", "in_progress", "completed")
}

// PlanUpdate is a plan the agent made or changed, by its ID.
type PlanUpdate struct {
	Plan PlanUpdateContent `json:"plan"`
	Extensible
}

// PlanUpdateContent is a plan as entries or as markdown.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type PlanUpdateContent struct {
	Items    *PlanItems
	Markdown *PlanMarkdown
}

func (u *PlanUpdateContent) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("items", &u.Items),
		serder.ArmOf("markdown", &u.Markdown),
	}
}

func (u *PlanUpdateContent) UnmarshalJSON(b []byte) error {
	*u = PlanUpdateContent{}
	return serder.DecodeUnion(b, "type", u.Arms())
}

func (u PlanUpdateContent) MarshalJSON() ([]byte, error) { return serder.EncodeUnion("type", u.Arms()) }

// PlanItems is a plan as entries.
type PlanItems struct {
	PlanID  string      `json:"planId" acp:"required"`
	Entries []PlanEntry `json:"entries" acp:"required"`
	Extensible
}

// PlanMarkdown is a plan as markdown, and the file that holds it, if any.
type PlanMarkdown struct {
	PlanID  string  `json:"planId" acp:"required"`
	Content string  `json:"content"`
	Path    *string `json:"path,omitzero" acp:"path"`
	Extensible
}

// PlanRemoved removes a plan.
type PlanRemoved struct {
	PlanID string `json:"planId" acp:"required"`
	Extensible
}

// AvailableCommandsUpdate is the chat's commands, every one of them.
type AvailableCommandsUpdate struct {
	AvailableCommands []AvailableCommand `json:"availableCommands" acp:"required"`
	Extensible
}

// AvailableCommand is a command the user may run in a chat.
type AvailableCommand struct {
	Name        string                    `json:"name" acp:"required"`
	Description string                    `json:"description"`
	Input       *UnstructuredCommandInput `json:"input,omitzero"`
	Extensible
}

// UnstructuredCommandInput is a command's input, the text after its name.
type UnstructuredCommandInput struct {
	Hint string `json:"hint"`
	Extensible
}

// CurrentModeUpdate is the chat's mode now.
type CurrentModeUpdate struct {
	CurrentModeID string `json:"currentModeId" acp:"required"`
	Extensible
}

// ConfigOptionUpdate is the chat's options, every one of them.
type ConfigOptionUpdate struct {
	ConfigOptions []SessionConfigOption `json:"configOptions" acp:"required"`
	Extensible
}

// SessionInfoUpdate changes what the chat's list entry says. A member left
// out is unchanged, and null clears it.
type SessionInfoUpdate struct {
	Title     serder.Nullable[string] `json:"title,omitzero"`
	UpdatedAt serder.Nullable[string] `json:"updatedAt,omitzero"`
	Extensible
}

// UsageUpdate is how much of its context a chat uses, and its cost.
type UsageUpdate struct {
	Used uint64 `json:"used"`
	Size uint64 `json:"size"`
	Cost *Cost  `json:"cost,omitzero"`
	Extensible
}

// Cost is an amount of money.
type Cost struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency" acp:"required"`
	Extensible
}

// Notice is a notice for the user. Its severity is open: ACP names info,
// warning and error, and lets an agent write others.
type Notice struct {
	Severity    string  `json:"severity" acp:"required"`
	Title       string  `json:"title"`
	Description *string `json:"description,omitzero"`
	Extensible
}

// CompactionUpdate is how a compaction of the chat's context goes. Its status
// is open, as a Notice's severity is. Its summary, error and _meta patch what
// the client holds: a member left out is unchanged, and null clears it.
type CompactionUpdate struct {
	CompactionID string                          `json:"compactionId" acp:"required"`
	Status       string                          `json:"status" acp:"required"`
	Summary      serder.Nullable[[]ContentBlock] `json:"summary,omitzero"`
	Error        serder.Nullable[string]         `json:"error,omitzero"`
	Meta         serder.Nullable[Meta]           `json:"_meta,omitzero"`
}

// CompactionSummaryChunk is a part of a compaction's summary.
type CompactionSummaryChunk struct {
	CompactionID string       `json:"compactionId" acp:"required"`
	Content      ContentBlock `json:"content"`
	Extensible
}

// SubagentUpdate changes what the chat says of a child session. A member
// left out is unchanged, and null clears it.
type SubagentUpdate struct {
	SessionID             SessionID                                    `json:"sessionId" acp:"required"`
	Title                 serder.Nullable[string]                      `json:"title,omitzero"`
	Description           serder.Nullable[string]                      `json:"description,omitzero"`
	Capabilities          serder.Nullable[SubagentSessionCapabilities] `json:"capabilities,omitzero"`
	State                 serder.Nullable[StateUpdate]                 `json:"state,omitzero"`
	Cwd                   serder.Nullable[string]                      `json:"cwd,omitzero" acp:"path"`
	AdditionalDirectories serder.Nullable[[]string]                    `json:"additionalDirectories,omitzero" acp:"path"`
	Extensible
}

// SubagentSessionCapabilities are what the client may do to a child session.
type SubagentSessionCapabilities struct {
	Cancel *Capability `json:"cancel,omitzero"`
	Extensible
}

// StateUpdate is a child session's state.
//
// NOTE: encoding/json calls UnmarshalJSON on a pointer, and MarshalJSON, IsZero
// and String only on what may not be addressable, so both receivers are needed.
//
//goland:noinspection GoMixedReceiverTypes
type StateUpdate struct {
	Running        *Capability
	Idle           *IdleStateUpdate
	RequiresAction *Capability
	Unknown        *Capability
}

func (u *StateUpdate) Arms() []serder.Arm {
	return []serder.Arm{
		serder.ArmOf("running", &u.Running),
		serder.ArmOf("idle", &u.Idle),
		serder.ArmOf("requires_action", &u.RequiresAction),
		serder.ArmOf("unknown", &u.Unknown),
	}
}

func (u *StateUpdate) UnmarshalJSON(b []byte) error {
	*u = StateUpdate{}
	return serder.DecodeUnion(b, "state", u.Arms())
}

func (u StateUpdate) MarshalJSON() ([]byte, error) { return serder.EncodeUnion("state", u.Arms()) }

// IdleStateUpdate is a child session that does no work, and why it stopped,
// if it says.
type IdleStateUpdate struct {
	StopReason *IdleStopReason `json:"stopReason,omitzero"`
	Error      *Error          `json:"error,omitzero"`
	Extensible
}

// IdleStopReason is why a child session stopped: a prompt's stop reason, or
// an error.
type IdleStopReason string

func (r *IdleStopReason) UnmarshalJSON(b []byte) error {
	return serder.UnmarshalEnum(b, r, "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled", "error")
}

// SessionMessage is a message between two sessions. A member left out is
// unchanged, and null clears it.
type SessionMessage struct {
	MessageID          string                          `json:"messageId" acp:"required"`
	SenderSessionID    serder.Nullable[SessionID]      `json:"senderSessionId,omitzero"`
	RecipientSessionID serder.Nullable[SessionID]      `json:"recipientSessionId,omitzero"`
	SenderMessageID    serder.Nullable[string]         `json:"senderMessageId,omitzero"`
	RecipientMessageID serder.Nullable[string]         `json:"recipientMessageId,omitzero"`
	Content            serder.Nullable[[]ContentBlock] `json:"content,omitzero"`
	Meta               serder.Nullable[Meta]           `json:"_meta,omitzero"`
}

// SessionMessageChunk is a part of a message between two sessions.
type SessionMessageChunk struct {
	MessageID string       `json:"messageId" acp:"required"`
	Content   ContentBlock `json:"content"`
	Extensible
}
