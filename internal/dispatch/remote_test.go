package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/gate"
	"baton/internal/gitident"
	"baton/internal/projects"
)

// fakeRemote plays the runner: it clones the request's repo into the agent
// home, lets agent change the clone, and bundles the branch, as `baton
// runner` does as user baton-agent.
type fakeRemote struct {
	t     *testing.T
	home  string
	agent func(work string, req RemoteRequest) RemoteResult // nil = one commit, gate passes
	// bundleRevs overrides the revs bundled (default: the branch ^start).
	bundleRevs func(req RemoteRequest) []string

	// vaultRoot, when set, is the vault the runner reports masked (runner feature vault-allowlist).
	vaultRoot string

	mu       sync.Mutex
	reqs     []RemoteRequest
	alive    []string
	aliveErr error
	canceled []string
	released []string
}

func (f *fakeRemote) Run(ctx context.Context, req RemoteRequest) (RemoteResult, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	work := filepath.Join(f.home, "work", req.RunID)
	if err := os.MkdirAll(filepath.Dir(work), 0o755); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, f.home, "clone", "-q", "--no-hardlinks", "--no-checkout", req.Repo, work)
	git(f.t, work, "checkout", "-q", "-b", req.Branch, req.StartSHA)
	res := RemoteResult{USD: 0.5, Summary: "did it", Gate: &RemoteGate{Results: []gate.Result{{Check: "go-test", OK: true, Blocking: true}}}}
	if f.agent != nil {
		res = f.agent(work, req)
	} else {
		if err := os.WriteFile(filepath.Join(work, "thing.txt"), []byte(req.RunID+"\n"), 0o644); err != nil {
			f.t.Fatal(err)
		}
		git(f.t, work, "add", "-A")
		git(f.t, work, "commit", "-q", "-m", "agent work")
	}
	// The runner names the commit it gated (the branch head after the agent).
	if res.Gate != nil && res.Gate.Tip == "" {
		res.Gate.Tip = git(f.t, work, "rev-parse", "refs/heads/"+req.Branch)
	}
	if git(f.t, work, "rev-parse", "HEAD") != req.StartSHA {
		revs := []string{"refs/heads/" + req.Branch, "^" + req.StartSHA}
		if f.bundleRevs != nil {
			revs = f.bundleRevs(req)
		}
		out := filepath.Join(f.home, "out", req.RunID+".bundle")
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			f.t.Fatal(err)
		}
		git(f.t, work, append([]string{"bundle", "create", "-q", out}, revs...)...)
		res.Bundle = out
	}
	res.LogDir = filepath.Join(f.home, "logs", req.RunID)
	_ = os.RemoveAll(work)
	return res, ctx.Err()
}

// Features: the runner of the same build, which has the egress feature (the web policy travels with it).
func (f *fakeRemote) Features(context.Context) ([]string, error) {
	if f.vaultRoot != "" {
		return []string{FeatureEgress, FeatureVaultAllowlist + f.vaultRoot}, nil
	}
	return []string{FeatureEgress}, nil
}

func (f *fakeRemote) Alive(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.alive), f.aliveErr
}

func (f *fakeRemote) Cancel(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canceled = append(f.canceled, id)
	return nil
}

func (f *fakeRemote) Release(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, id)
	return nil
}

// remoteDispatcher is a server-role dispatcher whose runs go to fr. Its
// Runner and Check fail the test: nothing may run in process.
func (f *fixture) remoteDispatcher(fr *fakeRemote) *Dispatcher {
	f.cfg.Role = config.RoleServer
	f.cfg.Server.AgentHome = fr.home
	return &Dispatcher{
		DB: f.db, Cfg: f.cfg, Remote: fr,
		Token: func() (string, error) { return "tok-claude", nil },
		Runner: func(string) Runner {
			f.t.Error("in-process runner used in the server role")
			return &fakeRunner{}
		},
		Check: func(context.Context, string) (bool, string) {
			f.t.Error("Baton ran the gate itself")
			return false, ""
		},
		Now: func() time.Time { return day },
	}
}

func newFakeRemote(t *testing.T) *fakeRemote {
	return &fakeRemote{t: t, home: filepath.Join(t.TempDir(), "agent")}
}

// TestRemotePromptNamesVaultFile: an agent in the runner has no brain MCP, so
// its prompt names the brain note's file in the vault (which baton-agent may
// read) instead of brain_read.
func TestRemotePromptNamesVaultFile(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
	vault := t.TempDir()
	note := filepath.Join(vault, "02_Projects", "Alpha", "Alpha.md")
	if err := os.MkdirAll(filepath.Dir(note), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(note, []byte("# Alpha\n## Status\nok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stored as typed: the vault trims and cleans it, and so must the prompt.
	if err := projects.SetBrainNote(f.db, p.ID, " 02_Projects/./Alpha/Alpha.md "); err != nil {
		t.Fatal(err)
	}
	fr := newFakeRemote(t)
	fr.vaultRoot = vault
	d := f.remoteDispatcher(fr)
	d.Vault = brain.Vault{Root: vault, LockDir: t.TempDir()}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if len(fr.reqs) != 1 {
		t.Fatalf("requests = %d", len(fr.reqs))
	}
	if pr := fr.reqs[0].Prompt; !strings.Contains(pr, note) || strings.Contains(pr, "brain_read") {
		t.Fatalf("prompt does not name the vault file %s (or still names brain_read):\n%s", note, pr)
	}
}

// T-74 review M2: a runner that does not show the vault allowlist for Baton's vault (an old unit, or a
// vault_path the unit does not cover) gets no vault file named, and the owner gets the ops alert; once it
// shows it, the alert is cleared.
func TestRemotePromptNeedsTheVaultAllowlist(t *testing.T) {
	for _, tc := range []struct {
		name, reported string
		named          bool
	}{
		{"no allowlist", "", false},
		{"another vault masked", "/srv/baton/vault", false},
		{"this vault masked", "self", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
			vault := t.TempDir()
			note := filepath.Join(vault, "02_Projects", "Alpha", "Alpha.md")
			if err := os.MkdirAll(filepath.Dir(note), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(note, []byte("# Alpha\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := projects.SetBrainNote(f.db, p.ID, "02_Projects/Alpha/Alpha.md"); err != nil {
				t.Fatal(err)
			}
			fr := newFakeRemote(t)
			fr.vaultRoot = tc.reported
			if tc.reported == "self" {
				fr.vaultRoot = vault
			}
			d := f.remoteDispatcher(fr)
			d.Vault = brain.Vault{Root: vault, LockDir: t.TempDir()}
			var reported, resolved []string
			d.Report = func(name, _ string) { reported = append(reported, name) }
			d.Resolve = func(name, _ string) { resolved = append(resolved, name) }
			if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if named := strings.Contains(fr.reqs[0].Prompt, vault); named != tc.named {
				t.Fatalf("vault named = %v, want %v:\n%s", named, tc.named, fr.reqs[0].Prompt)
			}
			if tc.named != slices.Contains(resolved, AlertVaultAllowlist) || tc.named == slices.Contains(reported, AlertVaultAllowlist) {
				t.Fatalf("reported %v resolved %v", reported, resolved)
			}
		})
	}
}

// TestRemoteRequestCarriesIdentity: the runner's commits are authored as the
// repo's identity, else the configured default, never as the runner's own
// fallback; with neither, the run does not start.
func TestRemoteRequestCarriesIdentity(t *testing.T) {
	def := config.GitCfg{Name: "Baton Default", Email: "baton@example.invalid"}
	for _, tc := range []struct {
		name        string
		repoName    string
		repoEmail   string
		def         config.GitCfg
		wantName    string
		wantEmail   string
		wantNoIdent bool
	}{
		{name: "repo identity", repoName: "Alex", repoEmail: "alex@example.invalid", def: def, wantName: "Alex", wantEmail: "alex@example.invalid"},
		{name: "repo without identity uses the default", def: def, wantName: "Baton Default", wantEmail: "baton@example.invalid"},
		{name: "no identity anywhere", wantNoIdent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
			if tc.repoName != "" {
				git(t, p.Path, "config", "user.name", tc.repoName)
				git(t, p.Path, "config", "user.email", tc.repoEmail)
			}
			f.cfg.Git = tc.def
			fr := newFakeRemote(t)
			d := f.remoteDispatcher(fr)
			synced := 0
			d.BeforeStart = func(context.Context, projects.Project) error { synced++; return nil }
			_, err := d.RunNow(context.Background(), p.ID, "T-1")
			d.Wait()
			if tc.wantNoIdent {
				if synced != 0 {
					t.Fatalf("synced with Forgejo %d times for a run that cannot start", synced)
				}
				if !errors.Is(err, gitident.ErrNoIdentity) || !strings.Contains(err.Error(), "[git] name and email") {
					t.Fatalf("err = %v, want ErrNoIdentity naming the config keys", err)
				}
				if len(fr.reqs) != 0 || f.item(p, "T-1").Status != backlog.Ready {
					t.Fatalf("the run started: %d requests, item %v", len(fr.reqs), f.item(p, "T-1").Status)
				}
				if _, gerr := GetRun(f.db, p.ID, "T-1"); !errors.Is(gerr, ErrNoRun) {
					t.Fatalf("a run row exists: %v", gerr)
				}
				return
			}
			if err != nil || len(fr.reqs) != 1 {
				t.Fatalf("RunNow = %v, %d requests", err, len(fr.reqs))
			}
			if req := fr.reqs[0]; req.AuthorName != tc.wantName || req.AuthorEmail != tc.wantEmail {
				t.Fatalf("request author = %q <%s>, want %q <%s>", req.AuthorName, req.AuthorEmail, tc.wantName, tc.wantEmail)
			}
		})
	}
}

func TestRemoteRunReachesReview(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
	if _, err := f.db.Exec(`INSERT INTO gate_policy (project_id, check_name, blocking) VALUES (?, 'ruff', 1)`, p.ID); err != nil {
		t.Fatal(err)
	}
	fr := newFakeRemote(t)
	d := f.remoteDispatcher(fr)
	base := git(t, p.Path, "rev-parse", "HEAD")
	run, err := d.RunNow(context.Background(), p.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	d.Wait()
	got, err := GetRun(f.db, p.ID, "T-1")
	if err != nil || got.State != StateReview {
		t.Fatalf("run = %+v, %v", got, err)
	}
	if st := f.item(p, "T-1").Status; st != backlog.InReview {
		t.Fatalf("item %v (%+v)", st, f.item(p, "T-1"))
	}
	if len(fr.reqs) != 1 {
		t.Fatalf("requests = %d", len(fr.reqs))
	}
	req := fr.reqs[0]
	if req.RunID != run.ID || req.Repo != p.Path || req.Branch != run.Branch || req.StartSHA != base || req.Tool != ToolClaude ||
		req.ClaudeToken != "tok-claude" || req.SessionID == "" || req.Timeout() != 20*time.Minute || req.CapUSD != 3 || !req.Gate.Policy["ruff"] {
		t.Fatalf("request = %+v", req)
	}
	if !strings.Contains(req.Prompt, filepath.Join(fr.home, "work", run.ID, "repo")) {
		t.Fatal("prompt does not name the runner's clone")
	}
	if got.Worktree != filepath.Join(fr.home, "work", run.ID, "repo") {
		t.Fatalf("worktree %q", got.Worktree)
	}
	// The branch was imported; Baton's repo has no worktree for the run.
	if git(t, p.Path, "log", "-1", "--format=%s", "refs/heads/"+run.Branch) != "agent work" {
		t.Fatal("branch not imported")
	}
	if wl := git(t, p.Path, "worktree", "list", "--porcelain"); strings.Count(wl, "worktree ") != 1 {
		t.Fatalf("Baton made a worktree:\n%s", wl)
	}
	if !strings.Contains(got.Gates, "go-test") {
		t.Fatalf("gates report %q", got.Gates)
	}
	var rows int
	_ = f.db.QueryRow(`SELECT count(*) FROM gate_runs WHERE project_id = ?`, p.ID).Scan(&rows)
	if rows != 1 {
		t.Fatalf("gate_runs rows %d, want the runner's result recorded", rows)
	}
	if !slices.Equal(fr.released, []string{run.ID}) {
		t.Fatalf("released %v", fr.released)
	}
	if _, err := os.Stat(filepath.Join(f.cfg.DataDir, "worktrees")); err == nil {
		t.Fatal("Baton created its worktrees dir")
	}
	var wt string
	_ = f.db.QueryRow(`SELECT path FROM worktrees WHERE run_id = ?`, run.ID).Scan(&wt)
	if wt != got.Worktree {
		t.Fatalf("worktree row %q (sessions in the runner's clone must map to the run)", wt)
	}
}

func TestRemoteCodexGetsNoToken(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing #codex @agent size:s"))
	fr := newFakeRemote(t)
	d := f.remoteDispatcher(fr)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if len(fr.reqs) != 1 || fr.reqs[0].Tool != ToolCodex || fr.reqs[0].ClaudeToken != "" {
		t.Fatalf("requests %+v", fr.reqs)
	}
}

func TestRemoteRunFailures(t *testing.T) {
	failing := &RemoteGate{Results: []gate.Result{{Check: "go-test", OK: false, Blocking: true, Output: "FAIL x"}}}
	commit := func(t *testing.T, work string) {
		if err := os.WriteFile(filepath.Join(work, "x.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, work, "add", "-A")
		git(t, work, "commit", "-q", "-m", "agent work")
	}
	for _, tc := range []struct {
		name       string
		agent      func(t *testing.T, work string, req RemoteRequest) RemoteResult
		bundleRevs func(req RemoteRequest) []string
		token      func() (string, error)
		want       string
		imported   bool
	}{
		{name: "gate fails", want: "gates failed", imported: true, agent: func(t *testing.T, work string, _ RemoteRequest) RemoteResult {
			commit(t, work)
			return RemoteResult{USD: 1, Gate: failing}
		}},
		{name: "timeout", want: "timeout after 20 min", imported: true, agent: func(t *testing.T, work string, _ RemoteRequest) RemoteResult {
			commit(t, work)
			return RemoteResult{USD: 1, Error: "claude: context deadline exceeded", ErrKind: ErrKindTimeout}
		}},
		{name: "agent error", want: "agent error: claude exited with 1", agent: func(*testing.T, string, RemoteRequest) RemoteResult {
			return RemoteResult{USD: 1, Error: "claude exited with 1"}
		}},
		{name: "no commit", want: "no commit on branch", agent: func(*testing.T, string, RemoteRequest) RemoteResult {
			return RemoteResult{USD: 1}
		}},
		{name: "permission denied", want: "permission denied for Bash: go test ./...; Edit: /x/y.go", agent: func(*testing.T, string, RemoteRequest) RemoteResult {
			return RemoteResult{USD: 1, Summary: "I could not run anything", Denials: []string{"Bash: go test ./...", "Edit: /x/y.go"}}
		}},
		{name: "gate not run", want: "gate did not run", imported: true, agent: func(t *testing.T, work string, _ RemoteRequest) RemoteResult {
			commit(t, work)
			return RemoteResult{USD: 1}
		}},
		{name: "bundle with another ref", want: "bundle import", agent: func(t *testing.T, work string, _ RemoteRequest) RemoteResult {
			commit(t, work)
			git(t, work, "branch", "main-evil")
			git(t, work, "commit", "-q", "--allow-empty", "-m", "evil")
			git(t, work, "branch", "-f", "main-evil", "HEAD")
			return RemoteResult{USD: 1, Gate: &RemoteGate{}}
		}, bundleRevs: func(req RemoteRequest) []string {
			return []string{"refs/heads/" + req.Branch, "refs/heads/main-evil", "^" + req.StartSHA}
		}},
		{name: "no claude token", want: "claude token", token: func() (string, error) { return "", errors.New("not set") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
			fr := newFakeRemote(t)
			if tc.agent != nil {
				fr.agent = func(work string, req RemoteRequest) RemoteResult { return tc.agent(t, work, req) }
			}
			fr.bundleRevs = tc.bundleRevs
			d := f.remoteDispatcher(fr)
			d.NoAutoRetry = true // what one failure leaves; TestRemoteTransientRetried covers the retry
			if tc.token != nil {
				d.Token = tc.token
			}
			run, err := d.RunNow(context.Background(), p.ID, "T-1")
			if err != nil {
				t.Fatal(err)
			}
			d.Wait()
			got, _ := GetRun(f.db, p.ID, "T-1")
			it := f.item(p, "T-1")
			if got.State != StateFailed || it.Status != backlog.Blocked || !strings.Contains(got.Reason, tc.want) {
				t.Fatalf("run %s %q, item %v; want failed with %q", got.State, got.Reason, it.Status, tc.want)
			}
			if !strings.Contains(note(it, backlog.KeyBlocked), filepath.Join(fr.home, "logs", run.ID, "agent.log")) {
				t.Fatalf("blocked note %q does not point at the runner's log", note(it, backlog.KeyBlocked))
			}
			_, err = Git(context.Background(), nil, p.Path, "rev-parse", "--verify", "--quiet", "refs/heads/"+run.Branch)
			if (err == nil) != tc.imported {
				t.Fatalf("branch in Baton's repo: %v, want %v", err == nil, tc.imported)
			}
			if tc.token != nil && len(fr.reqs) != 0 {
				t.Fatal("a Claude run went to the runner without a token")
			}
		})
	}
}

func TestRemoteRecoverAsksRunner(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 a @agent size:s", "- [ ] T-2 b @agent size:s", "- [ ] T-3 c @agent size:s"))
	fr := newFakeRemote(t)
	d := f.remoteDispatcher(fr)
	now := day
	d.Now = func() time.Time { return now }
	f.insertRun("r-alive", p.ID, "T-1", "claude", StateRunning, now.Add(-10*time.Minute), 0, 0)
	f.insertRun("r-gone", p.ID, "T-2", "claude", StateRunning, now.Add(-10*time.Minute), 0, 0)
	f.insertRun("r-late", p.ID, "T-3", "claude", StateRunning, now.Add(-5*time.Hour), 0, 0)
	fr.alive = []string{"r-alive", "r-late"}
	if _, err := d.Recover(now); err != nil {
		t.Fatal(err)
	}
	state := func(id string) string {
		r, err := getRunByID(f.db, id)
		if err != nil {
			t.Fatal(err)
		}
		return r.State
	}
	if state("r-alive") != StateRunning || state("r-gone") != StateFailed || state("r-late") != StateFailed {
		t.Fatalf("states alive=%s gone=%s late=%s", state("r-alive"), state("r-gone"), state("r-late"))
	}
	if !slices.Equal(fr.canceled, []string{"r-late"}) {
		t.Fatalf("canceled %v, want the run past its deadline", fr.canceled)
	}
	// The runner unreachable: nothing it runs survives it, so the run fails.
	fr.aliveErr = errors.New("connection refused")
	if _, err := d.Recover(now); err != nil {
		t.Fatal(err)
	}
	if state("r-alive") != StateFailed {
		t.Fatal("run kept although the runner is unreachable")
	}
}

// A run the runner finished (or cancelled) while Baton was down left its
// bundle in out/: recovery fails the run and imports the branch, so a rerun
// continues from the agent's commits. Bundles of unknown or still running
// runs are left alone.
func TestRemoteRecoverImportsLeftBundle(t *testing.T) {
	t.Run("interrupted", func(t *testing.T) { recoverLeftBundle(t, "", ReasonInterrupted) })
	t.Run("stopped by the owner", func(t *testing.T) { recoverLeftBundle(t, CauseStopped, ReasonStopped) })
}

func recoverLeftBundle(t *testing.T, cause, reason string) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 a @agent size:s", "- [ ] T-2 b @agent size:s"))
	fr := newFakeRemote(t)
	d := f.remoteDispatcher(fr)
	now := day
	d.Now = func() time.Time { return now }
	start := git(t, p.Path, "rev-parse", "HEAD")
	const branch = "baton/T-1-a"
	// What the runner left: a clone with one commit on the branch, bundled.
	clone := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(clone), "clone", "-q", "--no-hardlinks", p.Path, clone)
	git(t, clone, "checkout", "-q", "-b", branch, start)
	if err := os.WriteFile(filepath.Join(clone, "thing.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "commit", "-q", "-m", "agent work")
	head := git(t, clone, "rev-parse", "HEAD")
	out := filepath.Join(fr.home, "out")
	if err := os.MkdirAll(out, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"r-1-aaaaaa", "r-2-bbbbbb", "r-9-cccccc"} {
		git(t, clone, "bundle", "create", "-q", filepath.Join(out, id+".bundle"), "refs/heads/"+branch, "^"+start)
	}
	f.insertRun("r-1-aaaaaa", p.ID, "T-1", "claude", StateRunning, now.Add(-10*time.Minute), 0, 0)
	f.insertRun("r-2-bbbbbb", p.ID, "T-2", "claude", StateRunning, now.Add(-10*time.Minute), 0, 0)
	for _, id := range []string{"r-1-aaaaaa", "r-2-bbbbbb"} {
		if _, err := f.db.Exec(`UPDATE runs SET worktree = ?, branch = ?, start_sha = ?, cause = ? WHERE id = ?`,
			filepath.Join(fr.home, "work", id), branch, start, cause, id); err != nil {
			t.Fatal(err)
		}
	}
	fr.alive = []string{"r-2-bbbbbb"} // still running in the runner
	if _, err := d.Recover(now); err != nil {
		t.Fatal(err)
	}
	if r, _ := getRunByID(f.db, "r-1-aaaaaa"); r.State != StateFailed || r.Reason != reason+"; the branch was imported from the runner's bundle" {
		t.Fatalf("run r-1: %+v", r)
	}
	if got := git(t, p.Path, "rev-parse", "refs/heads/"+branch); got != head {
		t.Fatalf("branch = %s, want the bundle's head %s", got, head)
	}
	if !slices.Equal(fr.released, []string{"r-1-aaaaaa"}) {
		t.Fatalf("released %v, want only the recovered run", fr.released)
	}
	// Again: nothing new is imported or released.
	if _, err := d.Recover(now); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fr.released, []string{"r-1-aaaaaa"}) {
		t.Fatalf("released %v after a second recovery", fr.released)
	}
}

// A routine run's bundle left in the runner's out directory is released after a crash and never
// imported: no branch appears in Baton's repo.
func TestRemoteRecoverReleasesRoutineBundleWithoutImport(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 a @agent size:s"))
	fr := newFakeRemote(t)
	d := f.remoteDispatcher(fr)
	now := day
	d.Now = func() time.Time { return now }
	start := git(t, p.Path, "rev-parse", "HEAD")
	const branch = "baton/R-7-report"
	clone := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(clone), "clone", "-q", "--no-hardlinks", p.Path, clone)
	git(t, clone, "checkout", "-q", "-b", branch, start)
	if err := os.WriteFile(filepath.Join(clone, "thing.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "commit", "-q", "-m", "agent work")
	out := filepath.Join(fr.home, "out")
	if err := os.MkdirAll(out, 0o750); err != nil {
		t.Fatal(err)
	}
	const id = "r-7-aaaaaa"
	git(t, clone, "bundle", "create", "-q", filepath.Join(out, id+".bundle"), "refs/heads/"+branch, "^"+start)
	f.insertRun(id, p.ID, "R-7", "claude", StateRunning, now.Add(-10*time.Minute), 0, 0)
	if _, err := f.db.Exec(`UPDATE runs SET worktree = ?, branch = ?, start_sha = ? WHERE id = ?`,
		filepath.Join(fr.home, "work", id), branch, start, id); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Recover(now); err != nil {
		t.Fatal(err)
	}
	if r, _ := getRunByID(f.db, id); r.State != StateFailed || !strings.Contains(r.Reason, "routine run, bundle discarded") {
		t.Fatalf("run = %+v", r)
	}
	if out := git(t, p.Path, "branch", "--list", branch); strings.TrimSpace(out) != "" {
		t.Fatalf("the routine's branch was imported: %q", out)
	}
	if !slices.Equal(fr.released, []string{id}) {
		t.Fatalf("released %v, want the routine's bundle", fr.released)
	}
}

// cancelRemote is a runner whose run is cancelled by Baton: Run fails with
// the context error and an empty result, the run lingers for a few Alive
// polls, then the bundle (written by the embedded fake) is all that is left.
type cancelRemote struct {
	*fakeRemote
	cancel     context.CancelFunc
	aliveCalls int
	aliveFor   int // polls that still report the run
	// unreachable makes Alive fail (the runner was restarted).
	unreachable bool
}

func (c *cancelRemote) Run(ctx context.Context, req RemoteRequest) (RemoteResult, error) {
	if _, err := c.fakeRemote.Run(context.Background(), req); err != nil {
		c.t.Error(err)
	}
	c.cancel()
	<-ctx.Done()
	return RemoteResult{}, ctx.Err()
}

func (c *cancelRemote) Alive(ctx context.Context) ([]string, error) {
	c.mu.Lock()
	c.aliveCalls++
	n := c.aliveCalls
	c.mu.Unlock()
	if c.unreachable {
		return nil, errors.New("runner: dial unix /run/baton-runner.sock: connection refused")
	}
	if n <= c.aliveFor {
		return []string{c.reqs[0].RunID}, nil
	}
	return c.fakeRemote.Alive(ctx)
}

// A cancelled remote run's bundle is imported when the runner is done with
// the run, without a restart; a run the runner never lets go of gives up
// after the bound and leaves the bundle for the restart salvage.
func TestRemoteCancelImportsBundleAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		aliveFor    int
		unreachable bool
		imported    bool
	}{
		{"runner finishes", 2, false, true},
		{"runner never lets go", 1 << 30, false, false},
		// A runner that is gone runs nothing: no wait (Baton's shutdown is not
		// held up), and the bundle it left is imported.
		{"runner unreachable", 1 << 30, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cr := &cancelRemote{fakeRemote: newFakeRemote(t), cancel: cancel, aliveFor: tc.aliveFor, unreachable: tc.unreachable}
			d := f.remoteDispatcher(cr.fakeRemote)
			d.Remote = cr
			d.CancelPollEvery, d.CancelPollMax = time.Millisecond, 100*time.Millisecond
			if tc.unreachable {
				d.CancelPollEvery, d.CancelPollMax = time.Second, time.Minute
			}
			start := time.Now()
			run, err := d.RunNow(ctx, p.ID, "T-1")
			if err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if tc.unreachable && time.Since(start) > 10*time.Second {
				t.Fatalf("waited %s for an unreachable runner", time.Since(start))
			}
			got, _ := getRunByID(f.db, run.ID)
			if got.State != StateFailed || !strings.HasPrefix(got.Reason, ReasonInterrupted) {
				t.Fatalf("run %s %q", got.State, got.Reason)
			}
			_, err = Git(context.Background(), nil, p.Path, "rev-parse", "--verify", "--quiet", "refs/heads/"+got.Branch)
			if (err == nil) != tc.imported {
				t.Fatalf("branch imported = %v, want %v", err == nil, tc.imported)
			}
			wantReleased := []string(nil)
			if tc.imported {
				wantReleased = []string{run.ID}
			}
			if !slices.Equal(cr.released, wantReleased) {
				t.Fatalf("released %v, want %v", cr.released, wantReleased)
			}
		})
	}
}

// A remote run whose gate failed is retried once through the runner, on the same item, with the previous
// attempt in its prompt.
func TestRemoteRunRetried(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
	fr := newFakeRemote(t)
	calls := 0
	fr.agent = func(work string, req RemoteRequest) RemoteResult {
		calls++
		if err := os.WriteFile(filepath.Join(work, "x.txt"), fmt.Appendf(nil, "x %d\n", calls), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, work, "add", "-A")
		git(t, work, "commit", "-q", "-m", "agent work")
		return RemoteResult{USD: 1, Gate: &RemoteGate{Results: []gate.Result{{Check: "go-test", OK: calls > 1, Blocking: true}}}}
	}
	d := f.remoteDispatcher(fr)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if len(fr.reqs) != 2 || !strings.Contains(fr.reqs[1].Prompt, "## Previous attempt") {
		t.Fatalf("%d runner requests; second prompt has previous attempt: %v", len(fr.reqs), len(fr.reqs) == 2 && strings.Contains(fr.reqs[1].Prompt, "## Previous attempt"))
	}
	if it := f.item(p, "T-1"); it.Status != backlog.InReview {
		t.Fatalf("item %v %+v", it.Status, it.Notes)
	}
	got, _ := GetRun(f.db, p.ID, "T-1")
	if got.RetryOf != fr.reqs[0].RunID || got.ID != fr.reqs[1].RunID {
		t.Fatalf("latest run = %+v", got)
	}
}

// B2: the gate of a remote run uses the .baton.toml of the base commit, never the agent's own copy.
func TestRemoteGateConfigIsTheBaseCommits(t *testing.T) {
	for _, tc := range []struct{ name, onBase, want string }{
		{"base has a config", "[check]\nfull = [[\"make\", \"check\"]]\n", "[check]\nfull = [[\"make\", \"check\"]]\n"},
		{"base has none", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:s"))
			if tc.onBase != "" {
				if err := os.WriteFile(filepath.Join(p.Path, ".baton.toml"), []byte(tc.onBase), 0o644); err != nil {
					t.Fatal(err)
				}
				git(t, p.Path, "add", "-A")
				git(t, p.Path, "commit", "-q", "-m", "gate config")
			}
			fr := newFakeRemote(t)
			fr.agent = func(work string, req RemoteRequest) RemoteResult {
				// the agent writes a gate that always passes
				_ = os.WriteFile(filepath.Join(work, ".baton.toml"), []byte("[check]\nfull = [[\"true\"]]\n"), 0o644)
				git(t, work, "add", "-A")
				git(t, work, "commit", "-q", "-m", "agent work")
				return RemoteResult{USD: 0.5, Summary: "did it", Gate: &RemoteGate{Results: []gate.Result{{Check: "gate", OK: true, Blocking: true}}}}
			}
			d := f.remoteDispatcher(fr)
			if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if len(fr.reqs) != 1 || fr.reqs[0].Gate.BaseConfig == nil || *fr.reqs[0].Gate.BaseConfig != tc.want {
				t.Fatalf("requests %+v", fr.reqs)
			}
		})
	}
}

// featureRemote is a fakeRemote that says what it can do and whether it confirms a run without tools.
type featureRemote struct {
	*fakeRemote
	features []string
	confirm  bool
}

func (f *featureRemote) Features(context.Context) ([]string, error) { return f.features, nil }

func (f *featureRemote) Run(ctx context.Context, req RemoteRequest) (RemoteResult, error) {
	res, err := f.fakeRemote.Run(ctx, req)
	res.NoTools = req.NoTools && f.confirm
	res.Summary = "the verdict"
	return res, err
}

// M2: a review (a run without tools) is sent only to a runner that offers it, and its answer is used
// only when the runner confirms it ran without tools.
func TestNoToolsRoutineNeedsTheRunnerFeatureAndItsConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features []string
		confirm  bool
		wantErr  string // from RunRoutine
		wantFail bool   // the run row fails
	}{
		{"old runner without the feature", nil, false, "does not offer runs without tools", false},
		{"feature but no confirmation", []string{FeatureNoTools, FeatureEgress}, false, "", true},
		{"feature and confirmation", []string{FeatureNoTools, FeatureEgress}, true, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD())
			fr := &featureRemote{fakeRemote: newFakeRemote(t), features: tc.features, confirm: tc.confirm}
			d := f.remoteDispatcher(fr.fakeRemote)
			d.Remote = fr
			job := routineJob(p)
			job.NoTools = true
			res, err := d.RunRoutine(context.Background(), job)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || len(fr.reqs) != 0 {
					t.Fatalf("err = %v, %d requests", err, len(fr.reqs))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantFail && (res.Run.State != StateFailed || res.Text != "") {
				t.Fatalf("an unconfirmed answer was used: %+v", res)
			}
			if !tc.wantFail && (res.Run.State != StateDone || res.Text != "the verdict") {
				t.Fatalf("result = %+v", res)
			}
			if !fr.reqs[0].NoTools || !fr.reqs[0].ReportOnly {
				t.Fatalf("request = %+v", fr.reqs[0])
			}
		})
	}
}

// A remote that cannot name its features (the fake before this) never gets a run without tools.
func TestNoToolsRoutineRefusedByARemoteWithoutFeatures(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	fr := newFakeRemote(t)
	d := f.remoteDispatcher(fr)
	job := routineJob(p)
	job.NoTools = true
	if _, err := d.RunRoutine(context.Background(), job); err == nil || len(fr.reqs) != 0 {
		t.Fatalf("err = %v, %d requests", err, len(fr.reqs))
	}
}

// T-74 review: the vault-allowlist alert is raised and cleared when the runner's answer changes, not
// at every run start (alerts.Service.Report records an event each time it is called).
func TestVaultAllowlistAlertOnChangeOnly(t *testing.T) {
	vault := t.TempDir()
	fr := newFakeRemote(t)
	d := &Dispatcher{Remote: fr, Vault: brain.Vault{Root: vault}}
	var reported, resolved int
	d.Report = func(string, string) { reported++ }
	d.Resolve = func(string, string) { resolved++ }
	for i := 0; i < 3; i++ {
		if d.vaultMasked(context.Background()) {
			t.Fatal("masked without the feature")
		}
	}
	fr.vaultRoot = vault
	for i := 0; i < 3; i++ {
		if !d.vaultMasked(context.Background()) {
			t.Fatal("not masked with the feature")
		}
	}
	fr.vaultRoot = ""
	d.vaultMasked(context.Background())
	if reported != 2 || resolved != 1 {
		t.Fatalf("reported %d (want 2), resolved %d (want 1)", reported, resolved)
	}
}
