package agenttools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"baton/internal/brain"
	"baton/internal/events"
	"baton/internal/plugins"
	"baton/internal/projects"
	"baton/internal/restrict"
	"baton/internal/safego"
	"baton/internal/state"
)

// Path is the MCP endpoint; the listener answers nothing else.
const Path = "/mcp"

// EventKind is the audit event of every tool call.
const EventKind = "agent_tool"

// TagAgentProposed marks a task an agent filed during a run.
const TagAgentProposed = "agent-proposed"

// maxBody bounds a request body.
const maxBody = 1 << 20

// Server serves the agent tools. URL is the endpoint agents are given (http://<loopback addr>/mcp).
type Server struct {
	DB       *state.DB
	Vault    brain.Vault
	Registry *Registry
	// Policy says which notes only a work project's run may see (notes that mention a restricted term).
	Policy restrict.Policy
	URL    string
	// Plugins adds the tools of approved plugins (nil = none).
	Plugins Plugins
	Logger  *slog.Logger
	Now     func() time.Time

	idxMu sync.Mutex
	idx   *noteIndex
	// down is set when the listener failed: no more grants (runs go on without the tools).
	down atomic.Bool
}

func (s *Server) log() *slog.Logger {
	if s.Logger == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return s.Logger
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// GrantTools gives a run its token for the agent tools of its project (the dispatcher's
// AgentToolsGrantor). release must be called when the run is over.
//
// noBrain leaves the brain tools out, for a run on a provider profile (DeepSeek, OpenRouter): the tools
// do not hand the owner's notes to that provider and its prompt names no vault file, but the readable
// folders stay readable on disk for it. Codex (OpenAI) runs keep the brain tools. A grant with no tool left
// is refused, and the run goes ahead without tools.
//
// withPlugins offers the tools of the plugins the owner approved for the project (the runner must know them).
func (s *Server) GrantTools(runID, projectID string, reportOnly, noBrain, withPlugins bool) (url, token string, names []string, release func(), err error) {
	if s.URL == "" || s.down.Load() {
		return "", "", nil, nil, errors.New("agent tools: not listening")
	}
	p, err := projects.Get(s.DB, projectID)
	if err != nil {
		return "", "", nil, nil, fmt.Errorf("agent tools: project %s: %w", projectID, err)
	}
	names = Names(reportOnly, noBrain)
	g := Grant{RunID: runID, ProjectID: p.ID, Profile: p.Profile, ReportOnly: reportOnly, NoBrain: noBrain}
	var offered []plugins.StoredTool
	if withPlugins {
		offered = s.pluginsFor(g)
	}
	for _, t := range offered {
		names = append(names, t.AgentName)
	}
	if len(names) == 0 {
		return "", "", nil, nil, errors.New("agent tools: none for this run")
	}
	token, release, err = s.Registry.grant(g, offered)
	if err != nil {
		return "", "", nil, nil, err
	}
	return s.URL, token, names, release, nil
}

type grantKey struct{}

// Handler is the listener's whole HTTP surface: POST/GET/DELETE on Path with a live run's bearer
// token, nothing else. The MCP transport is stateless: every request carries the token.
func (s *Server) Handler() http.Handler {
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		g, _ := r.Context().Value(grantKey{}).(*grant)
		if g == nil {
			return nil
		}
		return s.mcpServer(g)
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, Logger: s.log()})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != Path {
			http.NotFound(w, r)
			return
		}
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		g, live := s.Registry.lookup(strings.TrimSpace(tok))
		if !ok || !live {
			w.Header().Set("WWW-Authenticate", `Bearer realm="baton-agent-tools"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), grantKey{}, g)))
	})
}

// Serve answers on ln until ctx ends. ln must be a loopback listener (the caller checks the address).
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 3 * time.Minute, // a plugin may take a minute to answer, and as long to start
		IdleTimeout:  120 * time.Second}
	safego.Go("agent tools shutdown", func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	})
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		s.down.Store(true)
		return err
	}
	s.down.Store(true)
	return nil
}

// audit records one call: run, tool and a reference (an item id, a path, a count), never a body.
func (s *Server) audit(g *grant, tool, ref string) {
	if err := events.Record(s.DB, EventKind, g.ProjectID, fmt.Sprintf("run %s: %s %s", g.RunID, tool, ref)); err != nil {
		s.log().Warn("agent tools: audit event", "err", err)
	}
	s.log().Info("agent tool", "run", g.RunID, "project", g.ProjectID, "tool", tool)
}

// auditRead records a successful brain call; a run's first maxReadAudits are recorded one by one, then
// one line says the rest are not (reads change nothing; the rows only show what a run looked at).
func (s *Server) auditRead(g *grant, tool, ref string) {
	switch n := g.read(); {
	case n == maxReadAudits+1:
		s.audit(g, tool, "further brain reads not recorded for this run")
	case n <= maxReadAudits:
		s.audit(g, tool, ref)
	}
}

// refused records a refused call: run, tool, the reason code (a fixed phrase, clipped) and, for a
// read, the path asked for (printable characters only, clipped); never note text and never what the
// agent wanted to file. A run's first maxRefusals refusals are recorded, then one line that says the
// rest are not.
func (s *Server) refused(g *grant, tool, code, path string) {
	switch n := g.refusal(); {
	case n == maxRefusals+1:
		s.audit(g, tool, "refused; further refusals suppressed for this run")
		return
	case n > maxRefusals:
		return
	}
	ref := "refused: " + clip(printable(code), 120)
	if path = printable(path); path != "" {
		ref += " (" + clip(path, 120) + ")"
	}
	s.audit(g, tool, ref)
}

// printable is s as one line of printable characters.
func printable(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)), " ")
}
