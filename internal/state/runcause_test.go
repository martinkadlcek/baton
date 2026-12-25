package state

import (
	"path/filepath"
	"testing"
)

// 00028 reads the cause of the runs that ended before it from what Baton wrote about them.
func TestRunCauseBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baton.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP TABLE plugin_filed`, `DROP TABLE plugin_triggers`, `DROP TABLE plugin_settings`, `DELETE FROM goose_db_version WHERE version_id = 34`,
		`DROP TABLE plugin_projects`, `DROP TABLE plugin_tools`, `DROP TABLE plugins`, `DELETE FROM goose_db_version WHERE version_id = 33`,
		`DELETE FROM goose_db_version WHERE version_id = 32`,
		`DROP TABLE reminders`, `DELETE FROM goose_db_version WHERE version_id = 31`,
		`DROP TABLE run_pulls`, `DELETE FROM goose_db_version WHERE version_id = 30`,
		`DROP TABLE run_lessons`, `DELETE FROM goose_db_version WHERE version_id = 29`,
		`ALTER TABLE runs DROP COLUMN state_at`, `ALTER TABLE runs DROP COLUMN cause`, `DELETE FROM goose_db_version WHERE version_id = 28`,
		`INSERT INTO events (ts, kind, text) VALUES (1, 'run_requeued', 'T-1 interrupted by a restart; requeued (run r-restart)')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	want := map[string]string{"r-restart": "requeued", "r-cut": "", "r-infra": "requeued", "r-done": "already_done", "r-fail": ""}
	for id, reason := range map[string]string{"r-restart": "run interrupted", "r-cut": "run interrupted", "r-infra": "x (infrastructure failure; requeued)",
		"r-done": "no commit: the agent says the work is already on main (commit abc); close the item", "r-fail": "gates failed"} {
		if _, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, reason)
			VALUES (?, 'p', 'T-1', 'claude', 'm', 's', 'b', 'main', '', 'failed', 1, ?)`, id, reason); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for id, w := range want {
		var got string
		if err := db.QueryRow(`SELECT cause FROM runs WHERE id = ?`, id).Scan(&got); err != nil || got != w {
			t.Errorf("%s: cause %q %v, want %q", id, got, err, w)
		}
	}
}
