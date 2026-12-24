package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/autopilot"
	"baton/internal/events"
	"baton/internal/orchestrator"
	"baton/internal/settings"
)

// telegramEvents returns the texts of the audit events of kind telegram.
func telegramEvents(t *testing.T, e *env) []string {
	t.Helper()
	evs, err := events.After(e.db, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.Kind == "telegram" {
			out = append(out, ev.Text)
		}
	}
	return out
}

func anyContains(l []string, s string) bool {
	for _, x := range l {
		if strings.Contains(x, s) {
			return true
		}
	}
	return false
}

// TestInformQuietRules (T-66): a run the autopilot will judge is not announced as ready for review,
// routine and reviewer runs (R- items) are never announced, a Mac command that worked is silent by
// default while one that failed or was refused is announced, and while the owner has muted the chat
// only a decision gets through.
func TestInformQuietRules(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	q := e.project("beta")
	o := &outbox{}
	inf := newInformer(e, o)
	inf.Quiet = func(id string) bool { return id == q.ID } // beta: auto-merge decides
	t0 := time.Now()
	inf.Tick(t0)

	rec(t, e, "run_review", q.ID, "T-1 Auto one ready for review ($0.10, run r-1)")
	rec(t, e, "run_review", p.ID, "T-2 Manual one ready for review ($0.10, run r-2)")
	rec(t, e, "run_failed", p.ID, "R-review-T-3 reviewer crashed (run r-3)")
	rec(t, e, "run_review", p.ID, "R-24 Weekly report ready for review ($0.05, run r-4)")
	e.satMac("dev1", "x", "Xproj", "private", true, "T-1", "x task")
	e.ack("c1", "dev1", "dev1/x", "merge", "merged baton/T-3-x", t0.Unix()+1)
	e.ack("c2", "dev1", "dev1/x", "merge", "error: review: merge conflict", t0.Unix()+2)
	e.ack("c3", "dev1", "dev1/x", "home_preview", "refused: not a git repository", t0.Unix()+3)
	inf.Tick(t0.Add(time.Second))
	inf.Tick(t0.Add(20 * time.Second))
	got := strings.Join(o.all(), "\n---\n")
	if b := inf.batch; len(b.Review) != 1 || b.Review["alpha"] != 1 {
		t.Errorf("waiting for the summary: %+v, want alpha's one run", b)
	}
	for _, want := range []string{"Mac command merge: error", "Mac command home_preview: refused"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, not := range []string{"Auto one", "Manual one", "R-review", "R-24", "merged baton/T-3-x"} {
		if strings.Contains(got, not) {
			t.Errorf("announced %q:\n%s", not, got)
		}
	}

	// A successful command is announced once its own switch is on.
	if err := SetKind(e.db, KindCommandDone, true); err != nil {
		t.Fatal(err)
	}
	e.ack("c4", "dev1", "dev1/x", "merge", "merged baton/T-4-x", t0.Unix()+4)
	inf.Tick(t0.Add(30 * time.Second))
	inf.Tick(t0.Add(50 * time.Second))
	if all := strings.Join(o.all(), "\n"); !strings.Contains(all, "merged baton/T-4-x") {
		t.Fatalf("command_done on, success not announced:\n%s", all)
	}

	// Quiet: review, failure and command lines are dropped; a decision still goes.
	before := len(o.all())
	if err := SetQuiet(e.db, t0.Add(2*time.Hour), "test"); err != nil {
		t.Fatal(err)
	}
	rec(t, e, "run_review", p.ID, "T-5 Muted ready for review ($0.10, run r-5)")
	rec(t, e, "run_failed", p.ID, "T-6 Muted failure (run r-6)")
	e.ack("c5", "dev1", "dev1/x", "merge", "error: boom", t0.Unix()+5)
	rec(t, e, "item_added", p.ID, "D-7 Which queue?")
	inf.Tick(t0.Add(60 * time.Second))
	inf.Tick(t0.Add(80 * time.Second))
	after := o.all()[before:]
	if len(after) != 1 || !strings.Contains(after[0], "Decision waits for you: alpha D-7 Which queue?") {
		t.Fatalf("while quiet sent %q, want only the decision", after)
	}
	for _, not := range []string{"Muted", "boom"} {
		if strings.Contains(after[0], not) {
			t.Fatalf("while quiet sent %q", after[0])
		}
	}
	// After the quiet ends, lines flow again.
	rec(t, e, "run_failed", p.ID, "T-8 Loud again (run r-8)")
	inf.Tick(t0.Add(3 * time.Hour))
	inf.Tick(t0.Add(3*time.Hour + 20*time.Second))
	if all := strings.Join(o.all(), "\n"); !strings.Contains(all, "T-8 Loud again") {
		t.Fatalf("after the quiet ended nothing was sent:\n%s", all)
	}
}

// TestQuietCommand (T-66): /quiet mutes for 8 hours by default or N hours, /quiet off ends it, each
// change is audited with who did it, and nonsense is answered with the usage.
func TestQuietCommand(t *testing.T) {
	e := newEnv(t)
	e.handle(msg(1, "/quiet"))
	until := QuietUntil(e.db)
	if want := e.now.Add(8 * time.Hour); !until.Equal(want.Truncate(time.Second)) {
		t.Fatalf("quiet until %v, want %v", until, want)
	}
	if !Quieted(e.db, e.now.Add(7*time.Hour)) || Quieted(e.db, e.now.Add(9*time.Hour)) {
		t.Fatal("Quieted does not follow the until time")
	}
	if got := e.lastSent(); !strings.Contains(got, "Quiet until") || !strings.Contains(got, "decisions") {
		t.Fatalf("reply = %q", got)
	}
	e.handle(msg(2, "/quiet 2"))
	if got := QuietUntil(e.db); !got.Equal(e.now.Add(2 * time.Hour).Truncate(time.Second)) {
		t.Fatalf("/quiet 2: until %v", got)
	}
	e.handle(msg(3, "/quiet off"))
	if !QuietUntil(e.db).IsZero() || Quieted(e.db, e.now) {
		t.Fatal("/quiet off did not end the quiet")
	}
	if got := e.lastSent(); !strings.Contains(got, "Notifications are back on") {
		t.Fatalf("reply = %q", got)
	}
	for _, bad := range []string{"/quiet 0", "/quiet 100", "/quiet soon"} {
		e.handle(msg(4, bad))
		if got := e.lastSent(); !strings.Contains(got, "Use: /quiet") {
			t.Fatalf("%s: reply = %q", bad, got)
		}
	}
	ev := telegramEvents(t, e)
	if !anyContains(ev, "notifications muted until") || !anyContains(ev, "telegram:4242") || !anyContains(ev, "notifications unmuted by telegram:4242") {
		t.Fatalf("audit = %q", ev)
	}
	// Czech
	e.handle(msg(5, "/quiet 3 prosím ztiš se"))
	if got := e.lastSent(); !strings.Contains(got, "Use: /quiet") && !strings.Contains(got, "Použij: /quiet") {
		t.Fatalf("reply = %q", got)
	}
}

// TestNotifyCommand (T-66): /notify lists the switches and the quiet state; /notify <kind> on|off
// toggles one switch and is audited with who did it; an unknown kind gets the usage.
func TestNotifyCommand(t *testing.T) {
	e := newEnv(t)
	e.handle(msg(1, "/notify"))
	got := e.lastSent()
	for _, want := range []string{"review: on", "blocked: on", "decision: on", "command: on", "command_done: off"} {
		if !strings.Contains(got, want) {
			t.Fatalf("/notify lacks %q:\n%s", want, got)
		}
	}
	e.handle(msg(2, "/notify review off"))
	if KindOn(e.db, KindReview) {
		t.Fatal("/notify review off left it on")
	}
	if got := e.lastSent(); !strings.Contains(got, "review: off") {
		t.Fatalf("reply = %q", got)
	}
	e.handle(msg(3, "/notify command_done on"))
	if !KindOn(e.db, KindCommandDone) {
		t.Fatal("/notify command_done on left it off")
	}
	if ev := telegramEvents(t, e); !anyContains(ev, `notification "review" turned off by telegram:4242`) {
		t.Fatalf("audit = %q", ev)
	}
	e.handle(msg(4, "/notify bogus off"))
	if got := e.lastSent(); !strings.Contains(got, "Use: /notify") {
		t.Fatalf("reply = %q", got)
	}
	if err := SetQuiet(e.db, e.now.Add(time.Hour), "test"); err != nil {
		t.Fatal(err)
	}
	e.handle(msg(5, "/notify"))
	if got := e.lastSent(); !strings.Contains(got, "Quiet until") {
		t.Fatalf("/notify does not show the quiet: %q", got)
	}
}

type announced struct {
	text string
	m    *Markup
}

type digestEnv struct {
	*env
	d     *MergeDigest
	sent  []announced
	plain []string
	fail  error
}

func newDigestEnv(t *testing.T) *digestEnv {
	de := &digestEnv{env: newEnv(t)}
	de.d = de.newDigest()
	return de
}

func (de *digestEnv) newDigest() *MergeDigest {
	return &MergeDigest{DB: de.db, Window: 30 * time.Minute, Link: "https://baton.example.test/#/board", Log: de.log, Pol: de.svc.Cfg.Policy(),
		Lang: func() orchestrator.Lang { return orchestrator.LangEN },
		Announce: func(_ context.Context, text string, m *Markup) error {
			if de.fail != nil {
				return de.fail
			}
			de.sent = append(de.sent, announced{text, m})
			return nil
		},
		Fallback: func(_, body string) error { de.plain = append(de.plain, body); return nil }}
}

func entry(i int) MergeEntry {
	return MergeEntry{ReviewID: int64(i), Item: fmt.Sprintf("T-%d", i), Line: fmt.Sprintf("alpha T-%d: Task number %d. Tests added.", i, i)}
}

// TestMergeDigest (T-66): merges within the window go out as one message with one Revert button per
// merge (same callback data as before), the pending merges survive a restart, a long list gets 8
// buttons and a pointer to the browser, a muted chat holds the summary until the quiet ends, and a
// failed send with buttons falls back to text.
func TestMergeDigest(t *testing.T) {
	de := newDigestEnv(t)
	t0 := time.Date(2026, 12, 21, 9, 0, 0, 0, time.Local)
	for i := 1; i <= 3; i++ {
		if err := de.d.Add(t0.Add(time.Duration(i)*time.Minute), entry(i)); err != nil {
			t.Fatal(err)
		}
	}
	de.d.Tick(context.Background(), t0.Add(20*time.Minute))
	if len(de.sent) != 0 {
		t.Fatalf("sent before the window closed: %+v", de.sent)
	}
	// restart: a new digest over the same database still has the three merges
	de.d = de.newDigest()
	var also []string // the other notification channels get the same summary as plain text, once
	de.d.Also = func(_, body string) { also = append(also, body) }
	de.d.Tick(context.Background(), t0.Add(32*time.Minute))
	if len(also) != 1 || !strings.Contains(also[0], "T-1; T-2; T-3") {
		t.Fatalf("other channels got %q", also)
	}
	if len(de.sent) != 1 {
		t.Fatalf("messages = %d, want 1", len(de.sent))
	}
	msg := de.sent[0]
	if !strings.Contains(msg.text, "Autopilot merged 3 tasks") {
		t.Fatalf("text = %q", msg.text)
	}
	for i := 1; i <= 3; i++ {
		if !strings.Contains(msg.text, fmt.Sprintf("Task number %d", i)) {
			t.Fatalf("text lacks merge %d: %q", i, msg.text)
		}
	}
	if msg.m == nil || len(msg.m.Rows) != 3 {
		t.Fatalf("markup = %+v, want 3 rows", msg.m)
	}
	for i, row := range msg.m.Rows {
		if len(row) != 1 || row[0].Data != fmt.Sprintf("v:%d", i+1) || !strings.Contains(row[0].Text, fmt.Sprintf("T-%d", i+1)) {
			t.Fatalf("row %d = %+v", i, row)
		}
	}
	de.d.Tick(context.Background(), t0.Add(70*time.Minute))
	if len(de.sent) != 1 {
		t.Fatal("the summary was sent twice")
	}

	// a single merge keeps the old shape: one line and one Revert button
	if err := de.d.Add(t0.Add(2*time.Hour), entry(9)); err != nil {
		t.Fatal(err)
	}
	de.d.Tick(context.Background(), t0.Add(2*time.Hour+31*time.Minute))
	if len(de.sent) != 2 || !strings.HasPrefix(de.sent[1].text, "Autopilot merged alpha T-9") || len(de.sent[1].m.Rows) != 1 || de.sent[1].m.Rows[0][0].Data != "v:9" {
		t.Fatalf("single = %+v", de.sent[len(de.sent)-1])
	}

	// eleven merges: 8 buttons and the rest in the browser
	t1 := t0.Add(5 * time.Hour)
	for i := 11; i <= 21; i++ {
		if err := de.d.Add(t1, entry(i)); err != nil {
			t.Fatal(err)
		}
	}
	de.d.Tick(context.Background(), t1.Add(31*time.Minute))
	last := de.sent[len(de.sent)-1]
	if len(last.m.Rows) != MaxRevertButtons || !strings.Contains(last.text, "3 more") || !strings.Contains(last.text, "https://baton.example.test/#/board") {
		t.Fatalf("long summary = %q with %d rows", last.text, len(last.m.Rows))
	}
	if n := len([]rune(last.text)); n > 500 {
		t.Fatalf("summary has %d runes", n)
	}

	// muted: held until the quiet ends, then sent
	t2 := t0.Add(10 * time.Hour)
	if err := SetQuiet(de.db, t2.Add(2*time.Hour), "test"); err != nil {
		t.Fatal(err)
	}
	n := len(de.sent)
	if err := de.d.Add(t2, entry(30)); err != nil {
		t.Fatal(err)
	}
	de.d.Tick(context.Background(), t2.Add(40*time.Minute))
	if len(de.sent) != n {
		t.Fatal("sent while muted")
	}
	de.d.Tick(context.Background(), t2.Add(2*time.Hour+time.Minute))
	if len(de.sent) != n+1 {
		t.Fatal("not sent after the quiet ended")
	}

	// a failed send with buttons falls back to plain text, once
	de.fail = errors.New("chat not linked")
	if err := de.d.Add(t2.Add(3*time.Hour), entry(40)); err != nil {
		t.Fatal(err)
	}
	de.d.Tick(context.Background(), t2.Add(4*time.Hour))
	if len(de.plain) != 1 || !strings.Contains(de.plain[0], "T-40") {
		t.Fatalf("fallback = %q", de.plain)
	}
	de.d.Tick(context.Background(), t2.Add(5*time.Hour))
	if len(de.plain) != 1 {
		t.Fatal("fallback repeated")
	}
}

// TestRevertInSummaryRemovesOnlyItsButton (T-66): pressing one Revert on a summary keeps the other
// merges' buttons; the last one pressed clears the keyboard.
func TestRevertInSummaryRemovesOnlyItsButton(t *testing.T) {
	e := newEnv(t)
	var calls []int64
	e.bot.RevertMerge = func(_ context.Context, id int64, _ string) error {
		calls = append(calls, id)
		if id == 3 {
			return autopilot.ErrAlreadyReverted
		}
		return nil
	}
	kb := &Markup{Rows: [][]Button{{{Text: "Revert T-1", Data: "v:1"}}, {{Text: "Revert T-2", Data: "v:2"}}, {{Text: "Revert T-3", Data: "v:3"}}}}
	p := press(1, "v:2")
	p.CallbackQuery.Message.ReplyMarkup = kb
	e.handle(p)
	edits := e.api.of("editMessageReplyMarkup")
	if len(calls) != 1 || calls[0] != 2 || len(edits) != 1 {
		t.Fatalf("calls %v, edits %d", calls, len(edits))
	}
	rows := fmt.Sprint(edits[0].Body["reply_markup"])
	if !strings.Contains(rows, "v:1") || strings.Contains(rows, "v:2") || !strings.Contains(rows, "v:3") {
		t.Fatalf("keyboard after revert = %s", rows)
	}
	// already reverted elsewhere: its button goes too
	p = press(2, "v:3")
	p.CallbackQuery.Message.ReplyMarkup = &Markup{Rows: [][]Button{{{Text: "Revert T-3", Data: "v:3"}}}}
	e.handle(p)
	edits = e.api.of("editMessageReplyMarkup")
	if rows := fmt.Sprint(edits[len(edits)-1].Body["reply_markup"]); strings.Contains(rows, "v:3") {
		t.Fatalf("keyboard = %s", rows)
	}
}

// Review fix 1 (T-66): a Revert button and the plain fallback never carry a raw project name or item
// id that mentions a restricted term, even in a project with a private profile.
func TestMergeButtonsHideWorkNames(t *testing.T) {
	q := mergeQueue{Entries: []MergeEntry{
		{ReviewID: 1, Project: "yonder-x", Item: "T-1", Line: "(hidden) T-1: (hidden)."},
		{ReviewID: 2, Project: "alpha", Item: "T-2 Yonder", Line: "alpha T-2: ok."},
	}}
	pol := newEnv(t).svc.Cfg.Policy()
	text, kb := composeMerges(pol, q, orchestrator.LangEN, "")
	plain := plainMerges(pol, q, orchestrator.LangEN, "")
	for _, s := range []string{text, plain, fmt.Sprint(kb.Rows)} {
		if strings.Contains(strings.ToLower(s), "yonder") {
			t.Fatalf("Yonder named in %q", s)
		}
	}
	if kb.Rows[0][0].Data != "v:1" || kb.Rows[1][0].Data != "v:2" || !strings.Contains(kb.Rows[1][0].Text, "alpha") {
		t.Fatalf("rows = %+v", kb.Rows)
	}
}

// Review fix 3 (T-66): Announce runs without the digest's lock (an Add during a slow send does not
// wait), only the entries that were sent are removed, and concurrent Add and Tick are race-free.
func TestMergeDigestSendsOutsideTheLock(t *testing.T) {
	de := newDigestEnv(t)
	t0 := time.Date(2026, 12, 21, 9, 0, 0, 0, time.Local)
	if err := de.d.Add(t0, entry(1)); err != nil {
		t.Fatal(err)
	}
	inSend, release := make(chan struct{}), make(chan struct{})
	var sent []string
	de.d.Announce = func(_ context.Context, text string, _ *Markup) error {
		close(inSend)
		<-release
		sent = append(sent, text)
		return nil
	}
	done := make(chan struct{})
	go func() { de.d.Tick(context.Background(), t0.Add(31*time.Minute)); close(done) }()
	<-inSend
	added := make(chan error, 1)
	go func() { added <- de.d.Add(t0.Add(31*time.Minute), entry(2)) }()
	select {
	case err := <-added:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Add waited for the send")
	}
	close(release)
	<-done
	if len(sent) != 1 || !strings.Contains(sent[0], "T-1") || strings.Contains(sent[0], "T-2") {
		t.Fatalf("sent = %q", sent)
	}
	q, err := de.d.load()
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Entries) != 1 || q.Entries[0].ReviewID != 2 {
		t.Fatalf("queue after the send = %+v, want only the merge added during it", q)
	}

	// many concurrent Adds and Ticks (go test -race)
	de.d.Announce = func(context.Context, string, *Markup) error { return nil }
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(i int) { defer wg.Done(); _ = de.d.Add(t0, entry(100+i)) }(i)
		go func() { defer wg.Done(); de.d.Tick(context.Background(), t0.Add(2*time.Hour)) }()
	}
	wg.Wait()
	de.d.Tick(context.Background(), t0.Add(3*time.Hour))
	if q, _ := de.d.load(); len(q.Entries) != 0 {
		t.Fatalf("left in the queue: %+v", q.Entries)
	}
}

// Review fix 4 (T-66): when removing the sent merges fails, they are not sent again on the next tick;
// a stored queue that cannot be read is kept under a backup key before anything overwrites it.
func TestMergeDigestStoreFailures(t *testing.T) {
	de := newDigestEnv(t)
	t0 := time.Date(2026, 12, 21, 9, 0, 0, 0, time.Local)
	if err := de.d.Add(t0, entry(1)); err != nil {
		t.Fatal(err)
	}
	saves := 0
	de.d.saveHook = func() error {
		saves++
		if saves == 1 {
			return errors.New("database is locked")
		}
		return nil
	}
	de.d.Tick(context.Background(), t0.Add(31*time.Minute))
	de.d.Tick(context.Background(), t0.Add(32*time.Minute))
	de.d.Tick(context.Background(), t0.Add(40*time.Minute))
	if len(de.sent) != 1 {
		t.Fatalf("sent %d times after a failed save, want once", len(de.sent))
	}
	if q, _ := de.d.load(); len(q.Entries) != 0 {
		t.Fatalf("the sent merge stayed queued: %+v", q.Entries)
	}

	// corrupt queue: kept under the backup key, then the new merge is queued
	de.d.saveHook = nil
	if err := settings.Set(de.db, keyMergeQueue, "{not json"); err != nil {
		t.Fatal(err)
	}
	if err := de.d.Add(t0.Add(time.Hour), entry(5)); err != nil {
		t.Fatal(err)
	}
	if got := settings.Get(de.db, keyMergeQueue+"_unreadable", ""); got != "{not json" {
		t.Fatalf("backup = %q", got)
	}
	if q, err := de.d.load(); err != nil || len(q.Entries) != 1 || q.Entries[0].ReviewID != 5 {
		t.Fatalf("queue = %+v, %v", q, err)
	}
}

// Review fix 5 (T-66): what the quiet held back is counted and, when it ends (on its own or with
// /quiet off), summarised in one line; the count survives a restart; nothing is summarised when
// nothing was held back.
func TestQuietSummaryWhenItEnds(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	o := &outbox{}
	inf := newInformer(e, o)
	inf.Link = "https://baton.example.test/#/board"
	t0 := time.Now()
	inf.Tick(t0)
	if err := SetQuiet(e.db, t0.Add(time.Hour), "test"); err != nil {
		t.Fatal(err)
	}
	rec(t, e, "run_review", p.ID, "T-1 One ready for review ($0.10, run r-1)")
	rec(t, e, "run_review", p.ID, "T-2 Two ready for review ($0.10, run r-2)")
	rec(t, e, "run_failed", p.ID, "T-3 Three (run r-3)")
	rec(t, e, "run_failed", p.ID, "R-review-T-3 not counted (run r-4)")
	e.satMac("dev1", "x", "Xproj", "private", true, "T-1", "x task")
	e.ack("c1", "dev1", "dev1/x", "merge", "error: conflict", t0.Unix()+1)
	inf.Tick(t0.Add(time.Second))
	// restart during the quiet: the count is kept
	inf = newInformer(e, o)
	inf.Link = "https://baton.example.test/#/board"
	inf.Tick(t0.Add(2 * time.Second))
	inf.Tick(t0.Add(30 * time.Second))
	if len(o.all()) != 0 {
		t.Fatalf("sent while quiet: %q", o.all())
	}
	inf.Tick(t0.Add(61 * time.Minute))
	inf.Tick(t0.Add(62 * time.Minute))
	got := o.all()
	if len(got) != 1 {
		t.Fatalf("messages after the quiet = %q", got)
	}
	for _, want := range []string{"4 updates while quiet", "2 ready for review", "1 failed or blocked", "1 Mac command", "https://baton.example.test/#/board"} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("summary lacks %q: %q", want, got[0])
		}
	}
	// once only, and a quiet with nothing held back ends silently
	if err := SetQuiet(e.db, t0.Add(63*time.Minute), "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := EndQuiet(e.db, "test"); err != nil {
		t.Fatal(err)
	}
	inf.Tick(t0.Add(70 * time.Minute))
	inf.Tick(t0.Add(80 * time.Minute))
	if len(o.all()) != 1 {
		t.Fatalf("summary repeated: %q", o.all())
	}
}
