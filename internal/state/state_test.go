package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenMigrates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "s.sqlite")
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"projects", "proposals", "usage_files", "usage", "sessions", "events", "gate_runs", "gate_policy", "applies",
		"auth_passkeys", "auth_recovery", "auth_sessions", "auth_enroll", "auth_failures", "connectors", "devices",
		"sat_seen", "sat_commands", "sat_outbox", "project_keys", "project_home", "remote_spend"}
	for _, tbl := range want {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s missing (%v)", tbl, err)
		}
	}
	_ = db.Close()
	db2, err := Open(p)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	_ = db2.Close()
}

// A path with URI characters ('#', '?', '%') opens exactly that file: before
// the escape, everything after '#' was dropped, so two such paths shared one
// database.
func TestOpenPathWithURICharacters(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a#one", "a#two", "q?x=1", "pct%41"} {
		p := filepath.Join(dir, name, "s.sqlite")
		db, err := Open(p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := db.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (1, 'x', '', ?)`, name); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM events`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: %d events (%v), want 1: the file is shared", name, n, err)
		}
		_ = db.Close()
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s: database not at its path: %v", name, err)
		}
	}
}

// A dev database that ran the visibility migration as 00011 (before it was
// renumbered to 00012) opens: main's 00011 is applied and 00012 recorded.
func TestRepairVisibility11(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baton.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Turn it into the old state: visibility schema under version 11, no
	// sat_brain_seen, no version 12.
	// Only version 12 goes: later migrations (00013 on) stay applied with their schema.
	for _, q := range []string{`DROP TABLE sat_brain_seen`, `DELETE FROM goose_db_version WHERE version_id = 12`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	db, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	var seen, v12 int
	_ = db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'sat_brain_seen'`).Scan(&seen)
	_ = db.QueryRow(`SELECT COUNT(*) FROM goose_db_version WHERE version_id = 12 AND is_applied`).Scan(&v12)
	if seen != 1 || v12 != 1 {
		t.Fatalf("sat_brain_seen %d, version 12 %d", seen, v12)
	}
	if _, err := db.Exec(`INSERT INTO plan_limits (tool, ts) VALUES ('claude', 1)`); err != nil {
		t.Fatal(err)
	}
}

// A "#", "?" or "%" in the path stays part of the file name.
// A directory name with URI characters holds the database itself, nothing beside it.
func TestOpenPathWithURICharsInDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a#b?c%41d")
	p := filepath.Join(dir, "state.sqlite")
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("database not at its path: %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Dir(dir)); len(ents) != 1 {
		t.Fatalf("extra files beside it: %v", ents)
	}
}

// A database from before T-49 (no project_home.base_branch) migrates with every server-homed row on main;
// a new row defaults to main too. Only an adopted repo's own default branch is ever stored otherwise.
func TestBaseBranchMigrationDefaultsOldRowsToMain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baton.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Turn it into the state before 00023: the column is gone and version 23 is not recorded. Later
	// migrations (T-51's 00024, T-56's 00025, T-69's 00026, T-64's 00027, T-85's 00028, T-78's 00029, T-77's 00030, T-79's 00031, 00032, T-114's 00033, 00034) are undone too: goose refuses a database whose version 23 is missing
	// below a recorded 24.
	for _, q := range []string{
		`DROP TABLE plugin_filed`, `DROP TABLE plugin_triggers`, `DROP TABLE plugin_settings`, `DELETE FROM goose_db_version WHERE version_id = 34`,
		`DROP TABLE plugin_projects`, `DROP TABLE plugin_tools`, `DROP TABLE plugins`, `DELETE FROM goose_db_version WHERE version_id = 33`,
		`DELETE FROM goose_db_version WHERE version_id = 32`,
		`DROP TABLE reminders`, `DELETE FROM goose_db_version WHERE version_id = 31`,
		`DROP TABLE run_pulls`, `DELETE FROM goose_db_version WHERE version_id = 30`,
		`DROP TABLE run_lessons`, `DELETE FROM goose_db_version WHERE version_id = 29`,
		`ALTER TABLE runs DROP COLUMN state_at`, `ALTER TABLE runs DROP COLUMN cause`, `DELETE FROM goose_db_version WHERE version_id = 28`,
		`ALTER TABLE breaker_infra DROP COLUMN item_id`, `DELETE FROM goose_db_version WHERE version_id = 27`,
		`DROP TABLE project_agent_web`, `DROP TABLE remote_branch_deletes`, `DROP TABLE budget_alerts`, `DROP TABLE item_retries`,
		`ALTER TABLE runs DROP COLUMN gated_sha`, `DELETE FROM goose_db_version WHERE version_id = 26`,
		`DROP TABLE breaker_infra`, `DROP TABLE breaker_projects`, `DELETE FROM goose_db_version WHERE version_id = 25`,
		`ALTER TABLE auth_sessions DROP COLUMN passkey_at`,
		`DROP TABLE autopilot_reviews`,
		`DROP TABLE autopilot_projects`,
		`DELETE FROM goose_db_version WHERE version_id = 24`,
		`ALTER TABLE project_home DROP COLUMN base_branch`,
		`ALTER TABLE home_moves DROP COLUMN cloning_at`,
		`ALTER TABLE home_moves DROP COLUMN base_branch`,
		`INSERT INTO home_moves (key, device, local_id, created) VALUES ('baton/pending', 'd', 'l', 1)`,
		`DELETE FROM goose_db_version WHERE version_id = 23`,
		`INSERT INTO project_home (project_id, home, forgejo_repo) VALUES ('old-a', 'server', 'baton/a')`,
		`INSERT INTO project_home (project_id, home) VALUES ('old-b', 'local')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	_ = db.Close()
	db, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`INSERT INTO project_home (project_id, home) VALUES ('new', 'server')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO project_home (project_id, home, base_branch) VALUES ('adopted', 'server', 'server-production-state')`); err != nil {
		t.Fatal(err)
	}
	var pending string
	var cloning int
	if err := db.QueryRow(`SELECT base_branch, cloning_at FROM home_moves WHERE key = 'baton/pending'`).Scan(&pending, &cloning); err != nil || pending != "main" || cloning != 0 {
		t.Errorf("a pending move from before = base %q cloning_at %d %v, want main and 0", pending, cloning, err)
	}
	for id, want := range map[string]string{"old-a": "main", "old-b": "main", "new": "main", "adopted": "server-production-state"} {
		var got string
		if err := db.QueryRow(`SELECT base_branch FROM project_home WHERE project_id = ?`, id).Scan(&got); err != nil || got != want {
			t.Errorf("base_branch of %s = %q %v, want %q", id, got, err, want)
		}
	}
}

// T-56: OpenNoMigrate (baton drain, run by deploy.sh with the new binary while the old one serves
// the database) must not apply a migration: the pre-deploy copy has to hold the old schema.
func TestOpenNoMigrateChangesNoSchema(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.sqlite")
	if err := os.WriteFile(p, nil, 0o600); err != nil { // an empty file is an empty SQLite database
		t.Fatal(err)
	}
	db, err := OpenNoMigrate(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("OpenNoMigrate created %d tables", n)
	}
}

// A first deploy has no database yet: OpenNoMigrate refuses and creates nothing (not the file, not its
// directory), so `baton drain on` fails clearly instead of on a missing settings table.
func TestOpenNoMigrateRefusesMissingFile(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{filepath.Join(dir, "state.sqlite"), filepath.Join(dir, "sub", "state.sqlite")} {
		db, err := OpenNoMigrate(p)
		if err == nil {
			_ = db.Close()
			t.Fatalf("OpenNoMigrate(%s) opened a missing database", p)
		}
		if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), p) {
			t.Fatalf("error %v: want one naming %s and wrapping ErrNotExist", err, p)
		}
	}
	ents, err := os.ReadDir(dir)
	if err != nil || len(ents) != 0 {
		t.Fatalf("OpenNoMigrate created %v (err %v)", ents, err)
	}
}

func freshMarker(t *testing.T, db *DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM settings WHERE key = ?`, KeyFreshInstall).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Only a database Open creates carries the new-install row; reopening it, or opening a database
// that already ran migrations (an existing install, with or without the row removed), never adds it.
func TestOpenMarksOnlyANewDatabase(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.sqlite")
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if freshMarker(t, db) != 1 {
		t.Fatal("a new database has no new-install row")
	}
	if _, err := db.Exec(`DELETE FROM settings WHERE key = ?`, KeyFreshInstall); err != nil { // consumed by the first serve
		t.Fatal(err)
	}
	_ = db.Close()
	db, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if freshMarker(t, db) != 0 {
		t.Error("reopening an existing database marked it as new")
	}
}

func TestOpenNoMigrateNeverMarks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.sqlite")
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`DELETE FROM settings WHERE key = ?`, KeyFreshInstall)
	_ = db.Close()
	db, err = OpenNoMigrate(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if freshMarker(t, db) != 0 {
		t.Error("OpenNoMigrate marked the database")
	}
}

// 00032 copies routines and their runs: nothing may be lost, and ids are never used again.
func TestRoutineTablesSurviveTheRebuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO routines (id, name, kind, schedule, created, updated) VALUES (7, 'a', 'report', '{}', 1, 1), (9, 'gone', 'plan', '{}', 1, 1)`,
		`INSERT INTO routine_runs (id, routine_id, state, origin, started) VALUES (3, 7, 'done', 'manual', 1)`,
		`DELETE FROM routines WHERE id = 9`,
		`DROP TABLE plugin_filed`, `DROP TABLE plugin_triggers`, `DROP TABLE plugin_settings`, `DELETE FROM goose_db_version WHERE version_id = 34`,
		`DROP TABLE plugin_projects`, `DROP TABLE plugin_tools`, `DROP TABLE plugins`, `DELETE FROM goose_db_version WHERE version_id = 33`,
		`DELETE FROM goose_db_version WHERE version_id = 32`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var runs int
	if err := db.QueryRow(`SELECT COUNT(*) FROM routine_runs rr JOIN routines r ON r.id = rr.routine_id WHERE rr.id = 3 AND r.id = 7`).Scan(&runs); err != nil || runs != 1 {
		t.Fatalf("runs = %d, %v", runs, err)
	}
	res, err := db.Exec(`INSERT INTO routines (name, builtin, kind, schedule, created, updated) VALUES ('u', 'unused', 'unused', '{}', 1, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := res.LastInsertId(); id != 10 {
		t.Errorf("new id = %d, want 10 (9 was used)", id)
	}
	if _, err := db.Exec(`DELETE FROM routines WHERE id = 7`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM routine_runs`).Scan(&runs); err != nil || runs != 0 {
		t.Errorf("the runs of a deleted routine stay: %d, %v", runs, err)
	}
}
