package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/plugins"
	"baton/internal/projects"
	"baton/internal/routines"
	"baton/internal/satellite"
)

// Routines (T-45): scheduled agent work. Reading the list and starting a run need the owner's browser
// identity (never a device token); creating, changing, pausing and deleting a routine, which is the
// authority for every run it will make, need a session signed in with a passkey in the server role
// (the Mac's own UI on 127.0.0.1 has no login, as everywhere else).
//
//	GET    /api/routines              the routines with their latest firings, and the projects to pick
//	GET    /api/routines/{id}/runs    the firings of one routine (?limit=, default 20), with result texts
//	POST   /api/routines              create (passkey)
//	PUT    /api/routines/{id}         edit (passkey)
//	POST   /api/routines/{id}/pause   {"paused": bool} (passkey)
//	DELETE /api/routines/{id}         delete (passkey)
//	POST   /api/routines/{id}/run     run now
func (s *Server) registerRoutines(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/routines", s.routinesList)
	mux.HandleFunc("GET /api/routines/{id}/runs", s.routineRuns)
	mux.HandleFunc("POST /api/routines", s.routineCreate)
	mux.HandleFunc("PUT /api/routines/{id}", s.routineUpdate)
	mux.HandleFunc("POST /api/routines/{id}/pause", s.routinePause)
	mux.HandleFunc("DELETE /api/routines/{id}", s.routineDelete)
	mux.HandleFunc("POST /api/routines/{id}/run", s.routineRun)
	mux.HandleFunc("GET /api/routines/spread", s.routineSpreadPreview)
	mux.HandleFunc("POST /api/routines/spread", s.routineSpreadApply)
}

// routineSpreadPreview shows which plan routines share a start time and where Spread would move
// them (T-72). Reading needs the owner's identity only.
func (s *Server) routineSpreadPreview(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.routineWho(w, r, false); !ok {
		return
	}
	pv, err := s.Routines.SpreadPreview()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if pv.Changes == nil {
		pv.Changes = []routines.SpreadChange{}
	}
	writeJSON(w, pv)
}

// routineSpreadApply moves exactly the previewed routines: body {"digest": "..."}. Like every routine
// change it needs a passkey session in the server role, and it alerts once.
func (s *Server) routineSpreadApply(w http.ResponseWriter, r *http.Request) {
	who, ok := s.routineWho(w, r, true)
	if !ok {
		return
	}
	var req struct {
		Digest string `json:"digest"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	n, err := s.Routines.SpreadApply(who, strings.TrimSpace(req.Digest))
	switch {
	case errors.Is(err, routines.ErrSpreadChanged):
		writeErr(w, http.StatusConflict, err)
		return
	case err != nil:
		writeErr(w, routineErrCode(err), err)
		return
	}
	if n > 0 {
		s.alertAsync("Routines re-timed", fmt.Sprintf("%d plan routine(s) moved to spread start times", n))
	}
	writeJSON(w, map[string]any{"moved": n})
}

// errNeedPasskeyRoutine refuses a routine change from a session that did not sign in with a passkey.
var errNeedPasskeyRoutine = errors.New("changing routines needs a session signed in with a passkey: sign out and sign in again with your passkey")

// routineWho returns the owner's identity, and for a change also checks the passkey session. It
// answers and returns false when the request is refused.
func (s *Server) routineWho(w http.ResponseWriter, r *http.Request, change bool) (string, bool) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return "", false
	}
	if change && s.Cfg.Role == config.RoleServer && (s.Passkey == nil || !s.Passkey(r)) {
		_ = events.Record(s.DB, "routine", "", fmt.Sprintf("%s %s refused for %s: the session is not signed in with a passkey", r.Method, r.URL.Path, who))
		writeErr(w, http.StatusForbidden, errNeedPasskeyRoutine)
		return "", false
	}
	return who, true
}

type routineRunJSON struct {
	ID      int64   `json:"id"`
	State   string  `json:"state"`
	Origin  string  `json:"origin"`
	Started *string `json:"started"`
	Ended   *string `json:"ended"`
	RunID   string  `json:"run_id,omitempty"`
	USD     float64 `json:"usd"`
	Reason  string  `json:"reason,omitempty"`
	Result  string  `json:"result,omitempty"`
	Filed   string  `json:"filed,omitempty"`
}

func toRoutineRunJSON(r routines.Run) routineRunJSON {
	return routineRunJSON{ID: r.ID, State: r.State, Origin: r.Origin, Started: rfc(r.Started), Ended: rfc(r.Ended), RunID: r.RunID,
		USD: r.USD, Reason: r.Reason, Result: r.Result, Filed: r.Filed}
}

type routineJSON struct {
	ID           int64             `json:"id"`
	Name         string            `json:"name"`
	Builtin      string            `json:"builtin,omitempty"`
	Kind         string            `json:"kind"`
	ProjectID    string            `json:"project_id,omitempty"`
	Project      string            `json:"project,omitempty"`
	Schedule     routines.Schedule `json:"schedule"`
	ScheduleText string            `json:"schedule_text"`
	Size         string            `json:"size"`
	Model        string            `json:"model,omitempty"`
	Instructions string            `json:"instructions,omitempty"`
	ReadyTarget  int               `json:"ready_target,omitempty"`
	MaxNew       int               `json:"max_new,omitempty"`
	Autostart    bool              `json:"autostart,omitempty"`
	MaxSize      string            `json:"max_size,omitempty"`
	CapRunUSD    float64           `json:"cap_run_usd"`
	CapDayUSD    float64           `json:"cap_day_usd"`
	Paused       bool              `json:"paused"`
	NextRun      *string           `json:"next_run"`
	// Quiet: the project is a work project, so nothing about this routine goes to Telegram.
	Quiet bool             `json:"quiet,omitempty"`
	Last  []routineRunJSON `json:"last"`
}

type routineProjectJSON struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Quiet bool   `json:"quiet,omitempty"`
	// Held: the project's agents are on hold (server role); a routine's read-only runs ignore that.
	Held bool `json:"held,omitempty"`
}

// routineView renders a routine with its latest firings.
func (s *Server) routineView(r routines.Routine, names map[string]projects.Project) routineJSON {
	p := names[r.ProjectID]
	j := routineJSON{ID: r.ID, Name: r.Name, Builtin: r.Builtin, Kind: r.Kind, ProjectID: r.ProjectID, Project: p.Name, Schedule: r.Schedule,
		ScheduleText: r.Schedule.Describe(), Size: r.Size, Model: r.Model, Instructions: r.Instructions, ReadyTarget: r.ReadyTarget,
		MaxNew: r.MaxNew, Autostart: r.Autostart, MaxSize: r.MaxSize, CapRunUSD: r.CapRunUSD, CapDayUSD: r.CapDayUSD, Paused: r.Paused, NextRun: rfc(r.NextRun),
		Quiet: r.ProjectID != "" && s.Cfg.IsWork(p.Profile), Last: []routineRunJSON{}}
	if runs, err := s.Routines.Runs(r.ID, 3); err == nil {
		for _, run := range runs {
			j.Last = append(j.Last, toRoutineRunJSON(run))
		}
	}
	return j
}

func (s *Server) projectIndex() map[string]projects.Project {
	out := map[string]projects.Project{}
	if ps, err := projects.List(s.DB, projects.Filter{}); err == nil {
		for _, p := range ps {
			out[p.ID] = p
		}
	}
	return out
}

func (s *Server) routinesList(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.routineWho(w, r, false); !ok {
		return
	}
	rs, err := s.Routines.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	names := s.projectIndex()
	out := make([]routineJSON, 0, len(rs))
	for _, x := range rs {
		out = append(out, s.routineView(x, names))
	}
	opts := []routineProjectJSON{}
	tracked := projects.TrackTracked
	if ps, err := projects.List(s.DB, projects.Filter{Track: &tracked}); err == nil {
		for _, p := range ps {
			if p.Git {
				opts = append(opts, routineProjectJSON{ID: p.ID, Name: p.Name, Quiet: s.Cfg.IsWork(p.Profile), Held: s.agentsHeld(p.ID)})
			}
		}
	}
	writeJSON(w, map[string]any{"routines": out, "projects": opts, "passkey_needed": s.Cfg.Role == config.RoleServer, "templates": s.routineTemplates()})
}

// routineTemplateJSON fills the form of a new routine. It is a plugin's text (T-114): the owner reads it there,
// picks the project and saves, with every check a routine typed by hand has.
type routineTemplateJSON struct {
	Plugin string         `json:"plugin"`
	Input  routines.Input `json:"input"`
}

func (s *Server) routineTemplates() []routineTemplateJSON {
	out := []routineTemplateJSON{}
	if s.Plugins == nil {
		return out
	}
	ps, err := s.Plugins.Store.List()
	if err != nil {
		slog.Warn("routine templates", "err", err)
		return out
	}
	for _, p := range ps {
		for _, t := range p.Manifest.Routines {
			out = append(out, routineTemplateJSON{Plugin: p.Manifest.Name, Input: templateInput(t)})
		}
	}
	return out
}

func templateInput(t plugins.RoutineTemplate) routines.Input {
	return routines.Input{Name: t.Name, Kind: t.Kind, Schedule: routines.Schedule{Kind: t.Repeat, Time: t.Time, Weekday: t.Weekday}, Size: t.Size,
		Instructions: strings.TrimSpace(t.Instructions), ReadyTarget: t.ReadyTarget, MaxNew: t.MaxNew, MaxSize: "m"}
}

func routineID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeErr(w, http.StatusBadRequest, errors.New("bad routine id"))
		return 0, false
	}
	return id, true
}

func routineErrCode(err error) int {
	switch {
	case errors.Is(err, routines.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, routines.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, routines.ErrBuiltin), errors.Is(err, routines.ErrTooMany), errors.Is(err, routines.ErrRunning), errors.Is(err, routines.ErrSkipped),
		errors.Is(err, routines.ErrNotStarted):
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func (s *Server) routineRuns(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.routineWho(w, r, false); !ok {
		return
	}
	id, ok := routineID(w, r)
	if !ok {
		return
	}
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			writeErr(w, http.StatusBadRequest, errors.New("limit must be 1 to 100"))
			return
		}
		limit = n
	}
	runs, err := s.Routines.Runs(id, limit)
	if err != nil {
		writeErr(w, routineErrCode(err), err)
		return
	}
	out := make([]routineRunJSON, 0, len(runs))
	for _, x := range runs {
		out = append(out, toRoutineRunJSON(x))
	}
	writeJSON(w, map[string]any{"runs": out})
}

// routineAlert tells the owner out of band about a change: the browser session is the authority for a
// routine's runs, so a change is never silent. A work project is not named.
func (s *Server) routineAlert(verb string, rt routines.Routine) {
	name := fmt.Sprintf("%q", rt.Name)
	if p, err := projects.Get(s.DB, rt.ProjectID); err == nil && s.Cfg.IsWork(p.Profile) {
		name = "for a work project"
	}
	s.alertAsync("Routine "+verb, name)
}

func (s *Server) routineCreate(w http.ResponseWriter, r *http.Request) {
	who, ok := s.routineWho(w, r, true)
	if !ok {
		return
	}
	var in routines.Input
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	rt, err := s.Routines.Create(who, in)
	if err != nil {
		writeErr(w, routineErrCode(err), err)
		return
	}
	s.routineAlert("created", rt)
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, s.routineView(rt, s.projectIndex()))
}

func (s *Server) routineUpdate(w http.ResponseWriter, r *http.Request) {
	who, ok := s.routineWho(w, r, true)
	if !ok {
		return
	}
	id, ok := routineID(w, r)
	if !ok {
		return
	}
	var in routines.Input
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	rt, err := s.Routines.Update(who, id, in)
	if err != nil {
		writeErr(w, routineErrCode(err), err)
		return
	}
	s.routineAlert("changed", rt)
	writeJSON(w, s.routineView(rt, s.projectIndex()))
}

func (s *Server) routinePause(w http.ResponseWriter, r *http.Request) {
	who, ok := s.routineWho(w, r, true)
	if !ok {
		return
	}
	id, ok := routineID(w, r)
	if !ok {
		return
	}
	var req struct {
		Paused *bool `json:"paused"`
	}
	if err := readJSON(r, &req); err != nil || req.Paused == nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"paused": true|false}`))
		return
	}
	rt, err := s.Routines.SetPaused(who, id, *req.Paused)
	if err != nil {
		writeErr(w, routineErrCode(err), err)
		return
	}
	s.routineAlert(map[bool]string{true: "paused", false: "resumed"}[rt.Paused], rt)
	writeJSON(w, s.routineView(rt, s.projectIndex()))
}

func (s *Server) routineDelete(w http.ResponseWriter, r *http.Request) {
	who, ok := s.routineWho(w, r, true)
	if !ok {
		return
	}
	id, ok := routineID(w, r)
	if !ok {
		return
	}
	rt, err := s.Routines.Get(id)
	if err == nil {
		err = s.Routines.Delete(who, id)
	}
	if err != nil {
		writeErr(w, routineErrCode(err), err)
		return
	}
	s.routineAlert("deleted", rt)
	writeJSON(w, map[string]bool{"deleted": true})
}

func (s *Server) routineRun(w http.ResponseWriter, r *http.Request) {
	who, ok := s.routineWho(w, r, false)
	if !ok {
		return
	}
	id, ok := routineID(w, r)
	if !ok {
		return
	}
	ctx := s.RunCtx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.Routines.RunNow(ctx, who, id); err != nil {
		writeErr(w, routineErrCode(err), err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]bool{"started": true})
}

// agentsHeld is the dispatcher's Hold (satellite.AgentsHeld); only the server role has one.
func (s *Server) agentsHeld(projectID string) bool {
	return s.Cfg.Role == config.RoleServer && satellite.AgentsHeld(s.DB, projectID)
}
