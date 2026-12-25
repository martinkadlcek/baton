package dispatch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/settings"
)

func candidateIDs(cs []Candidate) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Project+"/"+c.ItemID)
	}
	return out
}

func TestEligibleRules(t *testing.T) {
	f := newFixture(t)
	f.repo("tracked", projects.TrackTracked, backlogMD(
		"- [ ] T-1 Plain agent task @agent size:s",
		"- [ ] T-2 the owner's task @owner",
		"- [ ] T-3 No owner",
		"- [ ] T-4 Prod task #prod @agent",
		"- [ ] T-5 Security task #security @agent",
		"- [ ] T-6 Codex task p1 #codex @agent",
		"- [ ] T-7 Has a running run @agent",
		"- [ ] D-1 A decision in Ready @agent",
	))
	f.repo("untracked", projects.TrackNew, backlogMD("- [ ] T-1 Untracked agent task @agent"))
	f.repo("ignored", projects.TrackIgnored, backlogMD("- [ ] T-1 Ignored agent task @agent"))
	full := f.repo("full", projects.TrackTracked, "# Backlog\n\n## Ready\n\n- [ ] T-1 Project at review cap @agent\n\n"+
		"## In review\n\n- [ ] T-90 Waits @agent\n- [ ] T-91 Waits @agent\n- [ ] T-92 Waits @agent\n")
	inprog := f.repo("inprogress", projects.TrackTracked, "# Backlog\n\n## In progress\n\n- [ ] T-1 Already running @agent\n")
	_ = inprog
	f.insertRun("r-1", f.proj["tracked"].ID, "T-7", "claude", "running", day, 0, 0)
	for i := range 3 {
		f.insertRun("r-rev-"+strconv.Itoa(i), full.ID, "T-9"+strconv.Itoa(i), "claude", "review", day, 1, 0)
	}

	got, err := Eligible(f.db, f.cfg, day)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tracked/T-6", "tracked/T-1"} // p1 first
	if !slices.Equal(candidateIDs(got), want) {
		t.Fatalf("eligible = %v, want %v", candidateIDs(got), want)
	}
	tests := []struct {
		id, tool, model, size string
	}{
		{"T-6", "codex", "", "m"},
		{"T-1", "claude", "claude-sonnet-5-5", "s"},
	}
	for i, tc := range tests {
		c := got[i]
		if c.ItemID != tc.id || c.Tool != tc.tool || c.Model != tc.model || c.Size != tc.size {
			t.Errorf("candidate %d = %+v, want %+v", i, c, tc)
		}
	}

	// A merge in progress in the main tree makes the project ineligible.
	gitDir := filepath.Join(f.proj["tracked"].Path, ".git")
	if err := os.WriteFile(filepath.Join(gitDir, "MERGE_HEAD"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = Eligible(f.db, f.cfg, day)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("merge in progress still eligible: %v", candidateIDs(got))
	}
}

func TestBudgetBlocksStart(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	f.insertRun("r-old", p.ID, "T-0", "claude", "merged", day.Add(-time.Hour), 48, 0)
	f.insertRun("r-yesterday", p.ID, "T-0", "claude", "merged", day.Add(-24*time.Hour), 40, 0)
	if usd, _ := SpentToday(f.db, day); usd != 48 {
		t.Fatalf("spent today = %v, want 48 (yesterday excluded)", usd)
	}
	r := commitRunner(t)
	d := f.dispatcher(r, true)
	started, err := d.Tick(context.Background())
	d.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if len(started) != 0 || len(r.Specs()) != 0 {
		t.Fatalf("started %d runs over budget", len(started))
	}
	st, err := GetStatus(f.db, f.cfg, day)
	if err != nil {
		t.Fatal(err)
	}
	if st.Reason != "budget reached" || st.SpentUSD != 48 || st.BudgetUSD != 50 {
		t.Fatalf("status = %+v", st)
	}
	if f.item(p, "T-1").Status != backlog.Ready {
		t.Fatal("item moved although nothing started")
	}
}

func TestTickRunsToReview(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
	r := commitRunner(t)
	d := f.dispatcher(r, true)
	var reviewed []Run
	d.OnReview = func(run Run) { reviewed = append(reviewed, run) }
	started, err := d.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if len(started) != 1 {
		t.Fatalf("started %d", len(started))
	}
	it := f.item(p, "T-1")
	if it.Status != backlog.InReview {
		t.Fatalf("status = %v", it.Status)
	}
	ev := note(it, backlog.KeyEvidence)
	if !strings.Contains(ev, "gates passed, $1.25, 1 files ("+started[0].ID+")") {
		t.Fatalf("evidence = %q", ev)
	}
	if note(it, backlog.KeyBranch) != "baton/T-1-add-the-thing" || note(it, backlog.KeyRun) != started[0].ID {
		t.Fatalf("notes = %+v", it.Notes)
	}
	run, err := GetRun(f.db, p.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != "review" || run.USD != 1.25 || run.Branch != "baton/T-1-add-the-thing" || run.BaseBranch != "main" ||
		run.Model != "claude-sonnet-5-5" || run.CapUSD != 3 || !strings.HasPrefix(run.Summary, "Added the thing.") || run.Gates != "ok   go test" {
		t.Fatalf("run = %+v", run)
	}
	if len(reviewed) != 1 || reviewed[0].ID != run.ID {
		t.Fatalf("OnReview = %+v", reviewed)
	}
	var wt string
	if err := f.db.QueryRow(`SELECT path FROM worktrees WHERE project_id = ? AND item_id = 'T-1' AND run_id = ?`, p.ID, run.ID).Scan(&wt); err != nil {
		t.Fatalf("worktree row: %v", err)
	}
	if wt != filepath.Join(f.cfg.DataDir, "worktrees", p.ID, "T-1") || wt != run.Worktree {
		t.Fatalf("worktree = %s", wt)
	}
	spec := r.Specs()[0]
	if !slices.Contains(spec.Env, "GIT_CONFIG_KEY_0=remote.origin.pushurl") || !slices.Contains(spec.Env, "GIT_CONFIG_VALUE_0=disabled://") ||
		!slices.Contains(spec.Env, "GIT_CONFIG_COUNT=1") {
		t.Fatalf("push guard env missing: %v", spec.Env)
	}
	if spec.Timeout != 20*time.Minute || spec.CapUSD != 3 || spec.SessionID == "" || spec.LogDir != filepath.Join(f.cfg.DataDir, "runs", run.ID) {
		t.Fatalf("spec = %+v", spec)
	}
	// The main tree is untouched apart from BACKLOG.md and still on main.
	if b := git(t, p.Path, "rev-parse", "--abbrev-ref", "HEAD"); b != "main" {
		t.Fatalf("main tree branch = %s", b)
	}
	if n := git(t, p.Path, "rev-list", "--count", "main..baton/T-1-add-the-thing"); n != "1" {
		t.Fatalf("branch commits = %s", n)
	}
}

func TestGateFailureBlocks(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent"))
	d := f.dispatcher(commitRunner(t), false)
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	it := f.item(p, "T-1")
	run, _ := GetRun(f.db, p.ID, "T-1")
	if it.Status != backlog.Blocked || !strings.HasPrefix(note(it, backlog.KeyBlocked), "gates failed (run "+run.ID) {
		t.Fatalf("item = %v %+v", it.Status, it.Notes)
	}
	if run.State != "failed" || run.Gates != "FAIL go test" {
		t.Fatalf("run = %+v", run)
	}
	if _, err := os.Stat(run.Worktree); err != nil {
		t.Fatalf("worktree must be kept after a failure: %v", err)
	}
}

func TestRunWithoutCommitBlocks(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent"))
	// The agent commits, but on another branch.
	r := &fakeRunner{fn: func(_ context.Context, s RunSpec) RunResult {
		for _, args := range [][]string{{"checkout", "-q", "-b", "elsewhere"}, {"commit", "-q", "--allow-empty", "-m", "x"}} {
			if out, err := exec.Command("git", append([]string{"-C", s.Worktree}, args...)...).CombinedOutput(); err != nil {
				t.Errorf("git: %v %s", err, out)
			}
		}
		return RunResult{USD: 0.5, Summary: "did it"}
	}}
	checked := false
	d := f.dispatcher(r, true)
	d.Check = func(context.Context, string) (bool, string) { checked = true; return true, "" }
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	it := f.item(p, "T-1")
	if it.Status != backlog.Blocked || !strings.HasPrefix(note(it, backlog.KeyBlocked), "no commit on branch (run ") {
		t.Fatalf("item = %v %+v", it.Status, it.Notes)
	}
	if checked {
		t.Fatal("gates ran without a commit")
	}
	run, _ := GetRun(f.db, p.ID, "T-1")
	if run.State != "failed" || run.Reason != "no commit on branch" || run.USD != 0.5 {
		t.Fatalf("run = %+v", run)
	}
}

// TestDeniedRunBlocksWithReason: a run that ends without a commit after the
// engine denied its tools says so, instead of "no commit on branch".
func TestDeniedRunBlocksWithReason(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent"))
	r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult {
		return RunResult{USD: 0.2, Summary: "I could not run the tests", Denials: []string{"Bash: go test ./...", "Write: /w/a.go"}}
	}}
	d := f.dispatcher(r, true)
	d.Check = func(context.Context, string) (bool, string) { return true, "" }
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	it := f.item(p, "T-1")
	want := "permission denied for Bash: go test ./...; Write: /w/a.go (run "
	if it.Status != backlog.Blocked || !strings.HasPrefix(note(it, backlog.KeyBlocked), want) {
		t.Fatalf("item = %v %+v", it.Status, it.Notes)
	}
	run, _ := GetRun(f.db, p.ID, "T-1")
	if run.State != "failed" || !strings.HasPrefix(run.Reason, "permission denied for ") {
		t.Fatalf("run = %+v", run)
	}
}

// TestMCPDenialsDoNotHideNoCommit: only MCP tool denials leave the usual
// reason (they are not what stopped the run).
func TestMCPDenialsDoNotHideNoCommit(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent"))
	r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult {
		return RunResult{Summary: "gave up", Denials: []string{"mcp__brain__brain_remember: x"}}
	}}
	d := f.dispatcher(r, true)
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if run, _ := GetRun(f.db, p.ID, "T-1"); run.Reason != "no commit on branch" {
		t.Fatalf("run = %+v", run)
	}
}

func TestTimeoutBlocks(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Slow thing @agent size:l"))
	// A killed agent prints no result JSON: the runner reports no cost.
	r := &fakeRunner{fn: func(_ context.Context, _ RunSpec) RunResult {
		return RunResult{Err: context.DeadlineExceeded}
	}}
	d := f.dispatcher(r, true)
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	it := f.item(p, "T-1")
	if it.Status != backlog.Blocked || !strings.HasPrefix(note(it, backlog.KeyBlocked), "timeout after 90 min: too big for one run, split it or retry it (run ") {
		t.Fatalf("item = %v %+v", it.Status, it.Notes)
	}
	if r.Specs()[0].Timeout != 90*time.Minute {
		t.Fatalf("timeout = %v", r.Specs()[0].Timeout)
	}
	// No usage rows ingested yet: the run is charged its size-l cap, not $0.
	if run, _ := GetRun(f.db, p.ID, "T-1"); run.USD != 15 {
		t.Fatalf("usd = %v, want the $15 cap", run.USD)
	}
}

func TestRecoverInterruptedRuns(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, "# Backlog\n\n## In progress\n\n- [ ] T-1 Was running @agent  Branch: baton/T-1-was-running\n  Run: r-dead\n- [ ] T-2 Still running @agent\n")
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(f.dir, "kept-worktree")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	f.insertRun("r-dead", p.ID, "T-1", "claude", "running", day.Add(-time.Hour), 0, dead.Process.Pid)
	agent := sleeper(t, true)
	f.insertRun("r-alive", p.ID, "T-2", "claude", "running", day.Add(-time.Hour), 0, agent.Process.Pid)
	if _, err := f.db.Exec(`UPDATE runs SET worktree = ? WHERE id = 'r-dead'`, wt); err != nil {
		t.Fatal(err)
	}
	n, err := Recover(f.db, f.cfg, day)
	if err != nil || n != 1 {
		t.Fatalf("recover = %d %v", n, err)
	}
	run, _ := GetRun(f.db, p.ID, "T-1")
	if run.State != "failed" || run.Reason != "run interrupted" || run.Cause != CauseRequeued || run.Ended.IsZero() {
		t.Fatalf("dead run = %+v", run)
	}
	// A restart interrupted it: the item goes back to Ready once, with its branch (T-56).
	it := f.item(p, "T-1")
	if it.Status != backlog.Ready || !strings.HasPrefix(note(it, backlog.KeyBlocked), "run interrupted by a restart; requeued once (run r-dead") ||
		note(it, backlog.KeyBranch) != "baton/T-1-was-running" {
		t.Fatalf("item = %v %+v", it.Status, it.Notes)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("worktree must be kept")
	}
	alive, _ := GetRun(f.db, p.ID, "T-2")
	if alive.State != "running" {
		t.Fatalf("live run touched: %+v", alive)
	}
}

// The second interruption of the same item is never requeued: it is blocked with the reason.
func TestRecoverRequeuesOnlyOnce(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, "# Backlog\n\n## In progress\n\n- [ ] T-1 Was running @agent  Branch: baton/T-1-was-running\n  Run: r-dead\n")
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	f.insertRun("r-dead", p.ID, "T-1", "claude", "running", day.Add(-time.Hour), 0, dead.Process.Pid)
	if n, err := Recover(f.db, f.cfg, day); err != nil || n != 1 {
		t.Fatalf("first recover = %d %v", n, err)
	}
	if st := f.item(p, "T-1").Status; st != backlog.Ready {
		t.Fatalf("first interruption: %v, want Ready", st)
	}
	// It runs again (item In progress, a new run row) and a restart interrupts it again.
	if err := updateBacklog(p.Path, func(doc *backlog.Document) error { return doc.Move("T-1", backlog.InProgress) }); err != nil {
		t.Fatal(err)
	}
	f.insertRun("r-dead2", p.ID, "T-1", "claude", "running", day.Add(-30*time.Minute), 0, dead.Process.Pid)
	if n, err := Recover(f.db, f.cfg, day); err != nil || n != 1 {
		t.Fatalf("second recover = %d %v", n, err)
	}
	it := f.item(p, "T-1")
	if it.Status != backlog.Blocked || !strings.Contains(note(it, backlog.KeyBlocked), "by a restart again; not requeued a second time (run r-dead2") {
		t.Fatalf("second interruption: %v %+v", it.Status, it.Notes)
	}
}

func TestRerunAfterDiscardUsesNewBranch(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent  Blocked: discarded by the owner: wrong approach\n  Run: r-old"))
	// The branch of the earlier run is still there.
	git(t, p.Path, "branch", "baton/T-1-add-the-thing")
	f.insertRun("r-old", p.ID, "T-1", "claude", "discarded", day.Add(-time.Hour), 1, 0)
	d := f.dispatcher(commitRunner(t), true)
	started, err := d.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if len(started) != 1 || started[0].Branch != "baton/T-1-add-the-thing-2" {
		t.Fatalf("started = %+v", started)
	}
	it := f.item(p, "T-1")
	if it.Status != backlog.InReview || note(it, backlog.KeyBranch) != "baton/T-1-add-the-thing-2" || note(it, backlog.KeyBlocked) != "" {
		t.Fatalf("item = %v %+v", it.Status, it.Notes)
	}
	if !strings.HasSuffix(started[0].Worktree, filepath.Join(p.ID, "T-1-2")) {
		t.Fatalf("worktree = %s", started[0].Worktree)
	}
}

func TestSendBackContinuesOnBranch(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
	r := commitRunner(t)
	d := f.dispatcher(r, true)
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	first, _ := GetRun(f.db, p.ID, "T-1")
	// The owner sends it back (what review.SendBack does).
	if _, err := f.db.Exec(`UPDATE runs SET state = 'sent_back' WHERE id = ?`, first.ID); err != nil {
		t.Fatal(err)
	}
	err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
		if err := doc.Move("T-1", backlog.Ready); err != nil {
			return err
		}
		_ = doc.SetNote("T-1", backlog.KeyRun, "")
		return doc.SetNote("T-1", backlog.KeyFeedback, "Please also handle the empty case")
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	specs := r.Specs()
	if len(specs) != 2 {
		t.Fatalf("runs = %d", len(specs))
	}
	if specs[1].Worktree != specs[0].Worktree {
		t.Fatalf("second run in %s, first in %s", specs[1].Worktree, specs[0].Worktree)
	}
	if !strings.Contains(specs[1].Prompt, "Please also handle the empty case") {
		t.Fatal("feedback missing from prompt")
	}
	second, _ := GetRun(f.db, p.ID, "T-1")
	if second.ID == first.ID || second.Branch != first.Branch || second.State != "review" {
		t.Fatalf("second run = %+v", second)
	}
	it := f.item(p, "T-1")
	if note(it, backlog.KeyFeedback) != "" || it.Status != backlog.InReview {
		t.Fatalf("item after rerun = %v %+v", it.Status, it.Notes)
	}
	if n := git(t, p.Path, "rev-list", "--count", "main.."+first.Branch); n != "2" {
		t.Fatalf("branch commits = %s", n)
	}
}

func TestConcurrencyAndPerProject(t *testing.T) {
	f := newFixture(t)
	a := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 First @agent size:s", "- [ ] T-2 Second @agent size:s"))
	b := f.repo("beta", projects.TrackTracked, backlogMD("- [ ] T-1 Third @agent size:s"))
	release := make(chan struct{})
	r := &fakeRunner{fn: func(ctx context.Context, s RunSpec) RunResult {
		<-release
		return RunResult{}
	}}
	d := f.dispatcher(r, true)
	started, err := d.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(started) != 2 {
		t.Fatalf("started %d, want 2", len(started))
	}
	if started[0].ProjectID == started[1].ProjectID {
		t.Fatalf("two runs in one project: %+v", started)
	}
	// A second tick while both run starts nothing.
	again, err := d.Tick(context.Background())
	if err != nil || len(again) != 0 {
		t.Fatalf("second tick started %d (%v)", len(again), err)
	}
	st, _ := GetStatus(f.db, f.cfg, day)
	if len(st.Running) != 2 {
		t.Fatalf("status running = %d", len(st.Running))
	}
	close(release)
	d.Wait()
	_ = a
	_ = b
}

func TestCodexDailyCap(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Codex job p1 #codex @agent"))
	q := f.repo("beta", projects.TrackTracked, backlogMD("- [ ] T-1 Claude job @agent"))
	for i := range 6 {
		f.insertRun("r-c"+strconv.Itoa(i), q.ID, "T-9", "codex", "merged", day.Add(-time.Minute), 0, 0)
	}
	if _, n := SpentToday(f.db, day); n != 6 {
		t.Fatalf("codex runs = %d", n)
	}
	r := commitRunner(t)
	d := f.dispatcher(r, true)
	started, err := d.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if len(started) != 1 || started[0].ProjectID != q.ID || started[0].Tool != "claude" {
		t.Fatalf("started = %+v", started)
	}
	if f.item(p, "T-1").Status != backlog.Ready {
		t.Fatal("codex item started over the daily cap")
	}
}

func TestPauseStartsNothing(t *testing.T) {
	f := newFixture(t)
	f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Job @agent"))
	if err := settings.Set(f.db, settings.KeyDispatchPaused, "true"); err != nil {
		t.Fatal(err)
	}
	d := f.dispatcher(commitRunner(t), true)
	started, err := d.Tick(context.Background())
	d.Wait()
	if err != nil || len(started) != 0 {
		t.Fatalf("paused tick started %d (%v)", len(started), err)
	}
	st, _ := GetStatus(f.db, f.cfg, day)
	if !st.Paused || st.Reason != "paused" || len(st.Queue) != 1 {
		t.Fatalf("status = %+v", st)
	}
}

func TestRunNowIgnoresProdAndOwner(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Prod fix #prod @owner size:s", "- [ ] T-2 Not ready"))
	_ = backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error { return doc.Move("T-2", backlog.Blocked) })
	u := f.repo("untracked", projects.TrackNew, backlogMD("- [ ] T-1 x @agent"))
	d := f.dispatcher(commitRunner(t), true)
	run, err := d.RunNow(context.Background(), p.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if run.ItemID != "T-1" || f.item(p, "T-1").Status != backlog.InReview {
		t.Fatalf("manual run = %+v", run)
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-2"); err == nil {
		t.Fatal("ran an item that is not Ready")
	}
	if _, err := d.RunNow(context.Background(), u.ID, "T-1"); err == nil {
		t.Fatal("ran an item in an untracked project")
	}
}

// TestStatusIncludesPool: the status the UI and CLI show counts the other
// side's spend of the shared pool, and the budget reason follows it.
func TestStatusIncludesPool(t *testing.T) {
	f := newFixture(t)
	f.insertRun("r-1", "p", "T-1", ToolClaude, StateReview, day, 4, 0)
	d := f.dispatcher(commitRunner(t), true)
	d.External = func(dd string) (float64, int) {
		if dd != day.Format("2006-01-02") {
			t.Errorf("External day = %q", dd)
		}
		return 45, 2
	}
	st, err := d.Status(day)
	if err != nil {
		t.Fatal(err)
	}
	if st.SpentUSD != 49 || st.CodexRuns != 2 || st.Reason != ReasonBudget {
		t.Fatalf("status = spent %v codex %d reason %q, want 49, 2, budget", st.SpentUSD, st.CodexRuns, st.Reason)
	}
	local, err := GetStatus(f.db, f.cfg, day)
	if err != nil || local.SpentUSD != 4 || local.Reason == ReasonBudget {
		t.Fatalf("GetStatus without a pool = %+v, %v", local, err)
	}
}

// TestServerWorktreesDir: in the server role run worktrees live under
// server.worktrees_dir; the local role keeps <data dir>/worktrees.
func TestServerWorktreesDir(t *testing.T) {
	for _, role := range []string{config.RoleLocal, config.RoleServer} {
		t.Run(role, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.Role = role
			f.cfg.Server.WorktreesDir = filepath.Join(f.dir, "srv-worktrees")
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
			d := f.dispatcher(commitRunner(t), true)
			r, err := d.RunNow(t.Context(), p.ID, "T-1")
			if err != nil {
				t.Fatal(err)
			}
			d.Wait()
			want := filepath.Join(f.cfg.DataDir, "worktrees", p.ID)
			if role == config.RoleServer {
				want = filepath.Join(f.cfg.Server.WorktreesDir, p.ID)
			}
			if filepath.Dir(r.Worktree) != want {
				t.Fatalf("worktree %s, want under %s", r.Worktree, want)
			}
		})
	}
}

func TestNoCommitNoteCarriesAgentMessage(t *testing.T) {
	long := "I stopped on purpose. " + strings.Repeat("Why? ", 600)
	for _, tc := range []struct {
		name    string
		summary string // what the runner returns
		log     string // agent.log content ("" = none)
		want    string // text that must be in the note
		max     int    // upper bound of the agent text in the note
	}{
		{name: "runner summary", summary: "Stopped.\nQ1: which db?\nQ2: which port?", want: "Stopped. Q1: which db? Q2: which port?"},
		{name: "result event in log", log: `{"type":"system","subtype":"init"}` + "\n" + `{"type":"assistant","message":"working"}` + "\n" +
			`{"type":"result","subtype":"success","is_error":false,"result":"I need a decision:\n1. A or B?"}` + "\n", want: "I need a decision: 1. A or B?"},
		{name: "single json result", log: `{"type":"result","result":"Only one question: why?","total_cost_usd":0.1}`, want: "Only one question: why?"},
		{name: "trimmed", summary: long, want: "I stopped on purpose.", max: 1500},
		{name: "no message", log: "noise only\n", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent"))
			r := &fakeRunner{fn: func(_ context.Context, s RunSpec) RunResult {
				if tc.log != "" {
					if err := os.MkdirAll(s.LogDir, 0o700); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(filepath.Join(s.LogDir, "agent.log"), []byte(tc.log), 0o600); err != nil {
						t.Error(err)
					}
				}
				return RunResult{Summary: tc.summary}
			}}
			d := f.dispatcher(r, true)
			if _, err := d.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			it := f.item(p, "T-1")
			n := note(it, backlog.KeyBlocked)
			if it.Status != backlog.Blocked || !strings.HasPrefix(n, "no commit on branch (run ") {
				t.Fatalf("item = %v %q", it.Status, n)
			}
			if tc.want == "" {
				if strings.Contains(n, "Agent's last message") {
					t.Fatalf("note has a message section without a message: %q", n)
				}
				return
			}
			if !strings.Contains(n, "Agent's last message: "+tc.want) {
				t.Fatalf("note %q lacks %q", n, tc.want)
			}
			if tc.max > 0 {
				_, msg, _ := strings.Cut(n, "Agent's last message: ")
				if len(msg) > tc.max {
					t.Fatalf("message is %d bytes, want <= %d", len(msg), tc.max)
				}
			}
			run, _ := GetRun(f.db, p.ID, "T-1")
			if run.Reason != "no commit on branch" {
				t.Fatalf("reason = %q", run.Reason)
			}
			if tc.summary == "" && !strings.Contains(strings.Join(strings.Fields(run.Summary), " "), tc.want) {
				t.Fatalf("run summary = %q, want the log's result", run.Summary)
			}
		})
	}
}

func TestStatusReasonCarriesThePauseNote(t *testing.T) {
	f := newFixture(t)
	day := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	if err := settings.Set(f.db, settings.KeyDispatchPaused, "true"); err != nil {
		t.Fatal(err)
	}
	if st, err := GetStatus(f.db, f.cfg, day); err != nil || st.Reason != ReasonPaused {
		t.Fatalf("plain pause: %q %v", st.Reason, err)
	}
	if err := settings.PauseDispatchWithNote(f.db, "new install: check budgets in Setup, then Resume"); err != nil {
		t.Fatal(err)
	}
	st, err := GetStatus(f.db, f.cfg, day)
	if err != nil || !st.Paused || st.Reason != "paused: new install: check budgets in Setup, then Resume" {
		t.Fatalf("with note: %+v %v", st, err)
	}
	if err := settings.SetDispatchPaused(f.db, false); err != nil {
		t.Fatal(err)
	}
	if st, _ := GetStatus(f.db, f.cfg, day); st.Paused || strings.Contains(st.Reason, "new install") {
		t.Fatalf("after resume: %+v", st)
	}
}
