// Package web serves baton's HTTP API and the embedded UI on 127.0.0.1.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/dispatch"
	"baton/internal/knowledge"
	"baton/internal/orchestrator"
	"baton/internal/plugins"
	"baton/internal/projects"
	"baton/internal/reviewqueue"
	"baton/internal/routines"
	"baton/internal/satellite"
	"baton/internal/state"
	"baton/internal/usage"
)

//go:embed all:dist
var dist embed.FS

// Server holds the API's dependencies.
type Server struct {
	DB     *state.DB
	Cfg    config.Config
	Vault  brain.Vault
	Prices usage.Prices
	// OnDecide runs after a decision is answered (brain append).
	OnDecide func(projects.Project, backlog.Item, string) error
	// BeforeDecide builds the hook that runs before a decision is written
	// (retro apply, see retro.DecideHook). diffSHA256 is the diff_sha256 the
	// decide request carried ("" when none): the hook must refuse when the
	// diff file no longer has that hash. A hook error leaves the decision open.
	BeforeDecide func(diffSHA256 string) func(projects.Project, backlog.Item, string) error
	// Port is the port the server listens on (0: Cfg.Port). Writes are only
	// accepted from this origin and from the Vite dev server (DevPort).
	Port int
	// AuditStore is the audit proposal store; nil disables proposals.
	Audit AuditStore
	Now   func() time.Time
	Log   *slog.Logger

	// Stage 2.
	// Dispatcher starts manual runs (POST /api/runs); nil refuses them.
	Dispatcher *dispatch.Dispatcher
	// RunCtx bounds runs started from the API (the serve lifetime, not the
	// request); nil = context.Background().
	RunCtx context.Context
	// Started and Version describe this server process (GET /api/system).
	Started time.Time
	Version string
	// Runtime holds the serve loops' last scan and ingest; nil reports none.
	Runtime *Runtime
	// ClaudeSettings is Claude Code's settings.json checked for baton's
	// hooks; "" = ~/.claude/settings.json.
	ClaudeSettings string

	// Stage 3 extension points (server role).
	// Routes register extra handlers on the mux before the /api/ catch-all,
	// so an unknown /api/x stays 404.
	Routes []func(*http.ServeMux)
	// Wrap wraps the guarded handler from the outside (the auth middleware);
	// it runs before guard. nil = none.
	Wrap func(http.Handler) http.Handler
	// PublicOrigin is an extra origin (https://host) accepted for writes in
	// the server role, besides https://Cfg.Server.PublicHost. "" = none.
	PublicOrigin string
	// EgressStats reports the agent egress proxy for the dispatcher status (server role, egress on); nil = off.
	EgressStats func() map[string]any
	// ReviewSync and ReviewPush become review.Deps.Sync and .Push for Merge
	// (server role: sync main with Forgejo first, push it after the merge
	// commit). nil = local behaviour.
	ReviewSync func(ctx context.Context, p projects.Project) error
	ReviewPush func(ctx context.Context, p projects.Project, branch string) error
	// ReviewPreflight becomes review.Deps.Preflight: Merge asks it before merging whether the base
	// branch is still on Forgejo.
	ReviewPreflight func(ctx context.Context, p projects.Project, branch string) error
	// Connectors is the connector registry (server role): /api/system shows
	// Syncthing's status and the Setup view the connector cards (/healthz
	// shows none of it: it is unauthenticated). nil = none.
	Connectors *connectors.Registry
	// TelegramUser is the user recorded with the Telegram chat (0 = none).
	TelegramUser func() int64
	// Identity names the owner for audit events in the server role: his
	// verified browser identity (false without one). nil there refuses
	// settings writes.
	Identity func(r *http.Request) (who string, ok bool)
	// Sat creates satellite commands for actions on Mac-homed projects
	// (server role); nil refuses them.
	Sat *satellite.Server
	// Alert tells the owner out of band (Telegram) about a security-relevant
	// request, whatever the notification toggle says (server role; nil = none).
	Alert func(title, body string) error
	// Passkey reports that the request's browser session signed in with a passkey (never TOTP or
	// a recovery code), server role. Giving agents authority to run on the VM (allowing a
	// project's agents, the Telegram autostart switch, routines) needs it; nil refuses.
	Passkey func(*http.Request) bool
	// Plugins are the installed plugins (server role with agent tools, T-114; nil = none).
	Plugins *plugins.Manager
	// PasskeyFresh reports that the request's session also has a passkey assertion from the last 5
	// minutes (step-up). The autopilot switches need it on top of Passkey; nil refuses.
	PasskeyFresh func(*http.Request) bool
	// AutopilotRevert reverts the auto-merge with that review id (autopilot.Service.Revert); nil
	// refuses.
	AutopilotRevert func(ctx context.Context, reviewID int64, who string) error
	// Auth reports the server login's state for the Setup checklist
	// (server role); nil = unknown.
	Auth func() (AuthState, error)
	// EnginesReady names the enabled engines that can run now (the Models
	// view's readiness) for the Setup checklist; nil = unknown.
	EnginesReady func(ctx context.Context) []string
	// Mover moves a project's home to the server from the Mac's UI
	// (satellite role); nil = the CLI only.
	Mover *satellite.Mover
	// Protection re-reads the default-branch protection of moved repos from
	// Forgejo (server role); nil = the Setup step cannot recheck.
	Protection satellite.ProtectionChecker

	// Adopter adopts an existing Forgejo repo on the server (server role,
	// POST /api/projects/adopt); nil = `baton home adopt` only.
	Adopter RepoAdopter

	// LogSecrets are the stored secrets masked in a run's log (GET /api/runs/{run}/log), besides what
	// looks like a credential; nil = none known (local and satellite roles). On an error no log is shown.
	LogSecrets func() ([]string, error)

	// Ask is the one chat (server role); nil = no Ask routes.
	Ask *orchestrator.Service
	// CanRemind reports that some channel can deliver a reminder (T-79); nil = yes.
	CanRemind func() bool

	// Routines are the scheduled jobs (T-45); nil = no routine routes. Routines are created,
	// changed, paused and deleted only from a session Passkey (above) accepts.
	Routines *routines.Service

	graph     *knowledge.GraphCache // the knowledge map's cache, see graphCache
	graphOnce sync.Once

	probe        runnerProbe
	protectionMu sync.Mutex         // one protection recheck at a time
	queueCaches  reviewqueue.Caches // the review queue's answers about immutable commits (T-73)
}

// AuditStore is the part of internal/audit the API uses.
type AuditStore interface {
	ListOpen(projectID string) ([]Proposal, error)
	Accept(id int64) (string, error)
	Dismiss(id int64) error
}

// Proposal is an open audit proposal as the API needs it.
type Proposal struct {
	ID        int64
	ProjectID string
	Check     string
	Kind      byte
	Title     string
	Body      string
	Priority  int
	Created   time.Time
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) deps() actions.Deps {
	return actions.Deps{DB: s.DB, OnDecide: s.OnDecide, Now: s.Now}
}

// Handler returns the full HTTP handler (API + UI).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/overview", s.overview)
	mux.HandleFunc("GET /api/needs-you", s.needsYou)
	mux.HandleFunc("POST /api/decisions/{project}/{id}", s.decide)
	mux.HandleFunc("GET /api/backlog", s.backlogList)
	mux.HandleFunc("POST /api/items", s.addItem)
	mux.HandleFunc("POST /api/items/{project}/{id}/move", s.moveItem)
	mux.HandleFunc("POST /api/items/{project}/{id}/comments", s.commentItem)
	mux.HandleFunc("POST /api/proposals/{id}/{action}", s.proposalAction)
	mux.HandleFunc("POST /api/items/{project}/{id}/start-at", s.startAt)
	mux.HandleFunc("GET /api/reminders", s.reminders)
	mux.HandleFunc("POST /api/reminders", s.addReminder)
	mux.HandleFunc("POST /api/reminders/{id}/cancel", s.cancelReminder)
	mux.HandleFunc("GET /api/projects", s.projectList)
	mux.HandleFunc("GET /api/projects/{id}", s.projectDetail)
	mux.HandleFunc("POST /api/projects/dispatch-hold", s.dispatchHoldBulk)
	mux.HandleFunc("POST /api/projects/adopt", s.adoptProject)
	mux.HandleFunc("GET /api/projects/pending-moves", s.pendingMoves)
	mux.HandleFunc("POST /api/projects/pending-moves/cancel", s.cancelPendingMove)
	mux.HandleFunc("POST /api/projects/{id}/dispatch-hold", s.dispatchHold)
	mux.HandleFunc("POST /api/projects/{id}/agent-web", s.projectAgentWeb)
	mux.HandleFunc("POST /api/projects/{id}/home/preview", s.homePreview)
	mux.HandleFunc("POST /api/projects/{id}/home/move", s.homeMove)
	mux.HandleFunc("POST /api/projects/{id}/home/upload", s.homeUpload)
	mux.HandleFunc("GET /api/projects/{id}/home/commands/{cid}", s.macHomeCommand)
	mux.HandleFunc("POST /api/projects/{id}/{action}", s.projectAction)
	mux.HandleFunc("GET /api/cost", s.cost)
	mux.HandleFunc("GET /api/metrics", s.metrics)
	mux.HandleFunc("GET /api/sessions/top", s.topSessions)
	mux.HandleFunc("GET /api/timeline", s.timeline)
	mux.HandleFunc("GET /api/activity", s.activity)
	mux.HandleFunc("GET /api/knowledge", s.knowledge)
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/agents", s.agentsList)
	mux.HandleFunc("GET /api/system", s.system)
	mux.HandleFunc("GET /api/dispatch", s.dispatchStatus)
	mux.HandleFunc("POST /api/dispatch/breaker/reset", s.breakerReset)
	mux.HandleFunc("POST /api/dispatch/{action}", s.dispatchAction)
	mux.HandleFunc("GET /api/runs", s.runHistory)
	mux.HandleFunc("GET /api/runs/{run}/log", s.runLog)
	mux.HandleFunc("POST /api/runs/{project}/{id}", s.runNow)
	mux.HandleFunc("POST /api/runs/{project}/{id}/retry", s.retryRun)
	mux.HandleFunc("GET /api/reviews/{project}/{id}", s.reviewDetail)
	mux.HandleFunc("POST /api/reviews/{project}/{id}/{action}", s.reviewAction)
	mux.HandleFunc("GET /api/brain", s.brainView)
	mux.HandleFunc("GET /api/brain/graph", s.brainGraph)
	mux.HandleFunc("GET /api/brain/note", s.brainNote)
	mux.HandleFunc("GET /api/settings/spending", s.spendingGet)
	mux.HandleFunc("PUT /api/settings/spending", s.spendingPut)
	mux.HandleFunc("DELETE /api/settings/spending", s.spendingPut)
	mux.HandleFunc("GET /api/plan-limits", s.planLimits)
	mux.HandleFunc("GET /api/setup", s.setup)
	mux.HandleFunc("POST /api/setup/protection/check", s.setupProtectionCheck)
	mux.HandleFunc("POST /api/plan-limits/clear", s.planLimitClear)
	mux.HandleFunc("POST /api/devices/{id}/dispatch/{action}", s.macDispatch)
	if s.Cfg.Role == config.RoleServer || s.Cfg.Role == config.RoleSatellite {
		mux.HandleFunc("GET "+HealthPath, s.healthz)
	}
	if s.Cfg.Role == config.RoleServer && s.Ask != nil {
		s.registerAsk(mux)
		s.registerTelegram(mux)
	}
	if s.Routines != nil {
		s.registerRoutines(mux)
	}
	if s.Cfg.Role == config.RoleServer {
		s.registerAutopilot(mux)
		if s.Plugins != nil {
			s.registerPlugins(mux)
		}
	}
	s.registerReviewQueue(mux)
	for _, reg := range s.Routes {
		reg(mux)
	}
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeErr(w, http.StatusNotFound, errors.New("unknown API route"))
	})
	mux.Handle("/", spa())
	h := s.guard(mux)
	if s.Wrap != nil {
		h = s.Wrap(h)
	}
	// Outermost: also the answers of the Access and session layers carry the headers, and a
	// panic anywhere below becomes a reported 500.
	return recoverHandlers(headers(h))
}

// DevPort is the Vite dev server, whose proxy forwards the UI's writes.
const DevPort = 7421

// guard only allows loopback hosts and same-origin JSON writes: a write must
// come from the server's own origin (or the Vite dev server), or carry
// neither Origin nor Sec-Fetch-Site (curl and other non-browser clients).
func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w.Header())
		next.ServeHTTP(w, r)
	})
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) && !s.publicHost(r.Host) {
			writeErr(w, http.StatusForbidden, errors.New("baton only answers on 127.0.0.1"))
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			switch o := r.Header.Get("Origin"); {
			case o != "" && !s.ownOrigin(o):
				writeErr(w, http.StatusForbidden, errors.New("cross-origin write refused"))
				return
			case o == "" && r.Header.Get("Sec-Fetch-Site") != "":
				writeErr(w, http.StatusForbidden, errors.New("browser write without Origin refused"))
				return
			}
			if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
				writeErr(w, http.StatusUnsupportedMediaType, errors.New("writes need Content-Type: application/json"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// publicHost reports whether hostport is the server role's public host
// (Cloudflare forwards it unchanged). Always false in the local role.
func (s *Server) publicHost(hostport string) bool {
	if s.Cfg.Role != config.RoleServer || s.Cfg.Server.PublicHost == "" {
		return false
	}
	return strings.EqualFold(hostport, s.Cfg.Server.PublicHost)
}

// ownOrigin reports whether o is http://127.0.0.1 or http://localhost on the
// server's port or DevPort; in the server role also https://PublicHost (and
// PublicOrigin when set).
func (s *Server) ownOrigin(o string) bool {
	if s.Cfg.Role == config.RoleServer {
		if s.Cfg.Server.PublicHost != "" && strings.EqualFold(o, "https://"+s.Cfg.Server.PublicHost) {
			return true
		}
		if s.PublicOrigin != "" && o == s.PublicOrigin {
			return true
		}
	}
	port := s.Port
	if port == 0 {
		port = s.Cfg.Port
	}
	for _, p := range []int{port, DevPort} {
		for _, h := range []string{"127.0.0.1", "localhost"} {
			if o == "http://"+net.JoinHostPort(h, strconv.Itoa(p)) {
				return true
			}
		}
	}
	return false
}

func loopbackHost(hostport string) bool {
	h := hostport
	if hh, _, err := net.SplitHostPort(hostport); err == nil {
		h = hh
	}
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}

func spa() http.Handler {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err)
	}
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p != "" {
			if _, err := fs.Stat(sub, p); err == nil {
				files.ServeHTTP(w, r)
				return
			}
		}
		b, err := fs.ReadFile(sub, "index.html")
		if err != nil {
			http.Error(w, "UI not built: run `make ui` and rebuild baton", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	writeJSONBody(w, v)
}

func writeJSONBody(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }

func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid JSON body")
	}
	return nil
}

func errCode(err error) int {
	switch {
	case errors.Is(err, backlog.ErrConflict), errors.Is(err, satellite.ErrHomedOnServer):
		return http.StatusConflict
	case errors.Is(err, projects.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, actions.ErrAgentCannotDecide), errors.Is(err, errUntracked):
		return http.StatusForbidden
	case errors.Is(err, actions.ErrNotDecided):
		return http.StatusUnprocessableEntity
	}
	return http.StatusBadRequest
}

func rfc(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
