// Package claude is Hermod's integration of Claude Code, in two parts: Claude
// as an agent.Agent and a session.ACP, which lists and runs its conversations
// and its ACP adapter and carries hooks in its settings; and the attach that
// a `claude` command line asks for, which AttachOptions builds. It follows
// Claude's command line, files and settings format and changes when they do.
// It runs every command through the shell.Executor it is built with, or the
// one it is handed for a start, and knows nothing of which workstation that
// reaches.
package claude

import (
	"encoding/json"
	"fmt"
	"github.com/zerlok/hermod/internal/proxy"
	"github.com/zerlok/hermod/internal/session"
	"strings"

	"github.com/zerlok/hermod/internal/agent"
	"github.com/zerlok/hermod/internal/shell"
)

// Config is what Claude is built with.
type Config struct {
	// Exec runs the commands that ask Claude about its conversations and its
	// config directory, on the workstation this Agent answers for.
	Exec shell.Executor
	// ReadFile reads a file of the caller's that `--settings` or `--mcp-config`
	// names, whose contents the conversation is given in place of the path.
	ReadFile func(name string) ([]byte, error)
}

// Agent is Claude Code's contract.
type Agent struct {
	cfg Config
}

var (
	_ agent.Agent = Agent{}
	_ session.ACP = Agent{}
)

// Program is Claude Code's program name: the command a conversation runs, and
// the base name of an argv that is Claude's.
const Program = "claude"

// New is Claude as cfg builds it.
func New(cfg Config) Agent { return Agent{cfg: cfg} }

// isSessionID accepts a UUID in its canonical 8-4-4-4-12 hexadecimal form,
// the only form Claude stores a conversation under, and safe as a file name.
func isSessionID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !isHex(r) {
				return false
			}
		}
	}
	return true
}

func isHex(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

// running is one entry of `claude agents --json`.
type running struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Name      string `json:"name"`
	StartedAt int64  `json:"startedAt"` // milliseconds since the epoch
}

// readAgents reads `claude agents --json` by lower-cased conversation ID:
// Claude writes IDs in lower case, while a caller may give one in upper case.
func readAgents(out []byte) (map[string]running, error) {
	var list []running
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("claude agents --json: %w", err)
	}
	byID := make(map[string]running, len(list))
	for _, r := range list {
		byID[strings.ToLower(r.SessionID)] = r
	}
	return byID, nil
}

// acpVersion is the ACP protocol version claude-agent-acp speaks.
const acpVersion = 1

// acpCapabilities are the agent capabilities claude-agent-acp answers
// `initialize` with, of those ACP declares: images and embedded context in
// prompts, MCP servers over HTTP and SSE, and loading, listing, resuming and
// closing sessions. Its forking is left out: session/fork is no method of
// ACP's, and a chat client's connection carries only ACP's and the client's own.
const acpCapabilities = `{
  "loadSession": true,
  "promptCapabilities": {"image": true, "embeddedContext": true},
  "mcpCapabilities": {"http": true, "sse": true},
  "sessionCapabilities": {"close": {}, "list": {}, "resume": {}}
}`

// Connect is claude-agent-acp's own answer to a connection start, so a client
// is answered before any adapter runs.
func (Agent) Connect() proxy.Handshake {
	h, err := proxy.NewHandshake(acpVersion, []byte(acpCapabilities))
	if err != nil {
		panic(fmt.Sprintf("claude: the declared ACP capabilities are invalid: %v", err))
	}
	return h
}
