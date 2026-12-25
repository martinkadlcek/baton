package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/events"
	"baton/internal/satellite"
	"baton/internal/telegram"
)

// holdEnv is a server-role Server with two projects homed on the server (agents held) and one that
// is not, and a switchable passkey session.
type holdEnv struct {
	s           *Server
	h           http.Handler
	a, b, local string
	passkey     bool
	// fresh is a passkey assertion from the last five minutes (the step-up).
	fresh    bool
	identity bool
	mu       sync.Mutex
	alerts   []string
	alerted  chan string
}

func newHoldEnv(t *testing.T) *holdEnv {
	t.Helper()
	s, local := newServer(t)
	fixedNow(s, time.Now())
	serverRole(t, s)
	a, b := gitProject(t, s), gitProject(t, s)
	for _, p := range []string{a.ID, b.ID} {
		setHomeRow(t, s, p, satellite.HomeServer, false)
		if err := satellite.SetDispatchHold(s.DB, p, true); err != nil {
			t.Fatal(err)
		}
	}
	e := &holdEnv{s: s, h: s.Handler(), a: a.ID, b: b.ID, local: local.ID, passkey: true, fresh: true, identity: true, alerted: make(chan string, 10)}
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", e.identity }
	s.Passkey = func(*http.Request) bool { return e.passkey }
	s.PasskeyFresh = func(*http.Request) bool { return e.fresh }
	s.Alert = func(title, body string) error {
		e.mu.Lock()
		e.alerts = append(e.alerts, title+": "+body)
		e.mu.Unlock()
		e.alerted <- title
		return nil
	}
	return e
}

func (e *holdEnv) held(t *testing.T, id string) bool {
	t.Helper()
	h, err := satellite.GetHome(e.s.DB, id)
	if err != nil {
		t.Fatal(err)
	}
	return h.DispatchHold
}

func (e *holdEnv) eventsOf(t *testing.T, kind string) []string {
	t.Helper()
	evs, err := events.List(e.s.DB, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.Kind == kind {
			out = append(out, ev.Text)
		}
	}
	return out
}

// TestDispatchHoldAllowNeedsPasskey: allowing a project's agents (single and bulk) is refused in a
// session that did not sign in with a passkey, and without the owner's identity; holding is not.
func TestDispatchHoldAllowNeedsPasskey(t *testing.T) {
	e := newHoldEnv(t)
	single := "/api/projects/" + e.a + "/dispatch-hold"
	bulk := "/api/projects/dispatch-hold"
	body := `{"ids":["` + e.a + `","` + e.b + `"],"hold":false}`

	e.passkey = false
	if rec := do(t, e.h, "POST", single, `{"hold":false}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "passkey") {
		t.Fatalf("single allow without passkey: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, e.h, "POST", bulk, body); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "passkey") {
		t.Fatalf("bulk allow without passkey: %d %s", rec.Code, rec.Body)
	}
	if !e.held(t, e.a) || !e.held(t, e.b) {
		t.Fatal("agents were allowed without a passkey session")
	}
	if got := e.eventsOf(t, "dispatch_hold"); len(got) != 2 || !strings.Contains(got[0], "refused") {
		t.Fatalf("refusals are audited: %v", got)
	}

	e.passkey, e.identity = true, false
	if rec := do(t, e.h, "POST", bulk, body); rec.Code != http.StatusForbidden || !e.held(t, e.a) {
		t.Fatalf("bulk allow without Alex's identity: %d", rec.Code)
	}

	// With the passkey every project gets a result and an audit event of its own.
	e.identity = true
	rec := do(t, e.h, "POST", bulk, `{"ids":["`+e.a+`","`+e.b+`","`+e.local+`","nosuch","`+e.a+`"],"hold":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk allow: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Results []holdResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 4 || !out.Results[0].OK || !out.Results[1].OK || out.Results[2].OK || out.Results[3].OK ||
		!strings.Contains(out.Results[2].Error, "not homed on this server") || out.Results[2].Name == "" {
		t.Fatalf("results = %+v", out.Results)
	}
	if e.held(t, e.a) || e.held(t, e.b) {
		t.Fatal("agents still held")
	}
	allowed := 0
	for _, ev := range e.eventsOf(t, "dispatch_hold") {
		if strings.Contains(ev, "agents allowed by owner@example.com") {
			allowed++
		}
	}
	if allowed != 2 {
		t.Fatalf("%d allow events, want one per project: %v", allowed, e.eventsOf(t, "dispatch_hold"))
	}

	// The Projects list shows the hold of server-homed projects only.
	var list struct {
		Projects []struct {
			ID           string `json:"id"`
			DispatchHold *bool  `json:"dispatch_hold"`
		} `json:"projects"`
	}
	if rec := do(t, e.h, "GET", "/api/projects", ""); json.Unmarshal(rec.Body.Bytes(), &list) != nil {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	for _, p := range list.Projects {
		switch p.ID {
		case e.a, e.b:
			if p.DispatchHold == nil || *p.DispatchHold {
				t.Errorf("%s: dispatch_hold = %v, want false (allowed)", p.ID, p.DispatchHold)
			}
		case e.local:
			if p.DispatchHold != nil {
				t.Errorf("local project has dispatch_hold %v", *p.DispatchHold)
			}
		}
	}

	// Holding again needs the owner's identity but no passkey: it takes authority away.
	e.passkey = false
	if rec := do(t, e.h, "POST", bulk, `{"ids":["`+e.a+`"],"hold":true}`); rec.Code != http.StatusOK || !e.held(t, e.a) {
		t.Fatalf("bulk hold: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, e.h, "POST", single, `{"hold":true}`); rec.Code != http.StatusOK {
		t.Fatalf("single hold: %d", rec.Code)
	}
	e.identity = false
	if rec := do(t, e.h, "POST", single, `{"hold":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("single hold without identity: %d", rec.Code)
	}
	if rec := do(t, e.h, "POST", bulk, `{"ids":["`+e.a+`"],"hold":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("bulk hold without identity: %d", rec.Code)
	}
	e.identity = true
	for _, bad := range []string{`{}`, `{"ids":[],"hold":true}`, `{"ids":["x"]}`, `nonsense`} {
		if rec := do(t, e.h, "POST", bulk, bad); rec.Code != http.StatusBadRequest {
			t.Errorf("bulk %s: %d", bad, rec.Code)
		}
	}
}

// TestTelegramAutostartRoute: turning the switch on needs a passkey session, turning it off only
// the owner's identity; either is audited and announced on Telegram, and reads back in the panel.
func TestTelegramAutostartRoute(t *testing.T) {
	e := newHoldEnv(t)
	put := func(body string) int {
		return tgDo(t, e.s, "PUT", "/api/telegram/autostart", body).Code
	}
	// the panel is registered only with Ask: give the server one (askServer's wiring)
	as, _ := askServer(t)
	e.s.Ask = as.Ask
	e.h = e.s.Handler()

	if rec := tgDo(t, e.s, "GET", "/api/telegram", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"autostart":false`) {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body)
	}
	e.passkey = false
	if code := put(`{"on":true}`); code != http.StatusForbidden || telegram.AutostartOn(e.s.DB) {
		t.Fatalf("PUT without passkey = %d, on = %v", code, telegram.AutostartOn(e.s.DB))
	}
	if got := e.eventsOf(t, "telegram"); len(got) != 1 || !strings.Contains(got[0], "refused") {
		t.Fatalf("refusal not audited: %v", got)
	}
	e.passkey, e.identity = true, false
	if code := put(`{"on":true}`); code != http.StatusForbidden || telegram.AutostartOn(e.s.DB) {
		t.Fatalf("PUT without identity = %d", code)
	}
	e.identity = true
	for _, bad := range []string{`{}`, `nonsense`} {
		if code := put(bad); code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d", bad, code)
		}
	}
	rec := tgDo(t, e.s, "PUT", "/api/telegram/autostart", `{"on":true}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"autostart":true`) || !telegram.AutostartOn(e.s.DB) {
		t.Fatalf("PUT on: %d %s", rec.Code, rec.Body)
	}
	select {
	case title := <-e.alerted:
		if !strings.Contains(title, "autostart") {
			t.Fatalf("alert %q", title)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no alert on Telegram")
	}
	e.mu.Lock()
	if len(e.alerts) != 1 || !strings.Contains(e.alerts[0], "owner@example.com") || !strings.Contains(e.alerts[0], "may start on their own") {
		t.Fatalf("alerts %v", e.alerts)
	}
	e.mu.Unlock()
	if ev := e.eventsOf(t, "telegram"); !strings.Contains(strings.Join(ev, "|"), "autostart for tasks from Telegram turned on by owner@example.com") {
		t.Fatalf("events %v", ev)
	}
	// the same value again changes nothing and says nothing
	if code := put(`{"on":true}`); code != 200 {
		t.Fatal(code)
	}
	// turning it off takes authority away: the owner's identity is enough, a passkey is not needed
	e.passkey, e.identity = false, false
	if code := put(`{"on":false}`); code != http.StatusForbidden || !telegram.AutostartOn(e.s.DB) {
		t.Fatalf("turn off without identity = %d", code)
	}
	e.identity = true
	if code := put(`{"on":false}`); code != 200 || telegram.AutostartOn(e.s.DB) {
		t.Fatal("turn off")
	}
	select {
	case <-e.alerted:
	case <-time.After(5 * time.Second):
		t.Fatal("no alert on turning off")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.alerts) != 2 || !strings.Contains(e.alerts[1], "turned off") || !strings.Contains(e.alerts[1], "tasks already filed keep their state") || !strings.Contains(e.alerts[1], "Hold agents") {
		t.Fatalf("alerts %v", e.alerts)
	}
}

// m6: "covered" always needs a fresh passkey assertion: the older Allow agents (single and bulk) and
// the Telegram autostart switch-on are refused with the step-up flag when the assertion is old, and
// go through after it; holding and turning off need none.
func TestAllowingAgentsAndAutostartNeedAFreshPasskeyCheck(t *testing.T) {
	e := newHoldEnv(t)
	as, _ := askServer(t)
	e.s.Ask = as.Ask
	e.h = e.s.Handler()
	e.fresh = false
	single := "/api/projects/" + e.a + "/dispatch-hold"
	bulk := "/api/projects/dispatch-hold"
	stepUp := func(rec *httptest.ResponseRecorder) bool {
		return rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), `"step_up":true`) && strings.Contains(rec.Body.String(), "step-up:")
	}
	if rec := do(t, e.h, "POST", single, `{"hold":false}`); !stepUp(rec) {
		t.Fatalf("single allow with an old assertion: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, e.h, "POST", bulk, `{"ids":["`+e.a+`","`+e.b+`"],"hold":false}`); !stepUp(rec) {
		t.Fatalf("bulk allow with an old assertion: %d %s", rec.Code, rec.Body)
	}
	if rec := tgDo(t, e.s, "PUT", "/api/telegram/autostart", `{"on":true}`); !stepUp(rec) || telegram.AutostartOn(e.s.DB) {
		t.Fatalf("autostart on with an old assertion: %d %s", rec.Code, rec.Body)
	}
	if !e.held(t, e.a) || !e.held(t, e.b) {
		t.Fatal("agents were allowed with an old assertion")
	}
	// holding and turning off remove authority: no passkey at all
	e.passkey = false
	if rec := do(t, e.h, "POST", single, `{"hold":true}`); rec.Code != http.StatusOK {
		t.Fatalf("hold: %d %s", rec.Code, rec.Body)
	}
	// after the step-up the same calls pass
	e.passkey, e.fresh = true, true
	if rec := do(t, e.h, "POST", single, `{"hold":false}`); rec.Code != http.StatusOK || e.held(t, e.a) {
		t.Fatalf("single allow after the step-up: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, e.h, "POST", bulk, `{"ids":["`+e.b+`"],"hold":false}`); rec.Code != http.StatusOK || e.held(t, e.b) {
		t.Fatalf("bulk allow after the step-up: %d %s", rec.Code, rec.Body)
	}
	if rec := tgDo(t, e.s, "PUT", "/api/telegram/autostart", `{"on":true}`); rec.Code != http.StatusOK || !telegram.AutostartOn(e.s.DB) {
		t.Fatalf("autostart on after the step-up: %d %s", rec.Code, rec.Body)
	}
}

// T-113: reviews from Telegram need a fresh passkey check and a recorded Telegram user to turn on; off needs
// only the owner's identity. Both are recorded and announced.
func TestTelegramReviewsRoute(t *testing.T) {
	e := newHoldEnv(t)
	as, _ := askServer(t)
	e.s.Ask = as.Ask
	user := int64(0)
	e.s.TelegramUser = func() int64 { return user }
	e.h = e.s.Handler()
	put := func(body string) *httptest.ResponseRecorder {
		return tgDo(t, e.s, "PUT", "/api/telegram/reviews", body)
	}
	refused := func(what string, code int) {
		t.Helper()
		if rec := put(`{"on":true}`); rec.Code != code || telegram.ReviewsOn(e.s.DB) {
			t.Fatalf("%s: %d %s", what, rec.Code, rec.Body)
		}
	}
	refused("no user recorded", http.StatusConflict)
	user = 42
	e.fresh = false
	refused("an old passkey check", http.StatusForbidden)
	e.fresh, e.passkey = true, false
	refused("no passkey session", http.StatusForbidden)
	e.passkey, e.identity = true, false
	refused("no identity", http.StatusForbidden)
	e.identity = true
	if rec := put(`{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty body: %d", rec.Code)
	}
	if rec := put(`{"on":true}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"reviews":true`) || !telegram.ReviewsOn(e.s.DB) {
		t.Fatalf("on: %d %s", rec.Code, rec.Body)
	}
	select {
	case <-e.alerted:
	case <-time.After(5 * time.Second):
		t.Fatal("not announced")
	}
	if ev := strings.Join(e.eventsOf(t, "telegram"), "|"); !strings.Contains(ev, "reviews from Telegram turned on by owner@example.com") {
		t.Fatalf("events %s", ev)
	}
	e.passkey, e.fresh = false, false
	if rec := put(`{"on":false}`); rec.Code != 200 || telegram.ReviewsOn(e.s.DB) {
		t.Fatalf("off: %d %s", rec.Code, rec.Body)
	}
}
