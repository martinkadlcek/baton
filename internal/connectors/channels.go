package connectors

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"baton/internal/credentials"
	"baton/internal/notify"
	"baton/internal/restrict"
)

// The notification channels besides Telegram (T-102): outbound only, any number at once. A channel is on
// while its secret is set.
func init() {
	for _, name := range notify.ChannelKinds {
		k := &kind{name: name, secret: name + "-url", needSecret: true, test: testChannel}
		switch name {
		case "matrix":
			k.keys, k.required, k.secret = []string{"homeserver", "room_id"}, []string{"homeserver", "room_id"}, "matrix-token"
		case "gotify":
			k.keys, k.required, k.secret = []string{"server"}, []string{"server"}, "gotify-token"
		default:
			secretChecks[name] = channelURLCheck(name)
		}
		kinds[name] = k
	}
}

// tokenServerKey is the setting with the server a channel's token is sent to, for the kinds whose secret is
// a token and not the address itself.
var tokenServerKey = map[string]string{"matrix": "homeserver", "gotify": "server"}

// channelURLCheck checks the address a channel posts to. Its message never holds the value.
func channelURLCheck(name string) func(string) error {
	return func(s string) error {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
			return errors.New("paste the whole address, starting with https://")
		}
		if _, err := secretURL(u.Scheme + "://" + u.Host); err != nil {
			return errors.New("the address must start with https:// (http only for this computer)")
		}
		host := strings.ToLower(u.Host)
		switch name {
		case "discord":
			if host != "discord.com" && host != "discordapp.com" || !strings.HasPrefix(u.Path, "/api/webhooks/") {
				return errors.New("a Discord webhook address starts with https://discord.com/api/webhooks/")
			}
		case "slack":
			if host != "hooks.slack.com" || !strings.HasPrefix(u.Path, "/services/") {
				return errors.New("a Slack webhook address starts with https://hooks.slack.com/services/")
			}
		case "mattermost":
			if i := strings.LastIndex(u.Path, "/hooks/"); i < 0 || strings.Trim(u.Path[i+len("/hooks/"):], "/") == "" {
				return errors.New("a Mattermost webhook address looks like https://<server>/hooks/<key>")
			}
		case "ntfy":
			if topic := strings.Trim(u.Path, "/"); topic == "" || strings.Contains(topic, "/") {
				return errors.New("a ntfy address is the server and one topic: https://<server>/<topic>")
			}
		}
		return nil
	}
}

// channel is the sender of a channel connector with these settings.
func (r *Registry) channel(name, secret string, cfg map[string]string, host string) (notify.Channel, error) {
	c := notify.Channel{Kind: name, Secret: secret, Host: host, HTTP: r.http()}
	key := tokenServerKey[name]
	if key == "" {
		return c, checkSecret(name, secret)
	}
	if u, err := url.Parse(cfg[key]); err == nil && u.User != nil {
		return c, errors.New(key + ": the address must not carry a name or password")
	}
	base, err := secretURL(cfg[key])
	if err != nil {
		return c, errors.New(key + ": " + err.Error())
	}
	c.URL = base
	if name != "matrix" {
		return c, nil
	}
	if !strings.HasPrefix(cfg["room_id"], "!") {
		return c, errors.New("room_id starts with ! (Room settings, Advanced, Internal room ID)")
	}
	c.Room = cfg["room_id"]
	return c, nil
}

func testChannel(r *Registry, _ context.Context, in *testInput) (bool, string) {
	c, err := r.channel(in.name, in.secret, in.cfg, "")
	if err == nil {
		err = c.Send("Baton test", "Connector test message")
	}
	if err != nil {
		return false, err.Error()
	}
	return true, "test message sent"
}

// Channels lists the notification channels set up now. One with broken settings is logged and left out.
// Only a channel with settings needs the database, so the others work while it is broken.
func (r *Registry) Channels(host string) []notify.Named {
	if r.Creds == nil {
		return nil
	}
	var out []notify.Named
	for _, name := range notify.ChannelKinds {
		k := kinds[name]
		secret, err := r.Creds.Get(k.secret)
		if errors.Is(err, credentials.ErrNotFound) || (err == nil && secret == "") {
			continue
		}
		if err != nil {
			r.logf("connectors: notification channel left out, its secret cannot be read", "name", name)
			continue
		}
		var cfg map[string]string
		if len(k.keys) > 0 {
			if r.DB == nil {
				continue
			}
			rw, lerr := r.load(name)
			cfg, err = r.effective(name, rw.cfg), lerr
		}
		var c notify.Channel
		if err == nil {
			c, err = r.channel(name, secret, cfg, host)
		}
		if err != nil {
			r.logf("connectors: notification channel left out", "name", name, "err", err)
			continue
		}
		out = append(out, notify.Named{Name: name, Sender: c})
	}
	return append(out, r.Plugins.now()...)
}

// PluginChannels are the notification channels of plugins (plugins.Manager.Channels). They are asked for at every
// message, and what is hidden from the other channels is hidden from them. Set may come after messages have begun.
type PluginChannels struct {
	list atomic.Pointer[func() []notify.Named]
}

// Set names the source.
func (c *PluginChannels) Set(list func() []notify.Named) { c.list.Store(&list) }

func (c *PluginChannels) now() []notify.Named {
	if c == nil {
		return nil
	}
	if list := c.list.Load(); list != nil {
		return (*list)()
	}
	return nil
}

// Fanout sends to first (Telegram; nil = only the others) and to every other channel set up. pol and
// workNames keep text that names a work project out of the others; when the names are not known (nil or
// an error), every text is hidden.
func (r *Registry) Fanout(first notify.Sender, host string, pol restrict.Policy, workNames func() ([]string, error), log *slog.Logger) notify.Fanout {
	return notify.Fanout{First: notify.Named{Name: "telegram", Sender: first}, Host: host, Log: log,
		Extra: func() []notify.Named { return r.Channels(host) },
		Hide: func(s string) bool {
			if pol.Mentions(s) || workNames == nil {
				return true
			}
			names, err := workNames()
			return err != nil || restrict.New("", true, names).Mentions(s)
		},
		Retry: []time.Duration{3 * time.Second}}
}

// isNotifyChannel reports a connector that Baton's own alerts go through: a change of one is announced
// before it is made, over the channels as they were.
func isNotifyChannel(name string) bool {
	return name == "telegram" || slices.Contains(notify.ChannelKinds, name)
}
