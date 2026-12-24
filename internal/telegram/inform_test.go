package telegram

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/events"
	"baton/internal/settings"
)

type outbox struct {
	mu   sync.Mutex
	msgs []string
	err  error
}

func (o *outbox) send(title, body string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return o.err
	}
	o.msgs = append(o.msgs, title+"\n"+body)
	return nil
}

func (o *outbox) all() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.msgs...)
}

func newInformer(e *env, o *outbox) *Informer {
	return &Informer{DB: e.db, Send: o.send, Coalesce: 10 * time.Second, MaxPerHour: 3, Log: e.log, Pol: e.svc.Cfg.Policy()}
}

func rec(t *testing.T, e *env, kind, project, text string) {
	t.Helper()
	if err := events.Record(e.db, kind, project, text); err != nil {
		t.Fatal(err)
	}
}

// TestInformKindsSwitchesAndCoalescing: each kind is announced once, a burst is one message, a
// switched-off kind is silent, and events from before the start are not replayed.
func TestInformKindsSwitchesAndCoalescing(t *testing.T) {
	e := newEnv(t)
	commandsDoneOn(t, e)
	p := e.project("alpha")
	rec(t, e, "run_review", p.ID, "T-0 before start ready for review ($0.10, run r-0)")
	o := &outbox{}
	inf := newInformer(e, o)
	t0 := time.Now()
	inf.Tick(t0) // primes after the old event

	rec(t, e, "run_failed", p.ID, "T-1 Fix the card: gate failed ($0.21, run r-1)")
	rec(t, e, "run_failed", p.ID, "T-2 no commit on branch (run r-2)")
	rec(t, e, "item_added", p.ID, "D-4 Which database?")
	rec(t, e, "item_added", p.ID, "T-9 an ordinary new task")
	rec(t, e, "item_moved", p.ID, "T-1 x -> Done")
	e.satMac("dev1", "x", "Xproj", "private", true, "T-1", "x task")
	e.ack("c1", "dev1", "dev1/x", "merge", "merged baton/T-3-x", t0.Unix()+1)
	inf.Tick(t0.Add(2 * time.Second))
	if len(o.all()) != 0 {
		t.Fatalf("sent before the burst settled: %q", o.all())
	}
	inf.Tick(t0.Add(13 * time.Second))
	got := o.all()
	if len(got) != 1 {
		t.Fatalf("messages = %d, want one coalesced message: %q", len(got), got)
	}
	m := got[0]
	for _, want := range []string{"Run blocked or failed: alpha T-1 Fix the card", "Run blocked or failed: alpha T-2 no commit on branch", "Decision waits for you: alpha D-4 Which database?", "Mac command merge: merged baton/T-3-x"} {
		if !strings.Contains(m, want) {
			t.Errorf("message lacks %q:\n%s", want, m)
		}
	}
	for _, not := range []string{"before start", "ordinary new task", "run r-"} {
		if strings.Contains(m, not) {
			t.Errorf("message has %q:\n%s", not, m)
		}
	}
	if n := len([]rune(m)); n > 500 {
		t.Fatalf("message has %d runes", n)
	}
	// Nothing is sent twice.
	inf.Tick(t0.Add(40 * time.Second))
	if len(o.all()) != 1 {
		t.Fatalf("repeated: %q", o.all())
	}

	// Switches: a kind turned off is silent; the master switch silences everything.
	if err := SetKind(e.db, KindBlocked, false); err != nil {
		t.Fatal(err)
	}
	rec(t, e, "run_failed", p.ID, "T-5 quiet (run r-5)")
	inf.Tick(t0.Add(50 * time.Second))
	inf.Tick(t0.Add(70 * time.Second))
	if len(o.all()) != 1 {
		t.Fatalf("a switched-off kind was sent: %q", o.all())
	}
	inf.Enabled = func() bool { return false }
	rec(t, e, "item_added", p.ID, "D-6 silent")
	inf.Tick(t0.Add(80 * time.Second))
	inf.Tick(t0.Add(100 * time.Second))
	if len(o.all()) != 1 {
		t.Fatalf("sent while notifications are off: %q", o.all())
	}
	if err := SetKind(e.db, "bogus", true); err == nil {
		t.Fatal("unknown kind accepted")
	}
}

// TestInformRateLimit: at most MaxPerHour messages an hour; the rest waits and goes out when the
// hour has passed; a long burst is bounded.
func TestInformRateLimit(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	o := &outbox{}
	inf := newInformer(e, o) // 3 an hour
	t0 := time.Now()
	inf.Tick(t0)
	at := t0
	for i := 1; i <= 5; i++ {
		rec(t, e, "run_failed", p.ID, fmt.Sprintf("T-%d item (run r-%d)", i, i))
		at = at.Add(30 * time.Second)
		inf.Tick(at)
		at = at.Add(20 * time.Second)
		inf.Tick(at)
	}
	if n := len(o.all()); n != 3 {
		t.Fatalf("sent %d in the first hour, want 3: %q", n, o.all())
	}
	inf.Tick(t0.Add(30 * time.Minute))
	if n := len(o.all()); n != 3 {
		t.Fatalf("sent over the limit: %d", n)
	}
	inf.Tick(t0.Add(61 * time.Minute))
	got := o.all()
	if len(got) != 4 {
		t.Fatalf("after the hour: %d messages, want 4", len(got))
	}
	last := got[3]
	if !strings.Contains(last, "T-4") || !strings.Contains(last, "T-5") {
		t.Fatalf("queued lines were not sent together:\n%s", last)
	}

	// Pending is bounded: a flood while limited drops the oldest and says so.
	o2 := &outbox{}
	e2 := newEnv(t)
	p2 := e2.project("alpha")
	inf2 := newInformer(e2, o2)
	inf2.MaxPerHour = 1
	inf2.Tick(t0)
	rec(t, e2, "run_failed", p2.ID, "T-1 first")
	inf2.Tick(t0.Add(time.Second))
	inf2.Tick(t0.Add(12 * time.Second)) // the one message of the hour
	for i := 0; i < 40; i++ {
		rec(t, e2, "run_failed", p2.ID, fmt.Sprintf("T-%d flood", 100+i))
	}
	inf2.Tick(t0.Add(30 * time.Second))
	inf2.Tick(t0.Add(70 * time.Minute))
	got2 := o2.all()
	if len(got2) != 2 || !strings.Contains(got2[1], "older updates were not sent") {
		t.Fatalf("flood handling: %q", got2)
	}
	for _, m := range got2 {
		if len([]rune(m)) > 500 {
			t.Fatalf("message over 500 runes: %d", len([]rune(m)))
		}
	}
}

// TestInformRetriesAFailedSend: a failed send keeps the lines and retries later; the error is not
// repeated in the log on every tick.
func TestInformRetriesAFailedSend(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	o := &outbox{err: fmt.Errorf("telegram: 502 Bad Gateway")}
	inf := newInformer(e, o)
	t0 := time.Now()
	inf.Tick(t0)
	rec(t, e, "run_failed", p.ID, "T-1 broke (run r-1)")
	inf.Tick(t0.Add(time.Second))
	inf.Tick(t0.Add(12 * time.Second))
	inf.Tick(t0.Add(20 * time.Second))
	if len(o.all()) != 0 {
		t.Fatal("sent despite the error")
	}
	o.mu.Lock()
	o.err = nil
	o.mu.Unlock()
	inf.Tick(t0.Add(80 * time.Second))
	if got := o.all(); len(got) != 1 || !strings.Contains(got[0], "T-1 broke") {
		t.Fatalf("retry = %q", got)
	}
	if n := strings.Count(e.logs.String(), "inform failed"); n != 1 {
		t.Fatalf("the failure was logged %d times", n)
	}
}

// TestInformWorkProjectsAreNotNamed: a work project is announced by item id only.
func TestInformWorkProjectsAreNotNamed(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	p.Profile = "yonder"
	e.register(p)
	if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder', name = 'Real Yonder Name' WHERE id = ?`, p.ID); err != nil {
		t.Fatal(err)
	}
	o := &outbox{}
	inf := newInformer(e, o)
	t0 := time.Now()
	inf.Tick(t0)
	rec(t, e, "run_failed", p.ID, "T-1 secret title (run r-1)")
	inf.Tick(t0.Add(time.Second))
	inf.Tick(t0.Add(12 * time.Second))
	got := o.all()
	if len(got) != 1 || strings.Contains(got[0], "Real Yonder Name") || strings.Contains(got[0], "secret title") || !strings.Contains(got[0], "T-1") {
		t.Fatalf("message = %q", got)
	}
}

// TestInformCursorSurvivesARestart: a second informer continues after the first one's cursor.
func TestInformCursorSurvivesARestart(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	o := &outbox{}
	inf := newInformer(e, o)
	t0 := time.Now()
	inf.Tick(t0)
	rec(t, e, "run_failed", p.ID, "T-1 one (run r-1)")
	inf.Tick(t0.Add(time.Second))
	if settings.Get(e.db, keyCursor, "") == "" {
		t.Fatal("cursor not stored")
	}
	rec(t, e, "run_failed", p.ID, "T-2 two (run r-2)") // while the server is down
	inf2 := newInformer(e, o)
	inf2.Tick(t0.Add(2 * time.Second))
	inf2.Tick(t0.Add(13 * time.Second))
	got := o.all()
	if len(got) != 1 || !strings.Contains(got[0], "T-2") {
		t.Fatalf("after restart: %q", got)
	}
}

// ack stores an acknowledged satellite command.
func (e *env) ack(id, device, key, kind, result string, at int64) {
	e.t.Helper()
	if _, err := e.db.Exec(`INSERT INTO sat_commands (id, device, project_key, kind, payload, created, acked, result) VALUES (?, ?, ?, ?, '{}', 1, ?, ?)`,
		id, device, key, kind, at, result); err != nil {
		e.t.Fatal(err)
	}
}

// TestCommandResultsOfWorkProjectsStayOut: a Mac command result can carry titles, answers and branch
// names; for a work project, one the Mac never reported or a device-wide command only the outcome
// goes to Telegram, and an error of a private project goes without its text (paths, remotes).
func TestCommandResultsOfWorkProjectsStayOut(t *testing.T) {
	e := newEnv(t)
	commandsDoneOn(t, e)
	e.satMac("dev1", "shop", "Real Yonder Project", "yonder", true, "T-1", "x")
	e.satMac("dev1", "priv", "Priv", "private", true, "T-1", "x")
	o := &outbox{}
	inf := newInformer(e, o)
	t0 := time.Now()
	inf.Tick(t0)
	at := t0.Unix() + 1
	for i, c := range []struct{ id, key, kind, result string }{
		{"c1", "dev1/shop", "add", "T-5 added: Secret migration of the price feed"},
		{"c2", "dev1/shop", "decide", "decided: use the Frankfurt datacenter"},
		{"c3", "dev1/shop", "merge", "error: baton/T-5-secret-price-feed did not merge"},
		{"c4", "dev1/shop", "home_preview", "refused: Yonder projects stay on the Mac"},
		{"c5", "dev1/shop", "upload", "preview: {\"branches\":[\"baton/T-5-secret-price-feed\"]}"},
		{"c6", "dev1/never-reported", "add", "T-6 added: Another secret title"},
		{"c7", "dev1/priv", "merge", "merged baton/T-3-fine"},
		{"c8", "dev1/priv", "home_preview", "preview: {\"branches\":[\"a\",\"b\"],\"x\":\"long\"}"},
		{"c9", "dev1/priv", "run", "error: worktree: fatal: /Users/someone/code-private/priv: https://u:tok@git.example/x"},
		{"c10", "dev1", "dispatch", "paused"},
	} {
		e.ack(c.id, "dev1", c.key, c.kind, c.result, at+int64(i))
	}
	inf.Tick(t0.Add(2 * time.Second))
	inf.Tick(t0.Add(20 * time.Second))
	inf.Tick(t0.Add(40 * time.Second)) // the lines over one message's limit go in the next
	got := strings.Join(o.all(), "\n")
	for _, leak := range []string{"Secret", "secret", "Frankfurt", "price-feed", "branches", "Another", "/Users/", "tok@", "fatal"} {
		if strings.Contains(got, leak) {
			t.Errorf("message leaks %q:\n%s", leak, got)
		}
	}
	for _, want := range []string{
		"Mac command add for a work project: done",
		"Mac command merge for a work project: error",
		"Mac command home_preview for a work project: refused",
		"Mac command merge: merged baton/T-3-fine",
		"Mac command home_preview: preview ready",
		"Mac command add: done", // never reported: outcome only, not called work
		"Mac command run: error (details in the browser)",
		"Mac command dispatch: done",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("message lacks %q:\n%s", want, got)
		}
	}
}

// TestAckCursorSurvivesRestart: commands acknowledged in the same second are neither lost nor repeated
// by a restart, and more than a page of them are all reported over time.
func TestAckCursorSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	commandsDoneOn(t, e)
	e.satMac("dev1", "x", "Xproj", "private", true, "T-1", "x task")
	o := &outbox{}
	t0 := time.Now()
	inf := newInformer(e, o)
	inf.MaxPerHour = 100
	inf.Tick(t0)
	at := t0.Unix() + 1
	e.ack("c-a", "dev1", "dev1/x", "merge", "merged one", at)
	e.ack("c-b", "dev1", "dev1/x", "merge", "merged two", at)
	inf.Tick(t0.Add(time.Second))
	inf.Tick(t0.Add(20 * time.Second))
	if n := len(o.all()); n != 1 {
		t.Fatalf("messages = %q", o.all())
	}
	// A restart: a new informer reads the stored cursor and repeats nothing, then sees a later ack
	// of the same second.
	inf2 := newInformer(e, o)
	inf2.MaxPerHour = 100
	inf2.Tick(t0.Add(30 * time.Second))
	e.ack("c-c", "dev1", "dev1/x", "merge", "merged three", at)
	inf2.Tick(t0.Add(31 * time.Second))
	inf2.Tick(t0.Add(60 * time.Second))
	all := strings.Join(o.all(), "\n")
	if strings.Count(all, "merged one") != 1 || strings.Count(all, "merged two") != 1 || strings.Count(all, "merged three") != 1 {
		t.Fatalf("messages:\n%s", all)
	}
}

// commandsDoneOn turns on the switch for Mac commands that worked (off by default since T-66), for
// the tests about how such a line is written.
func commandsDoneOn(t *testing.T, e *env) {
	t.Helper()
	if err := SetKind(e.db, KindCommandDone, true); err != nil {
		t.Fatal(err)
	}
}

// A work project the Mac reports under a profile name the server does not know (the Mac's own policy says
// "work") is a work project here too: only the outcome of its commands goes to Telegram.
func TestCommandResultOfAProjectTheMacCallsWorkStaysOut(t *testing.T) {
	e := newEnv(t)
	commandsDoneOn(t, e)
	e.satRow("dev1", "project", "shop", map[string]any{"project_id": "shop", "name": "Real Shop", "profile": "acme", "upload": true, "work": true})
	o := &outbox{}
	inf := newInformer(e, o)
	t0 := time.Now()
	inf.Tick(t0)
	e.ack("c1", "dev1", "dev1/shop", "add", "T-5 added: Secret migration of the price feed", t0.Unix()+1)
	inf.Tick(t0.Add(2 * time.Second))
	inf.Tick(t0.Add(20 * time.Second))
	got := strings.Join(o.all(), "\n")
	if strings.Contains(got, "Secret") || !strings.Contains(got, "Mac command add for a work project: done") {
		t.Fatalf("message: %s", got)
	}
}
