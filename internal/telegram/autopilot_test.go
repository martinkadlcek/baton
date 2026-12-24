package telegram

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/autopilot"
	"baton/internal/backlog"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/settings"
	"fmt"
)

// runs records what the fake dispatcher was asked to start.
type runs struct {
	mu   sync.Mutex
	list []string
	err  error
}

func (r *runs) start(_ context.Context, projectID, itemID string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return "", r.err
	}
	r.list = append(r.list, projectID+"/"+itemID)
	return "r-test-1", nil
}

func (r *runs) started() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.list...)
}

// runEnv is an env whose orchestrator has a fake dispatcher and a Ready task T-1 in alpha.
func runEnv(t *testing.T) (*env, *runs, projects.Project) {
	t.Helper()
	e := newEnv(t)
	r := &runs{}
	e.svc.Run = r.start
	p := e.project("alpha", "Fix the door")
	// T-49: a project that is not homed on the server is held (fail closed); this one is released
	if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, 'server', 0)`, p.ID); err != nil {
		t.Fatal(err)
	}
	e.autostart(true)
	return e, r, p
}

func (e *env) tag(p projects.Project, id, tag string) {
	e.t.Helper()
	path := filepath.Join(p.Path, "BACKLOG.md")
	b, err := os.ReadFile(path)
	if err != nil {
		e.t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	found := false
	for i, l := range lines {
		if strings.Contains(l, " "+id+" ") && !found {
			lines[i], found = l+" #"+tag, true
		}
	}
	if !found {
		e.t.Fatalf("no item %s in %s", id, path)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func TestRunStartsAReadyTaskWhenAutopilotCoversTheProject(t *testing.T) {
	e, r, p := runEnv(t)
	e.handle(msg(1, "/run alpha T-1"))
	if got := r.started(); len(got) != 1 || got[0] != p.ID+"/T-1" {
		t.Fatalf("started = %v (%s)", got, e.lastSent())
	}
	if got := e.lastSent(); !strings.Contains(got, "Started T-1 in alpha") || !strings.Contains(got, "r-test-1") {
		t.Fatalf("reply = %q", got)
	}
	if e.agent.calls() != 0 {
		t.Fatal("/run called the model")
	}
	// the audit event names who
	var n int
	_ = e.db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'telegram' AND text LIKE '%/run T-1 started by telegram:4242%'`).Scan(&n)
	if n != 1 {
		t.Fatalf("audit events = %d", n)
	}
}

func TestRunAcceptsAHeldTaskAndProjectsWithSpaces(t *testing.T) {
	e, r, p := runEnv(t)
	e.tag(p, "T-1", backlog.TagHeld)
	e.handle(msg(1, "/run alpha: t-1")) // a colon and a lower-case id are fine
	if got := r.started(); len(got) != 1 {
		t.Fatalf("a held task did not start: %v (%s)", got, e.lastSent())
	}
}

func TestRunRefusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(e *env, p projects.Project)
		text  string
		want  string
	}{
		{"autopilot off", func(e *env, _ projects.Project) { e.autostart(false) }, "/run alpha T-1", "Autopilot is off"},
		{"not homed on the server (fail closed)", func(e *env, p projects.Project) {
			_, _ = e.db.Exec(`DELETE FROM project_home WHERE project_id = ?`, p.ID)
		}, "/run alpha T-1", "Agents are held on alpha"},
		{"agents held", func(e *env, p projects.Project) {
			_, _ = e.db.Exec(`UPDATE project_home SET dispatch_hold = 1 WHERE project_id = ?`, p.ID)
		}, "/run alpha T-1", "Agents are held on alpha"},
		{"paused", func(e *env, _ projects.Project) { _ = settings.Set(e.db, settings.KeyDispatchPaused, "true") }, "/run alpha T-1", "Baton is paused"},
		{"dispatcher off", func(e *env, _ projects.Project) { e.svc.Cfg.Dispatch.Enabled = false }, "/run alpha T-1", "dispatcher is off"},
		{"#security", func(e *env, p projects.Project) { e.tag(p, "T-1", "security") }, "/run alpha T-1", "#security"},
		{"#prod", func(e *env, p projects.Project) { e.tag(p, "T-1", "prod") }, "/run alpha T-1", "#prod"},
		{"#needs-alex", func(e *env, p projects.Project) { e.tag(p, "T-1", "needs-alex") }, "/run alpha T-1", "#needs-alex"},
		{"not ready", func(e *env, p projects.Project) {
			_ = backlog.OpenStore(p.Path).Update(func(d *backlog.Document) error { return d.Move("T-1", backlog.InReview) })
		}, "/run alpha T-1", "not Ready"},
		{"no such task", nil, "/run alpha T-99", "no task T-99"},
		{"no such project", nil, "/run Ghost T-1", "no project"},
		{"no dispatcher", func(e *env, _ projects.Project) { e.svc.Run = nil }, "/run alpha T-1", "not running"},
		{"bad id", nil, "/run alpha fix", "use: /run"},
		{"no id", nil, "/run alpha", "Use: /run"},
		{"nothing", nil, "/run", "Use: /run"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, r, p := runEnv(t)
			if tt.setup != nil {
				tt.setup(e, p)
			}
			e.handle(msg(1, tt.text))
			if got := r.started(); len(got) != 0 {
				t.Fatalf("a refused /run started %v", got)
			}
			if got := e.lastSent(); !strings.Contains(strings.ToLower(got), strings.ToLower(tt.want)) {
				t.Fatalf("reply %q does not mention %q", got, tt.want)
			}
		})
	}
}

// m5: a /run from Telegram keeps to the dispatcher's caps (Concurrency and PerProject); the Board's
// own Run is the owner's and does not.
func TestRunRespectsTheConcurrencyCaps(t *testing.T) {
	insertRunning := func(e *env, id, project string) {
		t.Helper()
		if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started)
			VALUES (?, ?, 'T-9', 'claude', 'm', 's', 'b', 'main', 'w', 'running', 1)`, id, project); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("per project", func(t *testing.T) {
		e, r, p := runEnv(t)
		e.svc.Cfg.Dispatch.Concurrency, e.svc.Cfg.Dispatch.PerProject = 5, 1
		insertRunning(e, "r-1", p.ID)
		e.handle(msg(1, "/run alpha T-1"))
		if got := r.started(); len(got) != 0 || !strings.Contains(e.lastSent(), "Too many runs") {
			t.Fatalf("started %v, reply %q", got, e.lastSent())
		}
	})
	t.Run("in all", func(t *testing.T) {
		e, r, _ := runEnv(t)
		e.svc.Cfg.Dispatch.Concurrency, e.svc.Cfg.Dispatch.PerProject = 1, 5
		insertRunning(e, "r-1", "another-project")
		e.handle(msg(1, "/run alpha T-1"))
		if got := r.started(); len(got) != 0 || !strings.Contains(e.lastSent(), "Too many runs") {
			t.Fatalf("started %v, reply %q", got, e.lastSent())
		}
	})
	t.Run("room left", func(t *testing.T) {
		e, r, _ := runEnv(t)
		e.svc.Cfg.Dispatch.Concurrency, e.svc.Cfg.Dispatch.PerProject = 2, 2
		insertRunning(e, "r-1", "another-project")
		e.handle(msg(1, "/run alpha T-1"))
		if got := r.started(); len(got) != 1 {
			t.Fatalf("started %v, reply %q", got, e.lastSent())
		}
	})
}

func TestRunFailureFromTheDispatcherIsExplained(t *testing.T) {
	e, r, _ := runEnv(t)
	r.err = errors.New("dispatch: alpha T-1 waits for T-0 (not Done)")
	e.handle(msg(1, "/run alpha T-1"))
	if got := e.lastSent(); !strings.Contains(got, "Not started") || !strings.Contains(got, "waits for T-0") {
		t.Fatalf("reply = %q", got)
	}
}

func TestRunNeverForWorkOrMacProjects(t *testing.T) {
	e, r, _ := runEnv(t)
	dir := filepath.Join(e.svc.Cfg.Server.ReposDir, "Secretshop")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sp := e.register(projects.Project{ID: projects.ID(dir), Path: dir, Name: "Secretshop", Profile: "yonder", Git: true}, "Sell more")
	_, _ = e.db.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, 'server', 0)`, sp.ID)
	e.handle(msg(1, "/run Secretshop T-1"))
	e.handle(msg(2, "/run Ghostshop T-1"))
	sent := e.api.sent()
	if len(sent) != 2 || strings.ReplaceAll(sent[0], "Secretshop", "X") != strings.ReplaceAll(sent[1], "Ghostshop", "X") || !strings.Contains(sent[0], "no project") {
		t.Fatalf("a work project is not answered like an unknown name: %q", sent)
	}
	// a Mac project
	e.satMac("dev1", "mp", "macproj", "private", true, "T-5", "Mac task")
	e.handle(msg(3, "/run macproj T-5"))
	if got := e.lastSent(); !strings.Contains(got, "lives on a Mac") {
		t.Fatalf("Mac reply = %q", got)
	}
	if got := r.started(); len(got) != 0 {
		t.Fatalf("started %v", got)
	}
}

func TestRunAndPauseIgnoreStrangers(t *testing.T) {
	e, r, _ := runEnv(t)
	for i, text := range []string{"/run alpha T-1", "/pause", "/resume"} {
		e.handle(Update{UpdateID: int64(i + 1), Message: &Message{From: &User{ID: 999}, Chat: Chat{ID: 999, Type: "private"}, Text: text}})
	}
	if len(e.api.calls) != 0 || len(r.started()) != 0 || settings.Bool(e.db, settings.KeyDispatchPaused, false) {
		t.Fatalf("a stranger had an effect: calls %v started %v", e.api.calls, r.started())
	}
	if PanelOf(e.db).Ignored != 3 {
		t.Fatalf("ignored = %d", PanelOf(e.db).Ignored)
	}
}

func TestRunAnswersInCzechWhenTheOwnerWritesCzech(t *testing.T) {
	e, r, _ := runEnv(t)
	e.autostart(false)
	e.handle(msg(1, "/help ahoj")) // the chat's language is Czech from here
	e.handle(msg(2, "/run alpha T-1"))
	if got := e.lastSent(); !strings.Contains(got, "Autopilot je vypnutý") {
		t.Fatalf("Czech refusal = %q", got)
	}
	e.autostart(true)
	e.handle(msg(3, "/run alpha T-1"))
	if got := e.lastSent(); !strings.Contains(got, "Spuštěno T-1 v projektu alpha") {
		t.Fatalf("Czech start = %q", got)
	}
	if len(r.started()) != 1 {
		t.Fatalf("started = %v", r.started())
	}
}

func TestPauseAndResumeOnlyUndoTelegramsOwnPause(t *testing.T) {
	e := newEnv(t)
	paused := func() bool { return settings.Bool(e.db, settings.KeyDispatchPaused, false) }
	e.handle(msg(1, "/pause"))
	if !paused() || !settings.Bool(e.db, settings.KeyTelegramPaused, false) || !strings.Contains(e.lastSent(), "Paused") {
		t.Fatalf("paused=%v reply %q", paused(), e.lastSent())
	}
	e.handle(msg(2, "/resume"))
	if paused() || settings.Bool(e.db, settings.KeyTelegramPaused, false) || !strings.Contains(e.lastSent(), "Resumed") {
		t.Fatalf("paused=%v reply %q", paused(), e.lastSent())
	}
	// no pause: nothing to undo
	e.handle(msg(3, "/resume"))
	if !strings.Contains(e.lastSent(), "no pause from Telegram") {
		t.Fatalf("reply %q", e.lastSent())
	}
	// the owner's own pause (browser or CLI) is not Telegram's to undo
	if err := settings.Set(e.db, settings.KeyDispatchPaused, "true"); err != nil {
		t.Fatal(err)
	}
	e.handle(msg(4, "/pause"))
	if !strings.Contains(e.lastSent(), "paused already") || settings.Bool(e.db, settings.KeyTelegramPaused, false) {
		t.Fatalf("/pause on the owner's pause: marker %v reply %q", settings.Bool(e.db, settings.KeyTelegramPaused, false), e.lastSent())
	}
	e.handle(msg(5, "/resume"))
	if !paused() || !strings.Contains(e.lastSent(), "no pause from Telegram") {
		t.Fatalf("/resume undid the owner's pause: paused=%v reply %q", paused(), e.lastSent())
	}
	// audit: who paused and resumed
	var n int
	_ = e.db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'telegram' AND (text LIKE 'dispatcher paused by telegram:%' OR text LIKE 'dispatcher resumed by telegram:%')`).Scan(&n)
	if n != 2 {
		t.Fatalf("audit events = %d, want 2", n)
	}
}

func TestPauseResumeCzechAndHelp(t *testing.T) {
	e := newEnv(t)
	e.handle(msg(1, "/pause prosím"))
	if got := e.lastSent(); !strings.Contains(got, "Pozastaveno") {
		t.Fatalf("Czech /pause = %q", got)
	}
	e.handle(msg(2, "/resume prosím"))
	if got := e.lastSent(); !strings.Contains(got, "Pokračuje se") {
		t.Fatalf("Czech /resume = %q", got)
	}
	e.handle(msg(3, "/help ahoj"))
	for _, w := range []string{"/run <projekt> <T-N>", "/pause", "/resume"} {
		if !strings.Contains(e.lastSent(), w) {
			t.Errorf("Czech help lacks %q: %q", w, e.lastSent())
		}
	}
	e = newEnv(t)
	e.handle(msg(1, "/help"))
	if got := e.lastSent(); !strings.Contains(got, "/run <project> <T-N>") {
		t.Fatalf("English help = %q", got)
	}
}

func TestParseRun(t *testing.T) {
	tests := []struct {
		in, project, item string
		ok                bool
	}{
		{"alpha T-1", "alpha", "T-1", true},
		{"alpha: T-1", "alpha", "T-1", true},
		{"My Project T-12", "My Project", "T-12", true},
		{"  alpha   T-1 ", "alpha", "T-1", true},
		{"alpha", "", "", false},
		{"", "", "", false},
		{"T-1", "", "", false},
	}
	for _, tt := range tests {
		p, i, ok := parseRun(tt.in)
		if ok != tt.ok || p != tt.project || i != tt.item {
			t.Errorf("parseRun(%q) = %q %q %v", tt.in, p, i, ok)
		}
	}
}

func TestAutopilotMessages(t *testing.T) {
	const link = "https://baton.example.test/#/board"
	merged := AutopilotReport{Policy: ownerPolicy, Outcome: "merged", Project: "alpha", ItemID: "T-5", Title: "Fix the door", Summary: "Replaced the hinge."}
	title, body, ok := AutopilotMessage(merged, orchestrator.LangEN, link)
	if !ok || title != "Baton" || !strings.Contains(body, "Autopilot merged alpha T-5: Fix the door. Replaced the hinge.") || !strings.HasSuffix(body, link) {
		t.Fatalf("merged en = %q", body)
	}
	_, body, _ = AutopilotMessage(merged, orchestrator.LangCS, link)
	if !strings.Contains(body, "Autopilot sloučil alpha T-5: Fix the door.") || !strings.HasSuffix(body, link) {
		t.Fatalf("merged cs = %q", body)
	}
	needs := AutopilotReport{Policy: ownerPolicy, Outcome: "denied", Project: "alpha", ItemID: "T-6", Title: "Update CI", Detail: "touches .forgejo/ci.yml", Findings: []string{"also changes the runner"}}
	_, body, _ = AutopilotMessage(needs, orchestrator.LangEN, link)
	for _, w := range []string{"alpha T-6: Update CI needs you", "files that always need you", "touches .forgejo/ci.yml", "Reviewer: also changes the runner"} {
		if !strings.Contains(body, w) {
			t.Errorf("needs en lacks %q: %q", w, body)
		}
	}
	_, body, _ = AutopilotMessage(needs, orchestrator.LangCS, link)
	if !strings.Contains(body, "potřebuje tebe") || !strings.Contains(body, "Recenzent:") {
		t.Fatalf("needs cs = %q", body)
	}
	for _, outcome := range []string{"risky", "too_big", "gate", "not_approved", "review_failed", "merge_failed", "capped", "waiting", "unknown-new"} {
		_, body, ok := AutopilotMessage(AutopilotReport{Policy: ownerPolicy, Outcome: outcome, Project: "alpha", ItemID: "T-1", Title: "x"}, orchestrator.LangEN, link)
		if !ok || !strings.Contains(body, "needs you") {
			t.Errorf("outcome %s: %q", outcome, body)
		}
	}
	// a work project sends nothing; text that mentions a restricted term is hidden; the length is bounded with the link kept
	if _, _, ok := AutopilotMessage(AutopilotReport{Policy: ownerPolicy, Outcome: "merged", Project: "shop", Restricted: true}, orchestrator.LangEN, link); ok {
		t.Fatal("a work project's report was composed")
	}
	_, body, _ = AutopilotMessage(AutopilotReport{Policy: ownerPolicy, Outcome: "not_approved", Project: "alpha", ItemID: "T-1", Title: "Sync Yonder prices", Detail: "yonder api", Findings: []string{"calls the Yonder API"}}, orchestrator.LangEN, link)
	if strings.Contains(strings.ToLower(body), "yonder") || !strings.Contains(body, "(hidden)") {
		t.Fatalf("Yonder text leaked: %q", body)
	}
	long := AutopilotReport{Policy: ownerPolicy, Outcome: "denied", Project: strings.Repeat("p", 100), ItemID: "T-1", Title: strings.Repeat("t", 300), Detail: strings.Repeat("d", 300), Findings: []string{strings.Repeat("f", 400)}}
	_, body, _ = AutopilotMessage(long, orchestrator.LangEN, link)
	if len([]rune(body)) > 500 || !strings.HasSuffix(body, link) {
		t.Fatalf("length %d: %q", len([]rune(body)), body)
	}
}

func TestInformerIsQuietForProjectsTheAutopilotReports(t *testing.T) {
	e := newEnv(t)
	alpha := e.project("alpha")
	beta := e.project("beta")
	o := &outbox{}
	inf := newInformer(e, o)
	inf.Quiet = func(id string) bool { return id == alpha.ID }
	t0 := time.Now()
	inf.Tick(t0)
	rec(t, e, "run_review", alpha.ID, "T-1 Fix the card ready for review ($0.21, run r-1)")
	rec(t, e, "run_review", beta.ID, "T-2 Other card ready for review ($0.21, run r-2)")
	rec(t, e, "run_failed", alpha.ID, "T-3 no commit on branch (run r-3)")
	inf.Tick(t0.Add(time.Second))
	inf.Tick(t0.Add(13 * time.Second))
	inf.Tick(t0.Add(31 * time.Minute))
	inf.Tick(t0.Add(32 * time.Minute))
	got := strings.Join(o.all(), "\n")
	if strings.Contains(got, "alpha T-1") || !strings.Contains(got, "1 ready for review: beta 1") || !strings.Contains(got, "alpha T-3") {
		t.Fatalf("informer output:\n%s", got)
	}
}

// TestStopIsTheKillSwitch: /stop from the owner's chat sets the kill switch and the pause, cancels the
// running runs, is audited and refuses /run afterwards; a stranger's /stop does nothing and gets no
// answer; /resume clears only the pause and says the autopilot stays stopped.
func TestStopIsTheKillSwitch(t *testing.T) {
	e, r, _ := runEnv(t)
	cancelled := 0
	e.bot.StopRuns = func(context.Context) (int, error) { cancelled++; return 2, nil }

	stranger := Update{UpdateID: 9, Message: &Message{From: &User{ID: 999}, Chat: Chat{ID: 999, Type: "private"}, Text: "/stop"}}
	e.handle(stranger)
	if autopilotOff(e) || cancelled != 0 || len(e.api.sent()) != 0 {
		t.Fatal("a stranger's /stop did something or was answered")
	}

	e.handle(msg(1, "/stop"))
	if !autopilotOff(e) || !settings.Bool(e.db, settings.KeyDispatchPaused, false) || !settings.Bool(e.db, settings.KeyTelegramPaused, false) || cancelled != 1 {
		t.Fatalf("after /stop: off=%v paused=%v tgpaused=%v cancelled=%d", autopilotOff(e), settings.Bool(e.db, settings.KeyDispatchPaused, false),
			settings.Bool(e.db, settings.KeyTelegramPaused, false), cancelled)
	}
	if got := e.lastSent(); !strings.Contains(got, "Stopped") || !strings.Contains(got, "2 running run(s) cancelled") || !strings.Contains(got, "passkey") {
		t.Fatalf("reply = %q", got)
	}
	var n int
	_ = e.db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'autopilot' AND text LIKE 'STOP ALL by telegram:4242%'`).Scan(&n)
	if n != 1 {
		t.Fatalf("audit events = %d", n)
	}

	e.handle(msg(2, "/run alpha T-1"))
	if got := e.lastSent(); !strings.Contains(got, "stopped") || len(r.started()) != 0 {
		t.Fatalf("/run while stopped: %q started %v", got, r.started())
	}
	e.handle(msg(3, "/resume"))
	if got := e.lastSent(); !strings.Contains(got, "stays stopped") || settings.Bool(e.db, settings.KeyDispatchPaused, false) || !autopilotOff(e) {
		t.Fatalf("/resume: %q", got)
	}
	e.handle(msg(4, "/run alpha T-1"))
	if len(r.started()) != 0 {
		t.Fatal("/run started a task while the autopilot is stopped")
	}
}

func TestStopInCzechAndHelp(t *testing.T) {
	e := newEnv(t)
	e.handle(msg(1, "/stop zastav všechno, prosím, protože se něco pokazilo"))
	if got := e.lastSent(); !strings.Contains(got, "Zastaveno") || !autopilotOff(e) {
		t.Fatalf("reply = %q", got)
	}
	e2 := newEnv(t)
	e2.handle(msg(1, "/help"))
	if !strings.Contains(e2.lastSent(), "/stop") {
		t.Fatal("/help does not mention /stop")
	}
}

func autopilotOff(e *env) bool { return settings.Bool(e.db, settings.KeyAutopilotOff, false) }

// TestRevertButton: the Revert button on a merge report calls the revert for the owner's user only;
// a stranger's press is ignored; an unknown or already reverted merge is answered without an
// action; the keyboard is gone after a revert.
func TestRevertButton(t *testing.T) {
	e := newEnv(t)
	var calls []string
	var failure error
	e.bot.RevertMerge = func(_ context.Context, id int64, who string) error {
		calls = append(calls, fmt.Sprintf("%d by %s", id, who))
		return failure
	}
	if got := RevertButton(7, orchestrator.LangEN).Rows[0][0]; got.Data != "v:7" || got.Text != "Revert" {
		t.Fatalf("button = %+v", got)
	}
	e.handle(press(1, "v:7"))
	if len(calls) != 1 || calls[0] != "7 by telegram:4242" {
		t.Fatalf("calls = %v", calls)
	}
	if got := e.lastSent(); !strings.Contains(got, "was reverted") || !strings.Contains(got, "does not deploy") {
		t.Fatalf("reply = %q", got)
	}
	failure = autopilot.ErrAlreadyReverted
	e.handle(press(2, "v:7"))
	failure = autopilot.ErrNoSuchMerge
	e.handle(press(3, "v:8"))
	failure = errors.New("review: later commits conflict")
	e.handle(press(4, "v:9"))
	if len(calls) != 4 {
		t.Fatalf("calls = %v", calls)
	}
	// a stranger's press never reaches the revert
	stranger := press(5, "v:7")
	stranger.CallbackQuery.From = User{ID: 999}
	e.handle(stranger)
	if len(calls) != 4 {
		t.Fatalf("a stranger's press reverted: %v", calls)
	}
	// no hook: refused
	e.bot.RevertMerge = nil
	e.handle(press(6, "v:7"))
	if len(calls) != 4 {
		t.Fatal("reverted without a hook")
	}
}

// m10: the Revert button runs off the poll loop: while a revert is stuck (a push), /stop is handled at
// once. A panic in the handler is survived, and at most maxHeavyButtons run together.
func TestSlowButtonsDoNotHoldUpTheCommands(t *testing.T) {
	e, _, _ := runEnv(t)
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	e.bot.RevertMerge = func(ctx context.Context, id int64, who string) error {
		started <- struct{}{}
		<-release
		return nil
	}
	e.bot.StopRuns = func(context.Context) (int, error) { return 0, nil }
	cl, acc := e.client(), e.access()
	ctx := context.Background()

	e.bot.dispatch(ctx, cl, acc, press(1, "v:7"))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the revert did not start")
	}
	// the poll loop is free: /stop is handled while the revert is still running
	done := make(chan struct{})
	go func() {
		e.bot.dispatch(ctx, cl, acc, msg(2, "/stop"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("/stop waited for the revert")
	}
	if !autopilotOff(e) {
		t.Fatal("/stop did not take effect while a revert was running")
	}
	// a second press runs too; a third finds the slots full and is answered at once
	e.bot.dispatch(ctx, cl, acc, press(3, "v:8"))
	<-started
	finished := make(chan struct{})
	go func() {
		e.bot.dispatch(ctx, cl, acc, press(4, "v:9"))
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("a third slow button blocked the poll loop")
	}
	select {
	case <-started:
		t.Fatal("more than two slow buttons ran together")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	e.bot.wg.Wait()
}

func TestAPanickingButtonIsSurvived(t *testing.T) {
	e, _, _ := runEnv(t)
	e.bot.RevertMerge = func(context.Context, int64, string) error { panic("boom") }
	e.bot.dispatch(context.Background(), e.client(), e.access(), press(1, "v:7"))
	e.bot.wg.Wait() // returns: the panic was recovered, not propagated
	if slowButton("f:7") || slowButton("garbage") || !slowButton("v:7") || !slowButton("n:7") {
		t.Fatal("slowButton picks the wrong buttons")
	}
}
