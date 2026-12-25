package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"baton/internal/safego"
)

// sendTimeout bounds one message to one channel.
const sendTimeout = 10 * time.Second

// Channel delivers messages to one service besides Telegram. It only sends: nothing that arrives there
// is ever read, so no channel can start, approve or change work.
type Channel struct {
	// Kind is the connector kind: one of ChannelKinds.
	Kind string
	// Secret is what lets Baton post: the webhook URL (discord, slack, mattermost, webhook), the topic
	// URL (ntfy) or the token (matrix, gotify). It never appears in an error.
	Secret string
	// URL is the server (matrix, gotify) and Room the room id (matrix only).
	URL, Room string
	// Host is the only link target a message may carry (see Telegram.Host).
	Host string
	HTTP *http.Client
}

// ChannelKinds are the kinds Channel knows, in display order.
var ChannelKinds = []string{"discord", "slack", "mattermost", "ntfy", "gotify", "matrix", "webhook"}

// slackEscape keeps text literal in Slack: "<!channel>" and links are written with these characters.
var slackEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// mattermostText puts text in a code block, the one place where Mattermost neither notifies "@channel" or
// a person nor renders links and markup. Without backticks in the text nothing can close the block early.
func mattermostText(text string) string {
	return "```\n" + strings.ReplaceAll(text, "`", "'") + "\n```"
}

// request builds the call that delivers text. id names the message: Matrix drops a repeat with the same id.
func (c Channel) request(ctx context.Context, id, text string) (*http.Request, error) {
	target, method, header := c.Secret, http.MethodPost, map[string]string{}
	var payload any
	switch c.Kind {
	case "discord":
		payload = map[string]any{"content": text, "allowed_mentions": map[string]any{"parse": []string{}},
			"flags": 1 << 2} // SUPPRESS_EMBEDS
	case "slack":
		payload = map[string]any{"text": slackEscape.Replace(text), "mrkdwn": false, "unfurl_links": false, "unfurl_media": false}
	case "mattermost":
		payload = map[string]any{"text": mattermostText(text)}
	case "gotify":
		target = strings.TrimRight(c.URL, "/") + "/message"
		header["X-Gotify-Key"] = c.Secret
		payload = map[string]any{"message": text, "priority": 5, // 5: the app makes a sound
			"extras": map[string]any{"client::display": map[string]any{"contentType": "text/plain"}}}
	case "ntfy": // the body is the message as it is
	case "matrix":
		target = strings.TrimRight(c.URL, "/") + "/_matrix/client/v3/rooms/" + url.PathEscape(c.Room) + "/send/m.room.message/" + id
		method = http.MethodPut
		header["Authorization"] = "Bearer " + c.Secret
		payload = map[string]any{"msgtype": "m.text", "body": text, "m.mentions": map[string]any{}}
	case "webhook":
		payload = map[string]any{"source": "baton", "text": text}
	default:
		return nil, errors.New("unknown channel")
	}
	body := []byte(text)
	header["Content-Type"] = "text/plain; charset=utf-8"
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body, header["Content-Type"] = b, "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("the address is not valid") // the parse error quotes it
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return req, nil
}

// Send delivers title and body as plain text, cleaned and cut like a Telegram message. It follows no
// redirect (the secret would go along) and its errors carry neither the address nor the answer's body.
func (c Channel) Send(title, body string) error { return c.SendID(rand.Text(), title, body) }

// SendID is Send for a message that may be repeated: every attempt carries the same id.
func (c Channel) SendID(id, title, body string) error {
	text := Telegram{Host: c.Host}.Format(title, body)
	if text == "" {
		return fmt.Errorf("%s: empty message", c.Kind)
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	req, err := c.request(ctx, id, text)
	if err != nil {
		return fmt.Errorf("%s: %w", c.Kind, err)
	}
	hc := http.Client{}
	if c.HTTP != nil {
		hc = *c.HTTP
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %s", c.Kind, transportError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		err := fmt.Errorf("%s: HTTP %d %s", c.Kind, resp.StatusCode, http.StatusText(resp.StatusCode))
		if resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
			err = fmt.Errorf("%w (%w)", err, errRefused)
		}
		return err
	}
	return nil
}

// transportError names what went wrong without the URL, which is a secret for most channels.
func transportError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "no answer in time"
	default:
		return "the service could not be reached"
	}
}

// ErrNotSet is what a sender's error wraps when its channel is not set up: nothing to retry or log.
var ErrNotSet = errors.New("not set up")

// errRefused is in the error of a request the service will refuse again (a deleted webhook, say).
var errRefused = errors.New("not tried again")

// maxWaiting bounds the background retries that wait at one time.
const maxWaiting = 100

var waiting atomic.Int32

// Slow channels have places of their own, so that one that hangs never takes a retry from the others.
const maxSlow = 20

var slowWaiting atomic.Int32

// Named is a sender with the name the log uses.
type Named struct {
	Name string
	Sender
}

// Fanout sends every message to First and to each of the extra channels, all at once.
type Fanout struct {
	// First is the main channel (Telegram); a nil Sender means only the extra ones.
	First Named
	// Extra lists the channels set up now; it is asked for every message, so a change needs no restart.
	Extra func() []Named
	// Hide reports text that must not leave through an extra channel (it names a work project). Such a
	// message goes there as Hidden, so the owner still learns that something happened.
	Hide func(string) bool
	// Host is the only link target a message may carry (see Telegram.Host).
	Host string
	// Retry are the waits before each new attempt at a channel that failed while another one delivered.
	// The caller does not see that failure, so nobody else would repeat it.
	Retry []time.Duration
	// Background retries after Send returned (the server); a short-lived command waits instead.
	Background bool
	// RetryAll retries even when no channel delivered, for a caller that will not repeat the message.
	RetryAll bool
	Log      *slog.Logger
}

// Hidden replaces a message Fanout.Hide keeps out of a channel.
const Hidden = "Baton has a message that is not shown here. Open Baton to read it."

type delivery struct {
	Named
	id, title, body string
	extra           bool
}

func (d delivery) try() (err error) {
	err = fmt.Errorf("%s: internal error", d.Name)
	safego.Do("notification channel "+d.Name, func() {
		if s, ok := d.Sender.(interface {
			SendID(id, title, body string) error
		}); ok {
			err = s.SendID(d.id, d.title, d.body)
			return
		}
		err = d.Send(d.title, d.body)
	})
	return err
}

// Send succeeds when at least one channel delivered the message; a channel that did not is tried again
// on its own. It fails when none did, and the caller decides about a retry, as with one channel.
func (f Fanout) Send(title, body string) error {
	var all []delivery
	id := rand.Text()
	if f.First.Sender != nil {
		all = append(all, delivery{Named: f.First, id: id, title: title, body: body})
	}
	var extra []Named
	if f.Extra != nil {
		extra = f.Extra()
	}
	if len(extra) > 0 {
		// What is checked is also the text as it leaves: cleaning can join a name that was split.
		if clean := (Telegram{Host: f.Host}).Format(title, body); f.Hide != nil && (f.Hide(title+"\n"+body) || f.Hide(clean)) {
			title, body = "Baton", Hidden
		}
		for _, c := range extra {
			all = append(all, delivery{Named: c, id: id, title: title, body: body, extra: true})
		}
	}
	errs := make([]error, len(all))
	attempt := func(slow bool) (sent bool) {
		var wg sync.WaitGroup
		for i, d := range all {
			if d.slow() == slow {
				wg.Go(func() { errs[i] = d.try() })
			}
		}
		wg.Wait()
		for i, d := range all {
			sent = sent || d.slow() == slow && errs[i] == nil
		}
		return sent
	}
	// The caller may hold a lock: once a quick channel has the message (or the caller will not repeat it anyway),
	// nobody waits for a slow one.
	handed := false
	if (attempt(false) || f.RetryAll) && f.Background {
		for i, d := range all {
			if d.slow() {
				errs[i] = ErrNotSet // not counted here: later reports it itself
				handed = true
				f.later(d)
			}
		}
	} else {
		attempt(true)
	}
	var failed []delivery
	sent := false
	for i, err := range errs {
		switch {
		case err == nil:
			sent = true
		case !errors.Is(err, ErrNotSet):
			if !errors.Is(err, errRefused) {
				failed = append(failed, all[i])
			}
			f.warn("notify: a channel did not deliver", all[i].Name, err)
		}
	}
	if sent || f.RetryAll {
		f.retry(failed)
	}
	if !sent && !handed {
		return errors.Join(errs...)
	}
	return nil
}

// slow reports a channel that says of itself that it may take long (a plugin starts a program for every message).
func (d delivery) slow() bool {
	s, ok := d.Sender.(interface{ Slow() bool })
	return ok && s.Slow()
}

// later delivers after Send has returned, with the same retries.
func (f Fanout) later(d delivery) {
	if slowWaiting.Add(1) > maxSlow {
		slowWaiting.Add(-1)
		f.warn("notify: too many messages wait for slow channels, one dropped", d.Name, nil)
		return
	}
	at := time.Now()
	safego.Go("notification, slow channel", func() {
		defer slowWaiting.Add(-1)
		err := d.try()
		if err == nil || errors.Is(err, ErrNotSet) {
			return
		}
		f.warn("notify: a channel did not deliver", d.Name, err)
		if !errors.Is(err, errRefused) {
			f.again(d, at)
		}
	})
}

// retry repeats the failed deliveries, each on its own.
func (f Fanout) retry(failed []delivery) {
	at := time.Now()
	var wg sync.WaitGroup
	for _, d := range failed {
		if !f.Background {
			wg.Go(func() { f.again(d, at) })
			continue
		}
		if waiting.Add(1) > maxWaiting {
			waiting.Add(-1)
			f.warn("notify: too many messages wait for a retry, one dropped", d.Name, nil)
			continue
		}
		safego.Go("notification retry", func() {
			defer waiting.Add(-1)
			f.again(d, at)
		})
	}
	wg.Wait()
}

// again repeats one delivery until it succeeds or the waits are used up. An extra channel is looked up
// each time: one that was removed gets nothing more, one with a new address gets it there.
func (f Fanout) again(d delivery, at time.Time) {
	body := d.body
	for _, wait := range f.Retry {
		time.Sleep(wait)
		if d.extra {
			now := f.Extra()
			i := slices.IndexFunc(now, func(c Named) bool { return c.Name == d.Name })
			if i < 0 {
				return
			}
			d.Named = now[i]
		}
		if late := time.Since(at); late > time.Minute {
			d.body = fmt.Sprintf("%s\n(delayed %d min)", body, int(late.Minutes()))
		}
		err := d.try()
		if err == nil {
			return
		}
		f.warn("notify: a channel did not deliver again", d.Name, err)
		if errors.Is(err, errRefused) || errors.Is(err, ErrNotSet) {
			return
		}
	}
}

func (f Fanout) warn(msg, channel string, err error) {
	if f.Log != nil {
		f.Log.Warn(msg, "channel", channel, "err", err)
	}
}
