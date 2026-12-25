package runner

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"

	"baton/internal/dispatch"
	"baton/internal/engines"
)

// agentToolNames are the tools Baton's per-run MCP server may offer (internal/agenttools); the write
// tools never go to a report-only run.
var (
	agentReadTools  = []string{"brain_search", "brain_read"}
	agentWriteTools = []string{"backlog_add", "decision_propose"}
)

// pluginToolRe is the shape of a plugin tool's name (plugins.AgentToolName); maxPluginTools bounds a run's.
var pluginToolRe = regexp.MustCompile(`^p_[a-zA-Z0-9_-]{1,46}$`)

const maxPluginTools = 100

var agentToolsTokenRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// validateAgentTools checks a request's grant of Baton's agent tools (T-74): a loopback http endpoint
// at /mcp with a port, a token of the shape Baton issues, known tool names (the write tools only for
// a run that is not report-only, the brain tools only for a run without a provider profile such as
// DeepSeek or OpenRouter), and only for a Claude or Codex run that has tools.
func validateAgentTools(r dispatch.RemoteRequest) error {
	if r.AgentToolsURL == "" && r.AgentToolsToken == "" && len(r.AgentTools) == 0 {
		return nil
	}
	if r.Tool != engines.Claude && r.Tool != engines.Codex {
		return errors.New("agent tools go only to claude and codex runs")
	}
	if r.NoTools {
		return errors.New("agent tools for a run without tools")
	}
	u, err := url.Parse(r.AgentToolsURL)
	if err != nil || u.Scheme != "http" {
		return errors.New("agent tools url: want http://<loopback>:<port>/mcp")
	}
	ip := net.ParseIP(u.Hostname())
	if u.User != nil || ip == nil || !ip.IsLoopback() {
		return errors.New("agent tools url: loopback address only")
	}
	if u.Port() == "" {
		return errors.New("agent tools url: no port")
	}
	if u.Path != "/mcp" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("agent tools url: path must be /mcp")
	}
	if !agentToolsTokenRe.MatchString(r.AgentToolsToken) {
		return errors.New("agent tools token: not a Baton token")
	}
	if len(r.AgentTools) == 0 {
		return errors.New("no agent tools named")
	}
	plugins := 0
	for i, n := range r.AgentTools {
		switch {
		case slices.Contains(r.AgentTools[:i], n):
			return fmt.Errorf("agent tool %q named twice", n)
		case slices.Contains(agentReadTools, n):
			if r.Profile != "" {
				return fmt.Errorf("agent tool %q for a run on a provider profile (%s)", n, r.Profile)
			}
		case slices.Contains(agentWriteTools, n):
			if r.ReportOnly {
				return fmt.Errorf("agent tool %q in a report-only run", n)
			}
		case pluginToolRe.MatchString(n):
			if r.ReportOnly {
				return fmt.Errorf("plugin tool %q in a report-only run", n)
			}
			if plugins++; plugins > maxPluginTools {
				return errors.New("too many plugin tools")
			}
		default:
			return fmt.Errorf("unknown agent tool %q", n)
		}
	}
	return nil
}

// agentToolsSpec is the engine's view of the grant (nil = none).
func agentToolsSpec(r dispatch.RemoteRequest) *engines.AgentTools {
	if r.AgentToolsURL == "" {
		return nil
	}
	return &engines.AgentTools{URL: r.AgentToolsURL, Token: r.AgentToolsToken, Names: slices.Clone(r.AgentTools)}
}
