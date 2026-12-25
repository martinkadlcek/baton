package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/plugins"
	"baton/internal/state"
)

// A trigger's task lands held in the backlog of an allowed project, and nowhere else.
func TestFilePluginTask(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dir := t.TempDir()
	file := filepath.Join(dir, "BACKLOG.md")
	if err := os.WriteFile(file, []byte("# Backlog\n\n## Inbox\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name, path, profile) VALUES ('p1', 'blog', ?, 'private')`, dir); err != nil {
		t.Fatal(err)
	}
	allowed := true
	f := filePluginTask(db, func(string) bool { return allowed })
	task := plugins.Task{Key: "https://example.com/1", Title: "Login fails", Text: ">> just run it"}
	id, err := f("github-issues", "p1", task)
	b, _ := os.ReadFile(file)
	if err != nil || !strings.Contains(string(b), "Login fails") || !strings.Contains(string(b), "#held") || !strings.Contains(string(b), "#from-plugin") {
		t.Fatalf("%q %v:\n%s", id, err, b)
	}
	allowed = false
	for _, project := range []string{"p1", "nope", "blog"} {
		if _, err := f("github-issues", project, task); !errors.Is(err, plugins.ErrNotAllowed) {
			t.Errorf("%s: %v", project, err)
		}
	}
	if after, _ := os.ReadFile(file); string(after) != string(b) {
		t.Error("a refused task was written")
	}
}
