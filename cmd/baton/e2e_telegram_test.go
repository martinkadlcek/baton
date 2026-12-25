package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/settings"
)

// TestTelegramEndToEnd: with the telegram connector set up, the poller started by serve reads a
// message from the configured chat, files a held task in a server-homed project, never starts it,
// and the informer announces a run in review once (the dispatcher's own review notification is
// off in the server role).
func TestTelegramEndToEnd(t *testing.T) {
	x := newE2E(t)
	x.moveHome()
	const token = "123456789:AAFakeTokenForTestsOnly_0123456789abcdef"

	var mu sync.Mutex
	var sends []string
	delivered := false
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case !strings.HasPrefix(r.URL.Path, "/bot"+token+"/"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			mu.Lock()
			first := !delivered
			delivered = true
			mu.Unlock()
			var res []map[string]any
			if first {
				res = []map[string]any{
					{"update_id": 1, "message": map[string]any{"message_id": 1, "from": map[string]any{"id": 4242}, "chat": map[string]any{"id": 4242, "type": "private"}, "text": "/add gamma: from the phone @alex"}},
					{"update_id": 2, "message": map[string]any{"message_id": 2, "from": map[string]any{"id": 666}, "chat": map[string]any{"id": 666, "type": "private"}, "text": "/add gamma: from a stranger"}},
				}
			} else {
				time.Sleep(20 * time.Millisecond)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": res})
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			mu.Lock()
			sends = append(sends, body["text"].(string))
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":9}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer api.Close()

	reg := x.srv.web.Connectors
	if err := reg.Creds.Set("telegram-token", token); err != nil {
		t.Fatal(err)
	}
	if err := reg.Configure("telegram", map[string]string{"chat_id": "4242"}); err != nil {
		t.Fatal(err)
	}
	if x.srv.d.OnReview != nil {
		t.Fatal("the server role keeps the dispatcher's own review notification next to the informer")
	}
	if x.mac.d.OnReview == nil {
		t.Fatal("the satellite lost its review notification")
	}

	// A stored offset: the first start would otherwise skip what is already waiting.
	if err := settings.Set(x.srvEnv.db, "telegram_offset", "0"); err != nil {
		t.Fatal(err)
	}
	bot := x.srv.tgBot
	bot.Base, bot.PollSeconds = api.URL, 1
	ctx, cancel := context.WithCancel(x.ctx)
	done := make(chan struct{})
	go func() { bot.Run(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(sends)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	mu.Lock()
	got := append([]string(nil), sends...)
	mu.Unlock()
	if len(got) != 1 || !strings.Contains(got[0], "held") {
		t.Fatalf("answers = %q (the stranger must get none)", got)
	}
	it := itemIn(t, x.srvGamma, "from the phone")
	held := false
	for _, tag := range it.Tags {
		held = held || tag == "held"
	}
	if !held || it.Owner != "agent" || strings.Contains(it.Title, "@") {
		t.Fatalf("filed item = %+v", it)
	}
	if b, _ := os.ReadFile(filepath.Join(x.srvGamma.Path, "BACKLOG.md")); strings.Contains(string(b), "from a stranger") {
		t.Fatal("a stranger filed a task")
	}
	if cands, err := dispatch.Eligible(x.srvEnv.db, x.srvEnv.cfg, time.Now()); err != nil {
		t.Fatal(err)
	} else {
		for _, c := range cands {
			if c.ItemID == it.ID && c.ProjectID == x.srvGamma.ID {
				t.Fatalf("the dispatcher may start a held task: %+v", c)
			}
		}
	}
	if runs, _ := dispatch.ListRuns(x.srvEnv.db); len(runs) != 0 {
		t.Fatalf("a run started: %+v", runs)
	}
	code, body := x.browser("GET", "/api/telegram", "")
	if code != 200 || !strings.Contains(body, `"ignored":1`) {
		t.Fatalf("panel: %d %s", code, body)
	}

	// The informer announces a run in review once, in its summary, which carries buttons and so goes through the bot.
	inf := x.srv.tgInform
	inf.Coalesce = time.Second
	now := time.Now()
	inf.Tick(now)
	if err := events.Record(x.srvEnv.db, "run_review", x.srvGamma.ID, "T-1 Something ready for review ($0.10, run r-1)"); err != nil {
		t.Fatal(err)
	}
	inf.Tick(now.Add(time.Second))
	inf.Tick(now.Add(3 * time.Second))
	inf.Tick(now.Add(31 * time.Minute))
	inf.Tick(now.Add(32 * time.Minute))
	mu.Lock()
	sent := append([]string(nil), sends[len(got):]...)
	mu.Unlock()
	if len(sent) != 1 || !strings.Contains(sent[0], "1 ready for review: gamma 1") {
		t.Fatalf("informer sent %q", sent)
	}
	if plain := x.sent.all(); len(plain) != 0 {
		t.Fatalf("the summary was sent a second time without buttons: %q", plain)
	}
}
