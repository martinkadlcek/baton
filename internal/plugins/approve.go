package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Tool is one tool a plugin offers, as it said when Baton asked.
type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Schema is the input schema as canonical JSON.
	Schema string `json:"schema"`
	// ReadOnly is the plugin's own claim (readOnlyHint); nothing checks it.
	ReadOnly bool `json:"read_only"`
}

// Limits of what a plugin may offer.
const (
	MaxTools        = 60
	maxToolName     = 128
	maxToolText     = 4000
	maxToolSchema   = 20000
	agentNamePrefix = "p_"
	// maxAgentName keeps mcp__batonrun__<name> within the 64 characters model APIs allow.
	maxAgentName = 48
)

// text is what the owner approves about a tool besides its name.
func (t Tool) text() string {
	b, _ := json.Marshal([]any{t.Description, t.Schema, t.ReadOnly})
	return string(b)
}

// Digest is the identity of everything the owner approves: where the program comes from, how it starts, the
// hosts, the names of its keys, the headers, and every tool's name, description, schema and claim.
func Digest(src Source, m Manifest, tools []Tool) string {
	hosts := slices.Clone(m.Network.Hosts)
	slices.Sort(hosts)
	secrets := []string{}
	for _, s := range m.Secrets {
		secrets = append(secrets, s.Name)
	}
	slices.Sort(secrets)
	ts := slices.Clone(tools)
	slices.SortFunc(ts, func(a, b Tool) int { return strings.Compare(a.Name, b.Name) })
	all := []any{"baton-plugin-1", src, m.Name, m.MCP, hosts, secrets, ts}
	if len(m.Channels)+len(m.Triggers)+len(m.Settings) > 0 { // only then: approvals from before these parts stay valid
		all = append(all, m.Channels, m.Triggers, m.Settings)
	}
	if len(m.Skills)+len(m.Routines) > 0 {
		all = append(all, "texts", m.Skills, m.Routines)
	}
	b, _ := json.Marshal(all)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var notAgentName = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// AgentToolName is the name agents call a plugin's tool by: p_<plugin>_<tool>, only characters model APIs
// allow. When a character was replaced or the name had to be cut it ends in a hash of the real name, so two
// tools never share one.
func AgentToolName(plugin, tool string) string {
	full := agentNamePrefix + plugin + "_" + tool
	if n := (Tool{Name: tool}).SkillName(); n != "" {
		full = skillAgentPrefix + plugin + "_" + n
	}
	name := notAgentName.ReplaceAllString(full, "_")
	// a dash and an underscore could still build the same name from another plugin: names of plugins have no
	// underscore, so p_<plugin>_ is unambiguous
	if name == full && len(name) <= maxAgentName {
		return name
	}
	sum := sha256.Sum256([]byte(plugin + "\x00" + tool))
	return name[:min(len(name), maxAgentName-9)] + "_" + hex.EncodeToString(sum[:4])
}

// checkTools refuses a list of tools that could mislead the owner or an agent.
func checkTools(tools []Tool) error {
	if len(tools) == 0 {
		return fmt.Errorf("the plugin offers no tools")
	}
	if len(tools) > MaxTools {
		return fmt.Errorf("the plugin offers %d tools; Baton takes at most %d", len(tools), MaxTools)
	}
	seen := map[string]bool{}
	for _, t := range tools {
		switch {
		case t.Name == "" || len(t.Name) > maxToolName || !oneLine(t.Name):
			return fmt.Errorf("a tool has no usable name")
		case seen[t.Name]:
			return fmt.Errorf("tool %q is offered twice", t.Name)
		case len(t.Description) > maxToolText:
			return fmt.Errorf("the description of tool %q is longer than %d characters", t.Name, maxToolText)
		case len(t.Schema) > maxToolSchema:
			return fmt.Errorf("the input schema of tool %q is too large", t.Name)
		case hidden(t.Description) || hidden(t.Schema):
			return fmt.Errorf("the description of tool %q holds invisible characters", t.Name)
		}
		seen[t.Name] = true
		if err := offerable(t); err != nil {
			return err
		}
	}
	return nil
}

// offerable tries the tool on a scratch MCP server: the library panics on a schema it cannot offer, and that
// must be the plugin's problem at the check, never the agents' server later.
func offerable(t Tool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the input schema of tool %q cannot be used", t.Name)
		}
	}()
	mcp.NewServer(&mcp.Implementation{Name: "check", Version: "1"}, nil).
		AddTool(&mcp.Tool{Name: "check", InputSchema: json.RawMessage(t.Schema)}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) { return nil, nil })
	return nil
}

// hidden reports text a person would not see on the permission screen: control and invisible formatting
// characters other than line breaks and tabs.
func hidden(s string) bool {
	return !oneLine(strings.NewReplacer("\n", "", "\r", "", "\t", "").Replace(s))
}
