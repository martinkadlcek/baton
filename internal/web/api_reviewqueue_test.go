package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/reviewqueue"
)

func eventsText(t *testing.T, s *Server) string {
	t.Helper()
	evs, err := events.List(s.DB, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range evs {
		b.WriteString(e.Text + "\n")
	}
	return b.String()
}

func queueNote(it *backlog.Item, key string) string {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

type queueFixture struct {
	s    *Server
	h    http.Handler
	p    projects.Project
	run  dispatch.Run
	now  time.Time
	tipF func() string
}

func newQueueFixture(t *testing.T) *queueFixture {
	t.Helper()
	s, _ := newServer(t)
	now := fixedNow(s, time.Now())
	p := gitProject(t, s)
	d, _ := withDispatcher(t, s)
	h := s.Handler()
	if rec := do(t, h, "POST", "/api/runs/"+p.ID+"/T-1", "{}"); rec.Code != 200 {
		t.Fatalf("run now: %d %s", rec.Code, rec.Body)
	}
	d.Wait()
	run, err := dispatch.GetRun(s.DB, p.ID, "T-1")
	if err != nil || run.State != dispatch.StateReview {
		t.Fatalf("run = %+v %v", run, err)
	}
	return &queueFixture{s: s, h: h, p: p, run: run, now: now, tipF: func() string { return runGit(t, p.Path, "rev-parse", "refs/heads/"+run.Branch) }}
}

func (f *queueFixture) approve(t *testing.T, tip string) {
	t.Helper()
	if _, err := f.s.DB.Exec(`INSERT OR REPLACE INTO autopilot_reviews (run_id, project_id, item_id, outcome, final, findings, at, reviewed_tip, approved_tip)
		VALUES (?, ?, 'T-1', 'approved', 1, '["nit: a name"]', ?, ?, ?)`, f.run.ID, f.p.ID, f.now.Unix(), tip, tip); err != nil {
		t.Fatal(err)
	}
}

type queueBody struct {
	Items []struct {
		ItemID   string   `json:"item_id"`
		AI       string   `json:"ai"`
		Tip      string   `json:"tip"`
		Findings []string `json:"findings"`
		Conflict bool     `json:"conflict"`
		Stale    bool     `json:"stale"`
		StaleWhy string   `json:"stale_why"`
	} `json:"items"`
	Approved int `json:"approved"`
}

func (f *queueFixture) queue(t *testing.T) queueBody {
	t.Helper()
	rec := do(t, f.h, "GET", "/api/review-queue", "")
	if rec.Code != 200 {
		t.Fatalf("queue: %d %s", rec.Code, rec.Body)
	}
	var b queueBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if len(b.Items) != 1 {
		t.Fatalf("queue = %s", rec.Body)
	}
	return b
}

func TestReviewQueueMergesOnlyTheApprovedCommit(t *testing.T) {
	f := newQueueFixture(t)
	if q := f.queue(t); q.Items[0].AI != reviewqueue.AINotChecked || q.Approved != 0 || q.Items[0].Stale {
		t.Fatalf("before any review: %+v", q)
	}
	tip := f.tipF()
	f.approve(t, tip)
	q := f.queue(t)
	if it := q.Items[0]; it.AI != reviewqueue.AIApproved || it.Tip != tip || q.Approved != 1 || len(it.Findings) != 1 {
		t.Fatalf("approved: %+v", q)
	}

	// a commit the reviewer did not approve is refused, and nothing moves
	rec := do(t, f.h, "POST", "/api/review-queue/merge", `{"items":[{"project_id":"`+f.p.ID+`","item_id":"T-1","tip":"0123456789abcdef"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"merged":0`) || itemStatus(t, f.p, "T-1") != backlog.InReview {
		t.Fatalf("wrong tip: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, f.h, "POST", "/api/review-queue/merge", `{"items":[{"project_id":"`+f.p.ID+`","item_id":"T-1","tip":"`+tip+`"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"merged":1`) {
		t.Fatalf("merge: %d %s", rec.Code, rec.Body)
	}
	if itemStatus(t, f.p, "T-1") != backlog.Done || !strings.Contains(runGit(t, f.p.Path, "show", "main:thing.go"), "package thing") {
		t.Fatal("the approved run did not land on main")
	}
	if !strings.Contains(eventsText(t, f.s), "merged at the AI-approved commit "+tip[:10]+" by local") {
		t.Fatal("the merge was not recorded with who did it")
	}
}

func TestReviewQueueRefusesAMovedBranch(t *testing.T) {
	f := newQueueFixture(t)
	tip := f.tipF()
	f.approve(t, tip)
	// the branch moves after the approval
	wt := f.run.Worktree
	if err := os.WriteFile(filepath.Join(wt, "late.go"), []byte("package thing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, wt, "add", "-A")
	runGit(t, wt, "commit", "-q", "-m", "late")
	if q := f.queue(t); q.Items[0].AI != reviewqueue.AIOutdated || q.Items[0].Tip != "" {
		t.Fatalf("moved branch: %+v", q)
	}
	rec := do(t, f.h, "POST", "/api/review-queue/merge", `{"items":[{"project_id":"`+f.p.ID+`","item_id":"T-1","tip":"`+tip+`"}]}`)
	if !strings.Contains(rec.Body.String(), `"merged":0`) || itemStatus(t, f.p, "T-1") != backlog.InReview {
		t.Fatalf("a moved branch was merged: %s", rec.Body)
	}
}

func TestReviewQueueStaleAndRebaseViaAgent(t *testing.T) {
	f := newQueueFixture(t)
	// main changes the file the run added: the merge would conflict
	if err := os.WriteFile(filepath.Join(f.p.Path, "thing.go"), []byte("package other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.p.Path, "add", "-A")
	runGit(t, f.p.Path, "commit", "-q", "-m", "main moved")
	q := f.queue(t)
	if it := q.Items[0]; !it.Conflict || !it.Stale || !strings.Contains(it.StaleWhy, "conflicts with main") {
		t.Fatalf("conflict: %+v", q)
	}
	rec := do(t, f.h, "POST", "/api/review-queue/rebase", `{"project_id":"`+f.p.ID+`","item_id":"T-1"}`)
	if rec.Code != 200 {
		t.Fatalf("rebase: %d %s", rec.Code, rec.Body)
	}
	doc, err := backlog.OpenStore(f.p.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	it := doc.Find("T-1")
	if it.Status != backlog.Ready || !strings.Contains(queueNote(it, backlog.KeyFeedback), "Merge the base branch into this branch") {
		t.Fatalf("after rebase: %v %+v", it.Status, it.Notes)
	}
	// Not a verdict on the agent's work: the metrics join it to the item's next run (T-85).
	if run, err := dispatch.GetRun(f.s.DB, f.p.ID, "T-1"); err != nil || run.State != dispatch.StateSentBack || run.Cause != dispatch.CauseRebase {
		t.Fatalf("run after rebase: %+v %v", run, err)
	}
}

func TestReviewQueueOldRunIsStale(t *testing.T) {
	f := newQueueFixture(t)
	fixedNow(f.s, f.now.Add(4*24*time.Hour))
	if it := f.queue(t).Items[0]; !it.Stale || it.StaleWhy != "waiting 4 days" || it.Conflict {
		t.Fatalf("old run: %+v", it)
	}
}

func TestReviewQueueNeedsOwner(t *testing.T) {
	f := newQueueFixture(t)
	f.s.Cfg.Role = config.RoleServer
	f.s.Identity = func(*http.Request) (string, bool) { return "", false } // a device token or Telegram
	h := f.s.Handler()
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/review-queue", ""},
		{"POST", "/api/review-queue/merge", `{"items":[{"project_id":"x","item_id":"T-1","tip":"a"}]}`},
		{"POST", "/api/review-queue/rebase", `{"project_id":"x","item_id":"T-1"}`},
	} {
		if rec := do(t, h, c.method, c.path, c.body); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s without identity: %d", c.method, c.path, rec.Code)
		}
	}
}

// queueRepo makes a tracked git project named name whose Ready section holds items.
func queueRepo(t *testing.T, s *Server, name, items string) projects.Project {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "# Backlog\n\n## Needs decision\n\n## Ready\n\n" + items + "\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"
	if err := os.WriteFile(filepath.Join(dir, "BACKLOG.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "init"}} {
		runGit(t, dir, args...)
	}
	p := projects.Project{ID: projects.ID(dir), Path: dir, Name: name, Profile: "private", Git: true}
	if _, err := projects.Sync(s.DB, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(s.DB, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	p.Track = projects.TrackTracked
	return p
}

type queuedRun struct {
	p   projects.Project
	id  string
	tip string
	// look is the look_key the queue showed for the run ("" = none sent)
	look string
}

// withLook returns r with the look_key the queue shows for it now.
func withLook(t *testing.T, h http.Handler, r queuedRun) queuedRun {
	t.Helper()
	rec := do(t, h, "GET", "/api/review-queue", "")
	var q struct {
		Items []struct {
			ProjectID string `json:"project_id"`
			ItemID    string `json:"item_id"`
			LookKey   string `json:"look_key"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	for _, it := range q.Items {
		if it.ProjectID == r.p.ID && it.ItemID == r.id {
			r.look = it.LookKey
		}
	}
	return r
}

// approvedRun runs item id of p to In review and records an AI approval of its tip.
func approvedRun(t *testing.T, s *Server, d *dispatch.Dispatcher, p projects.Project, id string) queuedRun {
	t.Helper()
	if rec := do(t, s.Handler(), "POST", "/api/runs/"+p.ID+"/"+id, "{}"); rec.Code != 200 {
		t.Fatalf("run %s: %d %s", id, rec.Code, rec.Body)
	}
	d.Wait()
	run, err := dispatch.GetRun(s.DB, p.ID, id)
	if err != nil || run.State != dispatch.StateReview {
		t.Fatalf("run %s = %+v %v", id, run, err)
	}
	tip := runGit(t, p.Path, "rev-parse", "refs/heads/"+run.Branch)
	if _, err := s.DB.Exec(`INSERT OR REPLACE INTO autopilot_reviews (run_id, project_id, item_id, outcome, final, at, reviewed_tip, approved_tip)
		VALUES (?, ?, ?, 'approved', 1, ?, ?, ?)`, run.ID, p.ID, id, s.now().Unix(), tip, tip); err != nil {
		t.Fatal(err)
	}
	return queuedRun{p: p, id: id, tip: tip}
}

func mergeBody(runs []queuedRun, confirmed string) string {
	var parts []string
	for _, r := range runs {
		parts = append(parts, `{"project_id":"`+r.p.ID+`","item_id":"`+r.id+`","tip":"`+r.tip+`","confirmed_base":"`+confirmed+`","look_key":"`+r.look+`"}`)
	}
	return `{"items":[` + strings.Join(parts, ",") + `]}`
}

type mergeAnswer struct {
	Merged  int `json:"merged"`
	Results []struct {
		ItemID    string `json:"item_id"`
		ProjectID string `json:"project_id"`
		OK        bool   `json:"ok"`
		Error     string `json:"error"`
	} `json:"results"`
}

func postMerge(t *testing.T, h http.Handler, body string) mergeAnswer {
	t.Helper()
	rec := do(t, h, "POST", "/api/review-queue/merge", body)
	if rec.Code != 200 {
		t.Fatalf("merge: %d %s", rec.Code, rec.Body)
	}
	var a mergeAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	return a
}

// T-73 review: Merge all approved never lands a run that needs the owner's deliberate look (a production
// line, #security/#prod/#needs-alex/#data, protected paths or size): those merge one by one, with the
// base branch confirmed.
func TestMergeAllApprovedLeavesRunsThatNeedALook(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	d, _ := withDispatcher(t, s)
	prod := queueRepo(t, s, "prodline", "- [ ] T-1 Ship the thing @agent size:s\n")
	if _, err := s.DB.Exec(`INSERT INTO autopilot_projects (project_id, production) VALUES (?, 1)`, prod.ID); err != nil {
		t.Fatal(err)
	}
	plain := queueRepo(t, s, "plain", "- [ ] T-1 Add the thing @agent size:s\n- [ ] T-2 Rotate the keys @agent size:s #security\n")
	runs := []queuedRun{approvedRun(t, s, d, prod, "T-1"), approvedRun(t, s, d, plain, "T-1"), approvedRun(t, s, d, plain, "T-2")}
	h := s.Handler()

	rec := do(t, h, "GET", "/api/review-queue", "")
	var q struct {
		Items []struct {
			Project   string   `json:"project"`
			ItemID    string   `json:"item_id"`
			Base      string   `json:"base_branch"`
			NeedsLook []string `json:"needs_look"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil || len(q.Items) != 3 {
		t.Fatalf("queue: %s", rec.Body)
	}
	for _, it := range q.Items {
		want := it.Project == "prodline" || it.ItemID == "T-2"
		if (len(it.NeedsLook) > 0) != want || it.Base != "main" {
			t.Errorf("%s %s: needs_look %q base %q", it.Project, it.ItemID, it.NeedsLook, it.Base)
		}
	}

	a := postMerge(t, h, mergeBody(runs, ""))
	if a.Merged != 1 {
		t.Fatalf("bulk merged %d: %+v", a.Merged, a)
	}
	for _, r := range a.Results {
		ordinary := r.ProjectID == plain.ID && r.ItemID == "T-1"
		if r.OK != ordinary || (!ordinary && !strings.Contains(r.Error, "on its own")) {
			t.Errorf("result %+v", r)
		}
	}
	if itemStatus(t, prod, "T-1") != backlog.InReview || itemStatus(t, plain, "T-2") != backlog.InReview || itemStatus(t, plain, "T-1") != backlog.Done {
		t.Fatal("the wrong runs landed")
	}

	// alone, the production-line run needs its base branch confirmed
	if a := postMerge(t, h, mergeBody(runs[:1], "")); a.Merged != 0 || !strings.Contains(a.Results[0].Error, "confirm the base branch main") {
		t.Fatalf("single merge without confirmed_base: %+v", a)
	}
	if a := postMerge(t, h, mergeBody(runs[:1], "dev")); a.Merged != 0 {
		t.Fatalf("single merge with the wrong branch: %+v", a)
	}
	if a := postMerge(t, h, mergeBody([]queuedRun{withLook(t, h, runs[0])}, "main")); a.Merged != 1 || itemStatus(t, prod, "T-1") != backlog.Done {
		t.Fatalf("confirmed single merge: %+v", a)
	}
	if a := postMerge(t, h, mergeBody([]queuedRun{withLook(t, h, runs[2])}, "main")); a.Merged != 1 {
		t.Fatalf("confirmed #security merge: %+v", a)
	}
}

func TestMergeAllApprovedBounds(t *testing.T) {
	f := newQueueFixture(t)
	many := make([]queuedRun, mergeAllMax+1)
	for i := range many {
		many[i] = queuedRun{p: f.p, id: "T-1", tip: "x"}
	}
	if rec := do(t, f.h, "POST", "/api/review-queue/merge", mergeBody(many, "")); rec.Code != http.StatusBadRequest {
		t.Fatalf("%d items: %d", len(many), rec.Code)
	}
	if rec := do(t, f.h, "POST", "/api/review-queue/merge", `{"items":[]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("no items: %d", rec.Code)
	}
}

// In the server role the merge runs on the owner's identity and the merged event names him.
func TestReviewQueueMergeOnTheServerNamesOwner(t *testing.T) {
	f := newQueueFixture(t)
	f.s.Cfg.Role = config.RoleServer
	f.s.Identity = func(*http.Request) (string, bool) { return "alex@example.invalid", true }
	tip := f.tipF()
	f.approve(t, tip)
	h := f.s.Handler()
	if a := postMerge(t, h, mergeBody([]queuedRun{{p: f.p, id: "T-1", tip: tip}}, "")); a.Merged != 1 {
		t.Fatalf("merge: %+v", a)
	}
	text := eventsText(t, f.s)
	if !strings.Contains(text, "by alex@example.invalid") || !strings.Contains(text, "merged at the AI-approved commit") {
		t.Fatalf("events:\n%s", text)
	}
	evs, _ := events.List(f.s.DB, time.Time{}, 0)
	for _, e := range evs {
		if strings.Contains(e.Text, "AI-approved") && e.Kind != "review" {
			t.Fatalf("kind %q", e.Kind)
		}
	}
}

// Each refusal of the autopilot gets its own state, not "changes asked".
func TestReviewQueueNamesEachOutcome(t *testing.T) {
	f := newQueueFixture(t)
	for outcome, want := range map[string]string{"gate": reviewqueue.AIGate, "too_big": reviewqueue.AITooBig, "denied": reviewqueue.AIDenied, "risky": reviewqueue.AIRisky,
		"not_approved": reviewqueue.AIChanges, "review_failed": reviewqueue.AIFailed, "merge_failed": reviewqueue.AIOther} {
		if _, err := f.s.DB.Exec(`INSERT OR REPLACE INTO autopilot_reviews (run_id, project_id, item_id, outcome, final, at) VALUES (?, ?, 'T-1', ?, 1, ?)`,
			f.run.ID, f.p.ID, outcome, f.now.Unix()); err != nil {
			t.Fatal(err)
		}
		if got := f.queue(t).Items[0].AI; got != want {
			t.Errorf("%s: ai %q, want %q", outcome, got, want)
		}
	}
}

// Rebase via agent refuses a #security or #prod item: no agent would start it on its own.
func TestRebaseViaAgentRefusesRiskyItems(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	d, _ := withDispatcher(t, s)
	p := queueRepo(t, s, "gamma", "- [ ] T-1 Rotate the keys @agent size:s #security\n- [ ] T-2 Flip the switch @agent size:s #prod\n")
	approvedRun(t, s, d, p, "T-1")
	approvedRun(t, s, d, p, "T-2")
	for _, id := range []string{"T-1", "T-2"} {
		rec := do(t, s.Handler(), "POST", "/api/review-queue/rebase", `{"project_id":"`+p.ID+`","item_id":"`+id+`"}`)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "press Run yourself") || itemStatus(t, p, id) != backlog.InReview {
			t.Fatalf("%s: %d %s", id, rec.Code, rec.Body)
		}
	}
}

// In the server role a project whose agents are held is sent back with a note that it waits for Run.
func TestRebaseViaAgentSaysAHeldProjectWaitsForRun(t *testing.T) {
	f := newQueueFixture(t)
	f.s.Cfg.Role = config.RoleServer
	f.s.Identity = func(*http.Request) (string, bool) { return "alex@example.invalid", true }
	rec := do(t, f.s.Handler(), "POST", "/api/review-queue/rebase", `{"project_id":"`+f.p.ID+`","item_id":"T-1"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "waits in Ready until you press Run") {
		t.Fatalf("held: %d %s", rec.Code, rec.Body)
	}
}

// queueNeedsLook returns the needs_look reasons of item id in the queue.
func queueNeedsLook(t *testing.T, h http.Handler, projectID, id string) []string {
	t.Helper()
	rec := do(t, h, "GET", "/api/review-queue", "")
	var q struct {
		Items []struct {
			ProjectID string   `json:"project_id"`
			ItemID    string   `json:"item_id"`
			NeedsLook []string `json:"needs_look"`
			LookKey   string   `json:"look_key"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	for _, it := range q.Items {
		if it.ProjectID == projectID && it.ItemID == id {
			return it.NeedsLook
		}
	}
	t.Fatalf("%s not in the queue: %s", id, rec.Body)
	return nil
}

// M1: what the run's diff touches is read from the diff itself, not from the approval's text: an
// approval without any detail whose run adds package.json still needs a look.
func TestNeedsLookReadsTheDiffNotTheApprovalText(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	d, r := withDispatcher(t, s)
	p := queueRepo(t, s, "delta", "- [ ] T-1 Add the thing @agent size:s\n- [ ] T-2 Add more @agent size:s\n")
	r.mu.Lock()
	r.extra = map[string]string{"package.json": "{}\n"}
	r.mu.Unlock()
	withPkg := approvedRun(t, s, d, p, "T-1")
	r.mu.Lock()
	r.extra = nil
	r.mu.Unlock()
	plain := approvedRun(t, s, d, p, "T-2")
	h := s.Handler()
	if why := queueNeedsLook(t, h, p.ID, "T-1"); !strings.Contains(strings.Join(why, ";"), "package.json") {
		t.Fatalf("needs_look = %q", why)
	}
	a := postMerge(t, h, mergeBody([]queuedRun{withPkg, plain}, ""))
	if a.Merged != 1 || itemStatus(t, p, "T-1") != backlog.InReview {
		t.Fatalf("bulk with package.json: %+v", a)
	}
}

// m4, m5: #data and #needs-alex and the approval's own detail are reasons, each named once; a
// Merge all of one run that needs a look is still a bulk merge... of one: it needs the confirmation.
func TestNeedsLookTagsDetailAndOneRunMerge(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	d, _ := withDispatcher(t, s)
	p := queueRepo(t, s, "eps", "- [ ] T-1 Move the rows @agent size:s #data\n- [ ] T-2 Ask first @agent size:s #needs-alex #needs-alex\n- [ ] T-3 Plain @agent size:s\n")
	runs := []queuedRun{approvedRun(t, s, d, p, "T-1"), approvedRun(t, s, d, p, "T-2"), approvedRun(t, s, d, p, "T-3")}
	run3, _ := dispatch.GetRun(s.DB, p.ID, "T-3")
	if _, err := s.DB.Exec(`UPDATE autopilot_reviews SET detail = 'needs your eye: touches Makefile' WHERE run_id = ?`, run3.ID); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	for id, want := range map[string]string{"T-1": "#data", "T-2": "#needs-alex", "T-3": "touches Makefile"} {
		why := queueNeedsLook(t, h, p.ID, id)
		joined := strings.Join(why, ";")
		if !strings.Contains(joined, want) {
			t.Errorf("%s: needs_look %q lacks %q", id, why, want)
		}
		seen := map[string]bool{}
		for _, w := range why {
			if seen[w] {
				t.Errorf("%s: %q named twice", id, w)
			}
			seen[w] = true
		}
		if strings.Count(joined, "needs-alex") > 1 {
			t.Errorf("%s: tag named twice: %q", id, why)
		}
	}
	// one run that needs a look, sent alone without the confirmation: refused
	if a := postMerge(t, h, mergeBody(runs[:1], "")); a.Merged != 0 {
		t.Fatalf("one-run merge without confirmation: %+v", a)
	}
}

// m3: a single merge carries the reasons the dialog showed (look_key); the server refuses when its
// fresh reasons differ.
func TestSingleMergeRefusesChangedReasons(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	d, _ := withDispatcher(t, s)
	p := queueRepo(t, s, "zeta", "- [ ] T-1 Move the rows @agent size:s #data\n")
	run := approvedRun(t, s, d, p, "T-1")
	h := s.Handler()
	rec := do(t, h, "GET", "/api/review-queue", "")
	var q struct {
		Items []struct {
			LookKey string `json:"look_key"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil || len(q.Items) != 1 || q.Items[0].LookKey == "" {
		t.Fatalf("queue: %s", rec.Body)
	}
	key := q.Items[0].LookKey
	body := func(k string) string {
		return `{"items":[{"project_id":"` + p.ID + `","item_id":"T-1","tip":"` + run.tip + `","confirmed_base":"main","look_key":"` + k + `"}]}`
	}
	if a := postMerge(t, h, body("stale")); a.Merged != 0 || !strings.Contains(a.Results[0].Error, "changed") {
		t.Fatalf("stale reasons: %+v", a)
	}
	if a := postMerge(t, h, body(key)); a.Merged != 1 {
		t.Fatalf("matching reasons: %+v", a)
	}
}

// A run gated before T-69 has no gated commit: Merge all approved used to offer it and the merge
// refused it every time. It is left out of the bulk, and a single Merge confirms the commit by name.
func TestUngatedApprovedRunIsMergedOnlyByNamingItsCommit(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	d, _ := withDispatcher(t, s)
	p := queueRepo(t, s, "old", "- [ ] T-1 Add the thing @agent size:s\n- [ ] T-2 Add another thing @agent size:s\n")
	runs := []queuedRun{approvedRun(t, s, d, p, "T-1"), approvedRun(t, s, d, p, "T-2")}
	if _, err := s.DB.Exec(`UPDATE runs SET gated_sha = '' WHERE item_id = 'T-1'`); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	if body := do(t, h, "GET", "/api/review-queue", "").Body.String(); !strings.Contains(body, "you confirm "+runs[0].tip[:10]) || strings.Contains(body, runs[1].tip[:10]+"\"]") {
		t.Fatalf("the queue does not name the commit to confirm: %s", body)
	}
	if a := postMerge(t, h, mergeBody(runs, "")); a.Results[0].OK || !strings.Contains(a.Results[0].Error, "on its own") || itemStatus(t, p, "T-1") != backlog.InReview {
		t.Fatalf("bulk merge took the ungated run: %+v", a)
	}
	if a := postMerge(t, h, mergeBody(runs[:1], "main")); a.Merged != 0 {
		t.Fatalf("merged without the reasons shown: %+v", a)
	}
}

func TestUngatedApprovedRunMergesWhenConfirmed(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	d, _ := withDispatcher(t, s)
	p := queueRepo(t, s, "old", "- [ ] T-1 Add the thing @agent size:s\n")
	run := approvedRun(t, s, d, p, "T-1")
	if _, err := s.DB.Exec(`UPDATE runs SET gated_sha = ''`); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	if a := postMerge(t, h, mergeBody([]queuedRun{withLook(t, h, run)}, "main")); a.Merged != 1 || itemStatus(t, p, "T-1") != backlog.Done {
		t.Fatalf("confirmed merge: %+v", a)
	}
}

// m2: an unreadable autopilot setting counts as a production line (fail closed).
func TestProductionLineFailsClosed(t *testing.T) {
	s, _ := newServer(t)
	p := queueRepo(t, s, "eta", "")
	if s.ReviewQueue().ProductionLine(context.Background(), p, "main") {
		t.Fatal("main of a readable project counted as a production line")
	}
	if _, err := s.DB.Exec(`DROP TABLE autopilot_projects`); err != nil {
		t.Fatal(err)
	}
	if !s.ReviewQueue().ProductionLine(context.Background(), p, "main") {
		t.Fatal("an unreadable setting was not treated as a production line")
	}
}
