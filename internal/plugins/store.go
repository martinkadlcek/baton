package plugins

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"baton/internal/events"
	"baton/internal/state"
)

// Slots is how many programs can be installed: the systemd units baton-plugin@1 to @16.
const Slots = 16

// EventKind is the audit event of every change to a plugin.
const EventKind = "plugin"

// Errors the API maps to 404 and 409.
var (
	ErrUnknown = errors.New("no such plugin")
	ErrChanged = errors.New("the plugin changed since this page was loaded; look at it again")
)

// Plugin is an installed plugin.
type Plugin struct {
	ID       int64
	Source   Source
	Manifest Manifest
	// Slot is the systemd slot (0 for an address).
	Slot int
	On   bool
	// Digest is what is offered now, ApprovedDigest what the owner approved.
	Digest, ApprovedDigest, ApprovedBy string
	ApprovedAt, Created                time.Time
	Problem                            string
	Tools                              []StoredTool
	Projects                           []string
	// ChannelOK and TriggerOK are the owner's ticks for those parts.
	ChannelOK, TriggerOK bool
	// ChannelAt and ChannelError tell how the last message went.
	ChannelAt    time.Time
	ChannelError string
	// Settings are the values by project ("" = the whole plugin) and name.
	Settings map[string]map[string]string
	// Runs are the trigger's last runs by project.
	Runs map[string]TriggerRun
}

// TriggerRun is how a trigger's last run for a project went.
type TriggerRun struct {
	At    time.Time
	Error string
	// Fails counts failed runs in a row.
	Fails int
}

// Parts are the owner's ticks besides the tools.
type Parts struct{ Channel, Trigger bool }

// HasMCP, HasChannel and HasTrigger say what the plugin is made of.
func (p Plugin) HasMCP() bool     { return len(p.Manifest.MCP) > 0 }
func (p Plugin) HasChannel() bool { return len(p.Manifest.Channels) > 0 }
func (p Plugin) HasTrigger() bool { return len(p.Manifest.Triggers) > 0 }

// Carries reports whether Baton's messages may go through the plugin now.
func (p Plugin) Carries() bool { return p.Usable() && p.HasChannel() && p.ChannelOK }

// Proposes reports whether the plugin may propose tasks for the project now.
func (p Plugin) Proposes(projectID string) bool {
	return p.Usable() && p.HasTrigger() && p.TriggerOK && slices.Contains(p.Projects, projectID)
}

// MissingSettings lists the settings without a value, for the whole plugin (projectID "") or for one project.
func (p Plugin) MissingSettings(projectID string) []string {
	var out []string
	for _, s := range p.Manifest.Settings {
		if s.PerProject == (projectID != "") && p.Settings[projectID][s.Name] == "" {
			out = append(out, s.Name)
		}
	}
	return out
}

// StoredTool is a tool with the owner's answer.
type StoredTool struct {
	Tool
	AgentName string
	Allowed   bool
	// Seen is false for a tool the owner has not approved in exactly this form.
	Seen bool
}

// Usable reports whether agents may use the plugin at all: on, approved as it is now, nothing wrong.
func (p Plugin) Usable() bool {
	return p.On && p.Problem == "" && p.ApprovedDigest != "" && p.ApprovedDigest == p.Digest
}

// Store keeps plugins in the state database. The caller checks who may change what.
type Store struct {
	DB  *state.DB
	Now func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) event(name, format string, a ...any) {
	_ = events.Record(s.DB, EventKind, "", name+": "+fmt.Sprintf(format, a...))
}

// tx runs f in a transaction.
func (s *Store) tx(f func(*sql.Tx) error) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Reserve files a new plugin without tools and, for a program, gives it a free slot. It offers nothing until
// SetTools, Approve and AllowProject.
func (s *Store) Reserve(src Source, m Manifest, who string) (Plugin, error) {
	mj, err := json.Marshal(m)
	if err != nil {
		return Plugin{}, err
	}
	var id int64
	err = s.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM plugins WHERE name = ?`, m.Name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("a plugin named %s is installed already; remove it first", m.Name)
		}
		var slot sql.NullInt64
		if !m.Remote() {
			used := map[int64]bool{}
			rows, err := tx.Query(`SELECT slot FROM plugins WHERE slot IS NOT NULL`)
			if err != nil {
				return err
			}
			for rows.Next() {
				var v int64
				if err := rows.Scan(&v); err != nil {
					_ = rows.Close()
					return err
				}
				used[v] = true
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			for i := int64(1); i <= Slots && !slot.Valid; i++ {
				if !used[i] {
					slot = sql.NullInt64{Int64: i, Valid: true}
				}
			}
			if !slot.Valid {
				return fmt.Errorf("all %d slots are taken; remove a plugin first", Slots)
			}
		}
		res, err := tx.Exec(`INSERT INTO plugins (name, source_kind, source_ref, source_version, source_path, manifest, slot, digest, created, created_by)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, m.Name, src.Kind, src.Ref, src.Version, src.Path, string(mj), slot, Digest(src, m, nil), s.now().Unix(), who)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return Plugin{}, err
	}
	s.event(m.Name, "installed by %s from %s %s %s; nothing is allowed yet", who, src.Kind, src.Ref, src.Version)
	return s.Get(id)
}

// SetTools records what the plugin offers now. Answers to tools that are unchanged stay as ticks, but a digest
// that differs from the approved one keeps the whole plugin from being used until the owner approves again.
// It reports whether the plugin was approved and is not any more.
func (s *Store) SetTools(id int64, tools []Tool) (lapsed bool, err error) {
	if err := checkTools(tools); err != nil {
		return false, err
	}
	p, err := s.Get(id)
	if err != nil {
		return false, err
	}
	old := map[string]string{}
	allowed := map[string]bool{}
	for _, t := range p.Tools {
		allowed[t.Name] = t.Allowed
	}
	rows, err := s.DB.Query(`SELECT name, approved_text FROM plugin_tools WHERE plugin_id = ?`, id)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var n, t string
		if err := rows.Scan(&n, &t); err != nil {
			_ = rows.Close()
			return false, err
		}
		old[n] = t
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	digest := Digest(p.Source, p.Manifest, tools)
	err = s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM plugin_tools WHERE plugin_id = ?`, id); err != nil {
			return err
		}
		for _, t := range tools {
			keep := allowed[t.Name] && old[t.Name] == t.text()
			if _, err := tx.Exec(`INSERT INTO plugin_tools (plugin_id, name, agent_name, description, schema, read_only, allowed, approved_text) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				id, t.Name, AgentToolName(p.Manifest.Name, t.Name), t.Description, t.Schema, t.ReadOnly, keep, old[t.Name]); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE plugins SET digest = ?, problem = '' WHERE id = ?`, digest, id)
		return err
	})
	if err != nil {
		return false, err
	}
	lapsed = p.ApprovedDigest != "" && p.ApprovedDigest == p.Digest && digest != p.Digest
	if lapsed {
		s.event(p.Manifest.Name, "offers something else than the owner approved; stopped until the owner approves it again")
	}
	return lapsed, nil
}

// Approve records the owner's yes to exactly digest with the named tools, and turns the plugin on.
func (s *Store) Approve(id int64, digest string, tools []string, parts Parts, who string) error {
	p, err := s.Get(id)
	if err != nil {
		return err
	}
	if digest == "" || p.Digest != digest || p.HasMCP() && len(p.Tools) == 0 || parts.Channel && !p.HasChannel() || parts.Trigger && !p.HasTrigger() {
		return ErrChanged
	}
	for i, n := range tools {
		if slices.Contains(tools[:i], n) || !slices.ContainsFunc(p.Tools, func(t StoredTool) bool { return t.Name == n }) {
			return ErrChanged
		}
	}
	err = s.tx(func(tx *sql.Tx) error {
		// only while nothing changed since Get
		res, err := tx.Exec(`UPDATE plugins SET approved_digest = digest, approved_by = ?, approved_at = ?, is_on = 1, problem = '', allow_channel = ?, allow_trigger = ? WHERE id = ? AND digest = ?`,
			who, s.now().Unix(), parts.Channel, parts.Trigger, id, digest)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(ErrChanged, err)
		}
		for _, t := range p.Tools {
			if _, err := tx.Exec(`UPDATE plugin_tools SET allowed = ?, approved_text = ? WHERE plugin_id = ? AND name = ?`,
				slices.Contains(tools, t.Name), t.text(), id, t.Name); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.event(p.Manifest.Name, "approved by %s with %d of %d tools, channel %t, trigger %t", who, len(tools), len(p.Tools), parts.Channel, parts.Trigger)
	return nil
}

// AllowProject lets the agents of a project use the plugin's approved tools (the caller checks that the
// project may have plugins); DisallowProject takes that back.
func (s *Store) AllowProject(id int64, projectID, who string) error {
	p, err := s.Get(id)
	if err != nil {
		return err
	}
	if _, err := s.DB.Exec(`INSERT INTO plugin_projects (plugin_id, project_id, allowed_by, allowed_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		id, projectID, who, s.now().Unix()); err != nil {
		return err
	}
	_ = events.Record(s.DB, EventKind, projectID, fmt.Sprintf("%s: allowed for this project by %s", p.Manifest.Name, who))
	return nil
}

// DisallowProject ends a project's use of the plugin.
func (s *Store) DisallowProject(id int64, projectID, who string) error {
	p, err := s.Get(id)
	if err != nil {
		return err
	}
	if _, err := s.DB.Exec(`DELETE FROM plugin_projects WHERE plugin_id = ? AND project_id = ?`, id, projectID); err != nil {
		return err
	}
	_ = events.Record(s.DB, EventKind, projectID, fmt.Sprintf("%s: no longer allowed for this project, by %s", p.Manifest.Name, who))
	return nil
}

// SetOn turns an approved plugin on again, or any plugin off.
func (s *Store) SetOn(id int64, on bool, who string) error {
	p, err := s.Get(id)
	if err != nil {
		return err
	}
	if on && (p.ApprovedDigest == "" || p.ApprovedDigest != p.Digest) {
		return errors.New("approve what the plugin may do first")
	}
	if _, err := s.DB.Exec(`UPDATE plugins SET is_on = ?, problem = CASE WHEN ? THEN '' ELSE problem END WHERE id = ?`, on, on, id); err != nil {
		return err
	}
	s.event(p.Manifest.Name, "turned %s by %s", map[bool]string{true: "on", false: "off"}[on], who)
	return nil
}

// SetProblem stops a plugin for a reason Baton found; it reports whether that is news.
func (s *Store) SetProblem(id int64, problem string) (bool, error) {
	res, err := s.DB.Exec(`UPDATE plugins SET problem = ? WHERE id = ? AND problem = ''`, problem, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// StopAll turns every plugin off (Stop all, /stop).
func (s *Store) StopAll(who string) (int, error) {
	res, err := s.DB.Exec(`UPDATE plugins SET is_on = 0 WHERE is_on = 1`)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err == nil && n > 0 {
		s.event("all plugins", "turned off by %s (stop all)", who)
	}
	return int(n), err
}

// Remove deletes the plugin and every permission it had.
func (s *Store) Remove(id int64, who string) error {
	p, err := s.Get(id)
	if err != nil {
		return err
	}
	if _, err := s.DB.Exec(`DELETE FROM plugins WHERE id = ?`, id); err != nil {
		return err
	}
	s.event(p.Manifest.Name, "removed by %s", who)
	return nil
}

// Get returns one plugin.
func (s *Store) Get(id int64) (Plugin, error) {
	ps, err := s.list(`WHERE id = ?`, id)
	if err != nil {
		return Plugin{}, err
	}
	if len(ps) == 0 {
		return Plugin{}, ErrUnknown
	}
	return ps[0], nil
}

// List returns every plugin by name.
func (s *Store) List() ([]Plugin, error) { return s.list(``) }

func (s *Store) list(where string, args ...any) ([]Plugin, error) {
	rows, err := s.DB.Query(`SELECT id, source_kind, source_ref, source_version, source_path, manifest, slot, is_on, digest, approved_digest, approved_by, approved_at, problem, created, allow_channel, allow_trigger, channel_at, channel_error
		FROM plugins `+where+` ORDER BY name`, args...)
	if err != nil {
		return nil, err
	}
	var out []Plugin
	for rows.Next() {
		var p Plugin
		var mj string
		var slot sql.NullInt64
		var at, created, sent int64
		if err := rows.Scan(&p.ID, &p.Source.Kind, &p.Source.Ref, &p.Source.Version, &p.Source.Path, &mj, &slot, &p.On, &p.Digest, &p.ApprovedDigest, &p.ApprovedBy, &at, &p.Problem, &created,
			&p.ChannelOK, &p.TriggerOK, &sent, &p.ChannelError); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := json.Unmarshal([]byte(mj), &p.Manifest); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("plugin %d: manifest: %w", p.ID, err)
		}
		p.Slot, p.Created = int(slot.Int64), time.Unix(created, 0)
		if at > 0 {
			p.ApprovedAt = time.Unix(at, 0)
		}
		if sent > 0 {
			p.ChannelAt = time.Unix(sent, 0)
		}
		out = append(out, p)
	}
	// closed before the next query: the state database has one connection
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.fill(&out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) fill(p *Plugin) error {
	rows, err := s.DB.Query(`SELECT name, agent_name, description, schema, read_only, allowed, approved_text FROM plugin_tools WHERE plugin_id = ? ORDER BY name`, p.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var t StoredTool
		var seen string
		if err := rows.Scan(&t.Name, &t.AgentName, &t.Description, &t.Schema, &t.ReadOnly, &t.Allowed, &seen); err != nil {
			_ = rows.Close()
			return err
		}
		t.Seen = seen == t.text()
		p.Tools = append(p.Tools, t)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	rows, err = s.DB.Query(`SELECT project_id FROM plugin_projects WHERE plugin_id = ? ORDER BY project_id`, p.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		p.Projects = append(p.Projects, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return s.fillParts(p)
}

// SecretName is the credentials store's name of a plugin's key. A plugin's name holds no double dash, so the
// first one ends it and two plugins never share a key.
func SecretName(plugin, key string) string {
	return "plugin-" + plugin + "--" + strings.ToLower(strings.ReplaceAll(key, "_", "-"))
}
