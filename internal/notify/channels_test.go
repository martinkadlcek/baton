package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type seenRequest struct {
	method, path, auth, key, body string
}

func channelServer(t *testing.T, code int) (*httptest.Server, *seenRequest) {
	t.Helper()
	got := &seenRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = seenRequest{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("X-Gotify-Key"), string(b)}
		if code == http.StatusFound {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(code)
		_, _ = io.WriteString(w, "secret-path echoed")
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func TestChannelRequests(t *testing.T) {
	const text = "<!channel> @everyone *hi* ```"
	for _, tc := range []struct {
		kind  string
		check func(t *testing.T, got seenRequest, m map[string]any)
	}{
		{"discord", func(t *testing.T, _ seenRequest, m map[string]any) {
			am, _ := m["allowed_mentions"].(map[string]any)
			if parse, ok := am["parse"].([]any); !ok || len(parse) != 0 || !strings.HasPrefix(m["content"].(string), "Run ready\n") {
				t.Errorf("payload %v", m)
			}
		}},
		{"slack", func(t *testing.T, _ seenRequest, m map[string]any) {
			if s := m["text"].(string); strings.Contains(s, "<!") || !strings.Contains(s, "&lt;!channel&gt;") || m["mrkdwn"] != false {
				t.Errorf("payload %v", m)
			}
		}},
		{"mattermost", func(t *testing.T, _ seenRequest, m map[string]any) {
			// One code block around everything: nothing in the text can close it.
			s, _ := m["text"].(string)
			if in, ok := strings.CutPrefix(s, "```\n"); !ok || strings.Count(s, "`") != 6 || !strings.HasSuffix(in, "@everyone *hi* '''\n```") {
				t.Errorf("payload %v", m)
			}
		}},
		{"gotify", func(t *testing.T, got seenRequest, m map[string]any) {
			extras, _ := m["extras"].(map[string]any)
			display, _ := extras["client::display"].(map[string]any)
			if got.path != "/base/message" || got.key != "tok" || m["message"] != "Run ready\n"+text || display["contentType"] != "text/plain" {
				t.Errorf("request %+v", got)
			}
		}},
		{"ntfy", func(t *testing.T, got seenRequest, _ map[string]any) {
			if got.body != "Run ready\n"+text {
				t.Errorf("body %q", got.body)
			}
		}},
		{"matrix", func(t *testing.T, got seenRequest, m map[string]any) {
			if got.method != http.MethodPut || got.auth != "Bearer tok" || m["msgtype"] != "m.text" ||
				!strings.HasPrefix(got.path, "/_matrix/client/v3/rooms/%21room:example.com/send/m.room.message/") {
				t.Errorf("request %+v", got)
			}
		}},
		{"webhook", func(t *testing.T, _ seenRequest, m map[string]any) {
			if m["source"] != "baton" || m["text"] != "Run ready\n"+text {
				t.Errorf("payload %v", m)
			}
		}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			srv, got := channelServer(t, http.StatusOK)
			c := Channel{Kind: tc.kind, Secret: srv.URL + "/secret-path"}
			if tc.kind == "matrix" {
				c = Channel{Kind: "matrix", Secret: "tok", URL: srv.URL, Room: "!room:example.com"}
			}
			if tc.kind == "gotify" {
				c = Channel{Kind: "gotify", Secret: "tok", URL: srv.URL + "/base/"}
			}
			if err := c.Send("Run ready", text); err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if tc.kind != "ntfy" {
				if err := json.Unmarshal([]byte(got.body), &m); err != nil {
					t.Fatal(err)
				}
			}
			tc.check(t, *got, m)
		})
	}
	if len(ChannelKinds) != 7 {
		t.Error("a new kind needs a case here")
	}
}

// Neither the address (a secret) nor the service's answer reaches an error, and no redirect is followed.
func TestChannelErrorsKeepTheSecret(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusFound} {
		srv, got := channelServer(t, code)
		err := Channel{Kind: "webhook", Secret: srv.URL + "/secret-path"}.Send("a", "b")
		if err == nil || strings.Contains(err.Error(), "secret-path") || got.path != "/secret-path" {
			t.Errorf("%d: err %v, last request %s", code, err, got.path)
		}
	}
	srv, _ := channelServer(t, 200)
	srv.Close()
	for _, u := range []string{srv.URL + "/secret-path", "http://bad host/secret-path", "::secret-path"} {
		if err := (Channel{Kind: "ntfy", Secret: u}).Send("a", "b"); err == nil || strings.Contains(err.Error(), "secret-path") {
			t.Errorf("%s: err %v", u, err)
		}
	}
}

func TestFanout(t *testing.T) {
	fail := SenderFunc(func(string, string) error { return errors.New("down") })
	unset := SenderFunc(func(string, string) error { return fmt.Errorf("telegram: %w", ErrNotSet) })
	var n atomic.Int32
	var last atomic.Value
	ok := SenderFunc(func(title, body string) error { n.Add(1); last.Store(title + "|" + body); return nil })
	boom := SenderFunc(func(string, string) error { panic("x") })
	extra := func(s ...Sender) func() []Named {
		return func() []Named {
			var out []Named
			for _, c := range s {
				out = append(out, Named{"extra", c})
			}
			return out
		}
	}
	for _, tc := range []struct {
		name  string
		f     Fanout
		sent  int32
		wants bool
	}{
		{"only the first", Fanout{First: Named{"telegram", ok}}, 1, true},
		{"all get it", Fanout{First: Named{"telegram", ok}, Extra: extra(ok, ok)}, 3, true},
		{"the first is not set up", Fanout{First: Named{"telegram", unset}, Extra: extra(ok), Retry: []time.Duration{time.Hour}}, 1, true},
		{"only extras", Fanout{Extra: extra(ok)}, 1, true},
		{"an extra fails", Fanout{First: Named{"telegram", ok}, Extra: extra(fail, boom)}, 1, true},
		{"nothing delivered", Fanout{First: Named{"telegram", fail}, Extra: extra(fail)}, 0, false},
	} {
		n.Store(0)
		if err := tc.f.Send("t", "b"); (err == nil) != tc.wants || n.Load() != tc.sent {
			t.Errorf("%s: err %v, sent %d", tc.name, err, n.Load())
		}
	}
	// Text that names a work project stays out of the extra channels, and the owner still hears of it.
	var first string
	f := Fanout{First: Named{"telegram", SenderFunc(func(_, b string) error { first = b; return nil })}, Extra: extra(ok),
		Hide: func(s string) bool { return strings.Contains(s, "acme") }}
	if err := f.Send("t", "ac\x01me"); err != nil || last.Load() != "Baton|"+Hidden {
		t.Errorf("a name split by a control character left: err %v, extra %q", err, last.Load())
	}
	if err := f.Send("t", "acme run"); err != nil || first != "acme run" || last.Load() != "Baton|"+Hidden {
		t.Errorf("err %v, first %q, extra %q", err, first, last.Load())
	}
}

// The channel that failed is tried again on its own; the one that delivered gets the message once.
func TestFanoutRetriesOnlyTheFailedChannel(t *testing.T) {
	for _, background := range []bool{false, true} {
		var tg, other atomic.Int32
		f := Fanout{Background: background, Retry: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
			First: Named{"telegram", SenderFunc(func(string, string) error {
				if tg.Add(1) < 3 {
					return errors.New("timeout")
				}
				return nil
			})},
			Extra: func() []Named {
				return []Named{{"ntfy", SenderFunc(func(string, string) error { other.Add(1); return nil })}}
			}}
		if err := f.Send("t", "b"); err != nil {
			t.Fatal(err)
		}
		for range 200 {
			if tg.Load() >= 3 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		if tg.Load() != 3 || other.Load() != 1 {
			t.Errorf("background %v: telegram tried %d times, ntfy %d", background, tg.Load(), other.Load())
		}
	}
}

// What the service refuses for good is not repeated; a removed channel gets nothing more, a changed one
// gets the message at its new address; RetryAll repeats although nothing was delivered.
func TestFanoutRetryLimits(t *testing.T) {
	wait := []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	gone, got := channelServer(t, http.StatusNotFound)
	var hits atomic.Int32
	count := func(c Channel) Sender {
		return SenderFunc(func(a, b string) error { hits.Add(1); return c.Send(a, b) })
	}
	f := Fanout{RetryAll: true, Retry: wait, Extra: func() []Named { return []Named{{"webhook", count(Channel{Kind: "webhook", Secret: gone.URL})}} }}
	if err := f.Send("t", "b"); err == nil || hits.Load() != 1 || got.method != http.MethodPost {
		t.Errorf("a 404: err %v, %d attempts", err, hits.Load())
	}

	var old, renewed atomic.Int32
	fails := SenderFunc(func(string, string) error { old.Add(1); return errors.New("timeout") })
	calls := 0
	next := []Named{}
	f.Extra = func() []Named {
		if calls++; calls == 1 {
			return []Named{{"ntfy", fails}}
		}
		return next
	}
	if err := f.Send("t", "b"); err == nil || old.Load() != 1 {
		t.Errorf("a removed channel: err %v, %d attempts", err, old.Load())
	}
	calls, next = 0, []Named{{"ntfy", SenderFunc(func(string, string) error { renewed.Add(1); return nil })}}
	if err := f.Send("t", "b"); err == nil || old.Load() != 2 || renewed.Load() != 1 {
		t.Errorf("a changed channel: old %d, new %d", old.Load(), renewed.Load())
	}
}

// Every attempt at one Matrix message uses one transaction id, so the homeserver drops a repeat.
func TestMatrixRepeatKeepsItsID(t *testing.T) {
	srv, got := channelServer(t, http.StatusBadGateway)
	seen := map[string]int{}
	c := Channel{Kind: "matrix", Secret: "tok", URL: srv.URL, Room: "!r:example.com"}
	extra := func() []Named {
		if got.path != "" {
			seen[got.path]++
		}
		return []Named{{"matrix", c}}
	}
	f := Fanout{RetryAll: true, Retry: []time.Duration{0, 0}, Extra: extra}
	_ = f.Send("t", "b")
	if seen[got.path]++; len(seen) != 1 || seen[got.path] != 3 {
		t.Errorf("transactions %v", seen)
	}
}

type slowSender struct{ gate, got chan string }

func (s slowSender) Slow() bool { return true }
func (s slowSender) Send(_, body string) error {
	<-s.gate
	s.got <- body
	return nil
}

// On the server nobody waits for a slow channel once another one has the message; alone it is waited for.
func TestFanoutDoesNotWaitForASlowChannel(t *testing.T) {
	s := slowSender{make(chan string), make(chan string, 1)}
	f := Fanout{Background: true, First: Named{"telegram", SenderFunc(func(string, string) error { return nil })}, Extra: func() []Named { return []Named{{"plugin", s}} }}
	if err := f.Send("t", "hello"); err != nil { // would hang here
		t.Fatal(err)
	}
	close(s.gate)
	if got := <-s.got; got != "hello" {
		t.Errorf("got %q", got)
	}
	f.First = Named{}
	if err := f.Send("t", "alone"); err != nil || <-s.got != "alone" {
		t.Errorf("alone: %v", err)
	}
	// one that hangs takes no place from the retries of the others
	hung := slowSender{make(chan string), make(chan string, 200)}
	f = Fanout{Background: true, RetryAll: true, Extra: func() []Named { return []Named{{"plugin", hung}} }}
	for range maxWaiting + 10 {
		if err := f.Send("t", "x"); err != nil { // handed over: no failure
			t.Fatal(err)
		}
	}
	if n, w := slowWaiting.Load(), waiting.Load(); n != maxSlow || w != 0 {
		t.Errorf("%d slow, %d others wait", n, w)
	}
	close(hung.gate)
	for range maxSlow {
		<-hung.got
	}
}
