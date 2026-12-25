package runner

import (
	"strings"
	"testing"

	"baton/internal/dispatch"
	"baton/internal/engines"
)

// toolsToken has a real token's shape (64 hex characters) without looking like a secret.
var toolsToken = strings.Repeat("0d", 32)

func toolsReq() dispatch.RemoteRequest {
	return dispatch.RemoteRequest{Tool: engines.Claude, AgentToolsURL: "http://127.0.0.1:7423/mcp", AgentToolsToken: toolsToken,
		AgentTools: []string{"brain_search", "brain_read", "backlog_add", "decision_propose"}}
}

// TestValidateAgentTools: the runner accepts only a loopback MCP endpoint, a token of the right shape and
// known tool names, for a Claude or Codex run that has tools.
func TestValidateAgentTools(t *testing.T) {
	tests := []struct {
		name string
		mod  func(r *dispatch.RemoteRequest)
		want string
	}{
		{"none", func(r *dispatch.RemoteRequest) { *r = dispatch.RemoteRequest{Tool: engines.Claude} }, ""},
		{"claude", func(*dispatch.RemoteRequest) {}, ""},
		{"codex", func(r *dispatch.RemoteRequest) { r.Tool = engines.Codex }, ""},
		{"ipv6 loopback", func(r *dispatch.RemoteRequest) { r.AgentToolsURL = "http://[::1]:7423/mcp" }, ""},
		{"gemini", func(r *dispatch.RemoteRequest) {
			r.Tool, r.EngineEnv = engines.Gemini, []string{"GEMINI_API_KEY=" + testKey}
		}, "claude and codex"},
		{"no-tools run", func(r *dispatch.RemoteRequest) { r.NoTools, r.ReportOnly = true, true }, "without tools"},
		{"remote host", func(r *dispatch.RemoteRequest) { r.AgentToolsURL = "http://evil.example:7423/mcp" }, "loopback"},
		{"localhost name", func(r *dispatch.RemoteRequest) { r.AgentToolsURL = "http://localhost:7423/mcp" }, "loopback"},
		{"https", func(r *dispatch.RemoteRequest) { r.AgentToolsURL = "https://127.0.0.1:7423/mcp" }, "http://"},
		{"other path", func(r *dispatch.RemoteRequest) { r.AgentToolsURL = "http://127.0.0.1:7423/api" }, "/mcp"},
		{"user info", func(r *dispatch.RemoteRequest) { r.AgentToolsURL = "http://a:b@127.0.0.1:7423/mcp" }, "loopback"},
		{"no port", func(r *dispatch.RemoteRequest) { r.AgentToolsURL = "http://127.0.0.1/mcp" }, "port"},
		{"short token", func(r *dispatch.RemoteRequest) { r.AgentToolsToken = "abc" }, "token"},
		{"token with a newline", func(r *dispatch.RemoteRequest) { r.AgentToolsToken = toolsToken[:63] + "\n" }, "token"},
		{"url without token", func(r *dispatch.RemoteRequest) { r.AgentToolsToken = "" }, "token"},
		{"unknown tool", func(r *dispatch.RemoteRequest) { r.AgentTools = append(r.AgentTools, "backlog_update") }, "unknown agent tool"},
		{"plugin tool", func(r *dispatch.RemoteRequest) { r.AgentTools = append(r.AgentTools, "p_weather_today") }, ""},
		{"plugin tool with a comma", func(r *dispatch.RemoteRequest) { r.AgentTools = append(r.AgentTools, "p_a,Bash") }, "unknown agent tool"},
		{"plugin tool that is too long", func(r *dispatch.RemoteRequest) { r.AgentTools = append(r.AgentTools, "p_"+strings.Repeat("a", 47)) }, "unknown agent tool"},
		{"report run with a plugin tool", func(r *dispatch.RemoteRequest) { r.ReportOnly, r.AgentTools = true, []string{"p_weather_today"} }, "report-only"},
		{"no tools named", func(r *dispatch.RemoteRequest) { r.AgentTools = nil }, "no agent tools"},
		{"duplicate", func(r *dispatch.RemoteRequest) { r.AgentTools = []string{"brain_read", "brain_read"} }, "twice"},
		{"report run with a write tool", func(r *dispatch.RemoteRequest) { r.ReportOnly = true }, "report-only"},
		{"report run reads", func(r *dispatch.RemoteRequest) { r.ReportOnly, r.AgentTools = true, []string{"brain_read"} }, ""},
		{"brain on another provider", func(r *dispatch.RemoteRequest) {
			r.Profile, r.EngineEnv = engines.ProfileDeepSeek, []string{"ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic", "ANTHROPIC_AUTH_TOKEN=" + testKey}
		}, "provider profile"},
		{"filing on another provider", func(r *dispatch.RemoteRequest) {
			r.Profile, r.EngineEnv = engines.ProfileDeepSeek, []string{"ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic", "ANTHROPIC_AUTH_TOKEN=" + testKey}
			r.AgentTools = []string{"backlog_add", "decision_propose"}
		}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := toolsReq()
			tc.mod(&r)
			err := validateAgentTools(r)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestAgentToolsSpec: the engine gets the grant as engines.AgentTools; no grant, no field.
func TestAgentToolsSpec(t *testing.T) {
	got := agentToolsSpec(toolsReq())
	if got == nil || got.URL != "http://127.0.0.1:7423/mcp" || got.Token != toolsToken || len(got.Names) != 4 {
		t.Fatalf("spec = %+v", got)
	}
	if agentToolsSpec(dispatch.RemoteRequest{Tool: engines.Claude}) != nil {
		t.Fatal("a request without a grant got agent tools")
	}
}

// TestScrubAgentToolsToken: the token never comes back in a summary or an error.
func TestScrubAgentToolsToken(t *testing.T) {
	if got := scrubSecrets("token "+toolsToken+" leaked", toolsReq()); strings.Contains(got, toolsToken) {
		t.Fatalf("scrubbed = %q", got)
	}
}
