package telegram

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A busy morning is one message: every project's agents finish within half an hour, and lessons are proposed.
func TestAMorningOfRunsIsOneSummary(t *testing.T) {
	e := newEnv(t)
	names := []string{"alpha", "beta", "gamma", "delta", "eps", "zeta"}
	var ids []string
	for _, n := range names {
		ids = append(ids, e.project(n).ID)
	}
	work := e.project("hidden")
	if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder', name = 'Real Yonder Name' WHERE id = ?`, work.ID); err != nil {
		t.Fatal(err)
	}
	o := &outbox{}
	start := func() *Informer {
		inf := newInformer(e, o)
		inf.Link = "https://baton.example.test/#/board"
		return inf
	}
	inf := start()
	t0 := time.Now().Truncate(time.Second)
	inf.Tick(t0)
	for k := range 24 {
		at := t0.Add(time.Duration(k) * time.Minute)
		rec(t, e, "run_review", ids[k%len(ids)], fmt.Sprintf("T-%d A title ready for review ($0.10, run r-%d)", k, k))
		if k == 5 {
			rec(t, e, "run_review", work.ID, "T-1 secret title ready for review ($0.10, run r-w)")
			rec(t, e, "item_added", ids[0], "D-16 Add lessons from alpha T-5?")
			rec(t, e, "item_added", ids[0], "D-17 Add the skill go-retry from alpha T-6?")
		}
		inf.Tick(at)
		inf.Tick(at.Add(20 * time.Second))
		if k == 12 {
			inf = start() // a restart keeps the summary
		}
	}
	if got := o.all(); len(got) != 0 {
		t.Fatalf("sent while the runs were still coming in: %q", got)
	}
	last := t0.Add(23 * time.Minute)
	inf.Tick(last.Add(29 * time.Minute))
	inf.Tick(last.Add(31 * time.Minute))
	inf.Tick(last.Add(32 * time.Minute))
	inf.Tick(last.Add(3 * time.Hour))
	got := o.all()
	if len(got) != 1 {
		t.Fatalf("messages = %q, want one summary", got)
	}
	for _, want := range []string{"25 ready for review: alpha 4, beta 4, delta 4, eps 4, gamma 4, +2 project(s)", "2 proposal(s) with lessons", inf.Link} {
		if !strings.Contains(got[0], want) {
			t.Errorf("summary lacks %q:\n%s", want, got[0])
		}
	}
	if strings.Contains(got[0], "Yonder") || strings.Contains(got[0], "secret") {
		t.Errorf("the summary names a work project:\n%s", got[0])
	}
}

// Results that keep coming do not put the summary off for ever, and failures and real decisions never wait.
func TestSummaryIsBoundedAndUrgentLinesAreNot(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	o := &outbox{}
	inf := newInformer(e, o)
	inf.MaxPerHour = 20
	t0 := time.Now().Truncate(time.Second)
	inf.Tick(t0)
	rec(t, e, "run_failed", p.ID, "T-90 broke (run r-90)")
	rec(t, e, "item_added", p.ID, "D-4 Add lessons to the school app?")
	inf.Tick(t0.Add(time.Second))
	inf.Tick(t0.Add(12 * time.Second))
	if got := o.all(); len(got) != 1 || !strings.Contains(got[0], "T-90 broke") || !strings.Contains(got[0], "Decision waits for you: alpha D-4") {
		t.Fatalf("urgent lines = %q", got)
	}
	for m := 1; m <= 125; m += 10 {
		rec(t, e, "run_review", p.ID, fmt.Sprintf("T-%d x ready for review", m))
		inf.Tick(t0.Add(time.Duration(m) * time.Minute))
		inf.Tick(t0.Add(time.Duration(m)*time.Minute + 15*time.Second))
	}
	if got := o.all(); len(got) != 2 || !strings.Contains(got[1], "13 ready for review: alpha 13") {
		t.Fatalf("after two hours of results: %q", got)
	}
}

// While the chat is muted the summary waits; a kind turned off in the meantime is left out.
func TestSummaryWaitsForTheQuietAndTheSwitch(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	o := &outbox{}
	inf := newInformer(e, o)
	t0 := time.Now().Truncate(time.Second)
	inf.Tick(t0)
	rec(t, e, "run_review", p.ID, "T-1 x ready for review")
	rec(t, e, "item_added", p.ID, "D-1 Add lessons from alpha T-1?")
	inf.Tick(t0.Add(time.Second))
	if err := SetQuiet(e.db, t0.Add(3*time.Hour), "test"); err != nil {
		t.Fatal(err)
	}
	inf.Tick(t0.Add(time.Hour))
	inf.Tick(t0.Add(time.Hour + time.Minute))
	if got := o.all(); len(got) != 0 {
		t.Fatalf("sent while quiet: %q", got)
	}
	if err := SetKind(e.db, KindReview, false); err != nil {
		t.Fatal(err)
	}
	inf.Tick(t0.Add(3*time.Hour + time.Minute))
	inf.Tick(t0.Add(3*time.Hour + 2*time.Minute))
	if got := o.all(); len(got) != 1 || strings.Contains(got[0], "ready for review") || !strings.Contains(got[0], "1 proposal(s)") {
		t.Fatalf("after the quiet: %q", got)
	}
}

// The summary is kept until it is delivered: not lost to a failing Telegram, a restart or a flood, and sent once.
func TestSummarySurvivesFailuresAndARestart(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	o := &outbox{err: errors.New("telegram: 502 Bad Gateway")}
	inf := newInformer(e, o)
	t0 := time.Now().Truncate(time.Second)
	inf.Tick(t0)
	rec(t, e, "run_review", p.ID, "T-1 x ready for review")
	inf.Tick(t0.Add(time.Second))
	inf.Tick(t0.Add(31 * time.Minute)) // due, but Telegram is down
	for k := range 40 {
		rec(t, e, "run_failed", p.ID, fmt.Sprintf("T-%d flood", 100+k))
	}
	inf.Tick(t0.Add(33 * time.Minute))
	inf = newInformer(e, o)
	inf.Tick(t0.Add(34 * time.Minute))
	o.mu.Lock()
	o.err = nil
	o.mu.Unlock()
	inf.Tick(t0.Add(36 * time.Minute))
	inf = newInformer(e, o)
	inf.Tick(t0.Add(37 * time.Minute))
	inf.Tick(t0.Add(5 * time.Hour))
	if got := o.all(); len(got) != 1 || !strings.Contains(got[0], "1 ready for review: alpha 1") {
		t.Fatalf("messages = %q, want the summary once", got)
	}
}
