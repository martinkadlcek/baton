package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/autopilot"
	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/reviewqueue"
	"baton/internal/settings"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// waitingRun is one finished run in review in its own project, approved by the AI review at its gated tip.
type waitingRun struct {
	p   projects.Project
	id  string
	tip string
}

func (r waitingRun) ref() string { return r.id + "." + r.tip[:tipOnButton] }

// inReview makes a project with task T-1 In review; file is what the run's branch adds, tags go on the task.
func (e *env) inReview(name, file string, n int, tags ...string) waitingRun {
	t := e.t
	t.Helper()
	dir := filepath.Join(e.svc.Cfg.Server.ReposDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	title := "Hide cancelled events @agent size:s"
	for _, tag := range tags {
		title += " #" + tag
	}
	md := "# Backlog\n\n## Ready\n\n## In progress\n\n## In review\n\n- [ ] T-1 " + title + "\n  Branch: baton/T-1-x\n\n## Blocked\n\n## Done\n"
	write := func(f, body string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("BACKLOG.md", md)
	write("README.md", "# x\n")
	gitIn(t, dir, "init", "-q", "-b", "main")
	gitIn(t, dir, "config", "user.name", "Test")
	gitIn(t, dir, "config", "user.email", "test@example.invalid")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "init")
	gitIn(t, dir, "switch", "-q", "-c", "baton/T-1-x")
	body := "changed\n"
	if strings.HasPrefix(file, "big") {
		body = strings.Repeat("line\n", 5000)
	}
	write(file, body)
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "work")
	tip := gitIn(t, dir, "rev-parse", "HEAD")
	gitIn(t, dir, "switch", "-q", "main")
	p := e.register(projects.Project{ID: projects.ID(dir), Path: dir, Name: name, Profile: "private", Git: true})
	r := waitingRun{p: p, id: fmt.Sprintf("r-179800923%d-f7219%d", n, n), tip: tip}
	ended := e.now.Add(-time.Hour).Unix() + int64(n)
	for q, args := range map[string][]any{
		`INSERT INTO project_home (project_id, home, dispatch_hold, base_branch) VALUES (?, 'server', 0, 'main')`: {p.ID},
		`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, usd, summary, gated_sha)
			VALUES (?, ?, 'T-1', 'claude', 'm', 's', 'baton/T-1-x', 'main', '', 'review', ?, ?, 0.14, 'Hid the cancelled events.', ?)`: {r.id, p.ID, ended - 60, ended, tip},
		`INSERT INTO autopilot_reviews (run_id, project_id, item_id, outcome, final, findings, at, reviewed_tip, approved_tip)
			VALUES (?, ?, 'T-1', 'approved', 1, '[]', ?, ?, ?)`: {r.id, p.ID, ended, tip, tip},
	} {
		if _, err := e.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (e *env) withReviews(on bool) {
	e.t.Helper()
	cfg := e.svc.Cfg
	now := func() time.Time { return e.now }
	e.bot.Reviews = &Reviews{DB: e.db, Cfg: cfg,
		Queue: &reviewqueue.Queue{DB: e.db, Cfg: cfg, Vault: e.svc.Vault, Now: now, Caches: &reviewqueue.Caches{}},
		SendBack: func(ctx context.Context, projectID, itemID, feedback, who string) error {
			return review.SendBack(ctx, review.Deps{DB: e.db, Cfg: cfg, Now: now, Who: who}, projectID, itemID, feedback)
		},
		Requeue: func(_ context.Context, projectID, itemID string) error {
			return dispatch.Requeue(e.db, projectID, itemID)
		}}
	if err := settings.Set(e.db, settings.KeyTelegramReviews, fmt.Sprint(on)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) status(p projects.Project, id string) backlog.Status {
	e.t.Helper()
	for _, it := range e.items(p) {
		if it.ID == id {
			return it.Status
		}
	}
	e.t.Fatalf("no item %s", id)
	return backlog.Ready
}

// all is every call Telegram got, as text.
func (e *env) all() string {
	var b strings.Builder
	for _, c := range e.api.calls {
		if c.Method != "getUpdates" {
			fmt.Fprintf(&b, "%s %v\n", c.Method, c.Body)
		}
	}
	return b.String()
}

func (e *env) reset() { e.api.calls = nil }

func TestReviewCardMergeAndRevertButton(t *testing.T) {
	e := newEnv(t)
	a := e.inReview("alpha", "a.txt", 1)
	b := e.inReview("beta", "b.txt", 2)
	e.withReviews(true)
	e.handle(msg(1, "/review"))
	got := e.all()
	for _, want := range []string{"alpha T-1  Hide cancelled events", "Checks passed, AI review approved. 1 files, +1 -0, $0.14", "Hid the cancelled events.", "1 more after this one",
		"m:1:" + a.ref(), "s:1:" + a.id, "h:1:" + a.id, "r:1:" + a.id, "https://baton.example.test/#/board?project="} {
		if !strings.Contains(got, want) {
			t.Errorf("card lacks %q:\n%s", want, got)
		}
	}
	e.reset()
	e.handle(press(2, "m:1:"+a.ref()))
	if e.status(a.p, "T-1") != backlog.InReview || !strings.Contains(e.all(), "Yes, merge into main") {
		t.Fatalf("one press must only ask:\n%s", e.all())
	}
	e.reset()
	e.handle(press(3, "y:1:"+a.ref()))
	if e.status(a.p, "T-1") != backlog.Done || gitIn(t, a.p.Path, "show", "main:a.txt") != "changed" {
		t.Fatalf("not merged:\n%s", e.all())
	}
	rv, _ := autopilot.GetReview(e.db, a.id)
	if !rv.Merged || rv.MergeCommit == "" || !strings.Contains(e.all(), fmt.Sprintf("v:%d", rv.ID)) {
		t.Fatalf("no Revert for the merge (%+v):\n%s", rv, e.all())
	}
	if n := autopilot.MergedSince(e.db, a.p.ID, time.Unix(0, 0)); n != 0 {
		t.Fatalf("the owner's merge counts toward the autopilot's cap: %d", n)
	}
	if e.status(b.p, "T-1") != backlog.InReview {
		t.Fatal("another run was touched")
	}
	// the same press again does nothing
	e.reset()
	e.handle(press(4, "y:1:"+a.ref()))
	if !strings.Contains(e.all(), "not in review any more") {
		t.Fatalf("second confirmation:\n%s", e.all())
	}
}

// Every rule refuses on its own; the run stays in review.
func TestReviewMergeRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		file   string
		tags   []string
		before func(e *env, r waitingRun) // before the first press
		mid    func(e *env, r waitingRun) // between Merge and Yes
		// press overrides what is pressed (default Merge, then Yes)
		ask, yes func(r waitingRun) string
	}{
		"switch off":          {before: func(e *env, _ waitingRun) { _ = SetReviews(e.db, false, "x") }},
		"switched off midway": {mid: func(e *env, _ waitingRun) { _ = SetReviews(e.db, false, "x") }},
		"stopped midway":      {mid: func(e *env, _ waitingRun) { e.handle(msg(50, "/stop")) }},
		"no user recorded": {before: func(e *env, _ waitingRun) {
			e.bot.Link = func() (Link, error) { return Link{Token: testToken, Chat: testChat}, nil }
		}},
		"another user is recorded": {before: func(e *env, _ waitingRun) {
			e.bot.Link = func() (Link, error) { return Link{Token: testToken, Chat: testChat, User: 7}, nil }
		}},
		"confirmation expired": {mid: func(e *env, _ waitingRun) { e.now = e.now.Add(confirmFor + time.Second) }},
		"confirmed unasked":    {ask: func(waitingRun) string { return "" }},
		"another commit":       {yes: func(r waitingRun) string { return "y:1:" + r.id + ".00000000" }},
		"commit cut short":     {ask: func(r waitingRun) string { return "m:1:" + r.id + "." + r.tip[:3] }, yes: func(r waitingRun) string { return "y:1:" + r.id + "." + r.tip[:3] }},
		"no commit":            {ask: func(r waitingRun) string { return "m:1:" + r.id }, yes: func(r waitingRun) string { return "y:1:" + r.id }},
		"branch moved": {mid: func(e *env, r waitingRun) {
			gitIn(e.t, r.p.Path, "branch", "-f", "baton/T-1-x", "main")
		}},
		"security":        {tags: []string{"security"}},
		"prod":            {tags: []string{"prod"}},
		"data":            {tags: []string{"data"}},
		"needs the owner": {tags: []string{"needs-owner"}},
		"too big":         {file: "big.txt"},
		"protected file":  {file: "package.json"},
		"pipeline file":   {file: ".github/workflows/x.yml"},
		"no gated commit": {before: func(e *env, r waitingRun) { e.exec(`UPDATE runs SET gated_sha = ''`) }},
		"not approved":    {before: func(e *env, r waitingRun) { e.exec(`UPDATE autopilot_reviews SET outcome = 'not_approved'`) }},
		"judged anew":     {mid: func(e *env, r waitingRun) { e.exec(`UPDATE autopilot_reviews SET outcome = 'not_approved'`) }},
		"production line": {mid: func(e *env, r waitingRun) { e.exec(`DROP TABLE autopilot_projects`) }}, // unreadable = production
		"became work":     {mid: func(e *env, r waitingRun) { e.exec(`UPDATE projects SET profile = 'yonder'`) }},
		"daily limit": {before: func(e *env, r waitingRun) {
			for range maxTelegramMerges {
				e.exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (` + fmt.Sprint(e.now.Unix()) + `, 'telegram_merge', 'p', 'x')`)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			file := tc.file
			if file == "" {
				file = "a.txt"
			}
			r := e.inReview("alpha", file, 1, tc.tags...)
			head := gitIn(t, r.p.Path, "rev-parse", "main")
			e.withReviews(true)
			if tc.before != nil {
				tc.before(e, r)
			}
			ask, yes := "m:1:"+r.ref(), "y:1:"+r.ref()
			if tc.ask != nil {
				ask = tc.ask(r)
			}
			if tc.yes != nil {
				yes = tc.yes(r)
			}
			if ask != "" {
				e.handle(press(2, ask))
			}
			if tc.mid != nil {
				tc.mid(e, r)
			}
			e.handle(press(3, yes))
			if e.status(r.p, "T-1") != backlog.InReview || gitIn(t, r.p.Path, "rev-parse", "main") != head {
				t.Fatalf("merged:\n%s", e.all())
			}
		})
	}
}

func (e *env) exec(q string) {
	e.t.Helper()
	if _, err := e.db.Exec(q); err != nil {
		e.t.Fatal(err)
	}
}

// A press or a message from somebody else never reaches the cards.
func TestReviewStrangers(t *testing.T) {
	e := newEnv(t)
	r := e.inReview("alpha", "a.txt", 1)
	e.withReviews(true)
	e.handle(press(1, "m:1:"+r.ref()))
	e.reset()
	u := press(2, "y:1:"+r.ref())
	u.CallbackQuery.From.ID = 999
	e.handle(u)
	if len(e.api.calls) != 0 || e.status(r.p, "T-1") != backlog.InReview {
		t.Fatalf("a stranger was served:\n%s", e.all())
	}
}

func TestReviewCardsHideWorkProjects(t *testing.T) {
	e := newEnv(t)
	byProfile := e.inReview("alpha", "a.txt", 1)
	e.inReview("yonder-tool", "a.txt", 2)
	if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder' WHERE id = ?`, byProfile.p.ID); err != nil {
		t.Fatal(err)
	}
	e.withReviews(true)
	e.handle(msg(1, "/review"))
	if s := e.api.sent(); len(s) != 1 || s[0] != "Nothing waits for review." {
		t.Fatalf("sent %q", s)
	}
	for _, a := range []string{"x:1:", "h:1:", "s:1:", "t:1:", "m:1:"} {
		e.handle(press(2, a+byProfile.id))
	}
	if got := e.all(); strings.Contains(got, "alpha") || strings.Contains(got, "a.txt") || strings.Contains(got, "yonder") {
		t.Fatalf("a work project was named:\n%s", got)
	}
}

func TestReviewCardLookOnlyWhileOff(t *testing.T) {
	e := newEnv(t)
	r := e.inReview("alpha", "a.txt", 1)
	e.withReviews(false)
	e.handle(msg(1, "/review"))
	got := e.all()
	if !strings.Contains(got, "is off") || strings.Contains(got, "m:1:") || strings.Contains(got, "s:1:") {
		t.Fatalf("card while off:\n%s", got)
	}
	e.reset()
	e.handle(press(2, "h:1:"+r.id))
	if got := e.all(); !strings.Contains(got, "a[.]txt +1 -0") || strings.Contains(got, "changed\n") {
		t.Fatalf("changes:\n%s", got)
	}
	for _, d := range []string{"s:1:" + r.id, "g:1:" + r.id, "o:1:" + r.id} {
		e.handle(press(3, d))
	}
	if e.status(r.p, "T-1") != backlog.InReview {
		t.Fatal("sent back while off")
	}
}

func (e *env) feedback(p projects.Project) string {
	for _, n := range e.items(p)[0].Notes {
		if n.Key == backlog.KeyFeedback {
			return n.Text
		}
	}
	return ""
}

func TestReviewSendBack(t *testing.T) {
	reply := func(id, to int64, text string) Update {
		u := msg(id, text)
		u.Message.ReplyTo = &Message{MessageID: to, Text: fmt.Sprintf(askEN, "alpha", "T-1")}
		return u
	}
	setup := func(t *testing.T, tags ...string) (*env, waitingRun) {
		e := newEnv(t)
		r := e.inReview("alpha", "a.txt", 1, tags...)
		e.withReviews(true)
		return e, r
	}
	t.Run("the reviewer's findings", func(t *testing.T) {
		e, r := setup(t)
		e.exec(`UPDATE autopilot_reviews SET outcome = 'not_approved', findings = '["no test"]'`)
		e.handle(press(1, "s:1:"+r.id))
		if !strings.Contains(e.all(), "g:1:"+r.id) || e.status(r.p, "T-1") != backlog.InReview {
			t.Fatalf("offer:\n%s", e.all())
		}
		e.handle(press(2, "g:1:"+r.id))
		if fb := e.feedback(r.p); e.status(r.p, "T-1") != backlog.Ready || !strings.HasPrefix(fb, dispatch.AIFeedbackPrefix) || !strings.Contains(fb, "no test") {
			t.Fatalf("feedback %q", fb)
		}
	})
	t.Run("own words, once", func(t *testing.T) {
		e, r := setup(t)
		e.handle(press(1, "s:1:"+r.id))
		if !strings.Contains(e.all(), "force_reply:true") {
			t.Fatalf("no question:\n%s", e.all())
		}
		e.handle(msg(2, "an ordinary message"))
		if e.status(r.p, "T-1") != backlog.InReview {
			t.Fatal("a message that answers nothing was taken as feedback")
		}
		calls := e.agent.calls()
		e.handle(reply(3, 101, "Use the shorter title"))
		if e.status(r.p, "T-1") != backlog.Ready || e.feedback(r.p) != "Use the shorter title" || e.agent.calls() != calls {
			t.Fatalf("feedback %q, model calls %d", e.feedback(r.p), e.agent.calls()-calls)
		}
	})
	t.Run("too late", func(t *testing.T) {
		e, r := setup(t)
		e.handle(press(1, "s:1:"+r.id))
		e.now = e.now.Add(answerFor + time.Second)
		e.handle(reply(2, 101, "late"))
		if e.status(r.p, "T-1") != backlog.InReview || !strings.Contains(e.all(), "expired") {
			t.Fatalf("late answer:\n%s", e.all())
		}
	})
	t.Run("after a restart", func(t *testing.T) {
		e, r := setup(t)
		e.handle(reply(1, 77, "words for a forgotten question"))
		if e.status(r.p, "T-1") != backlog.InReview || e.agent.calls() != 0 || !strings.Contains(e.all(), "expired") {
			t.Fatalf("forgotten question:\n%s", e.all())
		}
	})
	t.Run("switched off meanwhile", func(t *testing.T) {
		e, r := setup(t)
		e.handle(press(1, "s:1:"+r.id))
		_ = SetReviews(e.db, false, "x")
		e.handle(reply(2, 101, "words"))
		if e.status(r.p, "T-1") != backlog.InReview {
			t.Fatal("sent back while off")
		}
	})
	t.Run("risky tag", func(t *testing.T) {
		e, r := setup(t, "security")
		e.exec(`UPDATE autopilot_reviews SET findings = '["no test"]'`)
		for _, a := range []string{"s:1:", "g:1:", "o:1:"} {
			e.handle(press(1, a+r.id))
		}
		if e.status(r.p, "T-1") != backlog.InReview || strings.Contains(e.all(), "force_reply") {
			t.Fatalf("a #security run was sent back:\n%s", e.all())
		}
	})
}

func TestRetryButton(t *testing.T) {
	block := func(e *env, r waitingRun) {
		if err := backlog.OpenStore(r.p.Path).Update(func(d *backlog.Document) error {
			if err := d.Move("T-1", backlog.Blocked); err != nil {
				return err
			}
			return d.SetNote("T-1", backlog.KeyBlocked, "gates failed (run "+r.id+", log x)")
		}); err != nil {
			e.t.Fatal(err)
		}
		e.exec(`UPDATE runs SET state = 'failed'`)
	}
	for name, tc := range map[string]struct {
		tags []string
		off  bool
		want backlog.Status
	}{
		"back to Ready": {want: backlog.Ready},
		"switch off":    {off: true, want: backlog.Blocked},
		"security":      {tags: []string{"security"}, want: backlog.Blocked},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			r := e.inReview("alpha", "a.txt", 1, tc.tags...)
			block(e, r)
			e.withReviews(!tc.off)
			e.handle(press(1, "t:1:"+r.id))
			if got := e.status(r.p, "T-1"); got != tc.want {
				t.Fatalf("item is %v, want %v:\n%s", got, tc.want, e.all())
			}
		})
	}
}

// The summary and failures carry buttons; without them, or when they cannot be sent, the text goes out plain.
func TestInformButtons(t *testing.T) {
	e := newEnv(t)
	p, work := e.project("alpha"), e.project("hidden")
	e.exec(`UPDATE projects SET profile = 'yonder' WHERE name = 'hidden'`)
	e.withReviews(true)
	o := &outbox{}
	inf := newInformer(e, o)
	inf.MaxPerHour = 20
	inf.Link = "https://baton.example.test/#/board"
	var marks []*Markup
	fail := false
	inf.Announce = func(_ string, m *Markup) error {
		if fail {
			return fmt.Errorf("%w: down", ErrNotDelivered)
		}
		marks = append(marks, m)
		return nil
	}
	t0 := time.Now().Truncate(time.Second)
	inf.Tick(t0)
	rec(t, e, "run_failed", p.ID, "T-1 Fix it: gates failed ($0.21, run r-1798009231-f72191)")
	rec(t, e, "run_failed", work.ID, "T-2 secret: gates failed ($0.21, run r-1798009232-f72192)")
	inf.Tick(t0.Add(time.Second))
	inf.Tick(t0.Add(20 * time.Second))
	if len(marks) != 1 || len(marks[0].Rows) != 2 || marks[0].Rows[0][0].Data != "t:1:r-1798009231-f72191" || marks[0].Rows[1][0].URL != inf.Link {
		t.Fatalf("failure buttons: %+v", marks)
	}
	rec(t, e, "run_review", p.ID, "T-3 A title ready for review ($0.10, run r-3)")
	inf.Tick(t0.Add(30 * time.Second))
	inf.Tick(t0.Add(40 * time.Minute))
	if len(marks) != 2 || !hasAction(marks[1], actReview) || !hasAction(marks[1], actMute) {
		t.Fatalf("summary buttons: %+v", marks)
	}
	if len(o.all()) != 0 {
		t.Fatalf("sent twice: %q", o.all())
	}
	fail = true
	rec(t, e, "run_failed", p.ID, "T-1 Fix it: gates failed ($0.21, run r-1798009233-f72193)")
	inf.Tick(t0.Add(41 * time.Minute))
	inf.Tick(t0.Add(42 * time.Minute))
	if got := o.all(); len(got) != 1 || !strings.Contains(got[0], "alpha T-1") {
		t.Fatalf("no plain message when the buttons cannot be sent: %q", got)
	}
	_ = SetReviews(e.db, false, "x")
	fail = false
	rec(t, e, "run_failed", p.ID, "T-1 Fix it: gates failed ($0.21, run r-1798009234-f72194)")
	inf.Tick(t0.Add(43 * time.Minute))
	inf.Tick(t0.Add(44 * time.Minute))
	if len(marks) != 2 || len(o.all()) != 2 {
		t.Fatalf("a Retry button while the switch is off: %+v", marks[len(marks)-1])
	}
}

func TestMuteUntilTomorrow(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 25, h, m, 0, 0, time.UTC) }
	for in, want := range map[time.Time]time.Time{
		at(22, 0): time.Date(2026, 12, 26, 7, 0, 0, 0, time.UTC),
		at(8, 0):  time.Date(2026, 12, 26, 7, 0, 0, 0, time.UTC),
		at(1, 0):  at(7, 0),
		at(6, 30): time.Date(2026, 12, 26, 7, 0, 0, 0, time.UTC),
	} {
		if got := muteUntil(in); !got.Equal(want) {
			t.Errorf("muteUntil(%v) = %v, want %v", in, got, want)
		}
	}
	e := newEnv(t)
	e.withReviews(false)
	e.handle(press(1, "q:1"))
	if !Quieted(e.db, e.now.Add(time.Hour)) {
		t.Fatal("not muted")
	}
}

func TestStopTurnsReviewsOff(t *testing.T) {
	e := newEnv(t)
	e.withReviews(true)
	e.handle(msg(1, "/stop"))
	if ReviewsOn(e.db) {
		t.Fatal("reviews from Telegram survive /stop")
	}
	evs, _ := events.List(e.db, time.Time{}, 0)
	if len(evs) == 0 {
		t.Fatal("not recorded")
	}
}

// Restricted words in a branch or a tag, and git's own error text, stay in Baton.
func TestReviewTextsStayClean(t *testing.T) {
	e := newEnv(t)
	r := e.inReview("alpha", "README.md", 1, "needs-yonder")
	gitIn(t, r.p.Path, "switch", "-q", "-c", "yonder-line")
	if err := os.WriteFile(filepath.Join(r.p.Path, "README.md"), []byte("# other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, r.p.Path, "commit", "-qam", "other")
	e.exec(`UPDATE runs SET base_branch = 'yonder-line'`)
	e.withReviews(true)
	e.handle(msg(1, "/review"))
	for _, a := range []string{"s:1:", "g:1:", "o:1:"} {
		e.handle(press(2, a+r.id))
	}
	if got := e.all(); !strings.Contains(got, "conflicts with (hidden)") || strings.Contains(got, "yonder") {
		t.Fatalf("sent:\n%s", got)
	}
	secret := errors.New("fatal: unable to access ssh://git@forge.example/srv/repos/x")
	if s := mergeProblem(secret, "en"); strings.Contains(s, "forge") {
		t.Fatalf("mergeProblem = %q", s)
	}
}

// A merge that fails says so in Baton's words.
func TestReviewMergeFailure(t *testing.T) {
	e := newEnv(t)
	r := e.inReview("alpha", "a.txt", 1)
	e.withReviews(true)
	e.handle(press(1, "m:1:"+r.ref()))
	gitIn(t, r.p.Path, "switch", "-q", "-c", "elsewhere")
	e.reset()
	e.handle(press(2, "y:1:"+r.ref()))
	if got := e.all(); !strings.Contains(got, "Not merged: see the Board") || strings.Contains(got, "elsewhere") {
		t.Fatalf("sent:\n%s", got)
	}
}

// Two taps at once merge once, and the second does not take the Revert button away.
func TestReviewDoubleTap(t *testing.T) {
	e := newEnv(t)
	r := e.inReview("alpha", "a.txt", 1)
	e.withReviews(true)
	e.handle(press(1, "m:1:"+r.ref()))
	e.reset()
	done := make(chan struct{}, 2)
	for i := range 2 {
		go func() { e.handle(press(int64(2+i), "y:1:"+r.ref())); done <- struct{}{} }()
	}
	<-done
	<-done
	if e.status(r.p, "T-1") != backlog.Done {
		t.Fatalf("not merged:\n%s", e.all())
	}
	last := ""
	for _, c := range e.api.calls {
		if c.Method == "editMessageText" || c.Method == "editMessageReplyMarkup" {
			last = fmt.Sprint(c.Body)
		}
	}
	if !strings.Contains(last, "Merged into main") || !strings.Contains(last, "Revert") {
		t.Fatalf("the card ends as %s", last)
	}
}

// Retry never undoes the owner's own word on a task.
func TestRetryKeepsTheOwnersBlock(t *testing.T) {
	for name, change := range map[string]string{
		"discarded":    `UPDATE runs SET state = 'discarded'`,
		"blocked anew": ``,
		"became work":  `UPDATE projects SET profile = 'yonder'`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			r := e.inReview("alpha", "a.txt", 1)
			note := "gates failed (run " + r.id + ")"
			if change == "" {
				note = "not needed any more"
			}
			e.exec(`UPDATE runs SET state = 'failed'`)
			if err := backlog.OpenStore(r.p.Path).Update(func(d *backlog.Document) error {
				if err := d.Move("T-1", backlog.Blocked); err != nil {
					return err
				}
				return d.SetNote("T-1", backlog.KeyBlocked, note)
			}); err != nil {
				t.Fatal(err)
			}
			if change != "" {
				e.exec(change)
			}
			e.withReviews(true)
			e.handle(press(1, "t:1:"+r.id))
			if got := e.status(r.p, "T-1"); got != backlog.Blocked {
				t.Fatalf("item is %v", got)
			}
		})
	}
}

// A Telegram that cannot be reached got nothing, so the plain message goes out at once.
func TestUnreachableTelegramIsNotDelivered(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c := &Client{Base: srv.URL, Token: "123:abc"}
	if _, err := c.Send(t.Context(), 1, "x", nil); !errors.Is(err, ErrNotDelivered) || strings.Contains(err.Error(), "123:abc") {
		t.Fatalf("err = %v", err)
	}
}

// /stop cancels the running agents even when a switch cannot be written.
func TestStopCancelsWhenASettingFails(t *testing.T) {
	e := newEnv(t)
	e.withReviews(true)
	e.exec(`CREATE TRIGGER broken BEFORE UPDATE ON settings WHEN NEW.key = 'telegram_reviews' BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	cancelled := 0
	e.bot.StopRuns = func(context.Context) (int, error) { cancelled++; return 2, nil }
	e.reset()
	e.handle(msg(1, "/stop"))
	if cancelled != 1 || !autopilot.Off(e.db) || !strings.Contains(e.all(), "Stopped only in part") {
		t.Fatalf("cancelled %d, off %v:\n%s", cancelled, autopilot.Off(e.db), e.all())
	}
}
