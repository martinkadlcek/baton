// Package plugins connects separate programs to Baton (T-114). Stage 1: MCP servers whose tools agents may
// call. A plugin is a manifest plus where its program comes from; it runs in a systemd slot without a network
// (host.go, slot.go) or is an https address, and nothing it offers reaches an agent before the owner approved
// exactly those tools (approve.go) and allowed the project.
package plugins

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"baton/internal/egress"
)

// ManifestFile is the manifest's name at the top of a plugin's folder.
const ManifestFile = "baton-plugin.toml"

// Limits of a manifest.
const (
	maxManifest    = 64 << 10
	maxDescription = 300
	maxSecrets     = 10
	maxHosts       = 20
	maxArgs        = 40
	maxArg         = 1000
	maxSettings    = 10
	minEvery       = 5 * time.Minute
	maxEvery       = 24 * time.Hour
)

// Manifest is baton-plugin.toml.
type Manifest struct {
	Name        string `toml:"name" json:"name"`
	Version     string `toml:"version" json:"version"`
	Description string `toml:"description" json:"description"`
	// Baton is the oldest Baton it works with, ">=0.4" ("" = any).
	Baton   string   `toml:"baton" json:"baton,omitempty"`
	Secrets []Secret `toml:"secret" json:"secrets,omitempty"`
	Network Network  `toml:"network" json:"network"`
	// Settings are values the owner types in that are not secret, such as the repository to watch.
	Settings []Setting   `toml:"setting" json:"settings,omitempty"`
	MCP      []MCPServer `toml:"mcp" json:"mcp"`
	Channels []Channel   `toml:"channel" json:"channels,omitempty"`
	Triggers []Trigger   `toml:"trigger" json:"triggers,omitempty"`
	// Skills and Routines are text; nothing of them runs.
	Skills   []SkillRef        `toml:"skill" json:"skills,omitempty"`
	Routines []RoutineTemplate `toml:"routine" json:"routines,omitempty"`
}

// Setting is a plain value; the plugin gets it as an environment variable of that name.
type Setting struct {
	Name string `toml:"name" json:"name"`
	Help string `toml:"help" json:"help,omitempty"`
	// PerProject asks for one value for every project the plugin is allowed in (triggers only).
	PerProject bool `toml:"per_project" json:"per_project,omitempty"`
}

// Channel is a program that carries one of Baton's messages somewhere: {"id", "text"} on stdin, exit code 0 = sent.
type Channel struct {
	Command []string `toml:"command" json:"command"`
}

// Trigger is a program that proposes tasks: it runs once for every allowed project and prints one JSON task a line.
type Trigger struct {
	Command []string `toml:"command" json:"command"`
	// Every is how often it runs, "15m" (5 minutes to a day).
	Every string `toml:"every" json:"every"`
}

// Interval is Every as a duration (a validated manifest always has one).
func (t Trigger) Interval() time.Duration {
	d, err := time.ParseDuration(t.Every)
	if err != nil || d < minEvery {
		return maxEvery
	}
	return d
}

// Secret is a key the owner types in; the plugin gets it as an environment variable of that name.
type Secret struct {
	Name string `toml:"name" json:"name"`
	Help string `toml:"help" json:"help,omitempty"`
}

// Network lists the hosts the plugin may reach: "host", "host:port" or "*.suffix".
type Network struct {
	Hosts []string `toml:"hosts" json:"hosts"`
}

// MCPServer is one MCP server: a command that speaks MCP on stdin and stdout, or an https address.
type MCPServer struct {
	Command []string `toml:"command" json:"command,omitempty"`
	URL     string   `toml:"url" json:"url,omitempty"`
	// Headers are sent to URL; a value may hold ${NAME} of a declared secret.
	Headers map[string]string `toml:"headers" json:"headers,omitempty"`
}

var (
	nameRe       = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	secretRe     = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,63}$`)
	versionRe    = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$`)
	headerRe     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,63}$`)
	secretVar    = regexp.MustCompile(`\$\{([^}]*)\}`)
	keyHeaderRe  = regexp.MustCompile(`(?i)auth|key|token|secret|cookie|password`)
	keySettingRe = regexp.MustCompile(`(^|_)(AUTH|KEY|APIKEY|TOKEN|SECRET|PASSWORD|PASS)(_|$)`)
	batonRe      = regexp.MustCompile(`^>=\s*([0-9]+)\.([0-9]+)(?:\.([0-9]+))?$`)
)

// laterParts are parts of the design this Baton does not run yet.
var laterParts = []string{"engine"}

// reservedEnv are names a secret may not take: they steer the program loader, the proxy or the slot itself.
func reservedEnv(n string) bool {
	for _, p := range []string{"LD_", "DYLD_", "BATON_", "NODE_", "PYTHON", "GIT_", "NPM_CONFIG_", "UV_", "SSL_"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return slices.Contains([]string{"PATH", "HOME", "SHELL", "USER", "TMPDIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "BASH_ENV", "ENV", "IFS"}, n)
}

// ParseManifest reads and checks a manifest. A key it does not know is an error: a permission that Baton would
// ignore must not look granted.
func ParseManifest(b []byte) (Manifest, error) {
	var m Manifest
	if len(b) > maxManifest {
		return m, fmt.Errorf("%s is larger than %d KB", ManifestFile, maxManifest>>10)
	}
	if !utf8.Valid(b) {
		return m, fmt.Errorf("%s is not UTF-8", ManifestFile)
	}
	md, err := toml.Decode(string(b), &m)
	if err != nil {
		return Manifest{}, fmt.Errorf("%s: %w", ManifestFile, err)
	}
	if un := md.Undecoded(); len(un) > 0 {
		k := un[0]
		if slices.Contains(laterParts, k[0]) {
			return Manifest{}, fmt.Errorf("%s: [[%s]] is not supported by this version of Baton", ManifestFile, k[0])
		}
		return Manifest{}, fmt.Errorf("%s: unknown key %q", ManifestFile, k.String())
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, fmt.Errorf("%s: %w", ManifestFile, err)
	}
	return m, nil
}

// oneLine reports whether s is one line of printable text (no control or invisible formatting characters, which
// could make the permission screen show something else than what is there).
func oneLine(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	rs := []rune(s)
	for i, r := range rs {
		if !unicode.IsPrint(r) || invisible(r) && !styles(rs, i) {
			return false
		}
	}
	return true
}

// styles reports an emojiStyle that changes how the character before it looks: a symbol, or a keycap such as 1.
func styles(rs []rune, i int) bool {
	if rs[i] != emojiStyle || i == 0 {
		return false
	}
	before := rs[i-1]
	if before < 0x80 {
		return strings.ContainsRune("0123456789#*", before) && i+1 < len(rs) && rs[i+1] == '\u20e3'
	}
	return unicode.IsSymbol(before) || unicode.IsPunct(before) || before == '\u2139' || before == '\u24c2'
}

// emojiStyle asks for the colourful form of the symbol before it; one after a symbol is ordinary text.
const emojiStyle = '\ufe0f'

// invisible are characters unicode calls printable although nothing is drawn: a text can carry a whole hidden
// message in them.
func invisible(r rune) bool {
	return unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) || strings.ContainsRune("\u2800\U0001d159\U00013441\U00013442\U00016fe4", r)
}

// Validate checks a manifest, whether it came from a file or Baton wrote it.
func (m Manifest) Validate() error {
	if len(m.Name) < 2 || len(m.Name) > 31 || !nameRe.MatchString(m.Name) {
		return fmt.Errorf("name %q: want 2 to 31 lower-case letters, digits and single dashes, starting with a letter", m.Name)
	}
	if !versionRe.MatchString(m.Version) {
		return fmt.Errorf("version %q is not a version", m.Version)
	}
	if !oneLine(m.Description) || utf8.RuneCountInString(m.Description) > maxDescription {
		return fmt.Errorf("description: want one line of at most %d characters", maxDescription)
	}
	if m.Baton != "" && !batonRe.MatchString(m.Baton) {
		return fmt.Errorf(`baton %q: want ">=MAJOR.MINOR"`, m.Baton)
	}
	if len(m.Secrets) > maxSecrets {
		return fmt.Errorf("at most %d secrets", maxSecrets)
	}
	seen := map[string]bool{}
	for _, s := range m.Secrets {
		switch {
		case !secretRe.MatchString(s.Name):
			return fmt.Errorf("secret %q: want an environment variable name in capitals", s.Name)
		case reservedEnv(s.Name):
			return fmt.Errorf("secret %q: that name is reserved", s.Name)
		case seen[s.Name]:
			return fmt.Errorf("secret %q is there twice", s.Name)
		case !oneLine(s.Help) || utf8.RuneCountInString(s.Help) > maxDescription:
			return fmt.Errorf("secret %s: help must be one line of at most %d characters", s.Name, maxDescription)
		}
		seen[s.Name] = true
	}
	if len(m.Network.Hosts) > maxHosts {
		return fmt.Errorf("at most %d hosts", maxHosts)
	}
	for _, h := range m.Network.Hosts {
		if err := checkHost(h); err != nil {
			return err
		}
	}
	return m.validateParts(seen)
}

// validateParts checks what the plugin is made of; seen holds the names of its secrets.
func (m Manifest) validateParts(seen map[string]bool) error {
	if len(m.Settings) > maxSettings {
		return fmt.Errorf("at most %d settings", maxSettings)
	}
	names := maps.Clone(seen)
	for _, s := range m.Settings {
		switch {
		case !secretRe.MatchString(s.Name):
			return fmt.Errorf("setting %q: want an environment variable name in capitals", s.Name)
		case reservedEnv(s.Name):
			return fmt.Errorf("setting %q: that name is reserved", s.Name)
		case keySettingRe.MatchString(s.Name):
			return fmt.Errorf("setting %q sounds like a key: declare it as a [[secret]]", s.Name)
		case names[s.Name]:
			return fmt.Errorf("%q is there twice", s.Name)
		case !oneLine(s.Help) || utf8.RuneCountInString(s.Help) > maxDescription:
			return fmt.Errorf("setting %s: help must be one line of at most %d characters", s.Name, maxDescription)
		case s.PerProject && (len(m.Triggers) == 0 || len(m.MCP) > 0 || len(m.Channels) > 0):
			return fmt.Errorf("setting %s: per_project works only in a plugin that is a [[trigger]] and nothing else", s.Name)
		}
		names[s.Name] = true
	}
	switch {
	case len(m.MCP)+len(m.Channels)+len(m.Triggers)+len(m.Skills)+len(m.Routines) == 0:
		return errors.New("want at least one part: [[mcp]], [[channel]], [[trigger]], [[skill]] or [[routine]]")
	case len(m.MCP) > 1 || len(m.Channels) > 1 || len(m.Triggers) > 1:
		return errors.New("want at most one [[mcp]], one [[channel]] and one [[trigger]]")
	case m.Remote() && len(m.Channels)+len(m.Triggers)+len(m.Settings) > 0:
		return errors.New("an [[mcp]] address goes without a channel, a trigger and settings")
	}
	if err := m.checkTexts(); err != nil {
		return err
	}
	for _, c := range m.Channels {
		if err := checkCommand("channel", c.Command); err != nil {
			return err
		}
	}
	for _, t := range m.Triggers {
		if err := checkCommand("trigger", t.Command); err != nil {
			return err
		}
		if d, err := time.ParseDuration(t.Every); err != nil || d < minEvery || d > maxEvery || !oneLine(t.Every) {
			return errors.New(`[[trigger]]: every: want "5m" to "24h"`)
		}
	}
	for _, s := range m.MCP {
		return s.validate(m, seen)
	}
	return nil
}

func checkCommand(part string, cmd []string) error {
	if len(cmd) == 0 {
		return fmt.Errorf("[[%s]]: want a command", part)
	}
	if len(cmd) > maxArgs {
		return fmt.Errorf("[[%s]]: at most %d arguments", part, maxArgs)
	}
	for _, a := range cmd {
		if a == "" || len(a) > maxArg || !oneLine(a) {
			return fmt.Errorf("[[%s]]: a command argument is empty, too long or not one line", part)
		}
	}
	return nil
}

// checkHost accepts what the egress proxy can enforce and refuses a wildcard for a whole public suffix
// ("*.com", "*.co.uk"): a permission nobody can judge.
func checkHost(h string) error {
	r, err := egress.ParseRule(h)
	if err != nil {
		return fmt.Errorf("host %q: %w", h, err)
	}
	if r.Host == "localhost" || strings.HasSuffix(r.Host, ".localhost") || !hostNameRe.MatchString(r.Host) {
		return fmt.Errorf("host %q: want a public host name", h)
	}
	if r.Suffix {
		labels := strings.Split(r.Host, ".")
		if len(labels) < 2 || len(labels) == 2 && len(labels[1]) == 2 && len(labels[0]) <= 3 {
			return fmt.Errorf("host %q covers too much: name the site", h)
		}
	}
	return nil
}

var hostNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

func (s MCPServer) validate(m Manifest, secrets map[string]bool) error {
	switch {
	case len(s.Command) > 0 && s.URL != "":
		return errors.New("[[mcp]]: command or url, not both")
	case len(s.Command) > 0:
		if len(s.Headers) > 0 {
			return errors.New("[[mcp]]: headers go with url")
		}
		return checkCommand("mcp", s.Command)
	case s.URL == "":
		return errors.New("[[mcp]]: want a command or a url")
	}
	host, err := checkURL(s.URL)
	if err != nil {
		return fmt.Errorf("[[mcp]]: %w", err)
	}
	if !slices.Equal(m.Network.Hosts, []string{host}) {
		return fmt.Errorf("[network] hosts must be exactly [%q], the address of the server", host)
	}
	if len(s.Headers) > 10 {
		return errors.New("[[mcp]]: at most 10 headers")
	}
	for k, v := range s.Headers {
		if !headerRe.MatchString(k) || slices.Contains([]string{"host", "content-length", "content-type", "accept", "connection", "transfer-encoding", "mcp-session-id"}, strings.ToLower(k)) {
			return fmt.Errorf("[[mcp]]: header %q is not allowed", k)
		}
		if len(v) > maxArg || !oneLine(v) {
			return fmt.Errorf("[[mcp]]: header %s: want one line", k)
		}
		if keyHeaderRe.MatchString(k) && !secretVar.MatchString(v) {
			return fmt.Errorf("[[mcp]]: header %s holds a key: declare the key and write ${ITS_NAME} here, so that it is stored as a secret", k)
		}
		for _, x := range secretVar.FindAllStringSubmatch(v, -1) {
			if !secrets[x[1]] {
				return fmt.Errorf("[[mcp]]: header %s uses ${%s}, which is not a declared secret", k, x[1])
			}
		}
	}
	return nil
}

// checkURL accepts an https address of a named public host and returns the egress entry for it.
func checkURL(raw string) (host string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || !oneLine(raw) || len(raw) > maxArg {
		return "", errors.New("url: want https://host/path without a user name")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", errors.New("url: want no query: a key belongs into a header, as a declared secret")
	}
	h := strings.ToLower(u.Hostname())
	if net.ParseIP(h) != nil {
		return "", errors.New("url: want a host name, not an address")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return "", errors.New("url: bad port")
		}
		h = net.JoinHostPort(h, p)
	}
	if err := checkHost(h); err != nil {
		return "", err
	}
	return h, nil
}

// Remote reports whether the plugin is an https address (no slot).
func (m Manifest) Remote() bool { return len(m.MCP) == 1 && m.MCP[0].URL != "" }

// SupportedBy reports whether Baton's version (x.y.z, "dev" = newest) is new enough.
func (m Manifest) SupportedBy(version string) bool {
	want := batonRe.FindStringSubmatch(m.Baton)
	have := regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)(?:\.([0-9]+))?`).FindStringSubmatch(version)
	if want == nil || have == nil {
		return true
	}
	for i := 1; i <= 3; i++ {
		w, _ := strconv.Atoi(want[i])
		h, _ := strconv.Atoi(have[i])
		if h != w {
			return h > w
		}
	}
	return true
}
