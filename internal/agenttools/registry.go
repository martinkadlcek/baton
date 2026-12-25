// Package agenttools gives agent runs in the server role a small, project-bound MCP server (T-74):
// read-only brain search and read, and filing held follow-up tasks and decisions into the run's own
// project. Each run gets its own bearer token for as long as it runs; nothing else is reachable with
// it.
package agenttools

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"

	"baton/internal/plugins"
)

// Tool names.
const (
	ToolBrainSearch     = "brain_search"
	ToolBrainRead       = "brain_read"
	ToolBacklogAdd      = "backlog_add"
	ToolDecisionPropose = "decision_propose"
)

// Limits per run.
const (
	MaxAdds      = 5
	MaxDecisions = 2
	// maxRefusals refused calls of a run are audited one by one; then one line says the rest are not.
	maxRefusals = 20
	// maxReadAudits successful brain calls of a run are audited one by one; then one line says the rest
	// are not.
	maxReadAudits = 200
)

// Names are the tools a run gets: a report-only run (routines, investigations) only reads the brain;
// a run on a provider profile (DeepSeek, OpenRouter) gets no brain tools and only files.
func Names(reportOnly, noBrain bool) []string {
	var out []string
	if !noBrain {
		out = append(out, ToolBrainSearch, ToolBrainRead)
	}
	if !reportOnly {
		out = append(out, ToolBacklogAdd, ToolDecisionPropose)
	}
	return out
}

// Grant is what one run may do.
type Grant struct {
	RunID, ProjectID string
	// Profile is the project's profile: a note that mentions the work employer is invisible to any
	// project that is not a work project.
	Profile    string
	ReportOnly bool
	// NoBrain: no brain tools (a run on a provider profile such as DeepSeek or OpenRouter).
	NoBrain bool
}

// grant is a live grant with its counters.
type grant struct {
	Grant
	// plugins are the plugin tools the run was offered at its start.
	plugins                                       []plugins.StoredTool
	mu                                            sync.Mutex
	adds, decisions, refusals, reads, pluginCalls int
}

// pluginCall books one call of a plugin tool; false when the run has used its share.
func (g *grant) pluginCall() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pluginCalls++
	return g.pluginCalls <= MaxPluginCalls
}

// read counts one successful brain call and returns how many this run has made.
func (g *grant) read() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reads++
	return g.reads
}

// refusal counts one refused call and returns how many this run has had.
func (g *grant) refusal() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refusals++
	return g.refusals
}

// take books one use of a counted tool; false when the run has used its share.
func (g *grant) take(tool string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch tool {
	case ToolBacklogAdd:
		if g.adds >= MaxAdds {
			return false
		}
		g.adds++
	case ToolDecisionPropose:
		if g.decisions >= MaxDecisions {
			return false
		}
		g.decisions++
	}
	return true
}

// giveBack returns a use that did not happen (the write failed).
func (g *grant) giveBack(tool string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch tool {
	case ToolBacklogAdd:
		g.adds--
	case ToolDecisionPropose:
		g.decisions--
	}
}

// Registry holds the live grants by the SHA-256 of their token, in memory only: a restart ends them.
type Registry struct {
	mu     sync.Mutex
	grants map[[32]byte]*grant
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{grants: map[[32]byte]*grant{}} }

// grant issues a fresh token for g; release ends it (idempotent).
func (r *Registry) grant(g Grant, offered []plugins.StoredTool) (token string, release func(), err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", nil, fmt.Errorf("agent tools: token: %w", err)
	}
	token = hex.EncodeToString(raw[:])
	key := sha256.Sum256([]byte(token))
	r.mu.Lock()
	r.grants[key] = &grant{Grant: g, plugins: offered}
	r.mu.Unlock()
	var once sync.Once
	return token, func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.grants, key)
			r.mu.Unlock()
		})
	}, nil
}

// lookup finds the live grant of a token.
func (r *Registry) lookup(token string) (*grant, bool) {
	if len(token) != 64 {
		return nil, false
	}
	key := sha256.Sum256([]byte(token))
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.grants[key]
	return g, ok
}
