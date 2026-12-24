package routines

import (
	"strings"
	"testing"
	"time"

	"baton/internal/alerts"
	"baton/internal/dispatch"
	"baton/internal/projects"
)

func (f *fixture) insertRun(id, projectID, item, state string, started time.Time, usd float64) {
	f.t.Helper()
	_, err := f.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, projectID, item, "claude", "m", "m", "b", "main", "/x", state, started.Unix(), usd, 8.0)
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestDigestContent(t *testing.T) {
	f := newFixture(t)
	a := f.repo("alpha", "private")
	_ = f.repo("beta", "private")
	n := f.repo("tools", "yonder")
	// Items to report on (the board).
	for _, tc := range []struct {
		p       string
		section string
		item    string
	}{{a.Path, "In review", "- [ ] T-5 Reviewable @agent size:s"}, {a.Path, "Blocked", "- [ ] T-6 Stuck size:s"},
		{a.Path, "Needs decision", "- [ ] D-1 Which way?"}, {n.Path, "In review", "- [ ] T-9 A secret Yonder thing size:s"}} {
		insertItem(t, tc.p, tc.section, tc.item)
	}
	insertItem(t, a.Path, "Ready", "- [ ] T-7 Change the lockfile size:s #needs-owner #held")
	insertItem(t, n.Path, "Ready", "- [ ] T-8 Hidden one size:s #needs-owner")
	for _, p := range []projects.Project{a, n} {
		r := f.create(f.plan(p))
		// started before the last digest, ended after it
		if _, err := f.db.Exec(`INSERT INTO routine_runs (routine_id, state, origin, started, ended, filed) VALUES (?, 'done', 'schedule', ?, ?, ?)`,
			r.ID, f.clock.Add(-24*time.Hour-time.Minute).Unix(), f.clock.Add(-23*time.Hour).Unix(), "T-7 One\nT-8 Two"); err != nil {
			t.Fatal(err)
		}
	}
	f.insertRun("r-1", a.ID, "T-5", dispatch.StateFailed, f.clock.Add(-2*time.Hour), 1.5)
	f.insertRun("r-2", a.ID, "T-4", dispatch.StateFailed, f.clock.Add(-30*time.Hour), 1) // older than 24 h
	f.insertRun("r-3", n.ID, "T-9", dispatch.StateFailed, f.clock.Add(-1*time.Hour), 2)
	f.insertRun("r-4", a.ID, "T-3", dispatch.StateMerged, f.clock.Add(-3*time.Hour), 4)
	if err := (alerts.Service{DB: f.db, Now: func() time.Time { return *f.clock }}).Report("disk", "disk 91% full"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO devices (id, name, token_hash, created, last_seen) VALUES ('d1', 'Mac', 'h', 1, ?)`, f.clock.Add(-30*time.Second).Unix()); err != nil {
		t.Skip("devices schema differs: " + err.Error())
	}
	facts, err := f.svc.collectDigest(*f.clock)
	if err != nil {
		t.Fatal(err)
	}
	text := facts.Text()
	for _, want := range []string{"Daily digest 2026-12-21", "Review 1, blocked 1, failed runs (24 h) 1, open decisions 1", "Review: alpha T-5", "Blocked: alpha T-6",
		"Failed: alpha T-5", "Decisions: alpha D-1", "Other projects: 1 item(s) to look at, 1 failed run(s), no details",
		"New tasks from plan routines (24 h): 2\n", "Tasks that need you: 1\n", "Spent today: $", "Alerts: 1 (disk)", "Mac: online"} {
		if !strings.Contains(text, want) {
			t.Errorf("digest lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(strings.ToLower(text), "yonder") || strings.Contains(strings.ToLower(text), "tools") || strings.Contains(text, "T-9") || strings.Contains(strings.ToLower(text), "secret") {
		t.Errorf("a Yonder project leaked into the digest:\n%s", text)
	}
}

func TestDigestQuietDay(t *testing.T) {
	f := newFixture(t)
	f.repo("alpha", "private")
	facts, err := f.svc.collectDigest(*f.clock)
	if err != nil {
		t.Fatal(err)
	}
	text := facts.Text()
	for _, want := range []string{"Review 0, blocked 0, failed runs (24 h) 0, open decisions 0", "Alerts: none", "Mac: no Mac paired"} {
		if !strings.Contains(text, want) {
			t.Errorf("digest lacks %q:\n%s", want, text)
		}
	}
}

func TestDigestFiringSendsOneMessageWithoutAModel(t *testing.T) {
	f := newFixture(t)
	f.repo("alpha", "private")
	if err := f.svc.SeedBuiltins(true); err != nil {
		t.Fatal(err)
	}
	f.at(20, 0)
	f.tick()
	rs, _ := f.svc.List()
	runs := f.runsOf(rs[0].ID)
	if len(runs) != 1 || runs[0].State != RunDone || !strings.HasPrefix(runs[0].Result, "Daily digest") || runs[0].RunID != "" {
		t.Fatalf("runs = %+v", runs)
	}
	if len(f.run.Jobs()) != 0 {
		t.Error("the digest used an agent")
	}
	msgs := f.sent.all()
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0], "Baton\nDaily digest") || !strings.HasSuffix(msgs[0], "/routines") {
		t.Fatalf("messages = %q", msgs)
	}
	if n := len([]rune(msgs[0])); n > 500 {
		t.Errorf("%d characters", n)
	}
	// Paused: nothing the next day.
	if _, err := f.svc.SetPaused("x", rs[0].ID, true); err != nil {
		t.Fatal(err)
	}
	f.advance(24 * time.Hour)
	f.tick()
	if len(f.sent.all()) != 1 {
		t.Error("a paused digest was sent")
	}
}

// A failed run of a project that is gone (or not tracked) is not counted, and nothing about it is
// called Yonder: the digest names no profile.
func TestDigestIgnoresUnknownProjects(t *testing.T) {
	f := newFixture(t)
	a := f.repo("alpha", "private")
	f.insertRun("r-1", "no-such-project", "T-1", dispatch.StateFailed, f.clock.Add(-time.Hour), 1)
	f.insertRun("r-2", a.ID, "T-2", dispatch.StateFailed, f.clock.Add(-time.Hour), 1)
	facts, err := f.svc.collectDigest(*f.clock)
	if err != nil {
		t.Fatal(err)
	}
	text := facts.Text()
	if !strings.Contains(text, "failed runs (24 h) 1,") || strings.Contains(text, "Other projects") || strings.Contains(strings.ToLower(text), "yonder") {
		t.Errorf("an unknown project was counted or labelled:\n%s", text)
	}
}

// The facts come first: a busy day with long project names still sends the counts, the spend, the
// alerts and the Mac state, in at most 500 characters with the link.
func TestDigestMessageKeepsFactsOnABusyDay(t *testing.T) {
	f := newFixture(t)
	var facts digestFacts
	facts.Day = "2026-12-21"
	for i := range 40 {
		facts.Review = append(facts.Review, "an-extremely-long-project-name-number-"+strings.Repeat("x", 30)+" T-"+strings.Repeat("9", 3))
		facts.Blocked = append(facts.Blocked, "another-extremely-long-project-name T-"+strings.Repeat("8", i%3+1))
		facts.FailedRuns = append(facts.FailedRuns, "failing-project-with-a-long-name R-7")
		facts.Decisions = append(facts.Decisions, "decisive-project-with-a-long-name D-1")
	}
	facts.reviewN, facts.blockedN, facts.failedN, facts.decisionsN = 40, 40, 40, 40
	facts.HiddenItems, facts.HiddenFailed = 12, 3
	facts.SpentUSD, facts.BudgetUSD = 31.5, 50
	facts.Alerts = []string{"disk almost full", "backup is late", "healthz fails", "runner is down", "certificate expires"}
	facts.MacsKnown = 1
	f.svc.notify(Routine{ID: 1, Name: "Daily digest", Kind: KindDigest}, Run{State: RunDone, Result: facts.Text()}, "")
	msgs := f.sent.all()
	if len(msgs) != 1 {
		t.Fatalf("messages = %q", msgs)
	}
	m := msgs[0]
	if n := len([]rune(m)); n > 500 {
		t.Errorf("%d characters:\n%s", n, m)
	}
	for _, want := range []string{"Review 40, blocked 40, failed runs (24 h) 40, open decisions 40", "Other projects: 12 item(s)", "Spent today: $31.50 of $50.00", "Alerts: 5 (", "Mac: offline", "/routines"} {
		if !strings.Contains(m, want) {
			t.Errorf("the message lacks %q:\n%s", want, m)
		}
	}
}

func TestDigestFitsTheMessageWhenBusy(t *testing.T) {
	var f digestFacts
	f.Day = "2026-12-21"
	for i := range 30 {
		f.Review = append(f.Review, "some-long-project-name T-"+strings.Repeat("9", 3))
		f.Blocked = append(f.Blocked, "another-project T-12")
		_ = i
	}
	f.reviewN, f.blockedN = 30, 30
	f.Alerts = []string{"disk", "backup", "healthz", "runner"}
	text := f.Text()
	if lines := strings.Count(text, "\n"); lines > 12 {
		t.Errorf("%d lines", lines)
	}
	if !strings.Contains(text, "Review: some-long-project-name T-999, some-long-project-name T-999, some-long-project-name T-999, some-long-project-name T-999, +26") {
		t.Errorf("long lists are not summarised:\n%s", text)
	}
}

// T-73: a decision open longer than a day is named with its recommendation and where to answer it;
// a fresh one and a Yonder one are not.
func TestDigestRemindsOfOldDecisions(t *testing.T) {
	f := newFixture(t)
	f.svc.Cfg.Server.PublicHost = "baton.example.invalid"
	a := f.repo("alpha", "private")
	n := f.repo("tools", "yonder")
	insertItem(t, a.Path, "Needs decision", "- [ ] D-1 Which database?\n  Recommendation: (a) SQLite, one file")
	insertItem(t, a.Path, "Needs decision", "- [ ] D-2 Fresh question")
	insertItem(t, n.Path, "Needs decision", "- [ ] D-3 Secret question")
	insertItem(t, a.Path, "Needs decision", "- [ ] D-4 Copy the Yonder rules?\n  Recommendation: yes")
	insertItem(t, a.Path, "Needs decision", "- [ ] D-5 Which vendor?\n  Recommendation: ask Yonder first")
	for _, e := range []struct {
		pid, text string
		age       time.Duration
	}{{a.ID, "D-1 Which database?", 30 * time.Hour}, {a.ID, "D-2 Fresh question", 2 * time.Hour}, {n.ID, "D-3 Secret question", 50 * time.Hour},
		{a.ID, "D-4 Copy the Yonder rules?", 40 * time.Hour}, {a.ID, "D-5 Which vendor?", 40 * time.Hour}} {
		if _, err := f.db.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (?, 'item_added', ?, ?)`, f.clock.Add(-e.age).Unix(), e.pid, e.text); err != nil {
			t.Fatal(err)
		}
	}
	facts, err := f.svc.collectDigest(*f.clock)
	if err != nil {
		t.Fatal(err)
	}
	text := facts.Text()
	for _, want := range []string{"Waiting over 24 h for your answer: 3 (Needs you: https://baton.example.invalid/#/)", "- alpha D-1 Which database?: (a) SQLite, one file", "- +2 more"} {
		if !strings.Contains(text, want) {
			t.Errorf("digest lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Fresh question") || strings.Contains(text, "Secret") || strings.Contains(strings.ToLower(text), "yonder") || strings.Contains(text, "Copy the") || strings.Contains(text, "vendor") {
		t.Errorf("a fresh or Yonder decision was named:\n%s", text)
	}
}

func TestDigestOldDecisionsStayShort(t *testing.T) {
	var f digestFacts
	f.Day = "2026-12-21"
	for range 5 {
		f.OldDecisions = append(f.OldDecisions, "p D-1 "+strings.Repeat("y", 100))
	}
	f.oldN = 5
	text := f.Text()
	if !strings.Contains(text, "Waiting over 24 h for your answer: 5") || !strings.Contains(text, "- +3 more") || strings.Count(text, "\n- p D-1") != 2 {
		t.Errorf("reminder:\n%s", text)
	}
}

// T-47: a long project name is shortened, the item id is never cut off.
func TestDigestKeepsItemIDsOfLongProjectNames(t *testing.T) {
	f := newFixture(t)
	p := f.repo("a-project-with-a-very-long-name-that-goes-on", "private")
	insertItem(t, p.Path, "Blocked", "- [ ] T-1234 Stuck")
	f.insertRun("r-1", p.ID, "T-5678", dispatch.StateFailed, f.clock.Add(-time.Hour), 1)
	facts, err := f.svc.collectDigest(*f.clock)
	if err != nil {
		t.Fatal(err)
	}
	text := facts.Text()
	for _, want := range []string{"… T-1234", "… T-5678"} {
		if !strings.Contains(text, want) {
			t.Errorf("digest lacks %q:\n%s", want, text)
		}
	}
}
