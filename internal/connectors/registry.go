// Package connectors keeps the state of Baton's external connections (Claude,
// Codex, Forgejo, Tailscale, Syncthing, the brain, Telegram, Cloudflare
// Access, the Mac satellite): non-secret settings in SQLite, secrets in a
// credentials.Store, and a Test per kind. A secret never reaches SQLite, a
// Detail string, argv or the API.
package connectors

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/state"
)

// Status values.
const (
	StatusOK      = "ok"
	StatusFailing = "failing"
	StatusUnset   = "unset"
)

// Errors the API maps to 404 and 400.
var (
	ErrUnknown   = errors.New("unknown connector")
	ErrBadConfig = errors.New("bad connector config")
)

// Exec runs a command and returns its combined output.
type Exec func(ctx context.Context, name string, args ...string) ([]byte, error)

type envKey struct{}

// WithEnv returns a context whose KEY=VALUE pairs DefaultExec adds to the
// child's environment. It is how a secret reaches a command without argv.
func WithEnv(ctx context.Context, kv ...string) context.Context {
	return context.WithValue(ctx, envKey{}, append(EnvFrom(ctx), kv...))
}

// EnvFrom returns the pairs set with WithEnv.
func EnvFrom(ctx context.Context) []string {
	kv, _ := ctx.Value(envKey{}).([]string)
	return append([]string(nil), kv...)
}

// DefaultExec runs the command with the process environment plus WithEnv pairs.
func DefaultExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), EnvFrom(ctx)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.Bytes(), err
}

// Status is one connector as the API shows it.
type Status struct {
	Name       string            `json:"name"`
	Kind       string            `json:"kind"`
	Config     map[string]string `json:"config"`
	SecretSet  bool              `json:"secret_set"`
	Status     string            `json:"status"`
	CheckedAt  *time.Time        `json:"checked_at"`
	Detail     string            `json:"detail"`
	SetCommand string            `json:"set_command"`
	// SecretInput is true when the card offers a write-only paste field.
	SecretInput bool `json:"secret_input"`
	// ConfigKeys are the settings the card may edit (not secrets);
	// Pinned are those the config file decides.
	ConfigKeys []string `json:"config_keys"`
	Pinned     []string `json:"pinned"`
	Guide      *Guide   `json:"guide"`
}

// Registry reads and writes connector state and runs the tests.
type Registry struct {
	DB    *state.DB
	Creds credentials.Store
	// Exec runs external commands; nil = DefaultExec.
	Exec Exec
	// HTTP is used for every request; nil = a client with a 15 s timeout.
	HTTP *http.Client
	Now  func() time.Time
	// Defaults seed the config of a connector that has none stored (see
	// DefaultsFromConfig). Stored values win, except configPinned ones.
	Defaults map[string]map[string]string
	// Home is the home directory (Codex's auth.json); "" = config.Home().
	Home string
	Log  *slog.Logger
	// Identity names the person behind an API write (the owner's verified
	// browser identity). nil or false refuses every write: fail closed.
	Identity func(*http.Request) (who string, ok bool)
	// Passkey reports that the request's browser session signed in with a
	// passkey. Connector writes need it (a phished TOTP or recovery code
	// must not be enough to redirect backups or alerts); nil refuses them.
	Passkey func(*http.Request) bool
	// Alert, when set, tells the owner about every secret change (Telegram in
	// the server role). Best effort: a failed alert does not undo the change.
	Alert func(title, body string)
	// TelegramBase overrides the Bot API base URL (tests); "" = the real one.
	TelegramBase string
	// Plugins are the notification channels of plugins; nil = none.
	Plugins *PluginChannels
	// NoOwnLogins is set in the server role: runs there never use an
	// engine's own Google or Antigravity login (keys only), so those
	// connectors report not logged in.
	NoOwnLogins bool
	// NoAccess is passkey mode (server.identity = "passkey", T-54): Cloudflare Access is not used, so its
	// connector is not listed.
	NoAccess bool
	// AgyBin is Antigravity's binary ("" = agy).
	AgyBin string

	// tg is the one-time word Telegram chat discovery matches on (a
	// pointer, so a copy of the Registry shares it); made on first use.
	tg *tgWord
}

// DefaultsFromConfig maps the server config onto connector settings.
func DefaultsFromConfig(c config.Config) map[string]map[string]string {
	d := map[string]map[string]string{
		"cloudflare-access": {"team_domain": c.Server.AccessTeamDomain(), "audience": c.Server.AccessAud, "allowed_email": c.Server.AllowedEmail},
		"forgejo":           {"url": c.Server.ForgejoURL, "owner": c.Server.ForgejoOwner},
		"telegram":          {"chat_id": c.Server.TelegramChat},
		"brain":             {"vault_path": c.VaultPath},
	}
	if c.Role == config.RoleServer && c.DataDir != "" {
		d["backup"] = map[string]string{"dir": filepath.Join(c.DataDir, "backups")}
	}
	for k, m := range d {
		for key, v := range m {
			if v == "" {
				delete(m, key)
			}
		}
		if len(m) == 0 {
			delete(d, k)
		}
	}
	return d
}

func (r *Registry) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Registry) exec() Exec {
	if r.Exec != nil {
		return r.Exec
	}
	return DefaultExec
}

func (r *Registry) http() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (r *Registry) home() string {
	if r.Home != "" {
		return r.Home
	}
	return config.Home()
}

func (r *Registry) logf(msg string, args ...any) {
	if r.Log != nil {
		r.Log.Warn(msg, args...)
		return
	}
	slog.Warn(msg, args...)
}

// kind describes one connector kind.
type kind struct {
	name string
	// keys are the allowed non-secret config keys.
	keys []string
	// required are the config keys Test needs.
	required []string
	// secret is the credential name ("" = none); needSecret makes Test
	// report unset while it is missing.
	secret     string
	needSecret bool
	setCmd     string
	timeout    time.Duration
	test       func(r *Registry, ctx context.Context, in *testInput) (bool, string)
	// login kinds have no secret in Baton: present says whether the
	// engine's own login exists, and Test reports unset without one.
	login   bool
	present func(r *Registry) bool
}

// testInput is what a kind's test gets.
type testInput struct {
	name   string
	cfg    map[string]string
	secret string
}

// Kinds lists the connector kinds in display order.
var Kinds = []string{
	"cloudflare-access", "claude", "codex", "forgejo", "tailscale", "syncthing", "brain", "telegram",
	"discord", "slack", "mattermost", "ntfy", "gotify", "matrix", "webhook", "backup", "satellite",
}

var kinds = map[string]*kind{
	"cloudflare-access": {name: "cloudflare-access", keys: []string{"team_domain", "audience", "allowed_email"},
		required: []string{"team_domain", "audience", "allowed_email"}, test: testCloudflare},
	"claude": {name: "claude", keys: []string{"default_model", "budget_usd"}, secret: "claude-token", needSecret: true,
		timeout: 3 * time.Minute, test: testClaude},
	"codex": {name: "codex", setCmd: "codex login --device-auth", timeout: 3 * time.Minute, test: testCodex},
	"forgejo": {name: "forgejo", keys: []string{"url", "owner", "ssh_url", "ssh_host_fp"}, required: []string{"url"},
		secret: "forgejo-token", needSecret: true, timeout: time.Minute, test: testForgejo},
	"tailscale": {name: "tailscale", keys: []string{"tailnet", "hostname"}, secret: "tailscale-authkey", test: testTailscale},
	"syncthing": {name: "syncthing", keys: []string{"url", "folder_id", "device_id", "vault_path"}, required: []string{"folder_id"},
		secret: "syncthing-key", needSecret: true, test: testSyncthing},
	"brain":     {name: "brain", keys: []string{"vault_path", "repo_path"}, required: []string{"vault_path"}, test: testBrain},
	"telegram":  {name: "telegram", keys: []string{"chat_id", "user_id"}, required: []string{"chat_id"}, secret: "telegram-token", needSecret: true, test: testTelegram},
	"satellite": {name: "satellite", keys: []string{"device"}, test: testSatellite},
	"backup": {name: "backup", keys: []string{"dir"}, required: []string{"dir"}, secret: "backup-age-recipient", needSecret: true,
		test: testBackup},
}

var deviceRe = regexp.MustCompile(`^[a-z0-9-]+$`)

// resolve finds the kind of a connector name: a kind name, or satellite:<device>.
func resolve(name string) (*kind, bool) {
	if k, ok := kinds[name]; ok {
		return k, true
	}
	if dev, ok := strings.CutPrefix(name, "satellite:"); ok && deviceRe.MatchString(dev) {
		return kinds["satellite"], true
	}
	return nil, false
}

// secretLike matches config keys that look like they hold a secret.
var secretLike = regexp.MustCompile(`(?i)token|secret|key|password`)

// SecretLikeKey reports whether a config key is named like a secret.
func SecretLikeKey(k string) bool { return secretLike.MatchString(k) }

type row struct {
	cfg       map[string]string
	status    string
	checkedAt *time.Time
	detail    string
}

func (r *Registry) load(name string) (row, error) {
	out := row{cfg: map[string]string{}, status: StatusUnset}
	var cfg, status, detail sql.NullString
	var at sql.NullInt64
	err := r.DB.QueryRow(`SELECT config, status, checked_at, detail FROM connectors WHERE name = ?`, name).Scan(&cfg, &status, &at, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("connector %s: %w", name, err)
	}
	if cfg.Valid && cfg.String != "" {
		if err := json.Unmarshal([]byte(cfg.String), &out.cfg); err != nil || out.cfg == nil {
			out.cfg = map[string]string{}
		}
	}
	if status.Valid && status.String != "" {
		out.status = status.String
	}
	if at.Valid {
		t := time.Unix(at.Int64, 0).UTC()
		out.checkedAt = &t
	}
	out.detail = detail.String
	return out, nil
}

func (r *Registry) effective(name string, stored map[string]string) map[string]string {
	cfg := map[string]string{}
	k, _ := resolve(name)
	kn := ""
	if k != nil {
		kn = k.name
	}
	for key, v := range r.Defaults[name] {
		cfg[key] = v
	}
	if name != kn {
		for key, v := range r.Defaults[kn] {
			if _, ok := cfg[key]; !ok {
				cfg[key] = v
			}
		}
	}
	for key, v := range stored {
		if r.pinned(kn, key) {
			continue
		}
		cfg[key] = v
	}
	if kn == "satellite" && cfg["device"] == "" {
		if dev, ok := strings.CutPrefix(name, "satellite:"); ok {
			cfg["device"] = dev
		}
	}
	return cfg
}

// configPinned are settings the config file decides when it sets them: a
// secret is sent to them, so the web cannot redirect it (kind -> key ->
// config key, for the error message).
var configPinned = map[string]map[string]string{"forgejo": {"url": "server.forgejo_url"}}

// pinned reports whether key of kind kn is set by the config file.
func (r *Registry) pinned(kn, key string) bool {
	_, ok := configPinned[kn][key]
	return ok && r.Defaults[kn][key] != ""
}

func (r *Registry) secretSet(k *kind) bool {
	if k.name == "codex" {
		_, err := os.Stat(filepath.Join(r.home(), ".codex", "auth.json"))
		return err == nil
	}
	if k.present != nil {
		return k.present(r)
	}
	return k.secret != "" && r.Creds != nil && r.Creds.Has(k.secret)
}

func setCommand(name string, k *kind) string {
	if k.setCmd != "" {
		return k.setCmd
	}
	if k.secret == "" {
		return ""
	}
	return "baton connector set " + name
}

// Names returns every connector name: the kinds, then stored satellite:<device> ones.
func (r *Registry) names() []string {
	var names []string
	for _, k := range Kinds {
		if r.NoAccess && k == "cloudflare-access" {
			continue
		}
		names = append(names, k)
	}
	rows, err := r.DB.Query(`SELECT name FROM connectors WHERE name LIKE 'satellite:%' ORDER BY name`)
	if err != nil {
		r.logf("connectors: list satellites", "err", err)
		return names
	}
	defer func() { _ = rows.Close() }()
	var extra []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			if _, ok := resolve(n); ok {
				extra = append(extra, n)
			}
		}
	}
	sort.Strings(extra)
	return append(names, extra...)
}

// Get returns one connector's status.
func (r *Registry) Get(name string) (Status, error) {
	k, ok := resolve(name)
	if !ok {
		return Status{}, fmt.Errorf("%w %q", ErrUnknown, name)
	}
	rw, err := r.load(name)
	if err != nil {
		return Status{}, err
	}
	cfg := r.effective(name, rw.cfg)
	return Status{
		Name: name, Kind: k.name, Config: cfg, SecretSet: r.secretSet(k),
		Status: rw.status, CheckedAt: rw.checkedAt, Detail: rw.detail, SetCommand: setCommand(name, k),
		SecretInput: k.secret != "", ConfigKeys: append([]string{}, k.keys...), Pinned: r.pinnedKeys(k),
		Guide: guideFor(k, cfg),
	}, nil
}

// pinnedKeys lists the keys of k the config file sets (see configPinned).
func (r *Registry) pinnedKeys(k *kind) []string {
	out := []string{}
	for _, key := range k.keys {
		if r.pinned(k.name, key) {
			out = append(out, key)
		}
	}
	return out
}

// List returns every connector's status. A connector whose row cannot be
// read is shown failing with the reason.
func (r *Registry) List() []Status {
	var out []Status
	for _, n := range r.names() {
		s, err := r.Get(n)
		if err != nil {
			k, _ := resolve(n)
			s = Status{Name: n, Kind: k.name, Config: map[string]string{}, Status: StatusFailing, Detail: err.Error(), SetCommand: setCommand(n, k),
				SecretInput: k.secret != "", ConfigKeys: append([]string{}, k.keys...), Pinned: []string{}, Guide: guideFor(k, nil)}
		}
		out = append(out, s)
	}
	return out
}

const maxValueRunes = 512

// checkConfigure refuses settings Configure would not store.
func (r *Registry) checkConfigure(name string, cfg map[string]string) error {
	k, ok := resolve(name)
	if !ok {
		return fmt.Errorf("%w %q", ErrUnknown, name)
	}
	allowed := map[string]bool{}
	for _, key := range k.keys {
		allowed[key] = true
	}
	for key, v := range cfg {
		if SecretLikeKey(key) {
			return fmt.Errorf("%w: key %q looks like a secret; set secrets with `baton connector set %s`", ErrBadConfig, key, name)
		}
		if !allowed[key] {
			return fmt.Errorf("%w: %s has no setting %q (known: %s)", ErrBadConfig, k.name, key, strings.Join(k.keys, ", "))
		}
		if len([]rune(v)) > maxValueRunes || strings.ContainsFunc(v, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
			return fmt.Errorf("%w: value of %q is too long or has control characters", ErrBadConfig, key)
		}
		if k.name == "gotify" && key == "server" {
			// Gotify's own examples put the token into the address; settings are shown and audited as they are.
			if u, err := url.Parse(strings.TrimSpace(v)); err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return fmt.Errorf("%w: server is only the address (https://...), without a token, name or password", ErrBadConfig)
			}
		}
		if r.pinned(k.name, key) {
			return fmt.Errorf("%w: %s of %s is set by %s in config.toml; change it there", ErrBadConfig, key, k.name, configPinned[k.name][key])
		}
	}
	return nil
}

// Configure merges cfg into the connector's stored settings: an empty value
// removes the key. Keys named like a secret (token|secret|key|password,
// any case) and keys the kind does not define are refused: secrets go in
// through `baton connector set`.
func (r *Registry) Configure(name string, cfg map[string]string) error {
	if err := r.checkConfigure(name, cfg); err != nil {
		return err
	}
	k, _ := resolve(name)
	rw, err := r.load(name)
	if err != nil {
		return err
	}
	for key, v := range cfg {
		if v = strings.TrimSpace(v); v == "" {
			delete(rw.cfg, key)
		} else {
			rw.cfg[key] = v
		}
	}
	b, err := json.Marshal(rw.cfg)
	if err != nil {
		return err
	}
	_, err = r.DB.Exec(`INSERT INTO connectors(name, kind, config, status, checked_at, detail) VALUES(?, ?, ?, ?, NULL, '')
		ON CONFLICT(name) DO UPDATE SET kind = excluded.kind, config = excluded.config`, name, k.name, string(b), StatusUnset)
	if err != nil {
		return fmt.Errorf("connector %s: %w", name, err)
	}
	return nil
}

const maxDetailRunes = 300

// scrub removes every occurrence of the secret and flattens s to one line of
// at most 300 characters.
func scrub(s string, secrets ...string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "***")
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxDetailRunes {
		s = string(r[:maxDetailRunes-1]) + "…"
	}
	return s
}

// Test checks the connector, stores the status, the time and a detail line
// (which never holds the secret) and returns the new status.
func (r *Registry) Test(ctx context.Context, name string) Status {
	k, ok := resolve(name)
	if !ok {
		return Status{Name: name, Config: map[string]string{}, Status: StatusFailing, Detail: ErrUnknown.Error()}
	}
	rw, err := r.load(name)
	if err != nil {
		return Status{Name: name, Kind: k.name, Config: map[string]string{}, Status: StatusFailing, Detail: scrub(err.Error())}
	}
	in := &testInput{name: name, cfg: r.effective(name, rw.cfg)}
	if k.secret != "" && r.Creds != nil {
		if v, err := r.Creds.Get(k.secret); err == nil {
			in.secret = v
		}
	}
	status, detail := r.run(ctx, k, in)
	detail = scrub(detail, in.secret)
	at := r.now()
	if b, err := json.Marshal(rw.cfg); err == nil {
		_, err = r.DB.Exec(`INSERT INTO connectors(name, kind, config, status, checked_at, detail) VALUES(?, ?, ?, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET kind = excluded.kind, status = excluded.status, checked_at = excluded.checked_at, detail = excluded.detail`,
			name, k.name, string(b), status, at.Unix(), detail)
		if err != nil {
			r.logf("connectors: store status", "name", name, "err", err)
		}
	}
	s, err := r.Get(name)
	if err != nil {
		return Status{Name: name, Kind: k.name, Config: in.cfg, Status: status, Detail: detail}
	}
	s.Status, s.Detail = status, detail
	t := at.UTC().Truncate(time.Second)
	s.CheckedAt = &t
	return s
}

func (r *Registry) run(ctx context.Context, k *kind, in *testInput) (status, detail string) {
	if k.name == "codex" {
		if !r.secretSet(k) {
			return StatusUnset, "not logged in: run codex login --device-auth"
		}
	}
	if k.login && !r.secretSet(k) {
		return StatusUnset, "not logged in: run " + k.setCmd
	}
	var missing []string
	for _, key := range k.required {
		if in.cfg[key] == "" {
			missing = append(missing, key)
		}
	}
	if k.needSecret && in.secret == "" {
		missing = append(missing, "secret ("+setCommand(in.name, k)+")")
	}
	if len(missing) > 0 {
		return StatusUnset, "not configured: missing " + strings.Join(missing, ", ")
	}
	t := k.timeout
	if t == 0 {
		t = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	ok, d := k.test(r, ctx, in)
	if ok {
		return StatusOK, d
	}
	return StatusFailing, d
}

// SecretFor returns the credential name that `baton connector set <name>`
// writes, or an error that says what to do instead when the connector has no
// stored secret.
func SecretFor(name string) (string, error) {
	k, ok := resolve(name)
	if !ok {
		return "", fmt.Errorf("%w %q", ErrUnknown, name)
	}
	if k.secret == "" {
		if k.setCmd != "" {
			return "", fmt.Errorf("%s keeps no secret in Baton: run %s", name, k.setCmd)
		}
		return "", fmt.Errorf("%s has no secret to set", name)
	}
	return k.secret, nil
}
