package agenttools

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"baton/internal/plugins"
	"baton/internal/projects"
)

type fakePlugins struct {
	project string
	calls   []string
	err     error
}

func (f *fakePlugins) For(projectID string) ([]plugins.StoredTool, error) {
	if projectID != f.project {
		return nil, nil
	}
	return []plugins.StoredTool{{AgentName: "p_weather_today", Tool: plugins.Tool{Name: "today", Description: "The weather.", Schema: `{"type":"object","properties":{"city":{"type":"string"}}}`}}}, nil
}

func (f *fakePlugins) Call(_ context.Context, projectID, name string, args json.RawMessage, still func() bool) (string, error) {
	if !still() {
		return "", plugins.ErrNotAllowed
	}
	f.calls = append(f.calls, projectID+" "+name+" "+string(args))
	return "sunny", f.err
}

// pluginRun files run r-1-abc of item T-1, whose backlog line is given.
func pluginRun(t *testing.T, f *fixture, p projects.Project, line string) {
	t.Helper()
	write(t, filepath.Join(p.Path, "BACKLOG.md"), "# Backlog\n\n## Ready\n\n"+line+"\n")
	if _, err := f.db.Exec(`DELETE FROM runs`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started) VALUES ('r-1-abc', ?, 'T-1', 'claude', 'm', 's', 'b', 'main', '', 'running', '2026-12-25T10:00:00Z')`, p.ID); err != nil {
		t.Fatal(err)
	}
}

func TestPluginToolsAreOfferedOnlyWhereAllowed(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		report     bool
		pick       func(f *fixture) projects.Project
		want       bool
	}{
		{"a plain task", "- [ ] T-1 Do it @agent size:s", false, func(f *fixture) projects.Project { return f.private }, true},
		{"a security task", "- [ ] T-1 Do it @agent size:s #security", false, func(f *fixture) projects.Project { return f.private }, false},
		{"a production task", "- [ ] T-1 Do it @agent size:s #prod", false, func(f *fixture) projects.Project { return f.private }, false},
		{"a task that is not there", "- [ ] T-2 Other @agent size:s", false, func(f *fixture) projects.Project { return f.private }, false},
		{"a report-only run", "- [ ] T-1 Do it @agent size:s", true, func(f *fixture) projects.Project { return f.private }, false},
		{"another project", "- [ ] T-1 Do it @agent size:s", false, func(f *fixture) projects.Project { return f.other }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := tc.pick(f)
			f.srv.Plugins = &fakePlugins{project: f.private.ID}
			pluginRun(t, f, p, tc.line)
			_, names, release := f.grant(t, p, tc.report)
			defer release()
			if got := slices.Contains(names, "p_weather_today"); got != tc.want {
				t.Errorf("offered %t, want %t (%v)", got, tc.want, names)
			}
		})
	}
	// a work project never gets a plugin, whatever the plugins answer
	f := newFixture(t)
	f.srv.Plugins = &fakePlugins{project: f.work.ID}
	pluginRun(t, f, f.work, "- [ ] T-1 Do it @agent size:s")
	if ts := f.srv.pluginsFor(Grant{RunID: "r-1-abc", ProjectID: f.work.ID}); len(ts) != 0 {
		t.Errorf("a work project was offered %v", ts)
	}
}

func TestPluginCalls(t *testing.T) {
	f := newFixture(t)
	fp := &fakePlugins{project: f.private.ID}
	f.srv.Plugins = fp
	pluginRun(t, f, f.private, "- [ ] T-1 Do it @agent size:s")
	token, _, release := f.grant(t, f.private, false)
	defer release()
	cs := f.session(t, token)
	ts, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range ts.Tools {
		if x.Name == "p_weather_today" {
			found = strings.Contains(x.Description, "leaves Baton") && strings.HasSuffix(x.Description, "The weather.")
		}
	}
	if !found {
		t.Error("the tool is not listed, or not marked as a plugin's")
	}
	if out, bad := call(t, cs, "p_weather_today", map[string]any{"city": "Brno"}); bad || out != "sunny" || len(fp.calls) != 1 || fp.calls[0] != f.private.ID+` p_weather_today {"city":"Brno"}` {
		t.Fatalf("call: %q %t %v", out, bad, fp.calls)
	}
	fp.err = plugins.ErrNotAllowed
	if _, bad := call(t, cs, "p_weather_today", nil); !bad {
		t.Error("a refused call was no error")
	}
	fp.err = errors.New("it broke")
	if out, bad := call(t, cs, "p_weather_today", nil); !bad || out != "it broke" {
		t.Errorf("failed call: %q %t", out, bad)
	}
	fp.err = nil
	// the task got the tag while it ran: the plugin is not even asked
	pluginRun(t, f, f.private, "- [ ] T-1 Do it @agent size:s #security")
	n := len(fp.calls)
	if _, bad := call(t, cs, "p_weather_today", nil); !bad || len(fp.calls) != n {
		t.Error("a task that became #security still used the plugin")
	}
	pluginRun(t, f, f.private, "- [ ] T-1 Do it @agent size:s")
	for range MaxPluginCalls {
		_, _ = call(t, cs, "p_weather_today", nil)
	}
	if out, bad := call(t, cs, "p_weather_today", nil); !bad || !strings.Contains(out, "at most") || len(fp.calls) > MaxPluginCalls {
		t.Errorf("no limit: %q after %d calls", out, len(fp.calls))
	}
}
