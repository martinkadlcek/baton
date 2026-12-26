package dispatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/brain"
	"baton/internal/projects"
)

type fakeToolsGrantor struct {
	grants   []string // "project:reportOnly"
	released int
	err      error
}

func (g *fakeToolsGrantor) GrantTools(runID, projectID string, reportOnly, noBrain, withPlugins bool) (string, string, []string, func(), error) {
	if g.err != nil {
		return "", "", nil, nil, g.err
	}
	g.grants = append(g.grants, projectID+":"+map[bool]string{true: "report", false: "full"}[reportOnly]+map[bool]string{true: ":nobrain"}[noBrain])
	names := []string{"brain_search", "brain_read", "backlog_add", "decision_propose"}
	if reportOnly {
		names = names[:2]
	}
	if noBrain {
		names = names[2:]
	}
	return "http://127.0.0.1:7423/mcp", strings.Repeat("0c", 32), names, func() { g.released++ }, nil
}

// T-74: a remote run on a runner with the feature carries its project's agent tools (URL, token, names)
// and a prompt section naming them; the grant ends with the run. Without the feature, or without a
// grantor, or when the grant fails, the run goes ahead without tools.
func TestRemoteRunCarriesAgentTools(t *testing.T) {
	for _, tc := range []struct {
		name      string
		features  []string
		grantor   bool
		grantErr  error
		wantTools bool
	}{
		{"granted", []string{FeatureEgress, FeatureAgentTools}, true, nil, true},
		{"runner without the feature", []string{FeatureEgress}, true, nil, false},
		{"no grantor (local role)", []string{FeatureEgress, FeatureAgentTools}, false, nil, false},
		{"grant fails", []string{FeatureEgress, FeatureAgentTools}, true, errors.New("not listening"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
			fr := &featureRemote{fakeRemote: newFakeRemote(t), features: tc.features}
			d := f.remoteDispatcher(fr.fakeRemote)
			d.Remote = fr
			g := &fakeToolsGrantor{err: tc.grantErr}
			if tc.grantor {
				d.AgentTools = g
			}
			if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if len(fr.reqs) != 1 {
				t.Fatalf("%d requests", len(fr.reqs))
			}
			req := fr.reqs[0]
			if !tc.wantTools {
				if req.AgentToolsURL != "" || req.AgentToolsToken != "" || len(req.AgentTools) != 0 || strings.Contains(req.Prompt, "mcp__batonrun__") {
					t.Fatalf("tools without a grant: %+v", req.AgentTools)
				}
				return
			}
			if req.AgentToolsURL != "http://127.0.0.1:7423/mcp" || len(req.AgentToolsToken) != 64 || len(req.AgentTools) != 4 {
				t.Fatalf("request tools: %q %d %v", req.AgentToolsURL, len(req.AgentToolsToken), req.AgentTools)
			}
			if !strings.Contains(req.Prompt, "mcp__batonrun__backlog_add") || strings.Contains(req.Prompt, req.AgentToolsToken) {
				t.Fatalf("prompt does not name the tools or carries the token:\n%s", req.Prompt)
			}
			if len(g.grants) != 1 || g.grants[0] != p.ID+":full" || g.released != 1 {
				t.Fatalf("grants %v released %d", g.grants, g.released)
			}
		})
	}
}

// A no-tools run (the autopilot's review agent) never gets agent tools.
func TestNoToolsRunGetsNoAgentTools(t *testing.T) {
	d := &Dispatcher{AgentTools: &fakeToolsGrantor{}}
	fr := &featureRemote{fakeRemote: newFakeRemote(t), features: []string{FeatureAgentTools}}
	d.Remote = fr
	req, release := d.withAgentTools(context.Background(), RemoteRequest{RunID: "r-1", NoTools: true, ReportOnly: true, Tool: ToolClaude})
	defer release()
	if req.AgentToolsURL != "" || len(req.AgentTools) != 0 {
		t.Fatalf("no-tools run got tools: %+v", req)
	}
}

// AgentToolsPrompt names the granted tools only.
func TestAgentToolsPrompt(t *testing.T) {
	report := AgentToolsPrompt([]string{"brain_search", "brain_read"})
	if !strings.Contains(report, "mcp__batonrun__brain_read") || strings.Contains(report, "backlog_add") {
		t.Fatalf("report prompt:\n%s", report)
	}
	full := AgentToolsPrompt([]string{"brain_search", "brain_read", "backlog_add", "decision_propose"})
	if !strings.Contains(full, "mcp__batonrun__decision_propose") || !strings.Contains(full, "held") {
		t.Fatalf("full prompt:\n%s", full)
	}
}

// T-74: a remote routine run reads its brain note from the vault file (no brain_read exists without
// Baton's tools) and, with the tools granted, gets the report-only set (the brain tools only).
func TestRemoteRoutinePromptAndReportTools(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	vault := t.TempDir()
	note := filepath.Join(vault, "02_Projects", "Alpha", "Alpha.md")
	if err := os.MkdirAll(filepath.Dir(note), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(note, []byte("# Alpha\n## Status\nok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetBrainNote(f.db, p.ID, "02_Projects/Alpha/Alpha.md"); err != nil {
		t.Fatal(err)
	}
	fr := &featureRemote{fakeRemote: newFakeRemote(t), features: []string{FeatureEgress, FeatureAgentTools, FeatureVaultAllowlist + vault}}
	fr.agent = func(string, RemoteRequest) RemoteResult { return RemoteResult{Summary: "report"} }
	d := f.remoteDispatcher(fr.fakeRemote)
	d.Remote = fr
	d.Vault = brain.Vault{Root: vault}
	g := &fakeToolsGrantor{}
	d.AgentTools = g
	if _, err := d.RunRoutine(context.Background(), routineJob(p)); err != nil {
		t.Fatal(err)
	}
	req := fr.reqs[0]
	if strings.Contains(req.Prompt, "via brain_read") || !strings.Contains(req.Prompt, note) {
		t.Fatalf("routine prompt:\n%s", req.Prompt)
	}
	if len(g.grants) != 1 || g.grants[0] != p.ID+":report" || len(req.AgentTools) != 2 || strings.Contains(req.Prompt, "backlog_add") {
		t.Fatalf("grants %v tools %v prompt:\n%s", g.grants, req.AgentTools, req.Prompt)
	}
}

// toolsRemote is a runner with the agent-tools feature whose Run is the test's.
type toolsRemote struct {
	*fakeRemote
	run func(ctx context.Context, req RemoteRequest) (RemoteResult, error)
}

func (r *toolsRemote) Features(context.Context) ([]string, error) {
	return []string{FeatureEgress, FeatureAgentTools}, nil
}

func (r *toolsRemote) Run(ctx context.Context, req RemoteRequest) (RemoteResult, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	r.mu.Unlock()
	return r.run(ctx, req)
}

// T-74 review: the grant ends however the run ends: the runner unreachable, the run cancelled.
func TestAgentToolsReleasedOnErrorAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(ctx context.Context, cancel func()) (RemoteResult, error)
	}{
		{"runner error", func(context.Context, func()) (RemoteResult, error) {
			return RemoteResult{}, errors.New("runner: connection refused")
		}},
		{"cancelled", func(ctx context.Context, cancel func()) (RemoteResult, error) {
			cancel()
			<-ctx.Done()
			return RemoteResult{}, ctx.Err()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tr := &toolsRemote{fakeRemote: newFakeRemote(t)}
			tr.run = func(rctx context.Context, _ RemoteRequest) (RemoteResult, error) { return tc.run(rctx, cancel) }
			d := f.remoteDispatcher(tr.fakeRemote)
			d.Remote = tr
			d.CancelPollEvery, d.CancelPollMax = time.Millisecond, 50*time.Millisecond
			g := &fakeToolsGrantor{}
			d.AgentTools = g
			if _, err := d.RunNow(ctx, p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if len(g.grants) == 0 || g.released != len(g.grants) {
				t.Fatalf("grants %v released %d", g.grants, g.released)
			}
		})
	}
}

// T-74 review: a run routed to another provider (a profile) gets no brain tools and its prompt names
// no vault file; a brain note outside the folders agents may read is never named to a runner's agent.
func TestRemoteBrainNote(t *testing.T) {
	for _, tc := range []struct {
		note, profile string
		want          bool
	}{
		{"02_Projects/Alpha/Alpha.md", "", true},
		{"06_Knowledge/Go.md", "", true},
		{"02_Projects/Alpha/Alpha.md", "deepseek", false},
		{"01_Context/People/X.md", "", false},
		{"09_Archive/chat.md", "", false},
		{"06_Knowledge/Digests/d.md", "", false},
		{"02_Projects/../09_Archive/chat.md", "", false},
	} {
		if got := remoteBrainNote(tc.note, tc.profile); got != tc.want {
			t.Errorf("remoteBrainNote(%q, %q) = %v", tc.note, tc.profile, got)
		}
	}
	d := &Dispatcher{AgentTools: &fakeToolsGrantor{}}
	fr := &featureRemote{fakeRemote: newFakeRemote(t), features: []string{FeatureAgentTools}}
	d.Remote = fr
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	d.DB = f.db
	f.insertRun("r-9", p.ID, "T-1", ToolClaude, StateRunning, day, 0, 0)
	req, release := d.withAgentTools(context.Background(), RemoteRequest{RunID: "r-9", Tool: ToolClaude, Profile: "openrouter"})
	defer release()
	if slices.Contains(req.AgentTools, "brain_read") || len(req.AgentTools) != 2 || strings.Contains(req.Prompt, "brain_read") {
		t.Fatalf("profile run tools %v prompt %q", req.AgentTools, req.Prompt)
	}
}

// A guide is advice the agent may follow; what a plugin's tool answers never is.
func TestAgentToolsPromptGuides(t *testing.T) {
	guide := AgentToolsPrompt([]string{"p__house_upgrades"})
	if !strings.Contains(guide, "a guide the owner approved") || !strings.Contains(guide, "these rules come first") {
		t.Errorf("guide: %s", guide)
	}
	if tool := AgentToolsPrompt([]string{"p_house_upgrades"}); strings.Contains(tool, "a guide the owner approved") {
		t.Errorf("a tool passes as a guide: %s", tool)
	}
}
