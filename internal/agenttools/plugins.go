package agenttools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"baton/internal/backlog"
	"baton/internal/plugins"
)

// Plugins are the tools of the plugins the owner approved (T-114, plugins.Manager). Agents reach them only
// through this server: they never see a plugin's address or key.
type Plugins interface {
	// For lists the tools the agents of a project may use now.
	For(projectID string) ([]plugins.StoredTool, error)
	// Call runs one; it checks the owner's permission again, and still, when the plugin has started.
	Call(ctx context.Context, projectID, agentName string, args json.RawMessage, still func() bool) (string, error)
}

// MaxPluginCalls is how many plugin calls one run may make.
const MaxPluginCalls = 100

// maxPluginTools is how many plugin tools one run is offered: each costs context.
const maxPluginTools = 100

// noPluginTags keep a task away from plugins: what a plugin is sent leaves Baton.
var noPluginTags = []string{"security", "prod"}

// pluginsFor lists the plugin tools of a run: none for a work project, a report-only run, or an item that is
// not in the backlog or carries a tag of noPluginTags. Anything unreadable means none.
func (s *Server) pluginsFor(g Grant) []plugins.StoredTool {
	if s.Plugins == nil || !s.pluginsAllowed(g) {
		return nil
	}
	ts, err := s.Plugins.For(g.ProjectID)
	if err != nil {
		s.log().Warn("agent tools: plugins", "run", g.RunID, "err", err)
		return nil
	}
	return ts[:min(len(ts), maxPluginTools)]
}

func (s *Server) pluginsAllowed(g Grant) bool {
	if g.ReportOnly {
		return false
	}
	p, err := s.project(&grant{Grant: g})
	if err != nil || s.Policy.Hidden(p.Profile, p.Name) {
		return false
	}
	var item string
	if err := s.DB.QueryRow(`SELECT item_id FROM runs WHERE id = ? AND project_id = ?`, g.RunID, g.ProjectID).Scan(&item); err != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md"))
	if err != nil {
		return false
	}
	doc, _ := backlog.Parse(b)
	it := doc.Find(item)
	return it != nil && !slices.ContainsFunc(it.Tags, func(t string) bool { return slices.Contains(noPluginTags, t) })
}

// addPlugins registers the run's plugin tools.
func (s *Server) addPlugins(srv *mcp.Server, g *grant) {
	for _, t := range g.plugins {
		name := t.AgentName
		about := "[Plugin the owner connected; what you send leaves Baton] "
		if t.IsSkill() {
			about = "[Guide the owner approved; read it when it fits the task] "
		}
		srv.AddTool(&mcp.Tool{Name: name, Description: about + t.Description, InputSchema: json.RawMessage(t.Schema),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: t.ReadOnly}},
			func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				res, _, _ := text(s.pluginCall(ctx, g, name, r.Params.Arguments))
				return res, nil
			})
	}
}

func (s *Server) pluginCall(ctx context.Context, g *grant, name string, args json.RawMessage) (string, error) {
	if !g.pluginCall() {
		s.refused(g, name, "rate limit", "")
		return "", fmt.Errorf("this run may call plugin tools at most %d times", MaxPluginCalls)
	}
	if !s.pluginsAllowed(g.Grant) {
		s.refused(g, name, "not allowed", "")
		return "", plugins.ErrNotAllowed
	}
	out, err := s.Plugins.Call(ctx, g.ProjectID, name, args, func() bool { return s.pluginsAllowed(g.Grant) })
	switch {
	case errors.Is(err, plugins.ErrNotAllowed):
		s.refused(g, name, "not allowed", "")
	case err != nil:
		s.audit(g, name, "plugin call failed")
	default:
		s.audit(g, name, "plugin call")
	}
	return out, err
}
