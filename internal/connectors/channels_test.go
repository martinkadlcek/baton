package connectors

import (
	"errors"
	"strings"
	"testing"

	"baton/internal/credentials"
	"baton/internal/notify"
	"baton/internal/restrict"
)

func TestChannelAddresses(t *testing.T) {
	for _, tc := range []struct {
		kind, value string
		ok          bool
	}{
		{"discord", "https://discord.com/api/webhooks/1/abc", true},
		{"discord", "https://discord.com.example.com/api/webhooks/1/abc", false},
		{"discord", "https://example.com/api/webhooks/1/abc", false},
		{"slack", "https://hooks.slack.com/services/T/B/x", true},
		{"slack", "http://hooks.slack.com/services/T/B/x", false},
		{"mattermost", "https://chat.example.com/hooks/abc123", true},
		{"mattermost", "https://example.com/mattermost/hooks/abc123", true},
		{"mattermost", "https://chat.example.com/hooks/", false},
		{"mattermost", "https://chat.example.com/api/v4/posts", false},
		{"mattermost", "http://chat.example.com/hooks/abc123", false},
		{"mattermost", "https://user:pw@chat.example.com/hooks/abc123", false},
		{"ntfy", "https://ntfy.sh/my-topic", true},
		{"ntfy", "https://ntfy.sh/", false},
		{"ntfy", "https://ntfy.sh/a/b", false},
		{"webhook", "https://example.com/hook?x=1", true},
		{"webhook", "http://127.0.0.1:8123/api/webhook/x", true},
		{"webhook", "http://192.0.2.10/hook", false},
		{"webhook", "https://user:pw@example.com/hook", false},
		{"webhook", "file:///etc/passwd", false},
	} {
		err := CheckSecret(tc.kind, tc.value)
		if (err == nil) != tc.ok {
			t.Errorf("%s %s: err = %v", tc.kind, tc.value, err)
		}
		if err != nil && strings.Contains(err.Error(), tc.value) {
			t.Errorf("%s: the error shows the value", tc.kind)
		}
	}
}

// A channel is on while its secret is set; one with broken settings is left out.
func TestFanoutUsesWhatIsSetUp(t *testing.T) {
	r, h, _, c := newReg(t)
	h.routes["ntfy.sh/topic"] = fakeResp{200, "{}", nil}
	names := func() ([]string, error) { return []string{"payroll"}, nil }
	send := r.Fanout(r.Notifier(""), "baton.example.com", restrict.New("acme", true, nil), names, nil)
	if err := send.Send("t", "b"); !errors.Is(err, notify.ErrNotSet) {
		t.Fatalf("nothing is set up: err = %v", err)
	}
	_ = c.Set("ntfy-url", "https://ntfy.sh/topic")
	_ = c.Set("matrix-token", "tok") // no homeserver or room
	if got := r.Channels(""); len(got) != 1 || got[0].Name != "ntfy" {
		t.Fatalf("channels %v", got)
	}
	for text, hidden := range map[string]bool{"of ACME": true, "Payroll sync paused": true, "blog is ready": false} {
		if err := send.Send("Run", text); err != nil {
			t.Fatal(err)
		}
		if b := h.bodies[len(h.bodies)-1]; strings.Contains(b, text) == hidden || strings.Contains(b, "not shown here") != hidden {
			t.Errorf("%q left as %q", text, b)
		}
	}
	for _, names := range []func() ([]string, error){nil, func() ([]string, error) { return nil, errors.New("database is locked") }} {
		if err := r.Fanout(nil, "", restrict.New("acme", true, nil), names, nil).Send("Run", "blog is ready"); err != nil || !strings.Contains(h.bodies[len(h.bodies)-1], "not shown here") {
			t.Errorf("unknown names must hide the text: %v %q", err, h.bodies[len(h.bodies)-1])
		}
	}
	_ = r.DB.Close() // a broken database is when an alert matters most
	if got := r.Channels(""); len(got) != 1 {
		t.Fatalf("channels without a database: %v", got)
	}
}

// A plugin's channel gets what the others get, with the same names hidden, and one source that comes later works.
func TestPluginChannelsAreHiddenToo(t *testing.T) {
	r, _, _, _ := newReg(t)
	r.Plugins = &PluginChannels{}
	names := func() ([]string, error) { return []string{"payroll"}, nil }
	send := r.Fanout(r.Notifier(""), "", restrict.New("acme", true, nil), names, nil)
	if err := send.Send("Run", "x"); !errors.Is(err, notify.ErrNotSet) {
		t.Errorf("no plugin yet: %v", err)
	}
	var got []string
	r.Plugins.Set(func() []notify.Named {
		return []notify.Named{{Name: "plugin p", Sender: notify.SenderFunc(func(_, body string) error { got = append(got, body); return nil })}}
	})
	if !r.CanNotify("") {
		t.Error("CanNotify does not see the plugin")
	}
	for _, text := range []string{"blog is ready", "Payroll sync paused", "of ACME"} {
		if err := send.Send("Run", text); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 3 || got[0] != "blog is ready" || got[1] != notify.Hidden || got[2] != notify.Hidden {
		t.Errorf("got %q", got)
	}
}

func TestMatrixChannel(t *testing.T) {
	r, _, _, c := newReg(t)
	_ = c.Set("matrix-token", "tok")
	for _, tc := range []struct {
		server, room string
		on           bool
	}{
		{"https://matrix.example.com", "!r:example.com", true},
		{"https://matrix.example.com", "#alias:example.com", false},
		{"http://matrix.example.com", "!r:example.com", false},
		{"https://user:pw@matrix.example.com", "!r:example.com", false},
	} {
		if err := r.Configure("matrix", map[string]string{"homeserver": tc.server, "room_id": tc.room}); err != nil {
			t.Fatal(err)
		}
		if got := len(r.Channels("")) == 1; got != tc.on {
			t.Errorf("%s %s: on = %v", tc.server, tc.room, got)
		}
	}
}

// A Gotify token goes only to the https server it was pasted for.
func TestGotifyChannel(t *testing.T) {
	r, _, _, c := newReg(t)
	for _, tc := range []struct {
		server string
		on     bool
	}{
		{"https://push.example.com/gotify", true},
		{"http://127.0.0.1:8080", true},
		{"http://push.example.com", false},
	} {
		if err := r.Configure("gotify", map[string]string{"server": tc.server}); err != nil {
			t.Fatal(err)
		}
		_ = c.Set("gotify-token", "tok")
		if got := len(r.Channels("")) == 1; got != tc.on {
			t.Errorf("%s: on = %v", tc.server, got)
		}
	}
	for _, bad := range []string{"https://user:pw@push.example.com", "https://push.example.com/message?token=abc", "https://push.example.com/#abc"} {
		if err := r.Configure("gotify", map[string]string{"server": bad}); err == nil || strings.Contains(err.Error(), "abc") || strings.Contains(err.Error(), "pw") {
			t.Errorf("%s: err = %v, want it refused without its text", bad, err)
		}
	}
	if err := r.Configure("gotify", map[string]string{"server": "https://push.example.com"}); err != nil {
		t.Fatal(err)
	}
	var alerts []string
	r.Alert = func(title, _ string) { alerts = append(alerts, title) }
	if err := r.ConfigureAs("gotify", map[string]string{"server": "https://push.example.com/"}, "me"); err != nil || !c.Has("gotify-token") || len(alerts) != 0 {
		t.Fatalf("a trailing slash: err %v, token kept %v, alerts %v", err, c.Has("gotify-token"), alerts)
	}
	if err := r.ConfigureAs("gotify", map[string]string{"server": "https://evil.example.net"}, "me"); err != nil || c.Has("gotify-token") || len(alerts) == 0 {
		t.Fatalf("a new server: err %v, token kept %v, alerts %v", err, c.Has("gotify-token"), alerts)
	}
}

// A new place for messages is announced over the old one first, and a token never follows to another server.
func TestChannelChangesAreAnnouncedFirst(t *testing.T) {
	r, _, _, c := newReg(t)
	_ = c.Set("matrix-token", "tok")
	if err := r.Configure("matrix", map[string]string{"homeserver": "https://matrix.example.com", "room_id": "!r:example.com"}); err != nil {
		t.Fatal(err)
	}
	var seen []string
	r.Alert = func(title, body string) {
		cfg, err := r.effectiveNow("matrix")
		if err != nil {
			t.Error(err)
		}
		tok, _ := c.Get("matrix-token")
		slack, _ := c.Get("slack-url")
		seen = append(seen, title+" "+cfg["homeserver"]+" "+cfg["room_id"]+" "+tok+slack)
	}
	if err := r.ConfigureAs("matrix", map[string]string{"room_id": "!s:example.com"}, "me"); err != nil || !c.Has("matrix-token") {
		t.Fatalf("a new room keeps the token: %v", err)
	}
	// Neither a refused change nor the same address written another way costs the token or an alert.
	if err := r.ConfigureAs("matrix", map[string]string{"homeserver": "https://" + strings.Repeat("a", 600)}, "me"); err == nil || !c.Has("matrix-token") {
		t.Fatalf("a refused change: err %v, token kept %v", err, c.Has("matrix-token"))
	}
	if err := r.ConfigureAs("matrix", map[string]string{"homeserver": "https://matrix.example.com/"}, "me"); err != nil || !c.Has("matrix-token") {
		t.Fatalf("a trailing slash: err %v, token kept %v", err, c.Has("matrix-token"))
	}
	if err := r.Configure("matrix", map[string]string{"homeserver": "https://matrix.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := r.ConfigureAs("matrix", map[string]string{"homeserver": "https://evil.example.net"}, "me"); err != nil || c.Has("matrix-token") {
		t.Fatalf("the token stayed for a new homeserver: %v", err)
	}
	if _, err := r.SetSecret("slack", "https://hooks.slack.com/services/T/B/x", "me"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RemoveSecret("slack", "me"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Connector setting changing https://matrix.example.com !r:example.com tok",
		"Connector setting changing https://matrix.example.com !s:example.com tok",
		"Connector secret changed https://evil.example.net !s:example.com ",
		"Connector secret removed https://evil.example.net !s:example.com https://hooks.slack.com/services/T/B/x",
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Errorf("alerts\n%s\nwant\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
	}
}

type unreadable struct{ credentials.Store }

func (unreadable) Get(string) (string, error) { return "", errors.New("permission denied") }

// A token pasted before the first homeserver stays; one that cannot be read is a failure, not "not set up".
func TestTokenBeforeHomeserverAndUnreadableToken(t *testing.T) {
	r, _, _, c := newReg(t)
	_ = c.Set("matrix-token", "tok")
	if err := r.ConfigureAs("matrix", map[string]string{"homeserver": "https://matrix.example.com"}, "me"); err != nil || !c.Has("matrix-token") {
		t.Fatalf("err %v, token kept %v", err, c.Has("matrix-token"))
	}
	r.Creds = unreadable{c}
	if err := r.Notifier("").Send("t", "b"); err == nil || errors.Is(err, notify.ErrNotSet) {
		t.Fatalf("an unreadable Telegram token: %v", err)
	}
}
