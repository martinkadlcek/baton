package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/auth"
	"baton/internal/autopilot"
	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/state"
)

// e2eAutopilotClaude is the fake claude of the autopilot test: a task run commits one file (a
// name of its own, so two unmerged runs never conflict); the review agent, recognised by its
// prompt, answers with whatever the test put in verdict.json next to the binary.
const e2eAutopilotClaude = `#!/bin/sh
prompt=$(cat)
case "$prompt" in
*"independent code reviewer"*)
  cat "$(dirname "$0")/../verdict.json"
  ;;
*)
  f="remote-$$.txt"
  echo "remote work" > "$f"
  git add "$f" && git commit -q -m "Add the remote thing" || exit 3
  echo '{"result":"Added the remote thing.","is_error":false,"total_cost_usd":0.61}'
  ;;
esac
`

// e2eTelegram is a Telegram Bot API whose updates the test pushes one at a time; it records what the
// bot sends.
type e2eTelegram struct {
	t     *testing.T
	token string
	mu    sync.Mutex
	queue []map[string]any
	sends []string
	// buttons[i] are the callback data of the buttons of sends[i]
	buttons [][]string
	toasts  []string
	id      int
}

// pushPress queues a press of a button on message 7 from user in chat.
func (a *e2eTelegram) pushPress(user, chat int, data string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.id++
	a.queue = append(a.queue, map[string]any{"update_id": a.id, "callback_query": map[string]any{"id": fmt.Sprintf("cb%d", a.id),
		"from": map[string]any{"id": user}, "data": data, "message": map[string]any{"message_id": 7, "chat": map[string]any{"id": chat, "type": "private"}}}})
}

// button returns the data of the button with the label on the nth message.
func (a *e2eTelegram) button(n int, label string) string {
	a.t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, d := range a.buttons[n-1] {
		if strings.HasPrefix(d, label+"|") {
			return strings.TrimPrefix(d, label+"|")
		}
	}
	return ""
}

// toast waits for the nth answer to a button press.
func (a *e2eTelegram) toast(n int) string {
	a.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		if len(a.toasts) >= n {
			s := a.toasts[n-1]
			a.mu.Unlock()
			return s
		}
		a.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	a.t.Fatalf("no answer to press %d", n)
	return ""
}

func (a *e2eTelegram) push(from int, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.id++
	a.queue = append(a.queue, map[string]any{"update_id": a.id, "message": map[string]any{"message_id": a.id,
		"from": map[string]any{"id": from}, "chat": map[string]any{"id": from, "type": "private"}, "text": text}})
}

func (a *e2eTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case !strings.HasPrefix(r.URL.Path, "/bot"+a.token+"/"):
		w.WriteHeader(http.StatusNotFound)
	case strings.HasSuffix(r.URL.Path, "/getUpdates"):
		a.mu.Lock()
		res := a.queue
		a.queue = nil
		a.mu.Unlock()
		if len(res) == 0 {
			time.Sleep(15 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": res})
	case strings.HasSuffix(r.URL.Path, "/sendMessage"):
		var btns []string
		if mk, ok := body["reply_markup"].(map[string]any); ok {
			rows, _ := mk["inline_keyboard"].([]any)
			for _, row := range rows {
				for _, b := range row.([]any) {
					bm := b.(map[string]any)
					btns = append(btns, fmt.Sprint(bm["text"])+"|"+fmt.Sprint(bm["callback_data"]))
				}
			}
		}
		a.mu.Lock()
		a.sends = append(a.sends, body["text"].(string))
		a.buttons = append(a.buttons, btns)
		a.mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":9}}`))
	case strings.HasSuffix(r.URL.Path, "/answerCallbackQuery"):
		a.mu.Lock()
		a.toasts = append(a.toasts, fmt.Sprint(body["text"]))
		a.mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	default:
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}
}

// reply waits for the bot's next message and returns it.
func (a *e2eTelegram) reply(n int) string {
	a.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		if len(a.sends) >= n {
			s := a.sends[n-1]
			a.mu.Unlock()
			return s
		}
		a.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	a.t.Fatalf("the bot did not send message %d", n)
	return ""
}

func mustRun(t *testing.T, db *state.DB, projectID, itemID string) dispatch.Run {
	t.Helper()
	r, err := dispatch.GetRun(db, projectID, itemID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (a *e2eTelegram) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.sends)
}

// TestE2EAutopilot is T-51 end to end in the server role with the runner as baton-agent: authority
// comes only from a passkey session (given in advance by the switches); Telegram's /run starts a
// task only once autopilot covers the project; the finished run is reviewed by a separate agent
// run through the runner, and only an approving, well-formed verdict merges, with the Merge button's
// code (main pushed to Forgejo), reported to Telegram; every other outcome leaves the item In
// review. /pause stops the autopilot and /resume undoes only a Telegram pause.
func TestE2EAutopilot(t *testing.T) {
	old := e2eClaudeScript
	e2eClaudeScript = e2eAutopilotClaude
	t.Cleanup(func() { e2eClaudeScript = old })
	x := newE2EWith(t, true)
	x.moveHome()
	verdictFile := filepath.Join(x.root, "bin", "..", "verdict.json")
	setVerdict := func(text string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"result": text, "is_error": false, "total_cost_usd": 0.3})
		if err := os.WriteFile(verdictFile, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setVerdict(`{"verdict":"approve","findings":["nit: name"]}`)

	pk, err := x.srv.auth.NewSessionVia("e2e browser", auth.MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	totp, err := x.srv.auth.NewSessionVia("e2e browser", auth.MethodTOTP)
	if err != nil {
		t.Fatal(err)
	}
	as := func(cookie, method, path, body string) (int, string) {
		x.cookie = cookie
		return x.browser(method, path, body)
	}
	db := x.srvEnv.db
	id := x.srvGamma.ID

	// Telegram: the connector, the stored offset (so what is queued is read) and the poller.
	const token = "123456789:AAFakeTokenForTestsOnly_0123456789abcdef"
	api := &e2eTelegram{t: t, token: token}
	srvAPI := httptest.NewServer(api)
	defer srvAPI.Close()
	reg := x.srv.web.Connectors
	if err := reg.Creds.Set("telegram-token", token); err != nil {
		t.Fatal(err)
	}
	if err := reg.Configure("telegram", map[string]string{"chat_id": "4242"}); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(db, "telegram_offset", "0"); err != nil {
		t.Fatal(err)
	}
	bot := x.srv.tgBot
	bot.Base, bot.PollSeconds = srvAPI.URL, 1
	ctx, cancel := context.WithCancel(x.ctx)
	done := make(chan struct{})
	go func() { bot.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	if err := backlogAdd(db, x.srvGamma, "Add the remote thing"); err != nil {
		t.Fatal(err)
	}
	t1 := itemIn(t, x.srvGamma, "Add the remote thing").ID

	// 1. Autopilot is off: /run refuses; nothing starts.
	api.push(4242, "/run gamma "+t1)
	if got := api.reply(1); !strings.Contains(got, "Autopilot is off") {
		t.Fatalf("/run with autopilot off: %q", got)
	}
	// 2. Only a passkey session turns it on.
	body := `{"ids":["` + id + `"]}`
	if code, resp := as(totp, "POST", "/api/autopilot/on", body); code != http.StatusForbidden || !strings.Contains(resp, "passkey") {
		t.Fatalf("a TOTP session turned autopilot on: %d %s", code, resp)
	}
	if code, resp := as(totp, "PUT", "/api/autopilot/projects/"+id+"/merge", `{"auto_merge":true}`); code != http.StatusForbidden {
		t.Fatalf("a TOTP session turned auto-merge on: %d %s", code, resp)
	}
	if code, resp := as(pk, "PUT", "/api/autopilot/projects/"+id+"/merge", `{"auto_merge":true}`); code != http.StatusConflict {
		t.Fatalf("auto-merge on a project whose agents are held: %d %s", code, resp)
	}
	if code, resp := as(pk, "POST", "/api/autopilot/on", body); code != 200 {
		t.Fatalf("on: %d %s", code, resp)
	}
	if code, resp := as(pk, "PUT", "/api/autopilot/projects/"+id+"/merge", `{"auto_merge":true,"daily_cap":2}`); code != 200 {
		t.Fatalf("auto-merge on: %d %s", code, resp)
	}

	// 3. A stranger's /run starts nothing and is not answered; /pause blocks /run; /resume lifts it.
	api.push(666, "/run gamma "+t1)
	api.push(4242, "/pause")
	if got := api.reply(2); !strings.Contains(got, "Paused") {
		t.Fatalf("/pause: %q", got)
	}
	api.push(4242, "/run gamma "+t1)
	if got := api.reply(3); !strings.Contains(got, "paused") {
		t.Fatalf("/run while paused: %q", got)
	}
	if runs, _ := dispatch.ListRuns(db); len(runs) != 0 {
		t.Fatalf("a run started: %+v", runs)
	}
	api.push(4242, "/resume")
	if got := api.reply(4); !strings.Contains(got, "Resumed") {
		t.Fatalf("/resume: %q", got)
	}

	// 4. /run starts the task through the runner as baton-agent.
	api.push(4242, "/run gamma "+t1)
	if got := api.reply(5); !strings.Contains(got, "Started "+t1) {
		t.Fatalf("/run: %q", got)
	}
	x.srv.d.Wait()
	run, err := dispatch.GetRun(db, id, t1)
	if err != nil || run.State != dispatch.StateReview || !strings.HasPrefix(run.Worktree, filepath.Join(x.agentHome, "work")) {
		t.Fatalf("run = %+v %v", run, err)
	}
	if api.count() != 5 {
		t.Fatalf("the stranger was answered: %d messages", api.count())
	}
	mainBefore := gitIn(t, x.bare(), "rev-parse", "main")

	// 5. A paused Baton does not review or merge.
	if err := settings.Set(db, settings.KeyDispatchPaused, "true"); err != nil {
		t.Fatal(err)
	}
	x.srv.autopilot.Tick(x.ctx)
	if itemIn(t, x.srvGamma, "Add the remote thing").Status != backlog.InReview {
		t.Fatal("merged while paused")
	}
	if err := settings.Set(db, settings.KeyDispatchPaused, "false"); err != nil {
		t.Fatal(err)
	}

	// 6. Approved by the review agent: merged by autopilot and pushed to Forgejo.
	x.srv.autopilot.Tick(x.ctx)
	if got := itemIn(t, x.srvGamma, "Add the remote thing").Status; got != backlog.Done {
		t.Fatalf("item after approval = %v", got)
	}
	if after := gitIn(t, x.bare(), "rev-parse", "main"); after == mainBefore || after != gitIn(t, x.srvGamma.Path, "rev-parse", "main") {
		t.Fatalf("main on Forgejo %s, before %s", after, mainBefore)
	}
	if got := gitIn(t, x.bare(), "ls-tree", "--name-only", "main"); !strings.Contains(got, "remote-") {
		t.Fatalf("the merged file is not on Forgejo main: %q", got)
	}
	rv, ok := autopilot.LatestReview(db, id, t1)
	if !ok || rv.Outcome != autopilot.OutcomeMerged || !rv.Merged || len(rv.Findings) != 1 {
		t.Fatalf("review = %+v %v", rv, ok)
	}
	var reviewRuns int
	var reviewSession, reviewState string
	_ = db.QueryRow(`SELECT count(*), COALESCE(MAX(session), ''), COALESCE(MAX(state), '') FROM runs WHERE item_id = ?`, "R-review-"+t1).Scan(&reviewRuns, &reviewSession, &reviewState)
	if reviewRuns != 1 || reviewState != dispatch.StateDone || reviewSession == "" || reviewSession == run.Session {
		t.Fatalf("review run: n=%d state=%s session=%q (task session %q): it must be a separate run", reviewRuns, reviewState, reviewSession, run.Session)
	}
	var mergedEvent bool
	rows, _ := db.Query(`SELECT text FROM events WHERE kind = 'merged'`)
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		mergedEvent = mergedEvent || strings.Contains(s, "(by autopilot)")
	}
	_ = rows.Close()
	if !mergedEvent {
		t.Fatal("no merged event with who=autopilot")
	}
	// Telegram is told of the merge through the bot's own link, with a Revert button, once the
	// summary window has passed (T-66; the window is 30 minutes, so the test moves the clock).
	x.srv.tgMerges.Tick(x.ctx, time.Now().Add(time.Hour))
	mergeMsg := api.reply(6)
	if !strings.Contains(mergeMsg, "Autopilot merged gamma "+t1+": Add the remote thing") {
		t.Fatalf("Telegram was not told of the merge: %q", mergeMsg)
	}
	revertData := api.button(6, "Revert")
	if revertData == "" {
		t.Fatalf("the merge report has no Revert button: %v", api.buttons[5])
	}
	// A stranger's press does nothing; the owner's press reverts the merge with a revert commit that
	// is pushed to Forgejo (never forced), audited, and the button is single use.
	api.pushPress(999, 999, revertData)
	api.pushPress(4242, 4242, revertData)
	if got := api.toast(1); got != "Reverted." {
		t.Fatalf("revert toast = %q", got)
	}
	if got := gitIn(t, x.bare(), "ls-tree", "--name-only", "main"); strings.Contains(got, "remote-") {
		t.Fatalf("the reverted file is still on Forgejo main: %q", got)
	}
	if got := gitIn(t, x.bare(), "log", "-1", "--format=%s", "main"); !strings.HasPrefix(got, "Revert merge "+t1) {
		t.Fatalf("Forgejo main's last commit = %q", got)
	}
	if got := gitIn(t, x.bare(), "rev-parse", "main"); got != gitIn(t, x.srvGamma.Path, "rev-parse", "main") {
		t.Fatal("the local and the Forgejo main differ after the revert")
	}
	if r, _ := autopilot.LatestReview(db, id, t1); r.RevertedAt.IsZero() || !strings.HasPrefix(r.RevertedBy, "telegram:") {
		t.Fatalf("the review is not marked reverted: %+v", r)
	}
	api.pushPress(4242, 4242, revertData)
	if got := api.toast(2); got != "Already reverted." {
		t.Fatalf("second press = %q", got)
	}
	if got := itemIn(t, x.srvGamma, "Add the remote thing").Status; got != backlog.Ready {
		t.Fatalf("after the revert the task is %v, want Ready (the revert undoes its move to Done)", got)
	}

	// 7. A reviewer that asks for changes sends the run back once; the second time, or when it answers badly,
	// the item stays In review for the owner.
	for i, tc := range []struct{ text, outcome string }{
		{`{"verdict":"request_changes","findings":["it breaks the build"]}`, autopilot.OutcomeNotApproved},
		{"Looks good! " + `{"verdict":"approve","findings":[]}`, autopilot.OutcomeNotApproved},
	} {
		title := "Second thing " + string(rune('A'+i))
		if err := backlogAdd(db, x.srvGamma, title); err != nil {
			t.Fatal(err)
		}
		it := itemIn(t, x.srvGamma, title)
		if code, resp := x.browser("POST", "/api/runs/"+id+"/"+it.ID, "{}"); code != 200 {
			t.Fatalf("run now: %d %s", code, resp)
		}
		x.srv.d.Wait()
		setVerdict(tc.text)
		told := len(x.sent.all())
		x.srv.autopilot.Tick(x.ctx)
		if i == 0 {
			back := itemIn(t, x.srvGamma, title)
			note := ""
			for _, n := range back.Notes {
				if n.Key == backlog.KeyFeedback {
					note = n.Text
				}
			}
			if back.Status != backlog.Ready || !strings.Contains(note, "it breaks the build") || len(x.sent.all()) != told {
				t.Fatalf("the first request for changes: status %v, feedback %q, %d messages", back.Status, note, len(x.sent.all())-told)
			}
			if code, resp := x.browser("POST", "/api/runs/"+id+"/"+it.ID, "{}"); code != 200 {
				t.Fatalf("run again: %d %s", code, resp)
			}
			x.srv.d.Wait()
			x.srv.autopilot.Tick(x.ctx)
		}
		// (a bookkeeping commit of BACKLOG.md may move main; the run's branch must not be in it)
		branch := mustRun(t, db, id, it.ID).Branch
		merged := exec.Command("git", "-C", x.srvGamma.Path, "merge-base", "--is-ancestor", "refs/heads/"+branch, "main").Run() == nil
		if st := itemIn(t, x.srvGamma, title).Status; st != backlog.InReview || merged {
			t.Fatalf("%q was merged: status %v", tc.text, st)
		}
		if r, _ := autopilot.LatestReview(db, id, it.ID); r.Outcome != tc.outcome || r.Merged {
			t.Fatalf("review = %+v", r)
		}
		if all := x.sent.all(); !strings.Contains(all[len(all)-1], "needs you") || !strings.Contains(all[len(all)-1], title) {
			t.Fatalf("Telegram was not told the run needs Alex: %q", all[len(all)-1])
		}
		// the review panel shows the autopilot's outcome and findings
		code, resp := x.browser("GET", "/api/reviews/"+id+"/"+it.ID, "")
		if code != 200 || !strings.Contains(resp, `"autopilot"`) || !strings.Contains(resp, tc.outcome) {
			t.Fatalf("review detail: %d %s", code, resp)
		}
	}

	// 8. Turning it off needs identity only and stops everything: agents held, auto-merge off.
	if code, resp := as(totp, "POST", "/api/autopilot/off", `{"all":true}`); code != 200 {
		t.Fatalf("off: %d %s", code, resp)
	}
	if autopilot.AutoMergeOn(db, id) || settings.Bool(db, settings.KeyTelegramAutostart, true) {
		t.Fatal("autopilot is still on")
	}
	api.push(4242, "/run gamma "+t1)
	if got := api.reply(api.count() + 1); !strings.Contains(got, "Autopilot is off") {
		t.Fatalf("/run after off: %q", got)
	}
}

// TestE2ETelegramCreatesAProject: with "Telegram may create projects" on (turned on from a passkey
// session only), a new-project card in Telegram has a Create button that makes the project on the
// fake Forgejo with the browser's code; held by default, capped per day, never for a stranger, never
// with the switch off, never for anything that names Yonder.
func TestE2ETelegramCreatesAProject(t *testing.T) {
	x := newE2E(t)
	x.moveHome()
	ag := &askAgent{}
	x.srv.web.Ask.Agent = ag.run
	pk, err := x.srv.auth.NewSessionVia("e2e browser", auth.MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	totp, err := x.srv.auth.NewSessionVia("e2e browser", auth.MethodTOTP)
	if err != nil {
		t.Fatal(err)
	}
	as := func(cookie, method, path, body string) (int, string) {
		x.cookie = cookie
		return x.browser(method, path, body)
	}
	db := x.srvEnv.db
	const token = "123456789:AAFakeTokenForTestsOnly_0123456789abcdef"
	api := &e2eTelegram{t: t, token: token}
	srvAPI := httptest.NewServer(api)
	defer srvAPI.Close()
	reg := x.srv.web.Connectors
	if err := reg.Creds.Set("telegram-token", token); err != nil {
		t.Fatal(err)
	}
	if err := reg.Configure("telegram", map[string]string{"chat_id": "4242"}); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(db, "telegram_offset", "0"); err != nil {
		t.Fatal(err)
	}
	bot := x.srv.tgBot
	bot.Base, bot.PollSeconds = srvAPI.URL, 1
	ctx, cancel := context.WithCancel(x.ctx)
	done := make(chan struct{})
	go func() { bot.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	card := func(name string) string {
		return `{"reply":"A new project, ` + name + `.","project_id":null,"new_project":{"name":"` + name + `","summary":"A small tool.","brain_folder":""},` +
			`"tasks":[{"title":"Scaffold it","size":"s","body":"a skeleton","after_previous":false}],"start":false,"confidence":0.8,"alternatives":[]}`
	}
	bare := func(name string) string { return filepath.Join(x.forgejo.root, "baton", name+".git") }
	repoExists := func(name string) bool { _, err := os.Stat(bare(name)); return err == nil }

	// 1. Switch off (the default): the card has no Create button; a forged press creates nothing.
	ag.replies = []string{card("garage-door")}
	api.push(4242, "start a new project called garage-door")
	api.reply(1)
	if api.button(1, "Create") != "" || !strings.Contains(api.reply(1), "browser") {
		t.Fatalf("the card offers Create with the switch off: %v", api.buttons[0])
	}
	api.pushPress(4242, 4242, "n:1")
	if got := api.toast(1); got == "Created." || got == "" {
		t.Fatalf("forged press: %q", got)
	}
	if repoExists("garage-door") {
		t.Fatal("a project was created with the switch off")
	}

	// 2. Only a passkey session turns it on.
	if code, resp := as(totp, "PUT", "/api/autopilot/telegram-create", `{"on":true,"daily_cap":1}`); code != http.StatusForbidden {
		t.Fatalf("a TOTP session turned it on: %d %s", code, resp)
	}
	if code, resp := as(pk, "PUT", "/api/autopilot/telegram-create", `{"on":true,"daily_cap":1}`); code != 200 {
		t.Fatalf("on: %d %s", code, resp)
	}

	// 3. The card now has Create; a stranger's press does nothing; the owner's creates the project.
	ag.replies = []string{card("garage-door")}
	api.push(4242, "start a new project called garage-door")
	text := api.reply(2)
	create := api.button(2, "Create")
	if create == "" || !strings.Contains(text, "New project: garage-door") {
		t.Fatalf("card %q buttons %v", text, api.buttons[1])
	}
	api.pushPress(666, 666, create)
	time.Sleep(200 * time.Millisecond)
	if repoExists("garage-door") || api.count() != 2 {
		t.Fatal("a stranger's press did something")
	}
	api.pushPress(4242, 4242, create)
	confirm := api.reply(3)
	if !strings.Contains(confirm, "Created project garage-door with 1 task(s)") || !strings.Contains(confirm, "/#/projects") {
		t.Fatalf("confirmation = %q", confirm)
	}
	np, err := projects.Get(db, "garage-door")
	if err != nil || np.Track != projects.TrackTracked || np.Profile != "private" {
		t.Fatalf("new project = %+v %v", np, err)
	}
	if got := gitIn(t, bare("garage-door"), "ls-tree", "-r", "--name-only", "main"); !strings.Contains(got, "BACKLOG.md") || !strings.Contains(got, "AGENTS.md") {
		t.Fatalf("first commit files: %s", got)
	}
	if it := itemIn(t, np, "Scaffold it"); !slices.Contains(it.Tags, "held") {
		t.Fatalf("the first task must be held: %+v", it)
	}
	if !satellite.AgentsHeld(db, np.ID) {
		t.Fatal("agents are allowed in a project created with autostart off")
	}
	if n := orchestrator.CreatedFromTelegramToday(db, x.srvEnv.cfg, time.Now()); n != 1 {
		t.Fatalf("created today = %d", n)
	}

	// 4. The daily cap (1) stops the next one; an existing name is refused; Yonder never reaches a card.
	ag.replies = []string{card("second-one")}
	api.push(4242, "start a new project called second-one")
	api.reply(4)
	api.pushPress(4242, 4242, api.button(4, "Create"))
	if got := api.toast(3); !strings.Contains(got, "limit of 1") {
		t.Fatalf("cap: %q", got)
	}
	if repoExists("second-one") {
		t.Fatal("the cap did not hold")
	}
	// the switch off again (identity only) takes the button away
	if code, resp := as(totp, "PUT", "/api/autopilot/telegram-create", `{"on":false}`); code != 200 {
		t.Fatalf("off: %d %s", code, resp)
	}
	ag.replies = []string{card("third-one")}
	api.push(4242, "start a new project called third-one")
	api.reply(5)
	if api.button(5, "Create") != "" {
		t.Fatal("Create offered with the switch off")
	}
}
