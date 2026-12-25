package connectors

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"baton/internal/credentials"
	"baton/internal/events"
	"baton/internal/settings"
)

// SecretChange is what setting or removing a secret did: where the value
// is (or was) kept, and what the person must still do (a restart, a drop-in
// refresh) with the exact command; Restart is false when Baton reads the
// new value at once.
type SecretChange struct {
	Connector Status `json:"connector"`
	StoredIn  string `json:"stored_in"`
	Restart   bool   `json:"restart"`
	Note      string `json:"note"`
}

// errSecretless refuses a secret for a kind that keeps none.
func errSecretless(name string, k *kind) error {
	if k.setCmd != "" {
		return fmt.Errorf("%w: %s keeps no secret in Baton; log in with %s", ErrBadConfig, name, k.setCmd)
	}
	return fmt.Errorf("%w: %s has no secret to set", ErrBadConfig, name)
}

// SetSecret stores a connector's secret exactly as `baton connector set`
// does (credentials.SetWhere: the credentials dir on the server, the
// Keychain on a Mac, mode 0600), marks the connector untested and records
// an audit event naming who and where, never the value.
func (r *Registry) SetSecret(name, value, who string) (SecretChange, error) {
	k, ok := resolve(name)
	if !ok {
		return SecretChange{}, fmt.Errorf("%w %q", ErrUnknown, name)
	}
	if k.secret == "" {
		return SecretChange{}, errSecretless(name, k)
	}
	if err := checkSecret(k.name, value); err != nil {
		return SecretChange{}, err
	}
	if r.Creds == nil {
		return SecretChange{}, errors.New("no credential store")
	}
	// A notification channel is where alerts go: warn over the old one first.
	alertMsg := fmt.Sprintf("%s: secret %s was set by %s in the browser. If that was not you, sign out everywhere and rotate it.", name, k.secret, who)
	if isNotifyChannel(k.name) {
		r.alert("Connector secret changed", alertMsg)
	}
	where, err := credentials.SetWhere(r.Creds, k.secret, value)
	if err != nil {
		return SecretChange{}, storeErr(name, k, err, value)
	}
	if !isNotifyChannel(k.name) {
		r.alert("Connector secret changed", alertMsg)
	}
	r.markUntested(name, k, "secret set; press Test to check it")
	if k.name == "telegram" {
		r.telegramChanged(who)
	}
	r.audit(fmt.Sprintf("connector %s: secret %s set by %s (stored in %s)", name, k.secret, who, where))
	return r.change(name, where, false)
}

// RemoveSecret removes a connector's secret (credentials.Remove) and
// records an audit event.
func (r *Registry) RemoveSecret(name, who string) (SecretChange, error) {
	k, ok := resolve(name)
	if !ok {
		return SecretChange{}, fmt.Errorf("%w %q", ErrUnknown, name)
	}
	if k.secret == "" {
		return SecretChange{}, errSecretless(name, k)
	}
	if r.Creds == nil {
		return SecretChange{}, errors.New("no credential store")
	}
	if isNotifyChannel(k.name) {
		r.alert("Connector secret removed", fmt.Sprintf("%s: secret %s is being removed by %s in the browser; alerts through it stop now.", name, k.secret, who))
	}
	where, err := credentials.Remove(r.Creds, k.secret)
	if err != nil {
		return SecretChange{}, storeErr(name, k, err, "")
	}
	if !isNotifyChannel(k.name) {
		r.alert("Connector secret removed", fmt.Sprintf("%s: secret %s was removed by %s in the browser.", name, k.secret, who))
	}
	r.markUntested(name, k, "secret removed")
	if k.name == "telegram" {
		r.telegramChanged(who)
	}
	r.audit(fmt.Sprintf("connector %s: secret %s removed by %s (%s)", name, k.secret, who, where))
	return r.change(name, where, true)
}

// telegramChanged takes back what the owner allowed the old chat, user or bot: "Reviews from Telegram" goes off
// and is turned on again with a fresh passkey check.
func (r *Registry) telegramChanged(who string) {
	if !settings.Bool(r.DB, settings.KeyTelegramReviews, false) {
		return
	}
	if err := settings.Set(r.DB, settings.KeyTelegramReviews, "false"); err != nil {
		r.alert("Reviews from Telegram", "The Telegram chat, user or bot changed, but reviews from Telegram could not be turned off: turn them off on the Telegram card.")
		return
	}
	r.audit("reviews from Telegram turned off because the chat, user or bot was changed by " + who)
}

func (r *Registry) alert(title, body string) {
	if r.Alert != nil {
		r.Alert(title, body)
	}
}

func (r *Registry) change(name, where string, removed bool) (SecretChange, error) {
	s, err := r.Get(name)
	if err != nil {
		return SecretChange{}, err
	}
	note := "Baton uses the new value at once; no restart needed."
	if removed {
		note = "Removed. Baton stops using it at once; no restart needed."
	}
	return SecretChange{Connector: s, StoredIn: where, Note: note}, nil
}

// storeErr explains a failed write without the value: a read-only
// credentials dir means the unit predates web secrets.
func storeErr(name string, k *kind, err error, value string) error {
	msg := scrub(err.Error(), value)
	if errors.Is(err, syscall.EROFS) || errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("the service cannot write its credentials directory (%s). Deploy the current baton.service "+
			"(ReadWritePaths includes /etc/baton/credentials, see deploy/README.md, Updating), or set it on the server with: %s",
			msg, setCommand(name, k))
	}
	return errors.New(msg)
}

// markUntested resets the stored status, so an old "ok" does not vouch
// for a new or removed secret.
func (r *Registry) markUntested(name string, k *kind, detail string) {
	_, err := r.DB.Exec(`INSERT INTO connectors(name, kind, config, status, checked_at, detail) VALUES(?, ?, '{}', ?, NULL, ?)
		ON CONFLICT(name) DO UPDATE SET status = excluded.status, checked_at = NULL, detail = excluded.detail`,
		name, k.name, StatusUnset, detail)
	if err != nil {
		r.logf("connectors: reset status", "name", name, "err", err)
	}
}

func (r *Registry) audit(text string) {
	if err := events.Record(r.DB, "connector", "", text); err != nil {
		r.logf("connectors: audit event", "err", err)
	}
}

// Chat is a Telegram chat that wrote to the bot.
type Chat struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
	// UserID is the Telegram user who sent the word: Baton later obeys only this user in the chat
	// (in a private chat it equals ID).
	UserID string `json:"user_id,omitempty"`
	// Sender names that user (first and last name, @username) so the person can tell the senders of
	// one group apart: each distinct sender of the word is listed, none is picked silently.
	Sender string `json:"sender,omitempty"`
}

// tgWordTTL is how long a chat-discovery word stays valid.
const tgWordTTL = 15 * time.Minute

// tgWord is the current one-time word for Telegram chat discovery. Anyone
// can message a bot, so discovery lists only chats that sent this word,
// which only the owner's browser session has seen.
type tgWord struct {
	mu      sync.Mutex
	word    string
	expires time.Time
}

// TelegramWord issues a new one-time word for chat discovery (replacing
// any earlier one) and returns it with its expiry.
func (r *Registry) TelegramWord() (string, time.Time, error) {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}
	w := "baton-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
	t := r.tgState()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.word, t.expires = w, r.now().Add(tgWordTTL)
	return w, t.expires, nil
}

// tgInit guards the lazy creation of Registry.tg.
var tgInit sync.Mutex

// tgState returns the shared word state.
func (r *Registry) tgState() *tgWord {
	tgInit.Lock()
	defer tgInit.Unlock()
	if r.tg == nil {
		r.tg = &tgWord{}
	}
	return r.tg
}

// activeTelegramWord returns the current word, or "" when none is valid.
func (r *Registry) activeTelegramWord() string {
	t := r.tgState()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.word == "" || !r.now().Before(t.expires) {
		return ""
	}
	return t.word
}

// useTelegramWord ends w after a match, so it cannot match again.
func (r *Registry) useTelegramWord(w string) {
	t := r.tgState()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.word == w {
		t.word = ""
	}
}

// TelegramChats lists the chats that sent the bot the current one-time word
// (Bot API getUpdates), so the person can pick their chat ID instead of
// looking it up; a match uses the word up. It needs the stored bot token
// and a word from TelegramWord; the token never appears in an error.
func (r *Registry) TelegramChats(ctx context.Context) ([]Chat, error) {
	if r.Creds == nil {
		return nil, errors.New("no credential store")
	}
	tok, err := r.Creds.Get("telegram-token")
	if err != nil {
		return nil, fmt.Errorf("%w: paste the bot token first", ErrBadConfig)
	}
	word := r.activeTelegramWord()
	if word == "" {
		return nil, fmt.Errorf("%w: no valid word: press Find my chat ID to get a new one", ErrBadConfig)
	}
	base := r.TelegramBase
	if base == "" {
		base = "https://api.telegram.org"
	}
	var res struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Result      []struct {
			Message       *tgMessage `json:"message"`
			EditedMessage *tgMessage `json:"edited_message"`
			ChannelPost   *tgMessage `json:"channel_post"`
		} `json:"result"`
	}
	if _, err := r.getJSON(ctx, base+"/bot"+tok+"/getUpdates?limit=100&timeout=0&allowed_updates="+tgDiscoveryUpdates, nil, &res); err != nil {
		return nil, fmt.Errorf("telegram getUpdates failed: %s", scrub(err.Error(), tok))
	}
	if !res.OK {
		return nil, fmt.Errorf("telegram refused: %s", scrub(res.Description, tok))
	}
	type who struct{ chat, user int64 }
	seen := map[who]bool{}
	out := []Chat{}
	for i := len(res.Result) - 1; i >= 0; i-- { // newest first
		u := res.Result[i]
		for _, m := range []*tgMessage{u.Message, u.EditedMessage, u.ChannelPost} {
			if m == nil || m.Chat.ID == 0 || !hasWord(m.Text, word) {
				continue
			}
			var from int64
			if m.From != nil && !m.From.IsBot {
				from = m.From.ID
			}
			if seen[who{m.Chat.ID, from}] {
				continue
			}
			seen[who{m.Chat.ID, from}] = true
			title := m.Chat.Title
			if title == "" {
				title = strings.TrimSpace(m.Chat.FirstName + " " + m.Chat.LastName)
			}
			if m.Chat.Username != "" {
				title = strings.TrimSpace(title + " @" + m.Chat.Username)
			}
			c := Chat{ID: strconv.FormatInt(m.Chat.ID, 10), Type: m.Chat.Type, Title: clip(title, 80)}
			if from != 0 {
				c.UserID = strconv.FormatInt(from, 10)
				c.Sender = clip(senderName(m), 60)
			}
			out = append(out, c)
		}
	}
	if len(out) > 0 {
		r.useTelegramWord(word)
	}
	return out, nil
}

// hasWord reports whether text contains word as a whole word, any case.
func hasWord(text, word string) bool {
	for _, f := range strings.FieldsFunc(strings.ToLower(text), func(c rune) bool {
		return c != '-' && (c < 'a' || c > 'z') && (c < '0' || c > '9')
	}) {
		if f == word {
			return true
		}
	}
	return false
}

// tgDiscoveryUpdates is the update kinds chat discovery reads (URL-encoded JSON). It names them itself
// so a channel post is seen whatever the long-poll loop last asked for.
const tgDiscoveryUpdates = `%5B%22message%22%2C%22edited_message%22%2C%22channel_post%22%5D`

// senderName is "First Last @username" of the message's sender.
func senderName(m *tgMessage) string {
	if m.From == nil {
		return ""
	}
	n := strings.TrimSpace(m.From.FirstName + " " + m.From.LastName)
	if m.From.Username != "" {
		n = strings.TrimSpace(n + " @" + m.From.Username)
	}
	return n
}

type tgMessage struct {
	Text string `json:"text"`
	From *struct {
		ID        int64  `json:"id"`
		IsBot     bool   `json:"is_bot"`
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		Username  string `json:"username"`
	} `json:"from"`
	Chat struct {
		ID        int64  `json:"id"`
		Type      string `json:"type"`
		Title     string `json:"title"`
		Username  string `json:"username"`
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
	} `json:"chat"`
}

// SSHKey is Baton's own SSH key for Forgejo.
type SSHKey struct {
	PublicKey string `json:"public_key"`
	Path      string `json:"path"`
	Created   bool   `json:"created"`
}

// ForgejoSSHKey returns Baton's SSH public key (~/.ssh/id_ed25519.pub),
// generating the key pair first (ssh-keygen, no passphrase, mode 0600)
// when there is none. The private key never leaves the server.
func (r *Registry) ForgejoSSHKey(ctx context.Context, who string) (SSHKey, error) {
	dir := filepath.Join(r.home(), ".ssh")
	priv := filepath.Join(dir, "id_ed25519")
	out := SSHKey{Path: priv + ".pub"}
	if _, err := os.Stat(priv); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return out, fmt.Errorf("ssh dir: %w", err)
		}
		host, _ := os.Hostname()
		if b, err := r.exec()(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "baton@"+host, "-f", priv); err != nil {
			return out, fmt.Errorf("ssh-keygen failed: %s", firstLine(err, b))
		}
		out.Created = true
		r.audit(fmt.Sprintf("connector forgejo: SSH key %s generated by %s", priv, who))
	} else if err != nil {
		return out, fmt.Errorf("ssh key: %w", err)
	}
	pub, err := os.ReadFile(priv + ".pub")
	if err != nil {
		return out, fmt.Errorf("ssh public key: %w", err)
	}
	out.PublicKey = strings.TrimSpace(string(pub))
	return out, nil
}

// HostKey is one port's SSH host key as ssh-keyscan saw it.
type HostKey struct {
	Port        int    `json:"port"`
	Type        string `json:"type,omitempty"`
	Bits        int    `json:"bits,omitempty"`
	Fingerprint string `json:"fingerprint"`
	Matches     bool   `json:"matches"`
	Error       string `json:"error,omitempty"`
	line        string
}

// forgejoSSHPorts are the ports Forgejo's SSH may listen on: the host's own
// sshd answers on the other one.
var forgejoSSHPorts = []int{22, 2222}

// minRSABits is the smallest RSA host key Baton pins. Forgejo's built-in SSH
// server offers only RSA (4096 bits by default), so RSA must be accepted, but
// not the short keys ssh itself has deprecated.
const minRSABits = 3072

// hostKeyRank orders the accepted key types: lower wins when a port offers
// several and none has the fingerprint the user pasted. ssh-dss is not here
// on purpose: it is never accepted.
var hostKeyRank = map[string]int{
	"ssh-ed25519":         0,
	"ecdsa-sha2-nistp256": 1,
	"ecdsa-sha2-nistp384": 1,
	"ecdsa-sha2-nistp521": 1,
	"ssh-rsa":             2,
}

// ScanHostKeys reads the host keys (ed25519, ecdsa, rsa of at least 3072
// bits) on each candidate port and marks the one whose fingerprint is want
// (pasted from Forgejo's admin page). When a port offers several keys, the
// one with fingerprint want is shown; without a match the best type is shown
// (ed25519, then ecdsa, then rsa). The key shown is exactly the key a pin
// writes.
func (r *Registry) ScanHostKeys(ctx context.Context, host, want string) ([]HostKey, error) {
	if !validHost(host) {
		return nil, fmt.Errorf("%w: %q is not a host name", ErrBadConfig, host)
	}
	want = normFP(want)
	out := make([]HostKey, 0, len(forgejoSSHPorts))
	for _, p := range forgejoSSHPorts {
		hk := HostKey{Port: p}
		b, err := r.exec()(ctx, "ssh-keyscan", "-T", "8", "-p", strconv.Itoa(p), "-t", "ed25519,ecdsa,rsa", host)
		if err != nil && len(b) == 0 {
			hk.Error = "no answer: " + firstLine(err, nil)
			out = append(out, hk)
			continue
		}
		var weak string // why a weak key was skipped
		weakMatch := false
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 3 || strings.HasPrefix(line, "#") {
				continue
			}
			rank, ok := hostKeyRank[f[1]]
			if !ok {
				continue
			}
			nbits, err := keyBits(f[1], f[2])
			if err != nil {
				continue
			}
			fp, err := fingerprint(f[2])
			if err != nil {
				continue
			}
			if f[1] == "ssh-rsa" && nbits < minRSABits {
				// The key the user pasted a fingerprint of is the weak one: say
				// so, instead of showing another key as "no match". A later weak
				// key does not overwrite that message.
				switch {
				case want != "" && fp == want:
					weakMatch = true
					weak = fmt.Sprintf("the key with that fingerprint is too weak (rsa %d bits, at least %d needed); Baton will not pin it", nbits, minRSABits)
				case !weakMatch:
					weak = fmt.Sprintf("only a weak host key (rsa %d bits, at least %d needed)", nbits, minRSABits)
				}
				continue
			}
			cand := HostKey{Port: p, Type: f[1], Bits: nbits, Fingerprint: fp, Matches: want != "" && fp == want, line: strings.Join(f[:3], " ")}
			if hk.Fingerprint == "" || better(cand, hk, rank) {
				hk = cand
			}
		}
		if weakMatch && !hk.Matches {
			hk = HostKey{Port: p, Error: weak}
		}
		if hk.Fingerprint == "" && hk.Error == "" {
			hk.Error = weak
			if hk.Error == "" {
				hk.Error = "no usable host key (ed25519, ecdsa or rsa of at least 3072 bits)"
			}
		}
		out = append(out, hk)
	}
	return out, nil
}

// better reports whether cand (of rank) should replace cur: a fingerprint
// match always wins, then the lower-ranked type.
func better(cand, cur HostKey, rank int) bool {
	if cand.Matches != cur.Matches {
		return cand.Matches
	}
	return rank < hostKeyRank[cur.Type]
}

// keyBits returns the strength worth checking: the modulus size of an RSA
// key (0 for other types), and an error when the base64 blob is not a key of
// the type the line claims.
func keyBits(typ, b64 string) (int, error) {
	blob, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return 0, err
	}
	name, rest, ok := sshString(blob)
	if !ok || string(name) != typ {
		return 0, errors.New("key blob does not match its type")
	}
	if typ != "ssh-rsa" {
		return 0, nil
	}
	if _, rest, ok = sshString(rest); !ok { // public exponent
		return 0, errors.New("truncated rsa key")
	}
	n, _, ok := sshString(rest) // modulus
	if !ok {
		return 0, errors.New("truncated rsa key")
	}
	n = bytes.TrimLeft(n, "\x00")
	if len(n) == 0 {
		return 0, errors.New("empty rsa modulus")
	}
	return (len(n)-1)*8 + bits.Len8(n[0]), nil
}

// sshString reads one length-prefixed string of the SSH wire format.
func sshString(b []byte) (s, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(b)
	if uint64(n) > uint64(len(b)-4) {
		return nil, nil, false
	}
	return b[4 : 4+n], b[4+n:], true
}

// PinHostKey scans again, and only when port's key has fingerprint want
// adds that one key to ~/.ssh/known_hosts (replacing other keys of that
// host and port), and sets ssh_host_fp and, when unset, ssh_url.
func (r *Registry) PinHostKey(ctx context.Context, host string, port int, want, who string) (Status, error) {
	keys, err := r.ScanHostKeys(ctx, host, want)
	if err != nil {
		return Status{}, err
	}
	var hit *HostKey
	for i := range keys {
		if keys[i].Port == port {
			hit = &keys[i]
		}
	}
	if hit == nil || !hit.Matches {
		return Status{}, fmt.Errorf("%w: port %d of %s does not have fingerprint %s; scan again and pick the port that matches", ErrBadConfig, port, host, normFP(want))
	}
	name := host
	if port != 22 {
		name = "[" + host + "]:" + strconv.Itoa(port)
	}
	f := strings.Fields(hit.line)
	if err := r.writeKnownHost(name, f[1]+" "+f[2]); err != nil {
		return Status{}, err
	}
	rw, err := r.load("forgejo")
	if err != nil {
		return Status{}, err
	}
	cfg := map[string]string{"ssh_host_fp": hit.Fingerprint}
	eff := r.effective("forgejo", rw.cfg)
	if cur := eff["ssh_url"]; cur == "" {
		owner := eff["owner"]
		if owner == "" {
			owner = "baton"
		}
		cfg["ssh_url"] = fmt.Sprintf("ssh://git@%s:%d/%s/ssh-check.git", host, port, owner)
	} else if u, err := url.Parse(cur); err == nil && u.Scheme == "ssh" && u.Hostname() == host && u.Port() != strconv.Itoa(port) {
		// Same host on the other port: git follows the key that was just pinned.
		u.Host = host + ":" + strconv.Itoa(port)
		cfg["ssh_url"] = u.String()
	}
	if err := r.Configure("forgejo", cfg); err != nil {
		return Status{}, err
	}
	r.audit(fmt.Sprintf("connector forgejo: host key %s of %s pinned by %s", hit.Fingerprint, name, who))
	return r.Get("forgejo")
}

// writeKnownHost replaces the entries for name in ~/.ssh/known_hosts with
// one key line, atomically (0600).
func (r *Registry) writeKnownHost(name, key string) error {
	dir := filepath.Join(r.home(), ".ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("known_hosts: %w", err)
	}
	p := filepath.Join(dir, "known_hosts")
	old, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("known_hosts: %w", err)
	}
	var keep []string
	for _, line := range strings.Split(string(old), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if hostsField(f[0], name) {
			continue
		}
		keep = append(keep, line)
	}
	keep = append(keep, name+" "+key)
	tmp, err := os.CreateTemp(dir, ".known_hosts-")
	if err != nil {
		return fmt.Errorf("known_hosts: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(strings.Join(keep, "\n") + "\n"); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("known_hosts: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("known_hosts: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("known_hosts: %w", err)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return fmt.Errorf("known_hosts: %w", err)
	}
	return nil
}

// hostsField reports whether a known_hosts host field names name: plain
// (comma separated) or hashed (HashKnownHosts, "|1|salt|hash" with hash =
// HMAC-SHA1(salt, name), as `ssh-keygen -R` matches it). Marker lines
// (@revoked, @cert-authority) start with "@" and never match, so they stay.
func hostsField(field, name string) bool {
	for _, h := range strings.Split(field, ",") {
		if h == name || hashedHostIs(h, name) {
			return true
		}
	}
	return false
}

// hashedHostIs reports whether a hashed known_hosts entry is name.
func hashedHostIs(entry, name string) bool {
	rest, ok := strings.CutPrefix(entry, "|1|")
	if !ok {
		return false
	}
	saltB64, hashB64, ok := strings.Cut(rest, "|")
	if !ok {
		return false
	}
	salt, err1 := base64.StdEncoding.DecodeString(saltB64)
	want, err2 := base64.StdEncoding.DecodeString(hashB64)
	if err1 != nil || err2 != nil {
		return false
	}
	m := hmac.New(sha1.New, salt)
	m.Write([]byte(name))
	return hmac.Equal(m.Sum(nil), want)
}

// fingerprint is OpenSSH's SHA256 fingerprint of a base64 public key blob.
func fingerprint(b64 string) (string, error) {
	blob, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), nil
}

// normFP accepts a fingerprint with or without the SHA256: prefix and
// with trailing padding.
func normFP(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if f := strings.Fields(s); len(f) > 1 {
		for _, x := range f {
			if strings.HasPrefix(x, "SHA256:") {
				s = x
			}
		}
	}
	s = strings.TrimRight(strings.TrimPrefix(s, "SHA256:"), "=")
	return "SHA256:" + s
}

// validHost accepts a DNS name or an IP address.
func validHost(h string) bool {
	if net.ParseIP(h) != nil {
		return true
	}
	if h == "" || len(h) > 253 || strings.HasPrefix(h, "-") {
		return false
	}
	for _, c := range h {
		ok := c == '.' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !ok {
			return false
		}
	}
	return true
}

// ForgejoHost is the host of the forgejo connector's url (where SSH is
// expected too), or "".
func (r *Registry) ForgejoHost() string {
	rw, err := r.load("forgejo")
	if err != nil {
		return ""
	}
	cfg := r.effective("forgejo", rw.cfg)
	if u := cfg["ssh_url"]; u != "" {
		if n, err := knownHostsName(u); err == nil {
			n = strings.TrimPrefix(n, "[")
			if i := strings.Index(n, "]"); i >= 0 {
				n = n[:i]
			}
			return n
		}
	}
	b, err := baseURL(cfg["url"])
	if err != nil {
		return ""
	}
	b = strings.TrimPrefix(strings.TrimPrefix(b, "https://"), "http://")
	if i := strings.IndexAny(b, ":/"); i >= 0 {
		b = b[:i]
	}
	return b
}
