package acp

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/zerlok/hermod/internal/core/application/proxy"
	"github.com/zerlok/hermod/internal/core/foundation/serder"
)

// jsonOf is v as JSON.
func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := serder.MarshalJSON(v)
	if err != nil {
		t.Fatalf("encode %T: %v", v, err)
	}
	return string(b)
}

// TestConnTraces checks that at the debug level the connection logs every
// message it reads and writes, with its method, ID and chat, every
// credential it carries masked, and that above it the connection logs none.
func TestConnTraces(t *testing.T) {
	const credential = "s3cret-value"
	newSession := `{"jsonrpc":"2.0","id":3,"method":"session/new","params":{"cwd":"/p","mcpServers":[` +
		`{"name":"tool","command":"/bin/tool","args":[],"env":[{"name":"API_KEY","value":"` + credential + `"}]},` +
		`{"type":"http","name":"web","url":"https://mcp.example","headers":[{"name":"Authorization","value":"` + credential + `"}]}]}}`
	cases := []struct {
		name    string
		level   slog.Level
		line    string
		answer  *proxy.Outbound // put on Out under the request's token, when set
		want    []string
		wantNot []string
	}{
		{
			name: "a request read, its credentials masked", level: slog.LevelDebug, line: newSession,
			want:    []string{"acp: received", "peer=client", "method=session/new", "id=3", "API_KEY", "Authorization", "secret.Token(redacted)"},
			wantNot: []string{credential},
		},
		{
			name: "the answer that opens a chat names it", level: slog.LevelDebug, line: newSession,
			answer: &proxy.Outbound{Message: read(t, "session/new", true, `{"sessionId":"c7"}`)},
			want:   []string{"acp: sent", "method=session/new", "id=3", "chat=c7"},
		},
		{
			name: "a notification read names its chat", level: slog.LevelDebug,
			line: `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s1"}}`,
			want: []string{"acp: received", "method=session/cancel", "chat=s1"},
		},
		{
			name: "an answer names the chat of its request", level: slog.LevelDebug,
			line:   `{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"s1","prompt":[]}}`,
			answer: &proxy.Outbound{Err: &Error{Code: -32000, Message: "auth"}},
			want:   []string{"acp: sent", "method=session/prompt", "chat=s1", "-32000"},
		},
		{
			name: "nothing traced above the debug level", level: slog.LevelInfo, line: newSession,
			answer:  &proxy.Outbound{Message: read(t, "session/new", true, `{"sessionId":"c7"}`)},
			wantNot: []string{"acp: received", "acp: sent", credential},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := dialAt(t, Client, tc.level)
			e.send(t, tc.line)
			in := e.inbound(t)
			if tc.answer != nil {
				answer := *tc.answer
				answer.Answers = in.Request
				e.put(answer)
				e.next(t)
			}
			for _, want := range tc.want {
				if !strings.Contains(e.log.String(), want) {
					t.Errorf("logged %q, want it to hold %q", e.log.String(), want)
				}
			}
			for _, not := range tc.wantNot {
				if strings.Contains(e.log.String(), not) {
					t.Errorf("logged %q, want it without %q", e.log.String(), not)
				}
			}
		})
	}
}

// TestMasked checks that a message shown in a log masks every value tagged
// secret, and that the message it was copied from keeps its own.
func TestMasked(t *testing.T) {
	cases := []struct {
		name string
		v    any
		want any
	}{
		{"an environment variable",
			EnvVariable{Name: "K", Value: "v"},
			EnvVariable{Name: "K", Value: "secret.Token(redacted)"}},
		{"a header in a server",
			MCPServer{HTTP: &MCPServerHTTP{Name: "w", URL: "https://x", Headers: []HTTPHeader{{Name: "A", Value: "v"}}}},
			MCPServer{HTTP: &MCPServerHTTP{Name: "w", URL: "https://x", Headers: []HTTPHeader{{Name: "A", Value: "secret.Token(redacted)"}}}}},
		{"a map of variables",
			AuthMethodTerminal{ID: "t", Name: "n", Env: map[string]string{"K": "v"}},
			AuthMethodTerminal{ID: "t", Name: "n", Env: map[string]string{"K": "secret.Token(redacted)"}}},
		{"an empty value",
			EnvVariable{Name: "K"},
			EnvVariable{Name: "K", Value: "secret.Token(none)"}},
		{"nothing", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := jsonOf(t, tc.v)
			got := masked(tc.v)
			if jsonOf(t, got) != jsonOf(t, tc.want) {
				t.Errorf("masked = %s, want %s", jsonOf(t, got), jsonOf(t, tc.want))
			}
			if after := jsonOf(t, tc.v); after != before {
				t.Errorf("the original became %s, want %s", after, before)
			}
		})
	}
}
