package plugins

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"baton/internal/events"
)

// The stored side of triggers and channels.

const maxSettingValue = 500

func (s *Store) fillParts(p *Plugin) error {
	p.Settings, p.Runs = map[string]map[string]string{}, map[string]TriggerRun{}
	rows, err := s.DB.Query(`SELECT project_id, name, value FROM plugin_settings WHERE plugin_id = ?`, p.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var project, name, value string
		if err := rows.Scan(&project, &name, &value); err != nil {
			_ = rows.Close()
			return err
		}
		if p.Settings[project] == nil {
			p.Settings[project] = map[string]string{}
		}
		p.Settings[project][name] = value
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	rows, err = s.DB.Query(`SELECT project_id, last_run, error, fails FROM plugin_triggers WHERE plugin_id = ?`, p.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var project string
		var at int64
		var r TriggerRun
		if err := rows.Scan(&project, &at, &r.Error, &r.Fails); err != nil {
			_ = rows.Close()
			return err
		}
		r.At = time.Unix(at, 0)
		p.Runs[project] = r
	}
	return errors.Join(rows.Err(), rows.Close())
}

// SetSetting stores a plain setting; projectID is "" for one of the whole plugin. An empty value deletes it.
func (s *Store) SetSetting(id int64, projectID, name, value, who string) error {
	p, err := s.Get(id)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(p.Manifest.Settings, func(x Setting) bool { return x.Name == name && x.PerProject == (projectID != "") }) {
		return errors.New("the plugin has no such setting")
	}
	if value = strings.TrimSpace(value); !oneLine(value) || utf8.RuneCountInString(value) > maxSettingValue {
		return fmt.Errorf("a setting is one line of at most %d characters", maxSettingValue)
	}
	if value == "" {
		_, err = s.DB.Exec(`DELETE FROM plugin_settings WHERE plugin_id = ? AND project_id = ? AND name = ?`, id, projectID, name)
	} else {
		_, err = s.DB.Exec(`INSERT INTO plugin_settings (plugin_id, project_id, name, value) VALUES (?, ?, ?, ?)
			ON CONFLICT (plugin_id, project_id, name) DO UPDATE SET value = excluded.value`, id, projectID, name, value)
	}
	if err != nil {
		return err
	}
	_ = events.Record(s.DB, EventKind, projectID, fmt.Sprintf("%s: setting %s changed by %s", p.Manifest.Name, name, who))
	return nil
}

// channelResult records how a message went.
func (s *Store) channelResult(id int64, problem string) error {
	_, err := s.DB.Exec(`UPDATE plugins SET channel_at = ?, channel_error = ? WHERE id = ?`, s.now().Unix(), problem, id)
	return err
}

// triggerResult records a run and returns how many failed in a row.
func (s *Store) triggerResult(id int64, projectID, problem string) (fails int, err error) {
	err = s.DB.QueryRow(`INSERT INTO plugin_triggers (plugin_id, project_id, last_run, error, fails) VALUES (?1, ?2, ?3, ?4, ?4 <> '')
		ON CONFLICT (plugin_id, project_id) DO UPDATE SET last_run = ?3, error = ?4, fails = CASE WHEN ?4 = '' THEN 0 ELSE fails + 1 END
		RETURNING fails`, id, projectID, s.now().Unix(), problem).Scan(&fails)
	return fails, err
}

// filedKeep is how long a key is remembered after the trigger printed it last.
const filedKeep = 180 * 24 * time.Hour

// unfiled returns the tasks whose key has not been filed for the project, and remembers that the others were
// seen again.
func (s *Store) unfiled(plugin string, projectID string, ts []Task) ([]Task, error) {
	now := s.now()
	if _, err := s.DB.Exec(`DELETE FROM plugin_filed WHERE seen_at < ?`, now.Add(-filedKeep).Unix()); err != nil {
		return nil, err
	}
	var out []Task
	seen := map[string]bool{}
	for _, t := range ts {
		if seen[t.Key] {
			continue
		}
		seen[t.Key] = true
		res, err := s.DB.Exec(`UPDATE plugin_filed SET seen_at = ? WHERE plugin = ? AND project_id = ? AND key = ?`, now.Unix(), plugin, projectID, t.Key)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			out = append(out, t)
		}
	}
	return out, nil
}

// filedToday counts what the plugin filed in the last 24 hours, in all projects.
func (s *Store) filedToday(plugin string) (n int, err error) {
	err = s.DB.QueryRow(`SELECT COUNT(*) FROM plugin_filed WHERE plugin = ? AND filed_at > ?`, plugin, s.now().Add(-24*time.Hour).Unix()).Scan(&n)
	return n, err
}

func (s *Store) filed(plugin, projectID, key, itemID string) error {
	now := s.now().Unix()
	if _, err := s.DB.Exec(`INSERT INTO plugin_filed (plugin, project_id, key, item_id, filed_at, seen_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		plugin, projectID, key, itemID, now, now); err != nil {
		return err
	}
	_ = events.Record(s.DB, EventKind, projectID, fmt.Sprintf("%s: filed %s", plugin, itemID))
	return nil
}
