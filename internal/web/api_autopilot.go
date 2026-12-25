package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"baton/internal/autopilot"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/routines"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/telegram"
)

// Autopilot (T-51), server role. The switches are authority to run work and to land it, given in
// advance, so turning anything ON needs a session signed in with a passkey (never TOTP, a recovery
// code or a device token) and turning anything OFF only the owner's identity; every change is an
// `autopilot` event and a Telegram alert. A work project is never listed, covered or merged.
//
//	GET  /api/autopilot                       the switches, the server projects and their limits
//	POST /api/autopilot/on                    {ids, plan_routine} allow agents, autostart on, optional plan routine (passkey)
//	POST /api/autopilot/off                   {ids, all} hold agents, auto-merge off; all: autostart off too (identity)
//	PUT  /api/autopilot/projects/{id}/merge   {auto_merge, deny_globs, max_*, daily_cap}: on or a changed limit needs the passkey
//	POST /api/autopilot/revert                reverts an auto-merge with a revert commit (identity; same path as the Merge button)
//	POST /api/autopilot/stop                  Stop all: autopilot off, dispatcher paused, running runs cancelled (identity)
//	POST /api/autopilot/resume                clears Stop all (a fresh passkey assertion)
//	PUT  /api/autopilot/telegram-create       {on, daily_cap} "Telegram may create projects": on needs the passkey (identity to turn off)
//	PUT  /api/autopilot/review-all            {on} "AI review for every project" (T-73, default on): on needs the passkey
func (s *Server) registerAutopilot(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/autopilot", s.autopilotGet)
	mux.HandleFunc("POST /api/autopilot/on", s.autopilotOn)
	mux.HandleFunc("POST /api/autopilot/off", s.autopilotOff)
	mux.HandleFunc("PUT /api/autopilot/projects/{id}/merge", s.autopilotMerge)
	mux.HandleFunc("PUT /api/autopilot/telegram-create", s.autopilotTelegramCreate)
	mux.HandleFunc("POST /api/autopilot/stop", s.autopilotStop)
	mux.HandleFunc("POST /api/autopilot/revert", s.autopilotRevert)
	mux.HandleFunc("POST /api/autopilot/resume", s.autopilotResume)
	mux.HandleFunc("PUT /api/autopilot/review-all", s.autopilotReviewAll)
}

// autopilotReviewAll is the switch "AI review for every project" (T-73, default on): the tool-less
// review also judges runs of projects without auto-merge (it never merges there). It spends money
// unattended, so turning it on needs a fresh passkey like the other autopilot switches; off needs
// only the owner's identity.
func (s *Server) autopilotReviewAll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	if err := readJSON(r, &req); err != nil || req.On == nil {
		if _, ok := s.who(r); !ok {
			writeErr(w, http.StatusForbidden, errNotOwner)
			return
		}
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"on": true|false}`))
		return
	}
	var who string
	var ok bool
	if *req.On {
		who, ok = s.allowFresh(w, r, "autopilot", "turning on the AI review for every project")
	} else if who, ok = s.who(r); !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
	}
	if !ok {
		return
	}
	if autopilot.ReviewAllOn(s.DB) != *req.On {
		if err := autopilot.SetReviewAll(s.DB, *req.On, who); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		state := map[bool]string{true: "on", false: "off"}[*req.On]
		s.alertAsync("AI review for every project "+state, "turned "+state+" by "+who)
	}
	writeJSON(w, map[string]any{"review_all": *req.On})
}

type autopilotReviewJSON struct {
	// ReviewID is what POST /api/autopilot/revert takes; Revertable says the button applies.
	ReviewID    int64    `json:"review_id"`
	MergeCommit string   `json:"merge_commit,omitempty"`
	Revertable  bool     `json:"revertable"`
	RevertedBy  string   `json:"reverted_by,omitempty"`
	RevertedAt  *string  `json:"reverted_at,omitempty"`
	ItemID      string   `json:"item_id"`
	Outcome     string   `json:"outcome"`
	Detail      string   `json:"detail,omitempty"`
	Findings    []string `json:"findings"`
	Merged      bool     `json:"merged"`
	At          *string  `json:"at"`
}

func toAutopilotReviewJSON(r autopilot.Review) autopilotReviewJSON {
	j := autopilotReviewJSON{ReviewID: r.ID, ItemID: r.ItemID, Outcome: r.Outcome, Detail: r.Detail, Findings: r.Findings, Merged: r.Merged, At: rfc(r.At)}
	if r.Merged && r.MergeCommit != "" {
		j.MergeCommit = r.MergeCommit[:min(10, len(r.MergeCommit))]
		j.Revertable = r.RevertedAt.IsZero()
	}
	if !r.RevertedAt.IsZero() {
		j.RevertedBy, j.RevertedAt = r.RevertedBy, rfc(r.RevertedAt)
	}
	return j
}

type autopilotProjectJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	AgentsHeld  bool   `json:"agents_held"`
	Covered     bool   `json:"covered"`
	AutoMerge   bool   `json:"auto_merge"`
	PlanRoutine bool   `json:"plan_routine"`
	// The limits in force (the defaults where the project sets none).
	DenyGlobs []string `json:"deny_globs"`

	MaxDiffLines int `json:"max_diff_lines"`
	MaxFiles     int `json:"max_files"`
	DailyCap     int `json:"daily_cap"`
	// The base branch merges go into and whether it counts as a production line: the owner's flag
	// (ProductionSet, null = default) or the branch's default; the confirmation he gave for it.
	BaseBranch          string  `json:"base_branch"`
	Production          bool    `json:"production"`
	ProductionSet       *bool   `json:"production_set"`
	ProductionConfirmed bool    `json:"production_confirmed"`
	ProductionAckBy     string  `json:"production_ack_by,omitempty"`
	ProductionAckAt     *string `json:"production_ack_at"`
	// DeployCI are the pipeline files on the base branch that run on push: a merge pushed there may deploy.
	DeployCI    []string              `json:"deploy_ci"`
	MergedToday int                   `json:"merged_today"`
	EnabledBy   string                `json:"enabled_by,omitempty"`
	EnabledAt   *string               `json:"enabled_at"`
	Recent      []autopilotReviewJSON `json:"recent"`
}

// autopilotProjects are the projects the autopilot can cover: tracked git projects homed on this
// server whose profile is not the work profile.
func (s *Server) autopilotProjects() []projects.Project {
	tracked := projects.TrackTracked
	ps, err := projects.List(s.DB, projects.Filter{Track: &tracked})
	if err != nil {
		s.warn("autopilot projects", err)
		return nil
	}
	var out []projects.Project
	for _, p := range ps {
		if s.autopilotMay(p) {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) autopilotMay(p projects.Project) bool {
	return p.Track == projects.TrackTracked && p.Git && !s.Cfg.IsWork(p.Profile) && s.homeOf(p.ID) == "server"
}

// hasPlanRoutine reports a plan routine of the project (paused ones count).
func (s *Server) hasPlanRoutine(projectID string) bool {
	if s.Routines == nil {
		return false
	}
	rs, err := s.Routines.List()
	if err != nil {
		return false
	}
	for _, r := range rs {
		if r.Kind == routines.KindPlan && r.ProjectID == projectID {
			return true
		}
	}
	return false
}

func (s *Server) autopilotGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.who(r); !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	autostart := telegram.AutostartOn(s.DB)
	cfgs, err := autopilot.ListProjects(s.DB)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	day := autopilot.DayStart(s.DB, s.Cfg, s.now())
	out := []autopilotProjectJSON{}
	for _, p := range s.autopilotProjects() {
		c := cfgs[p.ID]
		_, lines, files, dailyCap := c.Effective()
		held := satellite.AgentsHeld(s.DB, p.ID)
		base := autopilot.ProjectBase(r.Context(), s.DB, p.ID, p.Path)
		ci := autopilot.PushCI(r.Context(), p.Path, base)
		j := autopilotProjectJSON{BaseBranch: base, Production: c.ProductionFor(base, len(ci) > 0), ProductionSet: c.Production, DeployCI: append([]string{}, ci...),
			ProductionConfirmed: c.AutoMerge && c.ProductionFor(base, len(ci) > 0) && c.Confirmed(base, len(ci) > 0), ProductionAckBy: c.ProductionAckBy, ProductionAckAt: rfc(c.ProductionAckAt), ID: p.ID, Name: p.Name, AgentsHeld: held, Covered: !held && autostart, AutoMerge: c.AutoMerge,
			PlanRoutine: s.hasPlanRoutine(p.ID), DenyGlobs: append([]string{}, c.DenyGlobs...), MaxDiffLines: lines, MaxFiles: files,
			DailyCap: dailyCap, MergedToday: autopilot.MergedSince(s.DB, p.ID, day), EnabledBy: c.EnabledBy, EnabledAt: rfc(c.EnabledAt),
			Recent: []autopilotReviewJSON{}}
		if rs, err := autopilot.RecentReviews(s.DB, p.ID, 3); err == nil {
			for _, rv := range rs {
				j.Recent = append(j.Recent, toAutopilotReviewJSON(rv))
			}
		}
		out = append(out, j)
	}
	writeJSON(w, map[string]any{
		"autostart": autostart, "paused": settings.Bool(s.DB, settings.KeyDispatchPaused, false),
		"paused_by_telegram": settings.Bool(s.DB, settings.KeyTelegramPaused, false), "stopped": autopilot.Off(s.DB),
		"dispatch_enabled": s.Cfg.Dispatch.Enabled, "routines": s.Routines != nil, "review_all": autopilot.ReviewAllOn(s.DB),
		"telegram_create": orchestrator.TelegramCreateOn(s.DB), "telegram_create_cap": orchestrator.TelegramCreateCap(s.DB),
		"telegram_created_today": orchestrator.CreatedFromTelegramToday(s.DB, s.Cfg, s.now()),
		"defaults": map[string]any{"deny_globs": autopilot.DefaultDenyGlobs, "max_diff_lines": autopilot.DefaultMaxDiffLines,
			"max_files": autopilot.DefaultMaxFiles, "daily_cap": autopilot.DefaultDailyCap, "telegram_create_cap": orchestrator.DefaultTelegramCreateCap,
			"telegram_create_cap_max": orchestrator.MaxTelegramCreateCap},
		"projects": out,
	})
}

// autopilotResult is the outcome for one project of a request.
type autopilotResult struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Routine string `json:"routine,omitempty"` // "created" or "exists" (a plan routine)
	Error   string `json:"error,omitempty"`
}

const maxAutopilotIDs = 200

// autopilotReq is the body of the on and off requests.
type autopilotReq struct {
	IDs         []string `json:"ids"`
	All         bool     `json:"all"`
	PlanRoutine bool     `json:"plan_routine"`
}

// autopilotIDs reads and bounds the ids of a request.
func autopilotIDs(w http.ResponseWriter, r *http.Request, v *autopilotReq) bool {
	if err := readJSON(r, v); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"ids": ["..."], ...}`))
		return false
	}
	if len(v.IDs) > maxAutopilotIDs {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("at most %d projects at a time", maxAutopilotIDs))
		return false
	}
	return true
}

// defaultPlanRoutine is the plan routine the master switch creates: a daily planner that tops the
// Ready queue up to 3 tasks (at most 2 new per run), whose tasks may start on their own within the
// dispatcher's limits, with a daily spending cap. Its start time is left empty, so the routines
// service gives it a free spread time (T-72) instead of starting every planner at once.
func defaultPlanRoutine(p projects.Project) routines.Input {
	return routines.Input{Name: "Autopilot plan: " + p.Name, Kind: routines.KindPlan, ProjectID: p.ID,
		Schedule: routines.Schedule{Kind: routines.Daily}, Size: "m", ReadyTarget: 3, MaxNew: 2, MaxSize: "m",
		Autostart: true, CapRunUSD: 2, CapDayUSD: 4,
		Instructions: "Autopilot: propose small, safe, well-checked improvements; nothing about deploys, production or secrets."}
}

func (s *Server) autopilotOn(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("autopilot runs on the server"))
		return
	}
	var req autopilotReq
	// A request body is read first, but the identity and passkey are checked before anything is learned from it.
	who, ok := s.allowFresh(w, r, "autopilot", "turning autopilot on")
	if !ok {
		return
	}
	if autopilot.Off(s.DB) {
		writeErr(w, http.StatusConflict, errors.New("autopilot is stopped (Stop all or /stop): resume it first"))
		return
	}
	if !autopilotIDs(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("pick at least one project"))
		return
	}
	if req.PlanRoutine && s.Routines == nil {
		writeErr(w, http.StatusConflict, errors.New("routines are not available here"))
		return
	}
	seen := map[string]bool{}
	results := []autopilotResult{}
	done := 0
	for _, id := range req.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		res := autopilotResult{ID: id, Name: id}
		p, err := projects.Get(s.DB, id)
		if err != nil {
			res.Error = "unknown project"
			results = append(results, res)
			continue
		}
		res.Name = p.Name
		if !s.autopilotMay(p) {
			res.Error = "not a server project the autopilot may cover"
			results = append(results, res)
			continue
		}
		if _, err := s.setDispatchHold(p, false, who); err != nil {
			res.Error = err.Error()
			results = append(results, res)
			continue
		}
		res.OK = true
		if req.PlanRoutine {
			if s.hasPlanRoutine(p.ID) {
				res.Routine = "exists"
			} else if _, err := s.Routines.Create(who, defaultPlanRoutine(p)); err != nil {
				res.Error = "agents allowed, but the plan routine failed: " + err.Error()
			} else {
				res.Routine = "created"
			}
		}
		_ = events.Record(s.DB, "autopilot", p.ID, fmt.Sprintf("%s: autopilot turned on by %s (agents allowed%s)", p.Name, who, map[bool]string{true: ", plan routine", false: ""}[res.Routine == "created"]))
		results = append(results, res)
		done++
	}
	if done > 0 && !telegram.AutostartOn(s.DB) {
		if err := telegram.SetAutostart(s.DB, true, who); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	if done > 0 {
		s.alertAsync("Baton: autopilot turned on", fmt.Sprintf("Baton: autopilot was turned on for %d project(s) by %s: agents allowed, tasks from Telegram may start on their own. Auto-merge stays off until you turn it on per project.", done, who))
	}
	writeJSON(w, map[string]any{"results": results, "autostart": telegram.AutostartOn(s.DB)})
}

func (s *Server) autopilotOff(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("autopilot runs on the server"))
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	var req autopilotReq
	if !autopilotIDs(w, r, &req) {
		return
	}
	ids := req.IDs
	if req.All {
		ids = nil
		for _, p := range s.autopilotProjects() {
			ids = append(ids, p.ID)
		}
	}
	if len(ids) == 0 && !req.All {
		writeErr(w, http.StatusBadRequest, errors.New("pick at least one project"))
		return
	}
	seen := map[string]bool{}
	results := []autopilotResult{}
	done := 0
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		res := autopilotResult{ID: id, Name: id}
		p, err := projects.Get(s.DB, id)
		if err != nil {
			res.Error = "unknown project"
			results = append(results, res)
			continue
		}
		res.Name = p.Name
		if _, err := s.setDispatchHold(p, true, who); err != nil {
			res.Error = err.Error()
			results = append(results, res)
			continue
		}
		if err := autopilot.TurnOff(s.DB, p.ID); err != nil {
			res.Error = err.Error()
			results = append(results, res)
			continue
		}
		res.OK = true
		_ = events.Record(s.DB, "autopilot", p.ID, fmt.Sprintf("%s: autopilot turned off by %s (agents held, auto-merge off)", p.Name, who))
		results = append(results, res)
		done++
	}
	if req.All && telegram.AutostartOn(s.DB) {
		if err := telegram.SetAutostart(s.DB, false, who); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	if req.All && orchestrator.TelegramCreateOn(s.DB) {
		if err := orchestrator.SetTelegramCreate(s.DB, false, 0, who); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	if done > 0 || req.All {
		s.alertAsync("Baton: autopilot turned off", fmt.Sprintf("Baton: autopilot was turned off for %d project(s) by %s: agents held, auto-merge off%s. Runs already going finish; tasks already filed keep their state.", done, who, map[bool]string{true: ", Telegram autostart and project creation off", false: ""}[req.All]))
	}
	writeJSON(w, map[string]any{"results": results, "autostart": telegram.AutostartOn(s.DB)})
}

func (s *Server) autopilotMerge(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("autopilot runs on the server"))
		return
	}
	var in autopilot.Input
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"auto_merge": true|false, "deny_globs": [...], "max_diff_lines": n, "max_files": n, "daily_cap": n}`))
		return
	}
	p, err := projects.Get(s.DB, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if !s.autopilotMay(p) {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s is not a server project the autopilot may cover", p.Name))
		return
	}
	if !in.AutoMerge {
		// Turning off removes authority: identity only. Limits are untouched.
		if err := autopilot.TurnOff(s.DB, p.ID); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		_ = events.Record(s.DB, "autopilot", p.ID, fmt.Sprintf("%s: auto-merge turned off by %s", p.Name, who))
		s.alertAsync("Baton: auto-merge turned off", fmt.Sprintf("Baton: auto-merge of %s was turned off by %s.", p.Name, who))
		s.autopilotGet(w, r)
		return
	}
	if _, ok := s.allowFresh(w, r, "autopilot", "turning auto-merge on for "+p.Name); !ok {
		return
	}
	if satellite.AgentsHeld(s.DB, p.ID) {
		writeErr(w, http.StatusConflict, fmt.Errorf("allow the agents of %s first (Autopilot on)", p.Name))
		return
	}
	base := autopilot.ProjectBase(r.Context(), s.DB, p.ID, p.Path)
	ci := autopilot.PushCI(r.Context(), p.Path, base)
	if err := autopilot.SetProject(s.DB, p.ID, in, who, s.now(), base, len(ci) > 0); err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, autopilot.ErrInvalid):
			code = http.StatusBadRequest
		case errors.Is(err, autopilot.ErrNeedsConfirmation):
			code = http.StatusConflict
			err = fmt.Errorf("%w (branch %q of %s): confirm that Baton may merge into %s of %s, the production line, without asking you", err, base, p.Name, base, p.Name)
			if len(ci) > 0 {
				err = fmt.Errorf("%w; a push to %s runs a pipeline (%s), so a merge there may deploy", err, base, strings.Join(ci, ", "))
			}
		}
		writeErr(w, code, err)
		return
	}
	text := fmt.Sprintf("%s: auto-merge turned on by %s", p.Name, who)
	if cfg, err := autopilot.GetProject(s.DB, p.ID); err == nil && cfg.ProductionFor(base, len(ci) > 0) {
		text += fmt.Sprintf("; PRODUCTION LINE: Baton may merge into %s of %s without asking (%s's exception, confirmed by %s)", base, p.Name, s.Cfg.OwnerName(), who)
	}
	_ = events.Record(s.DB, "autopilot", p.ID, text)
	s.alertAsync("Baton: auto-merge turned on", fmt.Sprintf("Baton: auto-merge of %s was turned on by %s. After a run passes its gate and an independent review approves it, Baton merges it into the project's base branch and pushes. A push may start the project's own pipeline, which Baton does not control.", p.Name, who))
	s.autopilotGet(w, r)
}

// autopilotTelegramCreate is PUT /api/autopilot/telegram-create {"on": bool, "daily_cap": n}: the
// switch "Telegram may create projects". Turning it ON gives Telegram new authority (a repo on
// Forgejo, a directory and a registered project) and needs a session signed in with a passkey;
// turning it OFF removes authority and needs only the owner's identity. Either way it is an event and a
// Telegram alert.
func (s *Server) autopilotTelegramCreate(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("autopilot runs on the server"))
		return
	}
	var req struct {
		On       *bool `json:"on"`
		DailyCap int   `json:"daily_cap"`
	}
	if err := readJSON(r, &req); err != nil || req.On == nil {
		if _, ok := s.who(r); !ok {
			writeErr(w, http.StatusForbidden, errNotOwner)
			return
		}
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"on": true|false, "daily_cap": 3}`))
		return
	}
	var who string
	var ok bool
	if *req.On {
		who, ok = s.allowFresh(w, r, "autopilot", "turning on project creation from Telegram")
	} else {
		who, ok = s.who(r)
		if !ok {
			writeErr(w, http.StatusForbidden, errNotOwner)
		}
	}
	if !ok {
		return
	}
	if req.DailyCap < 0 || req.DailyCap > orchestrator.MaxTelegramCreateCap {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("the daily cap is 1 to %d", orchestrator.MaxTelegramCreateCap))
		return
	}
	if orchestrator.TelegramCreateOn(s.DB) != *req.On || (*req.On && req.DailyCap > 0 && req.DailyCap != orchestrator.TelegramCreateCap(s.DB)) {
		if err := orchestrator.SetTelegramCreate(s.DB, *req.On, req.DailyCap, who); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		state := "off"
		if *req.On {
			state = fmt.Sprintf("on: a new project may be created from Telegram, at most %d a day (agents allowed in it only while Telegram autostart is on; auto-merge never)", orchestrator.TelegramCreateCap(s.DB))
		}
		s.alertAsync("Baton: Telegram project creation changed", fmt.Sprintf("Baton: creating projects from Telegram was turned %s (by %s).", state, who))
	}
	s.autopilotGet(w, r)
}

// autopilotStop is POST /api/autopilot/stop: the kill switch. It takes authority away, so the owner's
// identity is enough: autopilot off, the dispatcher paused, every running run cancelled (their
// work so far stays on their branches for review).
func (s *Server) autopilotStop(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("autopilot runs on the server"))
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	// A setting that could not be written never keeps the running agents from being cancelled.
	stopErr := autopilot.Stop(s.DB, who, false)
	n := 0
	if s.Dispatcher != nil {
		var err error
		if n, err = s.Dispatcher.StopAll(context.WithoutCancel(r.Context())); err != nil {
			s.warn("autopilot stop: cancel runs", err)
		}
	}
	if stopErr != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Errorf("%d running run(s) cancelled, but not every switch was turned off: %w", n, stopErr))
		return
	}
	s.alertAsync("Baton: STOP ALL", fmt.Sprintf("Baton: Stop all was pressed by %s: autopilot is off, the dispatcher is paused, %d running run(s) cancelled. Resume needs your passkey in the browser.", who, n))
	writeJSON(w, map[string]any{"ok": true, "cancelled": n})
}

// autopilotResume is POST /api/autopilot/resume: it clears the kill switch and the dispatcher pause.
// That gives authority back, so it needs a passkey session with a fresh assertion.
func (s *Server) autopilotResume(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("autopilot runs on the server"))
		return
	}
	who, ok := s.allowFresh(w, r, "autopilot", "resuming autopilot after Stop all")
	if !ok {
		return
	}
	if err := autopilot.Resume(s.DB, who); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	s.alertAsync("Baton: autopilot resumed", fmt.Sprintf("Baton: autopilot was resumed by %s after Stop all: the dispatcher continues; the switches you had set apply again.", who))
	s.autopilotGet(w, r)
}

// autopilotRevert is POST /api/autopilot/revert {review_id}: a revert commit of one auto-merge on
// its base branch, through the same sync and push as the Merge button (never forced). It undoes
// what the autopilot did, so the owner's identity is enough; it is audited with who. A conflict with
// later commits is refused and changes nothing.
func (s *Server) autopilotRevert(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("autopilot runs on the server"))
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	var req struct {
		ReviewID int64 `json:"review_id"`
	}
	if err := readJSON(r, &req); err != nil || req.ReviewID <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("review_id is required"))
		return
	}
	if s.AutopilotRevert == nil {
		writeErr(w, http.StatusConflict, errors.New("reverting is not available on this machine"))
		return
	}
	err := s.AutopilotRevert(context.WithoutCancel(r.Context()), req.ReviewID, who)
	switch {
	case err == nil:
		writeJSON(w, map[string]any{"ok": true})
	case errors.Is(err, autopilot.ErrNoSuchMerge):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, autopilot.ErrAlreadyReverted), errors.Is(err, review.ErrRevertConflict), errors.Is(err, review.ErrNotRevertable),
		errors.Is(err, review.ErrDirtyTree), errors.Is(err, review.ErrWrongBranch), errors.Is(err, review.ErrMainMoved), errors.Is(err, review.ErrAlreadyReverted):
		writeErr(w, http.StatusConflict, err)
	case errors.Is(err, review.ErrFollowUp):
		writeJSON(w, map[string]any{"ok": true, "warning": err.Error()})
	default:
		writeErr(w, http.StatusInternalServerError, err)
	}
}
