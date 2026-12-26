package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"baton/internal/backlog"
	"baton/internal/plugins"
	"baton/internal/projects"
	pluginlist "baton/plugins"
)

// The Plugins page (T-114, server role). Whatever gives a plugin something (installing it, a key, starting it,
// approving its tools, a project) needs a session signed in with a passkey and a passkey check of the last five
// minutes; taking something away needs the owner's identity only. Values of keys go in and never come out.
func (s *Server) registerPlugins(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/plugins", s.pluginsGet)
	mux.HandleFunc("POST /api/plugins", s.pluginInstall)
	mux.HandleFunc("DELETE /api/plugins/{id}", s.pluginRemove)
	mux.HandleFunc("PUT /api/plugins/{id}/keys/{key}", s.pluginKey)
	mux.HandleFunc("PUT /api/plugins/{id}/settings/{name}", s.pluginSetting)
	mux.HandleFunc("POST /api/plugins/{id}/check", s.pluginCheck)
	mux.HandleFunc("POST /api/plugins/{id}/try", s.pluginTry)
	mux.HandleFunc("GET /api/plugins/{id}/skills", s.pluginSkills)
	mux.HandleFunc("POST /api/plugins/{id}/approve", s.pluginApprove)
	mux.HandleFunc("POST /api/plugins/{id}/on", s.pluginOn)
	mux.HandleFunc("POST /api/plugins/{id}/projects", s.pluginProject)
}

type pluginToolJSON struct {
	Name        string `json:"name"`
	AgentName   string `json:"agent_name"`
	Description string `json:"description"`
	Schema      string `json:"schema"`
	ReadOnly    bool   `json:"read_only"` // the plugin's own claim
	Allowed     bool   `json:"allowed"`
	New         bool   `json:"new"`             // new or different since the owner last approved
	Skill       string `json:"skill,omitempty"` // the name of a skill: text, no program
}

type pluginKeyJSON struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Set         bool   `json:"set"`
}

// pluginSettingJSON is a plain setting; Values are by project ("" = the whole plugin).
type pluginSettingJSON struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	PerProject  bool              `json:"per_project"`
	Values      map[string]string `json:"values"`
}

type pluginChannelJSON struct {
	Command []string `json:"command"`
	Allowed bool     `json:"allowed"`
	LastAt  *string  `json:"last_at,omitempty"`
	Error   string   `json:"error,omitempty"`
}

type pluginTriggerJSON struct {
	Command []string `json:"command"`
	Every   string   `json:"every"`
	Allowed bool     `json:"allowed"`
	PerDay  int      `json:"per_day"`
	// Runs are the last runs by project.
	Runs map[string]pluginRunJSON `json:"runs"`
}

type pluginRunJSON struct {
	At    *string `json:"at"`
	Error string  `json:"error,omitempty"`
}

type pluginJSON struct {
	ID          int64               `json:"id"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Kind        string              `json:"kind"`
	Ref         string              `json:"ref"`
	Version     string              `json:"version"`
	Path        string              `json:"path,omitempty"`
	Command     []string            `json:"command"` // of its tools
	Hosts       []string            `json:"hosts"`
	Keys        []pluginKeyJSON     `json:"keys"`
	Tools       []pluginToolJSON    `json:"tools"`
	Projects    []string            `json:"projects"`
	Settings    []pluginSettingJSON `json:"settings"`
	Channel     *pluginChannelJSON  `json:"channel,omitempty"`
	Trigger     *pluginTriggerJSON  `json:"trigger,omitempty"`
	// Routines are the names of its routine templates.
	Routines []string `json:"routines"`
	Digest   string   `json:"digest"`
	// State: ready (only routine templates: nothing to approve), keys (one is missing), settings (one is missing), check (never started), approve (nothing approved yet), changed (it offers
	// something else than approved), broken (Baton could not take its tools), off, on.
	State      string  `json:"state"`
	Problem    string  `json:"problem,omitempty"`
	ApprovedBy string  `json:"approved_by,omitempty"`
	ApprovedAt *string `json:"approved_at,omitempty"`
}

func (s *Server) pluginView(p plugins.Plugin) pluginJSON {
	j := pluginJSON{ID: p.ID, Name: p.Manifest.Name, Description: p.Manifest.Description, Kind: p.Source.Kind, Ref: p.Source.Ref, Version: p.Source.Version,
		Command: []string{}, Path: p.Source.Path, Hosts: append([]string{}, p.Manifest.Network.Hosts...), Keys: []pluginKeyJSON{}, Tools: []pluginToolJSON{},
		Projects: append([]string{}, p.Projects...), Digest: p.Digest, Problem: p.Problem, ApprovedBy: p.ApprovedBy, ApprovedAt: rfc(p.ApprovedAt)}
	if p.HasMCP() {
		j.Command = append(j.Command, p.Manifest.MCP[0].Command...)
	}
	j.Settings, j.Routines = []pluginSettingJSON{}, []string{}
	for _, r := range p.Manifest.Routines {
		j.Routines = append(j.Routines, r.Name)
	}
	for _, x := range p.Manifest.Settings {
		v := map[string]string{}
		for project, vals := range p.Settings {
			if vals[x.Name] != "" {
				v[project] = vals[x.Name]
			}
		}
		j.Settings = append(j.Settings, pluginSettingJSON{Name: x.Name, Description: x.Help, PerProject: x.PerProject, Values: v})
	}
	current := p.ApprovedDigest != "" && p.ApprovedDigest == p.Digest
	for _, c := range p.Manifest.Channels {
		j.Channel = &pluginChannelJSON{Command: c.Command, Allowed: current && p.ChannelOK, LastAt: rfc(p.ChannelAt), Error: p.ChannelError}
	}
	for _, t := range p.Manifest.Triggers {
		j.Trigger = &pluginTriggerJSON{Command: t.Command, Every: t.Every, Allowed: current && p.TriggerOK, PerDay: plugins.MaxFiledADay, Runs: map[string]pluginRunJSON{}}
		for project, r := range p.Runs {
			j.Trigger.Runs[project] = pluginRunJSON{At: rfc(r.At), Error: r.Error}
		}
	}
	missing := s.Plugins.MissingKeys(p)
	for _, k := range p.Manifest.Secrets {
		j.Keys = append(j.Keys, pluginKeyJSON{Name: k.Name, Description: k.Help, Set: !slices.Contains(missing, k.Name)})
	}
	for _, t := range p.Tools {
		j.Tools = append(j.Tools, pluginToolJSON{Name: t.Name, AgentName: t.AgentName, Description: t.Description, Schema: t.Schema, ReadOnly: t.ReadOnly, Allowed: t.Allowed, New: !t.Seen, Skill: t.SkillName()})
	}
	switch {
	case p.Problem != "":
		j.State = "broken"
	case p.Incomplete():
		j.State, j.Problem = "broken", "its install did not finish: remove it and add it again"
	case len(missing) > 0:
		j.State = "keys"
	case len(p.MissingSettings("")) > 0:
		j.State = "settings"
	case !p.Started():
		j.State = "check"
	case len(p.Tools) == 0 && !p.HasChannel() && !p.HasTrigger():
		j.State = "ready"
	case p.ApprovedDigest == "":
		j.State = "approve"
	case p.ApprovedDigest != p.Digest:
		j.State = "changed"
	case !p.On:
		j.State = "off"
	default:
		j.State = "on"
	}
	return j
}

// pluginMay reports whether a project's agents may ever get plugins: a tracked project of this server that is
// neither a work project nor named by a restricted term.
func (s *Server) pluginMay(p projects.Project) bool {
	return s.autopilotMay(p) && !s.Cfg.Policy().Hidden(p.Profile, p.Name)
}

// PluginMay is pluginMay by id; a project Baton does not know may not.
func (s *Server) PluginMay(id string) bool {
	p, err := projects.Get(s.DB, id)
	return err == nil && p.ID == id && s.pluginMay(p)
}

func (s *Server) pluginsGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.who(r); !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	s.writePlugins(w)
}

func (s *Server) writePlugins(w http.ResponseWriter) {
	ps, err := s.Plugins.Store.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := []pluginJSON{}
	for _, p := range ps {
		out = append(out, s.pluginView(p))
	}
	type proj struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	may := []proj{}
	for _, p := range s.autopilotProjects() {
		if s.pluginMay(p) {
			may = append(may, proj{p.ID, p.Name})
		}
	}
	writeJSON(w, map[string]any{"plugins": out, "projects": may, "programs": s.Plugins.Gates != nil, "calls_per_run": 100, "list": publicList()})
}

// publicList is the list built into this Baton; a test keeps it valid.
var publicList = sync.OnceValue(func() []plugins.Listed {
	l, err := plugins.ParseIndex(pluginlist.Index)
	if err != nil {
		slog.Error("the public list of plugins cannot be read", "err", err)
		return []plugins.Listed{}
	}
	return l
})

// pluginSkills returns the whole text of the plugin's skills, for the owner to read before they approve.
func (s *Server) pluginSkills(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.who(r); !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	p, ok := s.plugin(w, r)
	if !ok {
		return
	}
	skills, err := s.Plugins.Skills(p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"skills": skills})
}

// plugin reads {id}.
func (s *Server) plugin(w http.ResponseWriter, r *http.Request) (plugins.Plugin, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusNotFound, plugins.ErrUnknown)
		return plugins.Plugin{}, false
	}
	p, err := s.Plugins.Store.Get(id)
	if err != nil {
		writePluginErr(w, err)
		return plugins.Plugin{}, false
	}
	return p, true
}

func writePluginErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, plugins.ErrUnknown):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, plugins.ErrChanged):
		writeErr(w, http.StatusConflict, err)
	default:
		writeErr(w, http.StatusBadRequest, err)
	}
}

func (s *Server) pluginInstall(w http.ResponseWriter, r *http.Request) {
	who, ok := s.allowFresh(w, r, plugins.EventKind, "installing a plugin")
	if !ok {
		return
	}
	var req struct {
		Kind        string            `json:"kind"`
		Ref         string            `json:"ref"`
		Version     string            `json:"version"`
		Name        string            `json:"name"`
		Description string            `json:"description"`
		Hosts       []string          `json:"hosts"`
		Keys        []string          `json:"keys"`
		Headers     map[string]string `json:"headers"`
		Args        []string          `json:"args"`
		Path        string            `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	src := plugins.Source{Kind: req.Kind, Ref: strings.TrimSpace(req.Ref), Version: strings.TrimSpace(req.Version), Path: strings.Trim(strings.TrimSpace(req.Path), "/")}
	var pkg plugins.Package
	var err error
	if src.Kind == plugins.KindGit {
		pkg, err = plugins.FetchGit(r.Context(), s.Plugins.Files, src)
	} else {
		m := plugins.Manifest{Name: strings.TrimSpace(req.Name), Description: strings.TrimSpace(req.Description), Network: plugins.Network{Hosts: req.Hosts},
			MCP: []plugins.MCPServer{{Headers: req.Headers, Command: req.Args}}}
		for _, k := range req.Keys {
			m.Secrets = append(m.Secrets, plugins.Secret{Name: k})
		}
		pkg, err = plugins.Wrap(src, m)
	}
	if err == nil && !pkg.Manifest.SupportedBy(s.Version) {
		err = fmt.Errorf("this plugin needs Baton %s", pkg.Manifest.Baton)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if pkg.Manifest.Program() && s.Plugins.Gates == nil {
		writeErr(w, http.StatusConflict, errors.New("plugins that are programs need the plugin slots of the server: run the installer once (deploy/README.md, Plugins)"))
		return
	}
	p, err := s.Plugins.Install(pkg, who)
	if err != nil {
		writePluginErr(w, err)
		return
	}
	s.alertAsync("Baton: plugin installed", fmt.Sprintf("Baton: the plugin %s was installed by %s. No agent can use it before you approve it.", p.Manifest.Name, who))
	s.writePlugins(w)
}

func (s *Server) pluginRemove(w http.ResponseWriter, r *http.Request) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	p, ok := s.plugin(w, r)
	if !ok {
		return
	}
	if err := s.Plugins.Remove(p.ID, who); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	s.writePlugins(w)
}

func (s *Server) pluginKey(w http.ResponseWriter, r *http.Request) {
	who, ok := s.allowFresh(w, r, plugins.EventKind, "setting a plugin's key")
	if !ok {
		return
	}
	p, ok := s.plugin(w, r)
	if !ok {
		return
	}
	var req struct {
		Value string `json:"value"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"value": "..."}`)) // never the value
		return
	}
	key := r.PathValue("key")
	if err := s.Plugins.SetKey(p, key, strings.TrimSpace(req.Value), who); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.alertAsync("Baton: plugin key changed", fmt.Sprintf("Baton: the key %s of the plugin %s was set by %s.", key, p.Manifest.Name, who))
	s.writePlugins(w)
}

func (s *Server) pluginCheck(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.allowFresh(w, r, plugins.EventKind, "starting a plugin"); !ok {
		return
	}
	p, ok := s.plugin(w, r)
	if !ok {
		return
	}
	// A page that is closed meanwhile must not leave the check half done.
	if _, err := s.Plugins.Check(context.WithoutCancel(r.Context()), p.ID); err != nil {
		writePluginErr(w, err)
		return
	}
	s.writePlugins(w)
}

// pluginSetting stores a plain setting. Like a key it decides where the plugin reads or sends, so it needs the
// passkey check.
func (s *Server) pluginSetting(w http.ResponseWriter, r *http.Request) {
	who, ok := s.allowFresh(w, r, plugins.EventKind, "changing a plugin's setting")
	if !ok {
		return
	}
	p, ok := s.plugin(w, r)
	if !ok {
		return
	}
	var req struct {
		Project string `json:"project"`
		Value   string `json:"value"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"project": "...", "value": "..."}`))
		return
	}
	if req.Project != "" && !s.PluginMay(req.Project) {
		writeErr(w, http.StatusBadRequest, errNoPluginProject)
		return
	}
	if err := s.Plugins.Store.SetSetting(p.ID, req.Project, r.PathValue("name"), req.Value, who); err != nil {
		writePluginErr(w, err)
		return
	}
	s.Plugins.End(p.ID) // the next start has the new value
	s.alertAsync("Baton: plugin setting changed", fmt.Sprintf("Baton: the setting %s of the plugin %s was changed by %s.", r.PathValue("name"), p.Manifest.Name, who))
	s.writePlugins(w)
}

// pluginTry sends a test message through the plugin's channel, or shows what its trigger would file for a
// project. It files nothing.
func (s *Server) pluginTry(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.allowFresh(w, r, plugins.EventKind, "starting a plugin"); !ok {
		return
	}
	p, ok := s.plugin(w, r)
	if !ok {
		return
	}
	var req struct {
		Part    string `json:"part"`
		Project string `json:"project"`
	}
	if err := readJSON(r, &req); err != nil || req.Part != "channel" && req.Part != "trigger" {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"part": "channel"} or {"part": "trigger", "project": "..."}`))
		return
	}
	if req.Part == "channel" {
		if err := s.Plugins.TryChannel(r.Context(), p.ID); err != nil {
			writePluginErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"titles": []string{}})
		return
	}
	ts, err := s.Plugins.TryTrigger(r.Context(), p.ID, req.Project)
	if err != nil {
		writePluginErr(w, err)
		return
	}
	titles := []string{}
	for _, t := range ts {
		titles = append(titles, backlog.CleanTitle(t.Title, 100))
	}
	writeJSON(w, map[string]any{"titles": titles})
}

var errNoPluginProject = errors.New("not a project that may use plugins") // the same answer for a hidden and an unknown one

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func (s *Server) pluginApprove(w http.ResponseWriter, r *http.Request) {
	who, ok := s.allowFresh(w, r, plugins.EventKind, "approving a plugin")
	if !ok {
		return
	}
	p, ok := s.plugin(w, r)
	if !ok {
		return
	}
	var req struct {
		Digest  string   `json:"digest"`
		Tools   []string `json:"tools"`
		Channel bool     `json:"channel"`
		Trigger bool     `json:"trigger"`
	}
	if err := readJSON(r, &req); err != nil || req.Digest == "" {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"digest": "...", "tools": ["..."]}`))
		return
	}
	if err := s.Plugins.Store.Approve(p.ID, req.Digest, req.Tools, plugins.Parts{Channel: req.Channel, Trigger: req.Trigger}, who); err != nil {
		writePluginErr(w, err)
		return
	}
	s.Plugins.Recheck(p.ID) // a part that lost its tick ends now
	s.alertAsync("Baton: plugin approved", fmt.Sprintf("Baton: the plugin %s was approved by %s: %d tool(s) or skill(s), notifications %s, proposing tasks %s.", p.Manifest.Name, who, len(req.Tools), yesNo(req.Channel), yesNo(req.Trigger)))
	s.writePlugins(w)
}

func (s *Server) pluginOn(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	bad := readJSON(r, &req) != nil || req.On == nil
	who, ok := s.giveOrTake(w, r, !bad && !*req.On, "turning a plugin on")
	if !ok {
		return
	}
	if bad {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"on": true|false}`))
		return
	}
	p, ok := s.plugin(w, r)
	if !ok {
		return
	}
	if err := s.Plugins.Store.SetOn(p.ID, *req.On, who); err != nil {
		writePluginErr(w, err)
		return
	}
	if !*req.On {
		s.Plugins.End(p.ID)
	}
	s.writePlugins(w)
}

func (s *Server) pluginProject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Project string `json:"project"`
		Allowed *bool  `json:"allowed"`
	}
	bad := readJSON(r, &req) != nil || req.Allowed == nil
	who, ok := s.giveOrTake(w, r, !bad && !*req.Allowed, "allowing a plugin in a project")
	if !ok {
		return
	}
	if bad {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"project": "...", "allowed": true|false}`))
		return
	}
	p, ok := s.plugin(w, r)
	if !ok {
		return
	}
	var err error
	if *req.Allowed {
		if !s.PluginMay(req.Project) {
			writeErr(w, http.StatusBadRequest, errNoPluginProject)
			return
		}
		err = s.Plugins.Store.AllowProject(p.ID, req.Project, who)
	} else {
		err = s.Plugins.Store.DisallowProject(p.ID, req.Project, who)
		s.Plugins.Recheck(p.ID)
	}
	if err != nil {
		writePluginErr(w, err)
		return
	}
	s.writePlugins(w)
}

// giveOrTake is the guard of a switch: taking needs the owner's identity, giving also a fresh passkey check.
func (s *Server) giveOrTake(w http.ResponseWriter, r *http.Request, take bool, what string) (string, bool) {
	if !take {
		return s.allowFresh(w, r, plugins.EventKind, what)
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
	}
	return who, ok
}
