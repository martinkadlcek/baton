package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDefaultRoots(t *testing.T) {
	t.Setenv("HOME", "/h")
	c := Default()
	if len(c.Roots) != 1 || c.Roots[0].Profile != "private" || c.Roots[0].Path != "/h/code" {
		t.Fatalf("roots = %+v", c.Roots)
	}
	if c.WorkProfile() != "work" || c.Owner() != "owner" || c.Dispatch.TimeZone != "" {
		t.Fatalf("work %q owner %q zone %q", c.WorkProfile(), c.Owner(), c.Dispatch.TimeZone)
	}
	if c.BrainLockDir != "/h/.cache/baton/brain-locks" || c.VaultPath != "/h/Documents/Brain" || c.Vault() != "Brain" {
		t.Fatalf("lock %q vault %q name %q", c.BrainLockDir, c.VaultPath, c.Vault())
	}
	if c.Port != 7420 || c.Models.Retro != "opus" || c.Models.Explorer != "haiku" || c.RetroBranch != "main" {
		t.Fatalf("defaults wrong: %+v", c)
	}
}

func TestLoadOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	p := filepath.Join(dir, "c.toml")
	if err := os.WriteFile(p, []byte("port = 7500\nretro_branch = \"stage1\"\nexcludes = [\"scratch\"]\n[models]\nreviewer = \"opus\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != 7500 || c.Models.Reviewer != "opus" || c.Models.Explorer != "haiku" || c.RetroBranch != "stage1" {
		t.Fatalf("override wrong: %+v", c)
	}
	if !slices.Contains(c.Excludes, "scratch") || !slices.Contains(c.Excludes, "node_modules") {
		t.Fatalf("excludes not merged: %v", c.Excludes)
	}
}

func TestLoadMissingFile(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "nope.toml"))
	if err != nil || c.Port != 7420 {
		t.Fatalf("got %+v %v", c, err)
	}
}

func TestLoadBadToml(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	_ = os.WriteFile(p, []byte("port = = 1"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestExpand(t *testing.T) {
	t.Setenv("HOME", "/h")
	for in, want := range map[string]string{"~": "/h", "~/x": "/h/x", "/a": "/a"} {
		if got := Expand(in); got != want {
			t.Errorf("Expand(%q) = %q", in, got)
		}
	}
}

func TestDispatchDefaults(t *testing.T) {
	t.Setenv("HOME", "/h")
	d := Default().Dispatch
	if !d.Enabled || d.DailyUSD != 50 || d.Concurrency != 2 || d.PerProject != 1 ||
		d.CodexRunsPerDay != 6 || d.MaxUnreviewed != 3 || !d.Notify || d.MonthlyUSD != 300 || d.ProjectDailyUSD != 20 ||
		d.Breaker.ProjectFailures != 3 || d.Breaker.InfraFailures != 3 || d.Breaker.RetryMinMin != 5 || d.Breaker.RetryMaxMin != 15 {
		t.Fatalf("dispatch defaults: %+v", d)
	}
	for size, want := range map[string]float64{"s": 3, "m": 8, "l": 15} {
		if d.CapUSD[size] != want {
			t.Errorf("cap %s = %v, want %v", size, d.CapUSD[size], want)
		}
	}
	for size, want := range map[string]int{"s": 20, "m": 45, "l": 90} {
		if d.TimeoutMin[size] != want {
			t.Errorf("timeout %s = %v, want %v", size, d.TimeoutMin[size], want)
		}
	}
	m := Default().Models
	if m.DispatchSmall != "claude-sonnet-5-5" || m.DispatchLarge != "claude-opus-5-5" {
		t.Fatalf("dispatch models: %+v", m)
	}
}

func TestDispatchOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	p := filepath.Join(dir, "c.toml")
	body := "[dispatch]\nenabled = false\ndaily_usd = 50\nconcurrency = 3\nnotify = false\ncap_usd = {s = 2}\ntimeout_min = {l = 120}\n[models]\ndispatch_small = \"haiku\"\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	d := c.Dispatch
	if d.Enabled || d.Notify || d.DailyUSD != 50 || d.Concurrency != 3 || d.PerProject != 1 || d.CodexRunsPerDay != 6 || d.MaxUnreviewed != 3 {
		t.Fatalf("dispatch override: %+v", d)
	}
	if d.CapUSD["s"] != 2 || d.CapUSD["m"] != 8 || d.CapUSD["l"] != 15 {
		t.Fatalf("cap_usd merge: %v", d.CapUSD)
	}
	if d.TimeoutMin["l"] != 120 || d.TimeoutMin["s"] != 20 || d.TimeoutMin["m"] != 45 {
		t.Fatalf("timeout_min merge: %v", d.TimeoutMin)
	}
	if c.Models.DispatchSmall != "haiku" || c.Models.DispatchLarge != "claude-opus-5-5" {
		t.Fatalf("models: %+v", c.Models)
	}
	// Defaults are not shared between Default() calls.
	if Default().Dispatch.CapUSD["s"] != 3 {
		t.Fatal("default cap map mutated")
	}
}

func TestConfigRoleDefaultsAndValidate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	write := func(body string) string {
		p := filepath.Join(dir, "c.toml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	c, err := Load(write(""))
	if err != nil {
		t.Fatal(err)
	}
	if c.Role != RoleLocal || c.Server.ReposDir != "/srv/baton/repos" || c.Server.WorktreesDir != "/srv/baton/worktrees" ||
		c.Server.ForgejoOwner != "baton" || c.Server.CredentialsDir != "/etc/baton/credentials" {
		t.Fatalf("defaults wrong: role=%q server=%+v", c.Role, c.Server)
	}
	if c.Server.AgentHome != "/srv/agent" || c.Server.RunnerSocket != "/run/baton-runner.sock" || c.Server.BatonUser != "baton" {
		t.Fatalf("runner defaults wrong: %+v", c.Server)
	}
	o, err := Load(write("[server]\nagent_home = \"/srv/a\"\nrunner_socket = \"/run/r.sock\"\nbaton_user = \"b\"\n"))
	if err != nil || o.Server.AgentHome != "/srv/a" || o.Server.RunnerSocket != "/run/r.sock" || o.Server.BatonUser != "b" {
		t.Fatalf("runner overrides: %+v %v", o.Server, err)
	}
	if err := Validate(c); err != nil {
		t.Fatalf("local default must validate: %v", err)
	}
	full := "[git]\nname = \"Baton\"\nemail = \"baton@example.invalid\"\n[server]\npublic_host = \"baton.example.com\"\naccess_team = \"team\"\naccess_aud = \"aud\"\nallowed_email = \"m@example.com\"\nforgejo_url = \"https://git.example.com\"\naccess_service_client_id = \"abc.access\"\n"
	passkey := "[git]\nname = \"Baton\"\nemail = \"baton@example.invalid\"\n[server]\nidentity = \"passkey\"\npublic_host = \"baton.example.com\"\nallowed_email = \"m@example.com\"\nforgejo_url = \"https://git.example.com\"\n"
	cases := []struct {
		name, body, wantErr string
	}{
		{"server complete", "role = \"server\"\n" + full, ""},
		{"server without git identity", "role = \"server\"\n" + strings.Replace(full, "[git]\nname = \"Baton\"\nemail = \"baton@example.invalid\"\n", "", 1), "git.name, git.email"},
		{"server without git email", "role = \"server\"\n" + strings.Replace(full, "email = \"baton@example.invalid\"\n", "", 1), "git.email"},
		{"server with an unfilled git placeholder", "role = \"server\"\n" + strings.Replace(full, "baton@example.invalid", "@GIT_EMAIL@", 1), "git.email"},
		{"server without aud", "role = \"server\"\n" + strings.Replace(full, "access_aud = \"aud\"\n", "", 1), "server.access_aud"},
		{"server without host", "role = \"server\"\n[server]\naccess_team = \"t\"\naccess_aud = \"a\"\nallowed_email = \"e\"\nforgejo_url = \"u\"\n", "server.public_host"},
		{"server without forgejo", "role = \"server\"\n" + strings.Replace(full, "forgejo_url = \"https://git.example.com\"\n", "", 1), "server.forgejo_url"},
		// No Cloudflare service token yet: the server starts, the satellite link is off.
		{"server without service client id", "role = \"server\"\n" + strings.Replace(full, "access_service_client_id = \"abc.access\"\n", "", 1), ""},
		{"server with non-ASCII email", "role = \"server\"\n" + strings.Replace(full, "m@example.com", "mé@example.com", 1), "ASCII"},
		{"satellite complete", "role = \"satellite\"\n[satellite]\nserver_url = \"https://baton.example.com\"\ndevice = \"mac\"\n", ""},
		{"satellite without url", "role = \"satellite\"\n[satellite]\ndevice = \"mac\"\n", "satellite.server_url"},
		{"satellite without device", "role = \"satellite\"\n[satellite]\nserver_url = \"https://b.example.com\"\n", "satellite.device"},
		{"satellite over http", "role = \"satellite\"\n[satellite]\nserver_url = \"http://baton.example.com\"\ndevice = \"mac\"\n", "https"},
		{"satellite over http to a lookalike host", "role = \"satellite\"\n[satellite]\nserver_url = \"http://127.0.0.1.evil.example\"\ndevice = \"mac\"\n", "https"},
		{"satellite without scheme", "role = \"satellite\"\n[satellite]\nserver_url = \"baton.example.com\"\ndevice = \"mac\"\n", "https"},
		{"satellite over http to loopback", "role = \"satellite\"\n[satellite]\nserver_url = \"http://127.0.0.1:7420\"\ndevice = \"mac\"\n", ""},
		{"satellite over http to localhost", "role = \"satellite\"\n[satellite]\nserver_url = \"http://localhost:7420\"\ndevice = \"mac\"\n", ""},
		{"satellite over http to ::1", "role = \"satellite\"\n[satellite]\nserver_url = \"http://[::1]:7420\"\ndevice = \"mac\"\n", ""},
		{"satellite headless", "role = \"satellite\"\n[satellite]\nserver_url = \"https://baton.example.com\"\ndevice = \"mac\"\nheadless = true\n", ""},
		{"headless in the local role", "[satellite]\nheadless = true\n", "satellite.headless"},
		{"headless in the server role", "role = \"server\"\n" + full + "[satellite]\nheadless = true\n", "satellite.headless"},
		{"unknown role", "role = \"cloud\"\n", "role"},
		{"adopt owners", "role = \"server\"\n" + full + "forgejo_adopt_owners = [\"home\", \"labs\"]\n", ""},
		{"adopt owner with a slash", "role = \"server\"\n" + full + "forgejo_adopt_owners = [\"home/x\"]\n", "not a Forgejo owner name"},
		{"adopt owner that is a flag", "role = \"server\"\n" + full + "forgejo_adopt_owners = [\"-x\"]\n", "not a Forgejo owner name"},
		{"adopt owner twice", "role = \"server\"\n" + full + "forgejo_adopt_owners = [\"home\", \"HOME\"]\n", "listed twice"},
		{"adopt owner is the create owner", "role = \"server\"\n" + full + "forgejo_adopt_owners = [\"Baton\"]\n", "forgejo_owner"},
		// T-54: identity without Cloudflare Access.
		{"access explicit", "role = \"server\"\n" + strings.Replace(full, "[server]\n", "[server]\nidentity = \"access\"\n", 1), ""},
		{"passkey complete", "role = \"server\"\n" + passkey, ""},
		{"passkey with trusted proxy", "role = \"server\"\n" + passkey + "trusted_proxy = \"127.0.0.1\"\n", ""},
		{"passkey, identity in capitals", "role = \"server\"\n" + strings.Replace(passkey, "\"passkey\"", "\"Passkey\"", 1), ""},
		{"server with no identity at all", "role = \"server\"\n" + strings.Replace(passkey, "identity = \"passkey\"\n", "", 1), "server.identity"},
		{"unknown identity", "role = \"server\"\n" + strings.Replace(passkey, "\"passkey\"", "\"oidc\"", 1), "server.identity"},
		{"passkey mixed with access", "role = \"server\"\n" + passkey + "access_team = \"team\"\n", "access_team"},
		{"passkey mixed with a service token", "role = \"server\"\n" + passkey + "access_service_client_id = \"abc.access\"\n", "access_service_client_id"},
		{"passkey without owner", "role = \"server\"\n" + strings.Replace(passkey, "allowed_email = \"m@example.com\"\n", "", 1), "server.allowed_email"},
		{"passkey without host", "role = \"server\"\n" + strings.Replace(passkey, "public_host = \"baton.example.com\"\n", "", 1), "server.public_host"},
		{"passkey on an IP", "role = \"server\"\n" + strings.Replace(passkey, "baton.example.com", "203.0.113.7", 1), "public_host"},
		{"passkey with a port", "role = \"server\"\n" + strings.Replace(passkey, "baton.example.com", "baton.example.com:8443", 1), "public_host"},
		{"passkey with a scheme", "role = \"server\"\n" + strings.Replace(passkey, "baton.example.com", "https://baton.example.com", 1), "public_host"},
		{"passkey with a path", "role = \"server\"\n" + strings.Replace(passkey, "baton.example.com", "baton.example.com/x", 1), "public_host"},
		{"trusted proxy is no IP", "role = \"server\"\n" + passkey + "trusted_proxy = \"proxy.local\"\n", "server.trusted_proxy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(write(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			err = Validate(c)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want mention of %s", err, tc.wantErr)
			}
		})
	}
}

func TestHeadless(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	p := filepath.Join(dir, "c.toml")
	cases := []struct {
		name, body string
		want       bool
	}{
		{"default off", "role = \"satellite\"\n", false},
		{"satellite on", "role = \"satellite\"\n[satellite]\nheadless = true\n", true},
		{"satellite off", "role = \"satellite\"\n[satellite]\nheadless = false\n", false},
		{"local role never headless", "[satellite]\nheadless = true\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if c.Headless() != tc.want {
				t.Fatalf("Headless() = %v, want %v", c.Headless(), tc.want)
			}
		})
	}
}

func TestAccessTeamForms(t *testing.T) {
	cases := []struct{ in, name, domain string }{
		{"myteam", "myteam", "myteam.cloudflareaccess.com"},
		{"myteam.cloudflareaccess.com", "myteam", "myteam.cloudflareaccess.com"},
		{"https://myteam.cloudflareaccess.com/", "myteam", "myteam.cloudflareaccess.com"},
		{" MyTeam.CloudflareAccess.com ", "myteam", "myteam.cloudflareaccess.com"},
		{"", "", ""},
	}
	for _, tc := range cases {
		s := ServerCfg{AccessTeam: tc.in}
		if got := s.AccessTeamName(); got != tc.name {
			t.Errorf("AccessTeamName(%q) = %q, want %q", tc.in, got, tc.name)
		}
		if got := s.AccessTeamDomain(); got != tc.domain {
			t.Errorf("AccessTeamDomain(%q) = %q, want %q", tc.in, got, tc.domain)
		}
	}
}

func TestCheckHTTPS(t *testing.T) {
	for _, tc := range []struct {
		url string
		ok  bool
	}{
		{"https://git.example.com", true},
		{"https://git.example.com:3000/x", true},
		{"http://127.0.0.1:3000", true},
		{"http://127.9.9.9", true},
		{"http://localhost", true},
		{"http://[::1]:80", true},
		{"http://git.example.com", false},
		{"http://localhost.evil.example", false},
		{"http://10.0.0.1", false},
		{"ftp://git.example.com", false},
		{"//git.example.com", false},
		{"https://", false},
		{"https://user:pw@git.example.com", false},
		{"", false},
	} {
		if err := CheckHTTPS(tc.url); (err == nil) != tc.ok {
			t.Errorf("CheckHTTPS(%q) = %v, want ok %v", tc.url, err, tc.ok)
		}
	}
}

func TestLoadEngines(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tests := []struct {
		name, body string
		want       Engines
	}{
		{name: "defaults", body: "", want: Engines{Bins: map[string]string{}, AntigravityPTY: true, AntigravityIdleMin: 10, AntigravityHardMin: 60}},
		{name: "overrides", body: "[engines]\nbins = {OpenCode = \"~/.opencode/bin/opencode\", gemini = \" \"}\nantigravity_pty = false\nantigravity_hard_min = 20\n",
			want: Engines{Bins: map[string]string{"opencode": filepath.Join(Home(), ".opencode/bin/opencode")}, AntigravityPTY: false,
				AntigravityIdleMin: 10, AntigravityHardMin: 20}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(p, []byte(tt.body), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(c.Engines, tt.want) {
				t.Fatalf("got %+v, want %+v", c.Engines, tt.want)
			}
		})
	}
}

func TestRetentionAndHealthConfig(t *testing.T) {
	c := Default()
	if c.Retention.EventDays != 90 || c.Retention.AgentFileDays != 30 || c.Health.DiskPercent != 85 || c.Health.BackupMaxAgeHours != 36 {
		t.Fatalf("defaults = %+v %+v", c.Retention, c.Health)
	}
	if got := c.Health.BackupPath("/srv/baton"); got != "/srv/baton/backups" {
		t.Fatalf("backup path = %q", got)
	}
	tests := []struct {
		name, toml string
		check      func(Config) bool
		wantErr    bool
	}{
		{"zero keeps everything", "[retention]\nevent_days = 0\nagent_file_days = 0\n", func(c Config) bool { return c.Retention.EventDays == 0 && c.Retention.AgentFileDays == 0 }, false},
		{"overrides", "[retention]\nevent_days = 7\n[health]\ndisk_percent = 70\nbackup_max_age_hours = 0\nbackup_dir = \"/x\"\n",
			func(c Config) bool {
				return c.Retention.EventDays == 7 && c.Retention.AgentFileDays == 30 && c.Health.DiskPercent == 70 && c.Health.BackupMaxAgeHours == 0 && c.Health.BackupPath("/d") == "/x"
			}, false},
		{"unset keys keep defaults", "port = 7421\n", func(c Config) bool { return c.Retention.EventDays == 90 && c.Health.DiskPercent == 85 }, false},
		{"negative retention", "[retention]\nevent_days = -1\n", nil, true},
		{"disk percent out of range", "[health]\ndisk_percent = 101\n", nil, true},
		{"disk percent zero", "[health]\ndisk_percent = 0\n", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if verr := Validate(c); (verr != nil) != tc.wantErr {
				t.Fatalf("Validate = %v, want error %v", verr, tc.wantErr)
			}
			if tc.check != nil && !tc.check(c) {
				t.Fatalf("config = %+v %+v", c.Retention, c.Health)
			}
		})
	}
}

func TestGitConfig(t *testing.T) {
	if c := Default(); !reflect.DeepEqual(c.Git, GitCfg{}) {
		t.Fatalf("default git = %+v, want empty", c.Git)
	}
	tests := []struct {
		name, toml string
		want       GitCfg
		wantErr    bool
	}{
		{"unset", "port = 7421\n", GitCfg{}, false},
		{"both", "[git]\nname = \" Baton \"\nemail = \"baton@example.invalid\"\n", GitCfg{Name: "Baton", Email: "baton@example.invalid"}, false},
		{"name only", "[git]\nname = \"Baton\"\n", GitCfg{Name: "Baton", Email: ""}, true},
		{"email only", "[git]\nemail = \"baton@example.invalid\"\n", GitCfg{Name: "", Email: "baton@example.invalid"}, true},
		{"email without a host", "[git]\nname = \"B\"\nemail = \"baton\"\n", GitCfg{Name: "B", Email: "baton"}, true},
		{"email with angle brackets", "[git]\nname = \"B\"\nemail = \"<b@x.invalid>\"\n", GitCfg{Name: "B", Email: "<b@x.invalid>"}, true},
		{"unfilled placeholder email", "[git]\nname = \"B\"\nemail = \"@GIT_EMAIL@\"\n", GitCfg{Name: "B", Email: "@GIT_EMAIL@"}, true},
		{"unfilled placeholder name", "[git]\nname = \"@GIT_NAME@\"\nemail = \"b@x.invalid\"\n", GitCfg{Name: "@GIT_NAME@", Email: "b@x.invalid"}, true},
		{"name with a newline", "[git]\nname = \"B\\nC\"\nemail = \"b@x.invalid\"\n", GitCfg{Name: "B\nC", Email: "b@x.invalid"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(c.Git, tc.want) {
				t.Fatalf("git = %+v, want %+v", c.Git, tc.want)
			}
			if verr := Validate(c); (verr != nil) != tc.wantErr {
				t.Fatalf("Validate = %v, want error %v", verr, tc.wantErr)
			}
		})
	}
}

func TestOrchestratorConfig(t *testing.T) {
	d := Default().Orchestrator
	if d.Model != "sonnet" || d.PerMessageUSD != 0.20 || d.DailyUSD != 5.00 {
		t.Fatalf("defaults = %+v", d)
	}
	tests := []struct {
		name, toml string
		want       Orchestrator
		wantErr    bool
	}{
		{"unset keeps defaults", "port = 7421\n", d, false},
		{"overrides", "[orchestrator]\nmodel = \"claude-sonnet-5-5\"\nper_message_usd = 0.5\ndaily_usd = 10\n", Orchestrator{"claude-sonnet-5-5", 0.5, 10, 1, "sonnet"}, false},
		{"model with context suffix", "[orchestrator]\nmodel = \"sonnet[1m]\"\n", Orchestrator{"sonnet[1m]", 0.20, 5, 1, "sonnet"}, false},
		{"partial keeps the rest", "[orchestrator]\ndaily_usd = 1\n", Orchestrator{"sonnet", 0.20, 1, 1, "sonnet"}, false},
		{"model with a space", "[orchestrator]\nmodel = \"sonnet --dangerously\"\n", d, true},
		{"model that looks like a flag", "[orchestrator]\nmodel = \"--help\"\n", d, true},
		{"zero per message", "[orchestrator]\nper_message_usd = 0\n", d, true},
		{"per message under a cent", "[orchestrator]\nper_message_usd = 0.004\ndaily_usd = 1\n", d, true},
		{"per message one cent", "[orchestrator]\nper_message_usd = 0.01\ndaily_usd = 1\n", Orchestrator{"sonnet", 0.01, 1, 1, "sonnet"}, false},
		{"per message too high", "[orchestrator]\nper_message_usd = 6\n", d, true},
		{"daily under per message", "[orchestrator]\nper_message_usd = 1\ndaily_usd = 0.5\n", d, true},
		{"daily absurd", "[orchestrator]\ndaily_usd = 1000\n", d, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if verr := Validate(c); (verr != nil) != tc.wantErr {
				t.Fatalf("Validate = %v, want error %v", verr, tc.wantErr)
			}
			if !tc.wantErr && c.Orchestrator != tc.want {
				t.Fatalf("orchestrator = %+v, want %+v", c.Orchestrator, tc.want)
			}
		})
	}
}

func TestTelegramConfig(t *testing.T) {
	if got := Default().Telegram.Model; got != "sonnet" {
		t.Fatalf("default telegram model = %q, want sonnet", got)
	}
	tests := []struct {
		name, toml, want string
		wantErr          bool
	}{
		{"unset keeps sonnet", "port = 7421\n", "sonnet", false},
		{"override", "[telegram]\nmodel = \"claude-haiku-4-5\"\n", "claude-haiku-4-5", false},
		{"alias with suffix", "[telegram]\nmodel = \"haiku[1m]\"\n", "haiku[1m]", false},
		{"model with a space", "[telegram]\nmodel = \"haiku --dangerously\"\n", "", true},
		{"model that looks like a flag", "[telegram]\nmodel = \"--help\"\n", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if verr := Validate(c); (verr != nil) != tc.wantErr {
				t.Fatalf("Validate = %v, want error %v", verr, tc.wantErr)
			}
			if !tc.wantErr && c.Telegram.Model != tc.want {
				t.Fatalf("model = %q, want %q", c.Telegram.Model, tc.want)
			}
		})
	}
}

// T-55: the limits of runs, the host check, retention of the big tables, the deep health
// checks and the Mac's watchdog all have defaults, can be changed, and are validated.
func TestOpsHardeningConfig(t *testing.T) {
	c := Default()
	if c.Server.RunMemoryMB != 3072 || c.Server.RunPidsMax != 2048 || c.Dispatch.MinFreeDiskPercent != 10 || c.Dispatch.MinMemAvailableMB != 1536 ||
		c.Retention.UsageRollupDays != 30 || c.Retention.GateRunDays != 90 || c.Retention.OutboxMax != 50000 || c.Retention.SessionDays != 90 || c.Health.RestoreDrillMaxAgeDays != 10 ||
		c.Health.DispatcherStaleMin != 10 || c.Health.RunOverdueMin != 30 || c.Health.SyncLagMin != 30 || c.Satellite.WatchdogMin != 10 {
		t.Fatalf("defaults: %+v %+v %+v %+v %+v", c.Server, c.Dispatch, c.Retention, c.Health, c.Satellite)
	}
	tests := []struct {
		name, toml string
		check      func(Config) bool
		wantErr    bool
	}{
		{"overrides", "[server]\nrun_memory_mb = 2048\nrun_pids_max = 512\n[dispatch]\nmin_free_disk_percent = 15\nmin_mem_available_mb = 0\n" +
			"[retention]\nusage_rollup_days = 7\ngate_run_days = 30\nsession_days = 45\noutbox_max = 100\n[health]\nrestore_drill_max_age_days = 3\ndispatcher_stale_min = 5\nrun_overdue_min = 0\nsync_lag_min = 60\n" +
			"[satellite]\nwatchdog_min = 5\nwatchdog_telegram_chat = \" 123 \"\n",
			func(c Config) bool {
				return c.Server.RunMemoryMB == 2048 && c.Server.RunPidsMax == 512 && c.Dispatch.MinFreeDiskPercent == 15 && c.Dispatch.MinMemAvailableMB == 0 &&
					c.Retention.UsageRollupDays == 7 && c.Retention.GateRunDays == 30 && c.Retention.OutboxMax == 100 && c.Retention.SessionDays == 45 && c.Health.RestoreDrillMaxAgeDays == 3 &&
					c.Health.DispatcherStaleMin == 5 && c.Health.RunOverdueMin == 0 && c.Health.SyncLagMin == 60 &&
					c.Satellite.WatchdogMin == 5 && c.Satellite.WatchdogTelegramChat == "123"
			}, false},
		{"limits off", "[server]\nrun_memory_mb = 0\nrun_pids_max = 0\n[satellite]\nwatchdog_min = 0\n",
			func(c Config) bool {
				return c.Server.RunMemoryMB == 0 && c.Server.RunPidsMax == 0 && c.Satellite.WatchdogMin == 0
			}, false},
		{"memory too small to run anything", "[server]\nrun_memory_mb = 100\n", nil, true},
		{"negative memory", "[server]\nrun_memory_mb = -1\n", nil, true},
		{"pids too few", "[server]\nrun_pids_max = 4\n", nil, true},
		{"disk share out of range", "[dispatch]\nmin_free_disk_percent = 95\n", nil, true},
		{"negative min memory", "[dispatch]\nmin_mem_available_mb = -5\n", nil, true},
		{"negative rollup", "[retention]\nusage_rollup_days = -1\n", nil, true},
		{"negative session retention", "[retention]\nsession_days = -1\n", nil, true},
		{"negative drill age", "[health]\nrestore_drill_max_age_days = -1\n", nil, true},
		{"negative outbox cap", "[retention]\noutbox_max = -1\n", nil, true},
		{"negative health limit", "[health]\nsync_lag_min = -1\n", nil, true},
		{"backup pruning is off by default", "", func(c Config) bool { return c.Backup.PruneWeeks == 0 }, false},
		{"backup pruning set", "[backup]\nprune_weeks = 4\n", func(c Config) bool { return c.Backup.PruneWeeks == 4 }, false},
		{"backup pruning of one week", "[backup]\nprune_weeks = 1\n", nil, true},
		{"negative backup pruning", "[backup]\nprune_weeks = -2\n", nil, true},
		{"watchdog of one minute", "[satellite]\nwatchdog_min = 1\n", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if verr := Validate(c); (verr != nil) != tc.wantErr {
				t.Fatalf("Validate = %v, want error %v", verr, tc.wantErr)
			}
			if tc.check != nil && !tc.check(c) {
				t.Fatalf("config = %+v %+v %+v %+v %+v", c.Server, c.Dispatch, c.Retention, c.Health, c.Satellite)
			}
		})
	}
}

func TestBreakerEgressAndBudgetConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	write := func(body string) Config {
		t.Helper()
		p := filepath.Join(dir, "c.toml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := write("[dispatch]\nmonthly_usd = 120\nproject_daily_usd = 0\n[dispatch.breaker]\ninfra_failures = 5\nretry_max = 0\n[egress]\nenabled = false\nallow = [\"a.example\", \"*.b.example\", \"c.example:2222\"]\n")
	if c.Dispatch.MonthlyUSD != 120 || c.Dispatch.ProjectDailyUSD != 0 || c.Dispatch.Breaker.InfraFailures != 5 ||
		c.Dispatch.Breaker.RetryMax != 0 || c.Dispatch.Breaker.ProjectFailures != 3 {
		t.Fatalf("dispatch = %+v", c.Dispatch)
	}
	if c.EgressOn() || len(c.Egress.Allow) != 3 || c.Egress.ListenAddr() != DefaultEgressListen {
		t.Fatalf("egress = %+v on=%v", c.Egress, c.EgressOn())
	}
	if !c.Dispatch.AdaptiveCaps || c.Dispatch.ReviewCapUSD != 1 || c.Dispatch.FixRuns != 1 || c.Dispatch.ReviewFixRuns != 1 {
		t.Fatalf("T-70/T-71 defaults: adaptive caps on, review cap $1, one fix run; got %+v", c.Dispatch)
	}
	if c := write("[dispatch]\nadaptive_caps = false\nreview_cap_usd = 0.5\nfix_runs = 0\nreview_fix_runs = 0\n"); c.Dispatch.ReviewFixRuns != 0 || c.Dispatch.AdaptiveCaps || c.Dispatch.ReviewCapUSD != 0.5 || c.Dispatch.FixRuns != 0 {
		t.Fatalf("adaptive_caps, review_cap_usd and fix_runs are read from the file: %+v", c.Dispatch)
	}
	if !c.Dispatch.Lessons {
		t.Fatal("lessons after every run (T-78) are on by default")
	}
	if c := write("[dispatch]\nlessons = false\n"); c.Dispatch.Lessons {
		t.Fatal("lessons = false is read from the file")
	}
	server := func(extra string) Config {
		return write("role = \"server\"\n[server]\npublic_host=\"h\"\naccess_team=\"t\"\naccess_aud=\"a\"\nallowed_email=\"e@x.y\"\nforgejo_url=\"https://f\"\n[git]\nname=\"n\"\nemail=\"n@x.y\"\n" + extra)
	}
	if c := server(""); !c.EgressOn() || c.Egress.ForgejoAllowed() {
		t.Fatal("egress is on in the server role by default, and agents do not reach Forgejo unless allowed")
	}
	if c := server("[egress]\nallow_forgejo = true\n"); !c.Egress.ForgejoAllowed() {
		t.Fatal("allow_forgejo = true lets agents reach Forgejo")
	}
	if c := server("[egress]\nenabled = false\nallow_forgejo = false\n"); c.EgressOn() || c.Egress.ForgejoAllowed() {
		t.Fatal("the emergency switch and allow_forgejo = false are honoured")
	}
	if write("[egress]\nenabled = true\n").EgressOn() {
		t.Fatal("egress never applies outside the server role")
	}
	for _, bad := range []string{
		"[egress]\nlisten = \"0.0.0.0:7422\"\n", "[egress]\nlisten = \"nonsense\"\n", "[egress]\nallow = [\"https://x.y\"]\n",
		"[dispatch.breaker]\nprobe_min = 10\nprobe_max_min = 5\n", "[dispatch.breaker]\nproject_failures = 0\n", "[dispatch]\nmonthly_usd = -1\n",
		"[dispatch]\nreview_cap_usd = 0\n", "[dispatch]\nreview_cap_usd = 60\n", "[dispatch]\nfix_runs = 2\n", "[dispatch]\nreview_fix_runs = 2\n",
	} {
		p := filepath.Join(dir, "bad.toml")
		_ = os.WriteFile(p, []byte(bad), 0o600)
		c, err := Load(p)
		if err == nil {
			err = Validate(c)
		}
		if err == nil {
			t.Errorf("config %q: want a validation error", bad)
		}
	}
}

// T-74: [agent_tools] is on in the server role by default on 127.0.0.1:7423, never outside it, can be
// switched off, and listens on loopback only.
func TestAgentToolsConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	load := func(body string) (Config, error) {
		p := filepath.Join(dir, "c.toml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err == nil {
			err = Validate(c)
		}
		return c, err
	}
	server := "role = \"server\"\n[server]\npublic_host=\"h\"\naccess_team=\"t\"\naccess_aud=\"a\"\nallowed_email=\"e@x.y\"\nforgejo_url=\"https://f\"\n[git]\nname=\"n\"\nemail=\"n@x.y\"\n"
	c, err := load(server)
	if err != nil || !c.AgentToolsOn() || c.AgentTools.ListenAddr() != DefaultAgentToolsListen {
		t.Fatalf("server default: on=%v addr=%q err=%v", c.AgentToolsOn(), c.AgentTools.ListenAddr(), err)
	}
	if c, _ := load(server + "[agent_tools]\nenabled = false\n"); c.AgentToolsOn() {
		t.Fatal("enabled = false is ignored")
	}
	if c, _ := load(server + "[agent_tools]\nlisten = \"[::1]:7500\"\n"); c.AgentTools.ListenAddr() != "[::1]:7500" {
		t.Fatalf("listen = %q", c.AgentTools.ListenAddr())
	}
	if c, _ := load("[agent_tools]\nenabled = true\n"); c.AgentToolsOn() {
		t.Fatal("agent tools outside the server role")
	}
	for _, bad := range []string{"[agent_tools]\nlisten = \"0.0.0.0:7423\"\n", "[agent_tools]\nlisten = \"localhost:7423\"\n", "[agent_tools]\nlisten = \"x\"\n"} {
		if _, err := load(bad); err == nil {
			t.Errorf("config %q: want a validation error", bad)
		}
	}
}

// T-67: the cap of one read-only investigation run started from the chat.
func TestInvestigateConfig(t *testing.T) {
	if d := Default().Orchestrator; d.InvestigateUSD != 1 || d.InvestigateModel != "sonnet" {
		t.Fatalf("defaults: %+v", d)
	}
	c := Default()
	c.Orchestrator.InvestigateModel = "--help"
	if Validate(c) == nil {
		t.Fatal("a flag as investigate_model accepted")
	}
	for _, tc := range []struct {
		toml    string
		want    float64
		wantErr bool
	}{
		{"port = 7421\n", 1, false},
		{"[orchestrator]\ninvestigate_usd = 2.5\ninvestigate_model = \"opus\"\n", 2.5, false},
		{"[orchestrator]\ninvestigate_usd = 0\n", 0, true},
		{"[orchestrator]\ninvestigate_usd = 50\n", 0, true},
	} {
		p := filepath.Join(t.TempDir(), "c.toml")
		if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		if verr := Validate(c); (verr != nil) != tc.wantErr {
			t.Fatalf("%q: Validate = %v", tc.toml, verr)
		}
		if tc.want == 2.5 && c.Orchestrator.InvestigateModel != "opus" {
			t.Fatalf("investigate_model = %q", c.Orchestrator.InvestigateModel)
		}
		if !tc.wantErr && c.Orchestrator.InvestigateUSD != tc.want {
			t.Fatalf("%q: %v", tc.toml, c.Orchestrator.InvestigateUSD)
		}
	}
}

// TestTelegramMergeReportMinutes (T-66): the merge summary window defaults to 30 minutes, can be set,
// and is bounded.
func TestTelegramMergeReportMinutes(t *testing.T) {
	tests := []struct {
		name, toml string
		want       time.Duration
		wantErr    bool
	}{
		{"unset", "port = 7421\n", 30 * time.Minute, false},
		{"set", "[telegram]\nmerge_report_minutes = 60\n", time.Hour, false},
		{"zero is the default", "[telegram]\nmerge_report_minutes = 0\n", 30 * time.Minute, false},
		{"negative", "[telegram]\nmerge_report_minutes = -1\n", 0, true},
		{"too long", "[telegram]\nmerge_report_minutes = 241\n", 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if verr := Validate(c); (verr != nil) != tc.wantErr {
				t.Fatalf("Validate = %v, want error %v", verr, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if got := c.Telegram.MergeReportWindow(); got != tc.want {
				t.Fatalf("window = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestLoadPersonalKeys covers the keys that carry an installation's own
// names: each set value wins, and [dispatch] time_zone is read from the file
// (it used to be dropped, so the default always applied).
func TestLoadPersonalKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	p := filepath.Join(dir, "c.toml")
	body := `work_profile_name = "acme"
owner_handle = "alex"
vault_path = "~/vaults/Notes"
brain_lock_dir = "~/.cache/notes/locks"
excludes = ["scratch"]

[dispatch]
time_zone = "America/New_York"

[[audit.identity]]
profile = "acme"
email = "alex@acme.example.com"

[[audit.identity]]
profile = "private"
not_email = "alex@acme.example.com"
`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(c); err != nil {
		t.Fatal(err)
	}
	tests := []struct{ name, got, want string }{
		{"work profile", c.WorkProfile(), "acme"},
		{"owner", c.Owner(), "alex"},
		{"vault", c.VaultPath, filepath.Join(dir, "vaults", "Notes")},
		{"vault name", c.Vault(), "Notes"},
		{"lock dir", c.BrainLockDir, filepath.Join(dir, ".cache", "notes", "locks")},
		{"time zone", c.Dispatch.TimeZone, "America/New_York"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
	if !c.IsWork("acme") || c.IsWork("private") || c.IsWork("") {
		t.Error("IsWork")
	}
	if !slices.Contains(c.Excludes, "scratch") || !slices.Contains(c.Excludes, "node_modules") {
		t.Errorf("excludes = %v", c.Excludes)
	}
	if len(c.Audit.Identity) != 2 || c.Audit.Identity[1].NotEmail != "alex@acme.example.com" {
		t.Errorf("identity = %+v", c.Audit.Identity)
	}
	c.VaultName = "Brain"
	if c.Vault() != "Brain" {
		t.Errorf("vault_name does not win: %q", c.Vault())
	}
}

func TestValidatePersonalKeys(t *testing.T) {
	tests := []struct {
		name string
		mod  func(*Config)
		ok   bool
	}{
		{"defaults", func(*Config) {}, true},
		{"work profile with space", func(c *Config) { c.WorkProfileName = "my work" }, false},
		{"owner upper case", func(c *Config) { c.OwnerHandle = "Alex" }, false},
		{"owner agent", func(c *Config) { c.OwnerHandle = "agent" }, false},
		{"rule without profile", func(c *Config) { c.Audit.Identity = []IdentityRule{{Email: "a@example.com"}} }, false},
		{"rule without check", func(c *Config) { c.Audit.Identity = []IdentityRule{{Profile: "work"}} }, false},
		{"rule ok", func(c *Config) { c.Audit.Identity = []IdentityRule{{Profile: "work", Name: "Team"}} }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Default()
			tt.mod(&c)
			if err := Validate(c); (err == nil) != tt.ok {
				t.Fatalf("Validate = %v, want ok %v", err, tt.ok)
			}
		})
	}
}

// The work profile name and restricted_terms decide what stays out of Telegram and the other third
// parties. The owner's setup (work_profile_name = "yonder", restricted_terms = ["yonder"]) must keep hiding
// exactly what it hid when the name was built in; another name hides the same way; no name hides nothing.
func TestPolicyFromConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	load := func(body string) Config {
		t.Helper()
		p := filepath.Join(dir, "c.toml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := Validate(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	tests := []struct {
		name, toml       string
		profile, text    string
		isWork, mentions bool
	}{
		{"owner's setup", "work_profile_name = \"yonder\"\nrestricted_terms = [\"yonder\"]\n", "yonder", "Yonder AD sync", true, true},
		{"owner's setup, private", "work_profile_name = \"yonder\"\nrestricted_terms = [\"yonder\"]\n", "private", "garden", false, false},
		{"another name", "work_profile_name = \"acme\"\n", "acme", "ACME tool", true, true},
		{"another name leaves the old one alone", "work_profile_name = \"acme\"\n", "yonder", "yonder", false, false},
		{"extra terms", "restricted_terms = [\"Globex\"]\n", "private", "for globex", false, true},
		{"nothing configured: only the default profile name, no words", "", "work", "get to work", true, false},
		{"nothing configured: private is open", "", "private", "yonder", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := load(tc.toml).Policy()
			if got := p.IsWork(tc.profile); got != tc.isWork {
				t.Errorf("IsWork(%q) = %v", tc.profile, got)
			}
			if got := p.Mentions(tc.text); got != tc.mentions {
				t.Errorf("Mentions(%q) = %v", tc.text, got)
			}
		})
	}
	// An empty Config (not loaded from anywhere) still has a work profile name and fails safe.
	if !(Config{}).Policy().IsWork("work") || (Config{}).Policy().Mentions("work") {
		t.Error("zero Config policy")
	}
}

func TestValidateRestrictedTerms(t *testing.T) {
	for _, tc := range []struct {
		terms []string
		ok    bool
	}{
		{nil, true}, {[]string{"yonder"}, true}, {[]string{""}, false}, {[]string{"a"}, false}, {[]string{"two\nlines"}, false},
	} {
		c := Default()
		c.RestrictedTerms = tc.terms
		if err := Validate(c); (err == nil) != tc.ok {
			t.Errorf("terms %q: Validate = %v", tc.terms, err)
		}
	}
}

func TestOwnerName(t *testing.T) {
	for _, tc := range []struct{ handle, name, capName string }{
		{"", "the owner", "The owner"},
		{"alex", "Alex", "Alex"},
		{"alex", "Alex", "Alex"},
	} {
		c := Config{OwnerHandle: tc.handle}
		if c.OwnerName() != tc.name || c.OwnerNameCap() != tc.capName {
			t.Errorf("handle %q: %q / %q", tc.handle, c.OwnerName(), c.OwnerNameCap())
		}
	}
}

// [[git.name_rule]] forces the commit name for matching repos; a rule needs both keys.
func TestGitNameRules(t *testing.T) {
	for _, tc := range []struct {
		name, toml string
		want       []GitNameRule
		wantErr    bool
	}{
		{"none", "port = 7421\n", nil, false},
		{"two rules", "[[git.name_rule]]\nmatch = \"acme\"\nname = \"Acme Team\"\n[[git.name_rule]]\nmatch = \"acme_site\"\nname = \"Acme Team\"\n",
			[]GitNameRule{{"acme", "Acme Team"}, {"acme_site", "Acme Team"}}, false},
		{"without a name", "[[git.name_rule]]\nmatch = \"acme\"\n", nil, true},
		{"without a match", "[[git.name_rule]]\nname = \"Acme Team\"\n", nil, true},
		{"match with a slash", "[[git.name_rule]]\nmatch = \"a/b\"\nname = \"X\"\n", nil, true},
		{"name with a newline", "[[git.name_rule]]\nmatch = \"acme\"\nname = \"A\\nB\"\n", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if verr := Validate(c); (verr != nil) != tc.wantErr {
				t.Fatalf("Validate = %v, want error %v", verr, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(c.Git.NameRules, tc.want) {
				t.Fatalf("rules = %+v, want %+v", c.Git.NameRules, tc.want)
			}
		})
	}
}

func TestLoadRecordsWhichKeysTheFileSets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	load := func(body string) Config {
		t.Helper()
		p := filepath.Join(dir, "c.toml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c, _ := Load(filepath.Join(dir, "absent.toml")); c.VaultPathSet || c.DispatchEnabledSet || !c.VaultOptional() {
		t.Errorf("no file: %+v", c)
	}
	if c := load("port = 7430\n"); c.VaultPathSet || c.DispatchEnabledSet || !c.VaultOptional() {
		t.Errorf("neither key: set=%v/%v optional=%v", c.VaultPathSet, c.DispatchEnabledSet, c.VaultOptional())
	}
	c := load("vault_path = \"/v\"\n[dispatch]\nenabled = false\n")
	if !c.VaultPathSet || !c.DispatchEnabledSet || c.VaultOptional() {
		t.Errorf("both keys: set=%v/%v optional=%v", c.VaultPathSet, c.DispatchEnabledSet, c.VaultOptional())
	}
	if c := load("[dispatch]\ndaily_usd = 5\n"); c.DispatchEnabledSet {
		t.Error("another [dispatch] key counted as enabled")
	}
	// Only the local role may go without a vault.
	for role, want := range map[string]bool{"": true, RoleLocal: true, RoleServer: false, RoleSatellite: false} {
		if got := (Config{Role: role}).VaultOptional(); got != want {
			t.Errorf("role %q: VaultOptional = %v, want %v", role, got, want)
		}
	}
}

// An unset [dispatch] time_zone follows the machine's own zone (TZ, /etc/localtime, /etc/timezone), and
// is UTC only when the host's zone cannot be told.
func TestHostTimeZone(t *testing.T) {
	dir := t.TempDir()
	noLink, noFile := filepath.Join(dir, "none"), filepath.Join(dir, "none-either")
	save1, save2 := localtimeLink, timezoneFile
	t.Cleanup(func() { localtimeLink, timezoneFile = save1, save2 })
	localtimeLink, timezoneFile = noLink, noFile

	t.Setenv("TZ", "")
	if got := HostTimeZone(); got != "" {
		t.Fatalf("nothing known: %q", got)
	}
	if got := (Config{}).TimeZoneName(); got != "UTC" {
		t.Fatalf("unknown host: %q, want UTC", got)
	}

	// /etc/timezone (Debian).
	if err := os.WriteFile(timezoneFile, []byte("Europe/Berlin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := HostTimeZone(); got != "Europe/Berlin" {
		t.Fatalf("timezone file: %q", got)
	}
	// /etc/localtime is a link into zoneinfo (macOS, systemd).
	link := filepath.Join(dir, "localtime")
	if err := os.Symlink("/usr/share/zoneinfo/Europe/Prague", link); err != nil {
		t.Fatal(err)
	}
	localtimeLink = link
	if got := HostTimeZone(); got != "Europe/Prague" {
		t.Fatalf("localtime link: %q", got)
	}
	// TZ wins, with or without the leading colon; "Local" and unknown names are ignored.
	t.Setenv("TZ", ":America/New_York")
	if got := HostTimeZone(); got != "America/New_York" {
		t.Fatalf("TZ: %q", got)
	}
	t.Setenv("TZ", "Local")
	if got := HostTimeZone(); got != "Europe/Prague" {
		t.Fatalf("TZ=Local: %q", got)
	}
	t.Setenv("TZ", "Mars/Olympus")
	if got := HostTimeZone(); got != "Europe/Prague" {
		t.Fatalf("TZ unknown: %q", got)
	}
	// A configured zone beats the host's.
	c := Default()
	if c.TimeZoneName() != "Europe/Prague" {
		t.Fatalf("unset: %q", c.TimeZoneName())
	}
	c.Dispatch.TimeZone = "Asia/Tokyo"
	if c.TimeZoneName() != "Asia/Tokyo" {
		t.Fatalf("set: %q", c.TimeZoneName())
	}
}

// The lines docs/upgrade-0.x.md tells the owner to add must load, validate and give the policy the
// owner's installation has always had: a guard against the page drifting from the config.
func TestUpgradeDocConfigLoads(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "upgrade-0.x.md"))
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	for _, part := range strings.Split(string(b), "```toml\n")[1:] {
		blocks = append(blocks, part[:strings.Index(part, "```")])
	}
	if len(blocks) != 3 {
		t.Fatalf("toml blocks = %d, want 3 (Mac, VM keys, VM tables)", len(blocks))
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	load := func(body string) Config {
		t.Helper()
		p := filepath.Join(dir, "c.toml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := Validate(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	mac := load("role = \"satellite\"\n" + blocks[0] + "\n[satellite]\nserver_url = \"https://baton.example.invalid\"\ndevice = \"mac\"\n")
	vm := load(blocks[1] + "\n[[roots]]\npath = \"/srv/baton/repos\"\nprofile = \"private\"\n\n" + blocks[2])
	// The page carries the installation's own values; what it must keep true is that they are consistent.
	for name, c := range map[string]Config{"mac": mac, "vm": vm} {
		p, wp := c.Policy(), c.WorkProfile()
		if wp == "" || wp == "private" || !p.IsWork(wp) || p.IsWork("private") || !p.Mentions(wp) || c.Owner() == "" ||
			c.TimeZoneName() == "" || c.Vault() == "" || len(c.Git.NameRules) != 2 || len(c.Audit.Identity) == 0 {
			t.Errorf("%s: work %q owner %q zone %q vault %q rules %d/%d", name, wp, c.Owner(), c.TimeZoneName(), c.Vault(), len(c.Git.NameRules), len(c.Audit.Identity))
		}
	}
	if len(mac.Roots) != 2 || mac.Roots[0].Profile != mac.WorkProfile() || mac.Roots[1].Profile != "private" || len(mac.Audit.Identity) != 3 {
		t.Errorf("mac roots %+v identity %d", mac.Roots, len(mac.Audit.Identity))
	}
}
