package claude

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/zerlok/hermod/internal/agent"
	"github.com/zerlok/hermod/internal/session"
)

const (
	uuid  = "0b7e5f3c-2a41-4c8e-9d6f-1e2a3b4c5d6e"
	upper = "0B7E5F3C-2A41-4C8E-9D6F-1E2A3B4C5D6E"
	fork  = "5d6e1e2a-3b4c-4c8e-9d6f-0b7e5f3c2a41"
)

// The attaches a `claude` command line asks for.
const (
	command      = "command"      // a long-running process, as `hermod attach` runs one
	runsOnce     = "once"         // a call that ends by itself: no worker, no relay
	conversation = "conversation" // a conversation's worker, with the transcripts' relay
)

func TestAttachOptions(t *testing.T) {
	cases := []struct {
		name       string
		argv       string // split on spaces; "" is an empty argv
		want       string
		wantID     string // "" when the call is no conversation
		noTerminal bool   // the caller is not on a terminal
		wantErr    error
	}{
		{"subcommand", "claude auth status", runsOnce, "", false, nil},
		{"mcp subcommand", "claude mcp list", runsOnce, "", false, nil},
		{"subcommand with a session flag", "claude agents --json --session-id " + uuid, runsOnce, "", false, nil},
		{"version", "claude --version", runsOnce, "", false, nil},
		{"short version", "claude -v", runsOnce, "", false, nil},
		{"help", "claude --help", runsOnce, "", false, nil},
		{"help with a session", "claude --session-id " + uuid + " -h", runsOnce, "", false, nil},
		{"settings read", "claude -p --input-format stream-json --output-format stream-json --verbose", runsOnce, "", false, nil},
		{"print long form", "claude --print hello", runsOnce, "", false, nil},
		{"print with a resume picker", "claude -p --resume", runsOnce, "", false, nil},
		{"print fork with no new session", "claude -p --resume " + uuid + " --fork-session", runsOnce, "", false, nil},
		{"by path", "/usr/local/bin/claude --version", runsOnce, "", false, nil},

		{"stream-json session", "claude --output-format stream-json --input-format stream-json --session-id=" + uuid, conversation, uuid, false, nil},
		{"stream-json resume", "claude --input-format=stream-json --resume=" + uuid, conversation, uuid, false, nil},
		{"print with a session", "claude -p --input-format stream-json --session-id " + uuid, conversation, uuid, false, nil},
		{"terminal resume", "claude --resume " + uuid + " --settings /tmp/s.json", conversation, uuid, false, nil},
		{"terminal new", "claude --session-id " + uuid + " --settings /tmp/s.json", conversation, uuid, false, nil},
		{"short resume", "claude -r " + uuid, conversation, uuid, false, nil},
		{"upper-case UUID", "claude --session-id " + upper, conversation, upper, false, nil},
		{"fork keyed by its new session", "claude --resume " + uuid + " --fork-session --session-id " + fork, conversation, fork, false, nil},
		{"fork with the new session first", "claude --session-id=" + fork + " --fork-session --resume=" + uuid, conversation, fork, false, nil},

		{"plain claude", "claude --model opus", command, "", false, nil},
		{"bare claude", "claude", command, "", false, nil},
		{"resume picker", "claude --resume", command, "", false, nil},
		{"resume search term", "claude --resume fix-login", command, "", false, nil},
		{"continue", "claude -c", command, "", false, nil},
		{"fork with no new session", "claude --resume " + uuid + " --fork-session", command, "", false, nil},
		{"malformed session id", "claude --session-id not-a-uuid", command, "", false, nil},
		{"session id missing value", "claude --session-id", command, "", false, nil},
		{"path traversal as an ID", "claude --session-id ../../../../../../../../../etc/passw", command, "", false, nil},
		{"subcommand word later is a prompt", "claude --model opus auth", command, "", false, nil},
		{"flags after -- are prompt text", "claude -- --version --session-id " + uuid, command, "", false, nil},
		{"session id consumes its value", "claude --session-id --version", command, "", false, nil},
		{"not claude", "htop -d 5", command, "", false, nil},
		{"claude-like name", "claude-code --version", command, "", false, nil},
		{"empty argv", "", command, "", false, nil},

		{"version without a terminal", "claude --version", runsOnce, "", true, nil},
		{"print without a terminal", "claude -p hello", runsOnce, "", true, nil},
		{"conversation without a terminal", "claude --session-id " + uuid, "", "", true, ErrNoTerminal},
		{"plain claude without a terminal", "claude --model opus", "", "", true, ErrNoTerminal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv := strings.Fields(tc.argv)
			opts, err := Agent{}.AttachOptions(argv, Agent{}, !tc.noTerminal)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("AttachOptions() error = %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			req := session.NewAttachRequest(opts...)
			got, id := command, ""
			switch {
			case req.Once:
				got = runsOnce
			case req.Conversation != nil:
				got, id = conversation, req.Conversation.ID
			}
			if got != tc.want || id != tc.wantID {
				t.Errorf("attach = %v, %q, want %v, %q", got, id, tc.want, tc.wantID)
			}
			if !slices.Equal(req.Args, argv) {
				t.Errorf("args = %q, want %q", req.Args, argv)
			}
			if wantPlaces := tc.want == conversation; (len(req.Places) == 1) != wantPlaces {
				t.Errorf("places = %d, want the transcripts' relay: %v", len(req.Places), wantPlaces)
			}
		})
	}
}

func TestConnect(t *testing.T) {
	cases := []struct {
		name    string
		version int
		object  string
		want    bool
	}{
		{"claude-agent-acp's answer", acpVersion, acpCapabilities, true},
		{"the same, spaced and ordered otherwise", 1, `{"sessionCapabilities":{"resume":{},"list":{},"close":{}},"mcpCapabilities":{"sse":true,"http":true},"promptCapabilities":{"embeddedContext":true,"image":true},"loadSession":true}`, true},
		{"another version", 2, acpCapabilities, false},
		{"no session loading", 1, `{"loadSession":false}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			other, err := agent.NewHandshake(tc.version, []byte(tc.object))
			if err != nil {
				t.Fatalf("NewHandshake() error: %v", err)
			}
			if got := (Agent{}).Connect().Equal(other); got != tc.want {
				t.Errorf("Connect().Equal() = %v, want %v", got, tc.want)
			}
		})
	}
}
