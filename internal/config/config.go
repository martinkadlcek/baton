// Package config loads baton's user configuration.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"baton/internal/restrict"
)

// Root is a workspace folder with its standards profile.
type Root struct {
	Path    string `toml:"path"`
	Profile string `toml:"profile"`
}

// Models names the model used for each agent role.
type Models struct {
	Explorer         string `toml:"explorer"`
	Reviewer         string `toml:"reviewer"`
	ReviewerDeep     string `toml:"reviewer_deep"`
	ImplementerSmall string `toml:"implementer_small"`
	Retro            string `toml:"retro"`
	DispatchSmall    string `toml:"dispatch_small"`
	DispatchLarge    string `toml:"dispatch_large"`
	// Subagent is the Claude Code default for subagents whose definition
	// names no model (general-purpose); set as CLAUDE_CODE_SUBAGENT_MODEL.
	Subagent string `toml:"subagent"`
}

// Dispatch configures the stage-2 dispatcher that runs @agent backlog items
// unattended. Money is API-equivalent USD; sizes are "s", "m", "l".
type Dispatch struct {
	Enabled         bool               `toml:"enabled"`
	DailyUSD        float64            `toml:"daily_usd"`
	Concurrency     int                `toml:"concurrency"`
	PerProject      int                `toml:"per_project"`
	CodexRunsPerDay int                `toml:"codex_runs_per_day"`
	MaxUnreviewed   int                `toml:"max_unreviewed"`
	CapUSD          map[string]float64 `toml:"cap_usd"`
	TimeoutMin      map[string]int     `toml:"timeout_min"`
	Notify          bool               `toml:"notify"`
	// TimeZone is the IANA zone the monthly budget counts months in, the
	// same on the VM and the Mac (a satellite follows the server's). Unset:
	// the host's own zone (TZ, /etc/localtime), else UTC.
	TimeZone string `toml:"time_zone"`
	// MinFreeDiskPercent and MinMemAvailableMB: the dispatcher starts no run
	// while the free share of the disk holding the work dirs is below the
	// first or MemAvailable is below the second (the reason shows in the
	// dispatch status). 0 turns that check off.
	MinFreeDiskPercent int `toml:"min_free_disk_percent"`
	MinMemAvailableMB  int `toml:"min_mem_available_mb"`
	// MonthlyUSD is the pooled monthly budget (0 = none; the built-in default is a hard stop at
	// 300). ProjectDailyUSD is what one project's runs may spend per day (0 = no per-project cap);
	// The owner overrides it per project in Settings.
	MonthlyUSD      float64 `toml:"monthly_usd"`
	ProjectDailyUSD float64 `toml:"project_daily_usd"`
	// Breaker holds the failure circuit breaker (T-56).
	Breaker Breaker `toml:"breaker"`
	// AdaptiveCaps sizes a run's cost cap from the project's (or all projects') past runs of the same
	// size: twice their 95th percentile, at least $1 and at most the size's cap_usd (T-71). Off = the
	// size's cap_usd as before.
	AdaptiveCaps bool `toml:"adaptive_caps"`
	// ReviewCapUSD is the cap of the autopilot's tool-less review run (R-review-*), which reads one
	// diff and answers (T-71).
	ReviewCapUSD float64 `toml:"review_cap_usd"`
	// FixRuns is how many automatic fix runs (0 or 1) a run whose gates failed gets before its item
	// is Blocked (T-70).
	FixRuns int `toml:"fix_runs"`
	// ReviewFixRuns is how many times (0 or 1) a finished task goes back to its agent without the owner when
	// the AI reviewer asks for changes, and once more when it only conflicts with its base branch.
	// 0 = every such result waits for the owner. Never for #security, #prod, #data and #needs-* tasks.
	ReviewFixRuns int `toml:"review_fix_runs"`
	// Lessons: after every finished task run a tool-less run (R-lessons-*, capped by review_cap_usd)
	// reads it and proposes lessons for the vault and skills for the kit as decisions in Baton's own
	// backlog; nothing is written before the owner approves (T-78). Server role with baton_repo only.
	// The reader uses only Claude without a provider profile: without one on the size-s route it waits.
	Lessons bool `toml:"lessons"`
}

// Breaker configures the dispatcher's failure circuit breaker: failures that come from the
// platform (the engine's API, the runner, Forgejo, the host) must not empty the Ready queue into
// Blocked and burn the budget.
type Breaker struct {
	// ProjectFailures consecutive failed runs in one project skip it for ProjectSkipMin minutes.
	ProjectFailures int `toml:"project_failures"`
	ProjectSkipMin  int `toml:"project_skip_min"`
	// InfraFailures infrastructure failures (in any projects) within WindowMin minutes trip the
	// global breaker: no run, routine or autopilot step starts until a probe succeeds (first
	// ProbeMin minutes after the trip, doubling up to ProbeMaxMin) or the owner resets it.
	InfraFailures int `toml:"infra_failures"`
	WindowMin     int `toml:"window_min"`
	ProbeMin      int `toml:"probe_min"`
	ProbeMaxMin   int `toml:"probe_max_min"`
	// An item whose run failed for an infrastructure reason goes back to Ready and waits
	// RetryMinMin to RetryMaxMin minutes (random), at most RetryMax times before it is Blocked.
	RetryMinMin int `toml:"retry_min_min"`
	RetryMaxMin int `toml:"retry_max_min"`
	RetryMax    int `toml:"retry_max"`
}

// DefaultBreaker is the built-in breaker setting.
func DefaultBreaker() Breaker {
	return Breaker{ProjectFailures: 3, ProjectSkipMin: 60, InfraFailures: 3, WindowMin: 30, ProbeMin: 5, ProbeMaxMin: 60,
		RetryMinMin: 5, RetryMaxMin: 15, RetryMax: 3}
}

// Effective fills the keys left at zero (a Config built without Default) from DefaultBreaker.
func (b Breaker) Effective() Breaker {
	d := DefaultBreaker()
	for _, k := range []struct {
		dst *int
		def int
	}{{&b.ProjectFailures, d.ProjectFailures}, {&b.ProjectSkipMin, d.ProjectSkipMin}, {&b.InfraFailures, d.InfraFailures},
		{&b.WindowMin, d.WindowMin}, {&b.ProbeMin, d.ProbeMin}, {&b.ProbeMaxMin, d.ProbeMaxMin},
		{&b.RetryMinMin, d.RetryMinMin}, {&b.RetryMaxMin, d.RetryMaxMin}} {
		if *k.dst == 0 {
			*k.dst = k.def
		}
	}
	return b
}

func validateBreaker(b Breaker) error {
	switch {
	case b.ProjectFailures < 1 || b.ProjectSkipMin < 1:
		return errors.New("dispatch.breaker.project_failures and project_skip_min must be at least 1")
	case b.InfraFailures < 1 || b.WindowMin < 1:
		return errors.New("dispatch.breaker.infra_failures and window_min must be at least 1")
	case b.ProbeMin < 1 || b.ProbeMaxMin < b.ProbeMin:
		return errors.New("dispatch.breaker.probe_min must be at least 1 and probe_max_min at least probe_min")
	case b.RetryMinMin < 1 || b.RetryMaxMin < b.RetryMinMin:
		return errors.New("dispatch.breaker.retry_min_min must be at least 1 and retry_max_min at least retry_min_min")
	case b.RetryMax < 0 || b.RetryMax > 20:
		return errors.New("dispatch.breaker.retry_max wants 0 to 20")
	}
	return nil
}

// Egress restricts what the agents of the server role can reach on the network: their processes
// may connect to loopback only and use Baton's allowlisting proxy (internal/egress) for the
// hosts below. Default on in the server role; off elsewhere (nothing runs in a runner there).
type Egress struct {
	// Enabled nil = on in the server role. false is the emergency switch: no proxy, no proxy
	// variables (also lift the unit's IPAddressDeny, deploy/egress-switch.sh off).
	Enabled *bool `toml:"enabled"`
	// Listen is the proxy's address (loopback only).
	Listen string `toml:"listen"`
	// Allow replaces the built-in list of hosts (egress.DefaultAllow): "host" (ports 80 and 443),
	// "host:port", "*.suffix". The engines' API hosts are always added; the Forgejo host only with allow_forgejo.
	Allow []string `toml:"allow"`
	// AllowForgejo (default false) lets agents reach the Forgejo host (https and git over ssh). Off keeps
	// the reach agents had before the proxy (no tailnet); Baton moves their work as bundles, not through Forgejo.
	AllowForgejo *bool `toml:"allow_forgejo"`
}

// EgressOn reports whether the agent egress restriction is on.
func (c Config) EgressOn() bool {
	if c.Role != RoleServer {
		return false
	}
	return c.Egress.Enabled == nil || *c.Egress.Enabled
}

// ForgejoAllowed reports whether the proxy lets agents reach the Forgejo host.
func (e Egress) ForgejoAllowed() bool { return e.AllowForgejo != nil && *e.AllowForgejo }

// DefaultEgressListen is where the proxy listens.
const DefaultEgressListen = "127.0.0.1:7422"

// ListenAddr is the proxy's address (the default when none is set).
func (e Egress) ListenAddr() string {
	if e.Listen == "" {
		return DefaultEgressListen
	}
	return e.Listen
}

func validateEgress(e Egress) error {
	host, _, err := net.SplitHostPort(e.ListenAddr())
	if err != nil {
		return fmt.Errorf("egress.listen %q: %w", e.Listen, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("egress.listen %q: loopback addresses only (127.0.0.1 or ::1)", e.Listen)
	}
	for _, a := range e.Allow {
		if strings.TrimSpace(a) == "" || strings.ContainsAny(a, " \t/@") {
			return fmt.Errorf("egress.allow %q: want host, host:port or *.suffix", a)
		}
	}
	return nil
}

// AgentTools configures Baton's per-run MCP server for agents in the server role (T-74,
// internal/agenttools): read-only brain tools and held follow-up tasks and decisions in the run's own
// project, reached on loopback with a per-run token.
type AgentTools struct {
	// Enabled nil = on in the server role; false runs agents without the tools.
	Enabled *bool `toml:"enabled"`
	// Listen is the endpoint's address (loopback only).
	Listen string `toml:"listen"`
}

// DefaultAgentToolsListen is where the agent tools listen.
const DefaultAgentToolsListen = "127.0.0.1:7423"

// AgentToolsOn reports whether runs in the server role get the agent tools.
func (c Config) AgentToolsOn() bool {
	return c.Role == RoleServer && (c.AgentTools.Enabled == nil || *c.AgentTools.Enabled)
}

// ListenAddr is the agent tools' address (the default when none is set).
func (a AgentTools) ListenAddr() string {
	if a.Listen == "" {
		return DefaultAgentToolsListen
	}
	return a.Listen
}

func validateAgentTools(a AgentTools) error {
	host, _, err := net.SplitHostPort(a.ListenAddr())
	if err != nil {
		return fmt.Errorf("agent_tools.listen %q: %w", a.Listen, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("agent_tools.listen %q: loopback addresses only (127.0.0.1 or ::1)", a.Listen)
	}
	return nil
}

// Roles a baton process can run as.
const (
	RoleLocal     = "local"
	RoleServer    = "server"
	RoleSatellite = "satellite"
)

// ServerCfg configures the server role (the cloud VM). Secrets are never
// stored here: they are read from files in CredentialsDir.
type ServerCfg struct {
	// Identity is who vouches for the browser (T-54): IdentityAccess (Cloudflare Access in front, then a Baton
	// session) or IdentityPasskey (Baton alone: a passkey session, no Access). "" = access when access_team or
	// access_aud is set; with neither, the server role refuses to start (IdentityMode).
	Identity string `toml:"identity"`
	// TrustedProxy is the IP of the reverse proxy whose X-Forwarded-For Baton reads, for log lines only
	// ("" = trust no forwarding header).
	TrustedProxy string `toml:"trusted_proxy"`
	PublicHost   string `toml:"public_host"`
	AccessTeam   string `toml:"access_team"`
	AccessAud    string `toml:"access_aud"`
	AllowedEmail string `toml:"allowed_email"`
	// AccessServiceClientID is the client ID (not the secret) of the
	// Cloudflare Access service token the Mac satellite uses; Access puts it
	// in the JWT's common_name. Optional: empty refuses every service token,
	// which turns the satellite link (/api/sat/*) off.
	AccessServiceClientID string `toml:"access_service_client_id"`
	ReposDir              string `toml:"repos_dir"`
	WorktreesDir          string `toml:"worktrees_dir"`
	ForgejoURL            string `toml:"forgejo_url"`
	ForgejoOwner          string `toml:"forgejo_owner"`
	// ForgejoAdoptOwners lists other Forgejo organisations whose existing
	// repos Baton adopts on a home move instead of creating a duplicate in
	// ForgejoOwner (decision D-5 a). Empty = adoption off. The bot must be a
	// team member with Write in each, never owner or admin.
	ForgejoAdoptOwners []string `toml:"forgejo_adopt_owners"`
	// ForgejoPulls opens a Forgejo pull request for every run branch in review
	// (webhooks and on: pull_request workflows react to it). Default false: no
	// pull request is opened and no review is read.
	ForgejoPulls bool `toml:"forgejo_pulls"`
	// ForgejoReviewers lists the Forgejo logins whose "Request changes" on such
	// a pull request sends the item back to the agent, and holds an automatic
	// merge. Empty = pull requests are opened, no review is read.
	ForgejoReviewers []string `toml:"forgejo_reviewers"`
	TelegramChat     string   `toml:"telegram_chat"`
	CredentialsDir   string   `toml:"credentials_dir"`
	// AgentHome is the home of user baton-agent: agent runs work in
	// work/<run>, log to logs/<run> and leave out/<run>.bundle there, and
	// its .claude and .codex logs are ingested for costs.
	AgentHome string `toml:"agent_home"`
	// RunnerSocket is the unix socket of `baton runner`. On the VM systemd
	// owns it (baton-runner.socket: root, group baton, 0660), so only Baton
	// can connect and no agent can replace it.
	RunnerSocket string `toml:"runner_socket"`
	// BatonUser is the user `baton serve` runs as; the runner accepts
	// connections from this user's uid only.
	BatonUser string `toml:"baton_user"`
	// AgentUser is the user every agent, git and gate process of a run
	// runs as (the runner itself runs as another user, baton-runner).
	AgentUser string `toml:"agent_user"`
	// RunMemoryMB and RunPidsMax are the limits (memory.max, pids.max) of
	// every run's own cgroup in the runner, so one runaway test or fork bomb
	// ends that run and not the VM. 0 = no limit of that kind.
	RunMemoryMB int `toml:"run_memory_mb"`
	RunPidsMax  int `toml:"run_pids_max"`
}

const accessSuffix = ".cloudflareaccess.com"

// Identity modes of the server role (ServerCfg.Identity).
const (
	IdentityAccess  = "access"
	IdentityPasskey = "passkey"
)

// IdentityMode is the effective identity mode: the configured one (lower case), else access when any
// Cloudflare Access key is set, else "" (Validate refuses that in the server role).
func (s ServerCfg) IdentityMode() string {
	if m := strings.ToLower(strings.TrimSpace(s.Identity)); m != "" {
		return m
	}
	if strings.TrimSpace(s.AccessTeam) != "" || strings.TrimSpace(s.AccessAud) != "" {
		return IdentityAccess
	}
	return ""
}

// AccessTeamName is the Zero Trust team name (the part before
// .cloudflareaccess.com). access_team may be written as the name or as the
// team domain, with or without https://.
func (s ServerCfg) AccessTeamName() string {
	t := strings.ToLower(strings.TrimSpace(s.AccessTeam))
	t = strings.TrimPrefix(strings.TrimPrefix(t, "https://"), "http://")
	t = strings.TrimRight(t, "/")
	return strings.TrimSuffix(t, accessSuffix)
}

// AccessTeamDomain is the team domain <name>.cloudflareaccess.com ("" when
// access_team is not set).
func (s ServerCfg) AccessTeamDomain() string {
	if n := s.AccessTeamName(); n != "" {
		return n + accessSuffix
	}
	return ""
}

// SatelliteCfg configures the satellite role (the Mac talking to the server).
type SatelliteCfg struct {
	ServerURL string `toml:"server_url"`
	Device    string `toml:"device"`
	// Headless makes `baton serve` open no HTTP listener (no local UI);
	// the owner uses the server's UI. Everything else keeps running: the
	// dispatcher for Mac-homed projects, ingest, the outbox export and push,
	// and the server's commands.
	Headless bool `toml:"headless"`
	// WatchdogMin: the Mac alerts (notification, and Telegram when the Mac has
	// its own bot token) when the server has not answered for this many
	// minutes (0 turns the watchdog off). WatchdogTelegramChat is the chat
	// the Mac's own bot (credential watchdog-telegram-token) writes to; with
	// either missing the Mac only shows a notification.
	WatchdogMin          int    `toml:"watchdog_min"`
	WatchdogTelegramChat string `toml:"watchdog_telegram_chat"`
}

// Headless reports whether serve runs without the local UI (satellite role
// with [satellite] headless = true).
func (c Config) Headless() bool { return c.Role == RoleSatellite && c.Satellite.Headless }

// Config is baton's configuration.
type Config struct {
	// Role is "local" (default), "server" or "satellite".
	Role      string       `toml:"role"`
	Server    ServerCfg    `toml:"server"`
	Satellite SatelliteCfg `toml:"satellite"`
	Roots     []Root       `toml:"roots"`
	Excludes  []string     `toml:"excludes"`
	VaultPath string       `toml:"vault_path"`
	DataDir   string       `toml:"data_dir"`
	BatonRepo string       `toml:"baton_repo"`
	Port      int          `toml:"port"`
	Models    Models       `toml:"models"`
	RetroDay  string       `toml:"retro_day"`
	RetroTime string       `toml:"retro_time"`
	// RetroBranch is the only branch of the baton repo retro applies commit on.
	RetroBranch string     `toml:"retro_branch"`
	Dispatch    Dispatch   `toml:"dispatch"`
	Egress      Egress     `toml:"egress"`
	AgentTools  AgentTools `toml:"agent_tools"`
	Engines     Engines    `toml:"engines"`
	Retention   Retention  `toml:"retention"`
	Health      Health     `toml:"health"`
	Backup      Backup     `toml:"backup"`
	Git         GitCfg     `toml:"git"`
	// Orchestrator configures Ask, the one chat that routes the owner's messages (server role).
	Orchestrator Orchestrator `toml:"orchestrator"`
	// Telegram configures the two-way Telegram chat (server role).
	Telegram TelegramCfg `toml:"telegram"`
	// WorkProfileName is the root profile of work projects: on a satellite
	// they stay on the machine, send only day totals (unless uploads are
	// switched on) and cannot move to the server. The server must use the
	// same name to recognise them.
	WorkProfileName string `toml:"work_profile_name"`
	// RestrictedTerms are words that must never reach Telegram, the chat
	// model, the daily digest or the agents' brain tools (matched in any
	// case anywhere in a text, so a note, project or task that mentions one
	// stays inside Baton). A work_profile_name set in this file counts as a
	// restricted term too. Default: none.
	RestrictedTerms []string `toml:"restricted_terms"`
	// OwnerHandle is the @handle Baton writes for items owned by the human
	// (any @handle but @agent marks such an item when read).
	OwnerHandle string `toml:"owner_handle"`
	// VaultName is the Obsidian vault name used in obsidian:// links
	// (default: the base name of VaultPath).
	VaultName string `toml:"vault_name"`
	// BrainLockDir holds the per-note flock files shared with every other
	// tool that writes the vault; they must all use the same directory.
	BrainLockDir string `toml:"brain_lock_dir"`
	Audit        Audit  `toml:"audit"`

	// VaultPathSet and DispatchEnabledSet record that config.toml itself names vault_path and
	// [dispatch] enabled (Load sets them; they are not config keys). A built-in default and a value
	// the owner chose behave differently: a missing vault is expected only while none was chosen,
	// and a new install pauses the dispatcher only while the owner has not said enabled either way.
	VaultPathSet bool `toml:"-"`
	// BrainLockDirSet: config.toml itself names brain_lock_dir (an unset one defaults to a Baton folder,
	// where tools that used the older shared lock folder no longer meet Baton's locks).
	BrainLockDirSet bool `toml:"-"`
	// BatonRepoSet: config.toml itself names baton_repo (the unset default is only a guess at where the
	// Baton checkout lives; retro and apply need a real one).
	BatonRepoSet bool `toml:"-"`
	// OwnerHandleSet: config.toml itself names owner_handle.
	OwnerHandleSet     bool `toml:"-"`
	DispatchEnabledSet bool `toml:"-"`
}

// VaultOptional reports that no brain vault is expected on this computer: the local role without a
// vault_path in config.toml (the built-in path, ~/Documents/Brain, usually does not exist on a fresh install or a
// Linux machine). A vault the owner named, or any other role, is expected to exist
// and its absence is reported.
func (c Config) VaultOptional() bool {
	return (c.Role == "" || c.Role == RoleLocal) && !c.VaultPathSet
}

// TelegramCfg is the model of the Telegram chat. Answers are short, but the model has to follow the
// live capability text, the facts and a lookup round, which Haiku did poorly (T-65), so the default is
// Sonnet. Its calls share the orchestrator's per-message and daily caps.
type TelegramCfg struct {
	// Model is the claude --model value (default "sonnet").
	Model string `toml:"model"`

	// MergeReportMinutes is how long the autopilot's merge reports are collected into one summary
	// message (T-66); 0 = 30.
	MergeReportMinutes int `toml:"merge_report_minutes"`
}

// MaxMergeReportMinutes bounds telegram.merge_report_minutes.
const MaxMergeReportMinutes = 240

// MergeReportWindow is the merge summary window (30 minutes unless set).
func (t TelegramCfg) MergeReportWindow() time.Duration {
	if t.MergeReportMinutes <= 0 {
		return 30 * time.Minute
	}
	return time.Duration(t.MergeReportMinutes) * time.Minute
}

func validateTelegram(t TelegramCfg) error {
	if !orchestratorModelRE.MatchString(t.Model) {
		return fmt.Errorf("telegram.model %q: want a model name or alias such as haiku", t.Model)
	}
	if t.MergeReportMinutes < 0 || t.MergeReportMinutes > MaxMergeReportMinutes {
		return fmt.Errorf("telegram.merge_report_minutes %d: want 1 to %d (0 = 30)", t.MergeReportMinutes, MaxMergeReportMinutes)
	}
	return nil
}

// Orchestrator is the model and the spending caps of the Ask chat: one
// `claude -p` call per message, no tools.
type Orchestrator struct {
	// Model is the claude --model value (default "sonnet").
	Model string `toml:"model"`
	// PerMessageUSD is the most one model call may cost; the call gets it as
	// --max-budget-usd. A message takes one call, or two when the first
	// answer was unusable and a retry fits under DailyUSD, so a message may
	// spend up to twice this. A message that finds today's spending at or
	// over DailyUSD is answered by the rules fallback without a call.
	PerMessageUSD float64 `toml:"per_message_usd"`
	DailyUSD      float64 `toml:"daily_usd"`
	// InvestigateUSD is the cap of one read-only investigation run the chat starts (T-67); it counts
	// in the agent budget like any run.
	InvestigateUSD float64 `toml:"investigate_usd"`
	// InvestigateModel is the model of an investigation run (size s; default sonnet).
	InvestigateModel string `toml:"investigate_model"`
}

var orchestratorModelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._\-]{0,63}(\[[0-9a-z]{1,8}\])?$`)

func validateOrchestrator(o Orchestrator) error {
	if !orchestratorModelRE.MatchString(o.Model) {
		return fmt.Errorf("orchestrator.model %q: want a model name or alias such as sonnet", o.Model)
	}
	// 0.01 is the smallest budget claude --max-budget-usd is given (two decimals).
	if !(o.PerMessageUSD >= 0.01 && o.PerMessageUSD <= 5) {
		return fmt.Errorf("orchestrator.per_message_usd %v: want at least 0.01 and at most 5", o.PerMessageUSD)
	}
	if !(o.DailyUSD >= o.PerMessageUSD && o.DailyUSD <= 100) {
		return fmt.Errorf("orchestrator.daily_usd %v: want at least per_message_usd and at most 100", o.DailyUSD)
	}
	if !orchestratorModelRE.MatchString(o.InvestigateModel) {
		return fmt.Errorf("orchestrator.investigate_model %q: want a model name or alias such as sonnet", o.InvestigateModel)
	}
	if !(o.InvestigateUSD >= 0.1 && o.InvestigateUSD <= 10) {
		return fmt.Errorf("orchestrator.investigate_usd %v: want at least 0.10 and at most 10", o.InvestigateUSD)
	}
	return nil
}

// GitCfg is the identity of the commits Baton makes itself (merge commits,
// bookkeeping commits, agent commits on the VM) in a repo that sets none of
// its own. Both keys or neither; with neither, such a repo's commit fails with
// a message naming these keys. The server role requires both. A name_rule forces the
// name for the repos it matches.
type GitCfg struct {
	Name  string `toml:"name"`
	Email string `toml:"email"`
	// NameRules force the commit name in the repos of some projects whatever the repo or the
	// default says (for example a team name for one customer's repos).
	NameRules []GitNameRule `toml:"name_rule"`
}

// GitNameRule says that commits in a project repo whose path matches Match (a project name:
// a path component, the owner of an "owner@name" server clone, or a repo name that is Match or
// starts with Match and a - _ or . separator; compared without case) use the name Name.
type GitNameRule struct {
	Match string `toml:"match"`
	Name  string `toml:"name"`
}

// Backup configures `baton backup`.
type Backup struct {
	// PruneWeeks: after a push, the weekly backup branches (backups-YYYY-Www) beyond the
	// newest PruneWeeks are deleted from the remote and the local clone. 0 (the default)
	// deletes nothing: the VM only ever appends to the backup repo. Turning it on lets whoever
	// holds the deploy key delete old backups (the owner's decision, deploy/README.md step 10).
	PruneWeeks int `toml:"prune_weeks"`
}

// Retention bounds what grows without a limit. 0 keeps everything of that kind.
type Retention struct {
	// EventDays: events and brain_events rows older than this are deleted by
	// `baton prune` (weekly job), which then vacuums the database.
	EventDays int `toml:"event_days"`
	// AgentFileDays: the runner deletes the logs and bundles of finished runs
	// (agent_home/logs/<run>, agent_home/out/<run>.bundle) older than this.
	AgentFileDays int `toml:"agent_file_days"`
	// UsageRollupDays: usage rows older than this are folded into one row per tool, session,
	// project, model, device, local day and priced/unpriced (no per-message rows).
	UsageRollupDays int `toml:"usage_rollup_days"`
	// GateRunDays: gate_runs rows older than this are deleted.
	GateRunDays int `toml:"gate_run_days"`
	// SessionDays: sessions, agent_sessions and acknowledged satellite commands
	// older than this are deleted.
	SessionDays int `toml:"session_days"`
	// OutboxMax caps the satellite's outbox (oldest rows go first).
	OutboxMax int `toml:"outbox_max"`
}

// Health configures `baton health` (baton-health.timer, server role).
type Health struct {
	// DiskPercent: a filesystem used above this share (of /, /srv) is a problem.
	DiskPercent int `toml:"disk_percent"`
	// BackupMaxAgeHours: the newest backup file older than this is a problem
	// (checked only when BackupDir holds backups).
	BackupMaxAgeHours int `toml:"backup_max_age_hours"`
	// RestoreDrillMaxAgeDays: the weekly restore drill's stamp older than this is a problem
	// (0 = off; no stamp = the drill timer is not installed, not checked).
	RestoreDrillMaxAgeDays int `toml:"restore_drill_max_age_days"`
	// BackupDir is where baton-backup.service writes; "" = <data_dir>/backups.
	BackupDir string `toml:"backup_dir"`
	// DispatcherStaleMin: the dispatcher's last tick older than this is a
	// problem (0 = off). RunOverdueMin: a running run older than its size's
	// timeout plus this is a problem. SyncLagMin: the newest Mac sync older
	// than this is a problem (0 = off; checked only when a Mac ever synced).
	DispatcherStaleMin int `toml:"dispatcher_stale_min"`
	RunOverdueMin      int `toml:"run_overdue_min"`
	SyncLagMin         int `toml:"sync_lag_min"`
}

// BackupPath is the directory the backup age is read from.
func (h Health) BackupPath(dataDir string) string {
	if h.BackupDir != "" {
		return h.BackupDir
	}
	return filepath.Join(dataDir, "backups")
}

// Audit configures `baton audit`.
type Audit struct {
	// Identity lists the git identity rules checked in each project.
	Identity []IdentityRule `toml:"identity"`
}

// IdentityRule is a git identity expectation for the projects of one root
// profile, optionally only those whose path contains PathContains. Email
// and Name are required values; NotEmail is an address the profile must
// not commit with. Empty fields are not checked.
type IdentityRule struct {
	Profile      string `toml:"profile"`
	PathContains string `toml:"path_contains"`
	Email        string `toml:"email"`
	NotEmail     string `toml:"not_email"`
	Name         string `toml:"name"`
}

// Defaults of the keys above.
const (
	DefaultWorkProfile = "work"
	DefaultOwnerHandle = "owner"
	// DefaultTimeZone is the zone used when [dispatch] time_zone is not set and the host's own zone
	// cannot be told (see HostTimeZone).
	DefaultTimeZone = "UTC"
)

// hostZoneFiles are where a Unix host records its zone; variables so tests can point them elsewhere.
var (
	localtimeLink = "/etc/localtime"
	timezoneFile  = "/etc/timezone"
)

// HostTimeZone is the IANA name of the machine's own time zone: the TZ variable, else the zone the
// /etc/localtime link points into, else /etc/timezone. "" when none of them names a zone the zone
// database knows (Windows, a container without any), so the caller falls back to DefaultTimeZone.
func HostTimeZone() string {
	known := func(n string) bool {
		n = strings.TrimSpace(n)
		if n == "" || strings.EqualFold(n, "local") {
			return false
		}
		_, err := time.LoadLocation(n)
		return err == nil
	}
	if tz := strings.TrimPrefix(strings.TrimSpace(os.Getenv("TZ")), ":"); known(tz) {
		return tz
	}
	if target, err := os.Readlink(localtimeLink); err == nil {
		if _, name, ok := strings.Cut(filepath.ToSlash(target), "zoneinfo/"); ok && known(name) {
			return name
		}
	}
	if b, err := os.ReadFile(timezoneFile); err == nil {
		if name := strings.TrimSpace(string(b)); known(name) {
			return name
		}
	}
	return ""
}

// TimeZoneName is the zone days and months are counted in: [dispatch] time_zone, else the host's own
// zone, else UTC. A satellite follows the server's zone instead (spending.Location).
func (c Config) TimeZoneName() string {
	if tz := strings.TrimSpace(c.Dispatch.TimeZone); tz != "" {
		return tz
	}
	if tz := HostTimeZone(); tz != "" {
		return tz
	}
	return DefaultTimeZone
}

// HandleRe is what a profile name or an owner handle may look like (it is
// written into BACKLOG.md tokens and pseudonyms).
var HandleRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// IsWork reports whether profile is the work profile.
func (c Config) IsWork(profile string) bool {
	return c.Policy().IsWork(profile)
}

// Policy is what must stay out of anything that leaves Baton for a third
// party: work projects and texts that mention a restricted term. The work
// profile name is a restricted term only when the file sets it, so the
// built-in default "work" never hides ordinary text.
func (c Config) Policy() restrict.Policy {
	return restrict.New(c.WorkProfile(), strings.TrimSpace(c.WorkProfileName) != "", c.RestrictedTerms)
}

// WorkProfile is the configured work profile name.
func (c Config) WorkProfile() string {
	if c.WorkProfileName != "" {
		return c.WorkProfileName
	}
	return DefaultWorkProfile
}

// Owner is the configured owner handle.
func (c Config) Owner() string {
	if c.OwnerHandle == "" {
		return DefaultOwnerHandle
	}
	return c.OwnerHandle
}

// OwnerName is how Baton's own texts (prompts, Telegram messages, alerts) name
// the owner: "the owner" while no owner_handle is set, else the handle with a
// capital ("alex" -> "Alex"). Use OwnerNameCap at the start of a sentence.
func (c Config) OwnerName() string {
	if strings.TrimSpace(c.OwnerHandle) == "" {
		return "the owner"
	}
	return upperFirst(c.OwnerHandle)
}

// OwnerNameCap is OwnerName with a capital first letter.
func (c Config) OwnerNameCap() string { return upperFirst(c.OwnerName()) }

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// Vault is the Obsidian vault name for obsidian:// links.
func (c Config) Vault() string {
	if c.VaultName != "" {
		return c.VaultName
	}
	return filepath.Base(c.VaultPath)
}

// Engines configures the agent engines besides Claude and Codex. Which
// engine runs which work (routing) is set in the Models view and stored in
// the state database; these are the machine's settings.
type Engines struct {
	// Bins overrides an engine's binary (engine id -> path or name on PATH).
	Bins map[string]string `toml:"bins"`
	// AntigravityPTY runs agy under a pseudo-terminal (default true: agy -p
	// is reported to hang without one).
	AntigravityPTY bool `toml:"antigravity_pty"`
	// AntigravityIdleMin kills agy after that many minutes without output;
	// AntigravityHardMin bounds a run below its size's timeout.
	AntigravityIdleMin int `toml:"antigravity_idle_min"`
	AntigravityHardMin int `toml:"antigravity_hard_min"`
}

// DefaultExcludes are base-name globs never treated as projects; the
// `excludes` key adds more.
var DefaultExcludes = []string{
	"*.tgz", "*.zip", "*-backup*", "*.baseline-*", "test", "git", "node_modules", ".venv",
}

// Home returns the user's home directory (HOME wins, for tests).
func Home() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// Default returns the built-in configuration.
func Default() Config {
	h := Home()
	return Config{
		Roots: []Root{
			{Path: filepath.Join(h, "code"), Profile: "private"},
		},
		Excludes:     append([]string(nil), DefaultExcludes...),
		VaultPath:    filepath.Join(h, "Documents", "Brain"),
		BrainLockDir: filepath.Join(h, ".cache", "baton", "brain-locks"),
		DataDir:      filepath.Join(h, ".local", "share", "baton"),
		BatonRepo:    filepath.Join(h, "code", "baton"),
		Port:         7420,
		OwnerHandle:  DefaultOwnerHandle,
		Models: Models{
			Explorer: "haiku", Reviewer: "sonnet", ReviewerDeep: "opus", ImplementerSmall: "sonnet",
			Retro: "opus", DispatchSmall: "claude-sonnet-5-5", DispatchLarge: "claude-opus-5-5", Subagent: "sonnet",
		},
		RetroDay:     "Sunday",
		RetroTime:    "21:00",
		RetroBranch:  "main",
		Dispatch:     DefaultDispatch(),
		Egress:       Egress{Listen: DefaultEgressListen},
		Engines:      Engines{Bins: map[string]string{}, AntigravityPTY: true, AntigravityIdleMin: 10, AntigravityHardMin: 60},
		Role:         RoleLocal,
		Retention:    Retention{EventDays: 90, AgentFileDays: 30, UsageRollupDays: 30, GateRunDays: 90, SessionDays: 90, OutboxMax: 50000},
		Health:       Health{DiskPercent: 85, BackupMaxAgeHours: 36, RestoreDrillMaxAgeDays: 10, DispatcherStaleMin: 10, RunOverdueMin: 30, SyncLagMin: 30},
		Orchestrator: Orchestrator{Model: "sonnet", PerMessageUSD: 0.20, DailyUSD: 5.00, InvestigateUSD: 1.00, InvestigateModel: "sonnet"},
		Telegram:     TelegramCfg{Model: "sonnet"},
		Server: ServerCfg{
			ReposDir: "/srv/baton/repos", WorktreesDir: "/srv/baton/worktrees",
			ForgejoOwner: "baton", CredentialsDir: "/etc/baton/credentials",
			AgentHome: "/srv/agent", RunnerSocket: "/run/baton-runner.sock", BatonUser: "baton", AgentUser: "baton-agent",
			RunMemoryMB: 3072, RunPidsMax: 2048,
		},
		Satellite: SatelliteCfg{WatchdogMin: 10},
	}
}

// Validate checks the role-specific settings. It does not touch the disk or
// the network.
func Validate(c Config) error {
	var missing []string
	need := func(key, v string) {
		if strings.TrimSpace(v) == "" {
			missing = append(missing, key)
		}
	}
	switch c.Role {
	case "", RoleLocal:
	case RoleServer:
		if err := validateIdentity(c.Server); err != nil {
			return err
		}
		need("server.public_host", c.Server.PublicHost)
		if c.Server.IdentityMode() == IdentityAccess {
			need("server.access_team", c.Server.AccessTeam)
			need("server.access_aud", c.Server.AccessAud)
		}
		need("server.allowed_email", c.Server.AllowedEmail)
		// access_service_client_id is optional: without it every service
		// token is refused, so the satellite link is off.
		need("server.forgejo_url", c.Server.ForgejoURL)
		// The VM's repos have no git identity of their own, so every merge,
		// bookkeeping and agent commit needs this one.
		need("git.name", c.Git.Name)
		need("git.email", c.Git.Email)
	case RoleSatellite:
		need("satellite.server_url", c.Satellite.ServerURL)
		need("satellite.device", c.Satellite.Device)
	default:
		return fmt.Errorf("role %q: want local, server or satellite", c.Role)
	}
	if len(missing) > 0 {
		return fmt.Errorf("role %s needs %s", c.Role, strings.Join(missing, ", "))
	}
	if c.Satellite.Headless && c.Role != RoleSatellite {
		return fmt.Errorf("satellite.headless needs role = %q (role is %q)", RoleSatellite, c.Role)
	}
	if c.Role == RoleSatellite {
		if err := CheckHTTPS(c.Satellite.ServerURL); err != nil {
			return fmt.Errorf("satellite.server_url: %w", err)
		}
	}
	if tz := strings.TrimSpace(c.Dispatch.TimeZone); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("dispatch.time_zone %q: %w", tz, err)
		}
	}
	if err := validateAdoptOwners(c.Server); err != nil {
		return err
	}
	if err := validateBreaker(c.Dispatch.Breaker); err != nil {
		return err
	}
	if err := validateEgress(c.Egress); err != nil {
		return err
	}
	if err := validateAgentTools(c.AgentTools); err != nil {
		return err
	}
	if c.Dispatch.MonthlyUSD < 0 || c.Dispatch.ProjectDailyUSD < 0 {
		return errors.New("dispatch.monthly_usd and dispatch.project_daily_usd must not be negative (0 = off)")
	}
	if r := c.Dispatch.ReviewCapUSD; !(r >= 0.01 && r <= 50) {
		return fmt.Errorf("dispatch.review_cap_usd %v: want at least 0.01 and at most 50", r)
	}
	if f := c.Dispatch.ReviewFixRuns; f < 0 || f > 1 {
		return fmt.Errorf("dispatch.review_fix_runs %d: want 0 (off) or 1", f)
	}
	if f := c.Dispatch.FixRuns; f < 0 || f > 1 {
		return fmt.Errorf("dispatch.fix_runs %d: want 0 (off) or 1", f)
	}
	if c.Retention.EventDays < 0 || c.Retention.AgentFileDays < 0 {
		return errors.New("retention.event_days and retention.agent_file_days must not be negative (0 keeps everything)")
	}
	if c.Retention.UsageRollupDays < 0 || c.Retention.GateRunDays < 0 || c.Retention.SessionDays < 0 || c.Retention.OutboxMax < 0 {
		return errors.New("retention.usage_rollup_days, gate_run_days, session_days and outbox_max must not be negative (0 keeps everything)")
	}
	if c.Dispatch.MinFreeDiskPercent < 0 || c.Dispatch.MinFreeDiskPercent > 90 || c.Dispatch.MinMemAvailableMB < 0 {
		return errors.New("dispatch.min_free_disk_percent wants 0 to 90 and dispatch.min_mem_available_mb must not be negative (0 turns a check off)")
	}
	if m := c.Server.RunMemoryMB; m < 0 || (m > 0 && m < 256) || c.Server.RunPidsMax < 0 || (c.Server.RunPidsMax > 0 && c.Server.RunPidsMax < 16) {
		return errors.New("server.run_memory_mb wants 0 (no limit) or at least 256, and server.run_pids_max 0 (no limit) or at least 16")
	}
	if c.Satellite.WatchdogMin < 0 || (c.Satellite.WatchdogMin > 0 && c.Satellite.WatchdogMin < 2) {
		return errors.New("satellite.watchdog_min wants 0 (off) or at least 2")
	}
	if c.Health.DispatcherStaleMin < 0 || c.Health.RunOverdueMin < 0 || c.Health.SyncLagMin < 0 {
		return errors.New("health.dispatcher_stale_min, run_overdue_min and sync_lag_min must not be negative (0 turns a check off)")
	}
	if c.Health.DiskPercent < 1 || c.Health.DiskPercent > 100 {
		return fmt.Errorf("health.disk_percent %d: want 1 to 100", c.Health.DiskPercent)
	}
	if c.Backup.PruneWeeks < 0 || c.Backup.PruneWeeks == 1 {
		return errors.New("backup.prune_weeks must be 0 (never delete) or at least 2 (the current week and the one before it)")
	}
	if c.Health.RestoreDrillMaxAgeDays < 0 {
		return errors.New("health.restore_drill_max_age_days must not be negative (0 turns the check off)")
	}
	if c.Health.BackupMaxAgeHours < 0 {
		return errors.New("health.backup_max_age_hours must not be negative (0 turns the backup age check off)")
	}
	if err := validateGit(c.Git); err != nil {
		return err
	}
	if err := validateOrchestrator(c.Orchestrator); err != nil {
		return err
	}
	if err := validateTelegram(c.Telegram); err != nil {
		return err
	}
	for key, v := range map[string]string{"work_profile_name": c.WorkProfileName, "owner_handle": c.OwnerHandle} {
		if v != "" && !HandleRe.MatchString(v) {
			return fmt.Errorf("%s %q: want lower-case letters, digits, _ or -, starting with a letter", key, v)
		}
	}
	for i, t := range c.RestrictedTerms {
		if t = strings.TrimSpace(t); len([]rune(t)) < 2 || strings.ContainsAny(t, "\r\n") {
			return fmt.Errorf("restricted_terms[%d] %q: want a word of at least 2 characters on one line", i, c.RestrictedTerms[i])
		}
	}
	if c.OwnerHandle == "agent" {
		return errors.New(`owner_handle "agent" is reserved for agent-owned items`)
	}
	for i, r := range c.Audit.Identity {
		if strings.TrimSpace(r.Profile) == "" {
			return fmt.Errorf("audit.identity[%d]: profile is required", i)
		}
		if r.Email == "" && r.NotEmail == "" && r.Name == "" {
			return fmt.Errorf("audit.identity[%d]: set email, not_email or name", i)
		}
	}
	if c.Role == RoleServer && !isASCII(c.Server.AllowedEmail) {
		return errors.New("server.allowed_email must be ASCII: login compares emails without Unicode folding")
	}
	return nil
}

// validateIdentity checks the identity mode (T-54): known, not mixed with Access keys in passkey mode, a
// public_host that can be a WebAuthn origin, and a trusted_proxy that is an IP.
func validateIdentity(s ServerCfg) error {
	switch s.IdentityMode() {
	case IdentityAccess:
	case IdentityPasskey:
		for key, v := range map[string]string{"access_team": s.AccessTeam, "access_aud": s.AccessAud,
			"access_service_client_id": s.AccessServiceClientID} {
			if strings.TrimSpace(v) != "" {
				return fmt.Errorf("server.identity = %q does not use Cloudflare Access: remove server.%s, or set identity = %q", IdentityPasskey, key, IdentityAccess)
			}
		}
		if h := strings.TrimSpace(s.PublicHost); h != "" {
			if err := checkPasskeyHost(h); err != nil {
				return err
			}
		}
	case "":
		return fmt.Errorf("role server needs server.identity: %q (Cloudflare Access in front) or %q (Baton's own passkey login behind any TLS proxy)", IdentityAccess, IdentityPasskey)
	default:
		return fmt.Errorf("server.identity %q: want %q or %q", s.Identity, IdentityAccess, IdentityPasskey)
	}
	if p := strings.TrimSpace(s.TrustedProxy); p != "" && net.ParseIP(p) == nil {
		return fmt.Errorf("server.trusted_proxy %q: want the proxy's IP address", s.TrustedProxy)
	}
	return nil
}

// checkPasskeyHost refuses a public_host that cannot be a passkey origin: it must be a bare DNS name (the
// WebAuthn RP ID, origin https://<host>), not an IP and without scheme, port or path.
func checkPasskeyHost(h string) error {
	bad := strings.ContainsAny(h, ":/@ ") || net.ParseIP(h) != nil || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".")
	if bad {
		return fmt.Errorf("server.public_host %q: passkey login needs a bare DNS name (no IP, scheme, port or path); TLS ends at the proxy", h)
	}
	return nil
}

// CheckHTTPS accepts an https URL with a host, or http to a loopback host
// (127.0.0.0/8, ::1, localhost) for tests and local tunnels. A URL that
// carries a secret (a token goes to it) must not travel in clear text.
func CheckHTTPS(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%q is not a URL: %w", raw, err)
	}
	if u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("%q: want https://host", raw)
	}
	if u.User != nil {
		return fmt.Errorf("%q: credentials in the URL are not allowed", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopback(u.Hostname()) {
			return nil
		}
	}
	return fmt.Errorf("%q: want https (http only to a loopback host)", raw)
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// DefaultDispatch returns the built-in dispatcher settings (fresh maps).
func DefaultDispatch() Dispatch {
	return Dispatch{
		Enabled:         true,
		DailyUSD:        50,
		Concurrency:     2,
		PerProject:      1,
		CodexRunsPerDay: 6,
		MaxUnreviewed:   3,
		CapUSD:          map[string]float64{"s": 3, "m": 8, "l": 15},
		TimeoutMin:      map[string]int{"s": 20, "m": 45, "l": 90},
		Notify:          true,

		MinFreeDiskPercent: 10,
		MinMemAvailableMB:  1536,
		MonthlyUSD:         300,
		ProjectDailyUSD:    20,
		Breaker:            DefaultBreaker(),
		AdaptiveCaps:       true,
		ReviewCapUSD:       1,
		FixRuns:            1,
		ReviewFixRuns:      1,
		Lessons:            true,
	}
}

// Dir is baton's config directory.
func Dir() string { return filepath.Join(Home(), ".config", "baton") }

// DefaultPath is the config file location.
func DefaultPath() string { return filepath.Join(Dir(), "config.toml") }

// PricesPath is the price table location.
func PricesPath() string { return filepath.Join(Dir(), "prices.toml") }

// StatePath is the SQLite state file inside the data dir.
func (c Config) StatePath() string { return filepath.Join(c.DataDir, "state.sqlite") }

// Load reads path over the defaults. A missing file yields Default().
func Load(path string) (Config, error) {
	c := Default()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, fmt.Errorf("read config: %w", err)
	}
	var f Config
	md, err := toml.Decode(string(b), &f)
	if err != nil {
		return c, fmt.Errorf("parse config %s: %w", path, err)
	}
	if len(f.Roots) > 0 {
		c.Roots = f.Roots
	}
	c.Excludes = mergeUnique(c.Excludes, f.Excludes)
	setStr(&c.VaultPath, f.VaultPath)
	setStr(&c.VaultName, strings.TrimSpace(f.VaultName))
	setStr(&c.BrainLockDir, f.BrainLockDir)
	setStr(&c.WorkProfileName, strings.TrimSpace(f.WorkProfileName))
	c.RestrictedTerms = f.RestrictedTerms
	setStr(&c.OwnerHandle, strings.TrimSpace(f.OwnerHandle))
	c.Audit.Identity = f.Audit.Identity
	c.VaultPathSet = md.IsDefined("vault_path")
	c.BrainLockDirSet = md.IsDefined("brain_lock_dir")
	c.OwnerHandleSet = md.IsDefined("owner_handle")
	c.BatonRepoSet = md.IsDefined("baton_repo")
	c.DispatchEnabledSet = md.IsDefined("dispatch", "enabled")
	setStr(&c.DataDir, f.DataDir)
	setStr(&c.BatonRepo, f.BatonRepo)
	setStr(&c.RetroDay, f.RetroDay)
	setStr(&c.RetroTime, f.RetroTime)
	setStr(&c.RetroBranch, f.RetroBranch)
	if md.IsDefined("port") {
		c.Port = f.Port
	}
	m := &c.Models
	setStr(&m.Explorer, f.Models.Explorer)
	setStr(&m.Reviewer, f.Models.Reviewer)
	setStr(&m.ReviewerDeep, f.Models.ReviewerDeep)
	setStr(&m.ImplementerSmall, f.Models.ImplementerSmall)
	setStr(&m.Retro, f.Models.Retro)
	setStr(&m.DispatchSmall, f.Models.DispatchSmall)
	setStr(&m.DispatchLarge, f.Models.DispatchLarge)
	setStr(&m.Subagent, f.Models.Subagent)
	mergeDispatch(&c.Dispatch, f.Dispatch, md)
	mergeEgress(&c.Egress, f.Egress, md)
	if md.IsDefined("agent_tools", "enabled") {
		c.AgentTools.Enabled = f.AgentTools.Enabled
	}
	setStr(&c.AgentTools.Listen, strings.TrimSpace(f.AgentTools.Listen))
	mergeEngines(&c.Engines, f.Engines, md)
	if md.IsDefined("retention", "event_days") {
		c.Retention.EventDays = f.Retention.EventDays
	}
	if md.IsDefined("retention", "agent_file_days") {
		c.Retention.AgentFileDays = f.Retention.AgentFileDays
	}
	for _, k := range []struct {
		key string
		dst *int
		src int
	}{
		{"usage_rollup_days", &c.Retention.UsageRollupDays, f.Retention.UsageRollupDays},
		{"gate_run_days", &c.Retention.GateRunDays, f.Retention.GateRunDays},
		{"session_days", &c.Retention.SessionDays, f.Retention.SessionDays},
		{"outbox_max", &c.Retention.OutboxMax, f.Retention.OutboxMax},
	} {
		if md.IsDefined("retention", k.key) {
			*k.dst = k.src
		}
	}
	for _, k := range []struct {
		key string
		dst *int
		src int
	}{
		{"dispatcher_stale_min", &c.Health.DispatcherStaleMin, f.Health.DispatcherStaleMin},
		{"run_overdue_min", &c.Health.RunOverdueMin, f.Health.RunOverdueMin},
		{"sync_lag_min", &c.Health.SyncLagMin, f.Health.SyncLagMin},
	} {
		if md.IsDefined("health", k.key) {
			*k.dst = k.src
		}
	}
	if md.IsDefined("health", "disk_percent") {
		c.Health.DiskPercent = f.Health.DiskPercent
	}
	if md.IsDefined("backup", "prune_weeks") {
		c.Backup.PruneWeeks = f.Backup.PruneWeeks
	}
	if md.IsDefined("health", "restore_drill_max_age_days") {
		c.Health.RestoreDrillMaxAgeDays = f.Health.RestoreDrillMaxAgeDays
	}
	if md.IsDefined("health", "backup_max_age_hours") {
		c.Health.BackupMaxAgeHours = f.Health.BackupMaxAgeHours
	}
	setStr(&c.Health.BackupDir, f.Health.BackupDir)
	setStr(&c.Orchestrator.Model, strings.TrimSpace(f.Orchestrator.Model))
	if md.IsDefined("orchestrator", "per_message_usd") {
		c.Orchestrator.PerMessageUSD = f.Orchestrator.PerMessageUSD
	}
	if md.IsDefined("orchestrator", "daily_usd") {
		c.Orchestrator.DailyUSD = f.Orchestrator.DailyUSD
	}
	setStr(&c.Orchestrator.InvestigateModel, strings.TrimSpace(f.Orchestrator.InvestigateModel))
	if md.IsDefined("orchestrator", "investigate_usd") {
		c.Orchestrator.InvestigateUSD = f.Orchestrator.InvestigateUSD
	}
	setStr(&c.Telegram.Model, strings.TrimSpace(f.Telegram.Model))
	if md.IsDefined("telegram", "merge_report_minutes") {
		c.Telegram.MergeReportMinutes = f.Telegram.MergeReportMinutes
	}
	setStr(&c.Git.Name, strings.TrimSpace(f.Git.Name))
	setStr(&c.Git.Email, strings.TrimSpace(f.Git.Email))
	if len(f.Git.NameRules) > 0 {
		c.Git.NameRules = f.Git.NameRules
	}
	setStr(&c.Role, strings.ToLower(strings.TrimSpace(f.Role)))
	sv := &c.Server
	setStr(&sv.Identity, strings.TrimSpace(f.Server.Identity))
	setStr(&sv.TrustedProxy, strings.TrimSpace(f.Server.TrustedProxy))
	setStr(&sv.PublicHost, f.Server.PublicHost)
	setStr(&sv.AccessTeam, f.Server.AccessTeam)
	setStr(&sv.AccessAud, f.Server.AccessAud)
	setStr(&sv.AllowedEmail, f.Server.AllowedEmail)
	setStr(&sv.AccessServiceClientID, f.Server.AccessServiceClientID)
	setStr(&sv.ReposDir, f.Server.ReposDir)
	setStr(&sv.WorktreesDir, f.Server.WorktreesDir)
	setStr(&sv.ForgejoURL, f.Server.ForgejoURL)
	setStr(&sv.ForgejoOwner, f.Server.ForgejoOwner)
	if len(f.Server.ForgejoAdoptOwners) > 0 {
		sv.ForgejoAdoptOwners = slices.Clone(f.Server.ForgejoAdoptOwners)
	}
	if f.Server.ForgejoPulls {
		sv.ForgejoPulls = true
	}
	if len(f.Server.ForgejoReviewers) > 0 {
		sv.ForgejoReviewers = slices.Clone(f.Server.ForgejoReviewers)
	}
	setStr(&sv.TelegramChat, f.Server.TelegramChat)
	setStr(&sv.CredentialsDir, f.Server.CredentialsDir)
	setStr(&sv.AgentHome, f.Server.AgentHome)
	setStr(&sv.RunnerSocket, f.Server.RunnerSocket)
	setStr(&sv.BatonUser, f.Server.BatonUser)
	setStr(&sv.AgentUser, f.Server.AgentUser)
	if md.IsDefined("server", "run_memory_mb") {
		sv.RunMemoryMB = f.Server.RunMemoryMB
	}
	if md.IsDefined("server", "run_pids_max") {
		sv.RunPidsMax = f.Server.RunPidsMax
	}
	if md.IsDefined("satellite", "watchdog_min") {
		c.Satellite.WatchdogMin = f.Satellite.WatchdogMin
	}
	setStr(&c.Satellite.WatchdogTelegramChat, strings.TrimSpace(f.Satellite.WatchdogTelegramChat))
	setStr(&c.Satellite.ServerURL, f.Satellite.ServerURL)
	setStr(&c.Satellite.Device, f.Satellite.Device)
	if md.IsDefined("satellite", "headless") {
		c.Satellite.Headless = f.Satellite.Headless
	}
	for i := range c.Roots {
		c.Roots[i].Path = Expand(c.Roots[i].Path)
	}
	c.VaultPath, c.DataDir, c.BatonRepo = Expand(c.VaultPath), Expand(c.DataDir), Expand(c.BatonRepo)
	c.BrainLockDir = Expand(c.BrainLockDir)
	return c, nil
}

// Expand replaces a leading ~ with the home directory.
func Expand(p string) string {
	if p == "~" {
		return Home()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(Home(), p[2:])
	}
	return p
}

// mergeEngines applies the [engines] keys present in the file.
func mergeEngines(e *Engines, f Engines, md toml.MetaData) {
	for k, v := range f.Bins {
		if v = strings.TrimSpace(v); v != "" {
			e.Bins[strings.ToLower(k)] = Expand(v)
		}
	}
	if md.IsDefined("engines", "antigravity_pty") {
		e.AntigravityPTY = f.AntigravityPTY
	}
	if f.AntigravityIdleMin > 0 {
		e.AntigravityIdleMin = f.AntigravityIdleMin
	}
	if f.AntigravityHardMin > 0 {
		e.AntigravityHardMin = f.AntigravityHardMin
	}
}

// mergeDispatch applies the keys present in the file; map keys are merged
// one by one so `cap_usd = {s = 2}` keeps the m and l defaults.
func mergeDispatch(d *Dispatch, f Dispatch, md toml.MetaData) {
	if md.IsDefined("dispatch", "enabled") {
		d.Enabled = f.Enabled
	}
	if md.IsDefined("dispatch", "notify") {
		d.Notify = f.Notify
	}
	if md.IsDefined("dispatch", "daily_usd") {
		d.DailyUSD = f.DailyUSD
	}
	if md.IsDefined("dispatch", "concurrency") {
		d.Concurrency = f.Concurrency
	}
	if md.IsDefined("dispatch", "per_project") {
		d.PerProject = f.PerProject
	}
	if md.IsDefined("dispatch", "codex_runs_per_day") {
		d.CodexRunsPerDay = f.CodexRunsPerDay
	}
	if md.IsDefined("dispatch", "min_free_disk_percent") {
		d.MinFreeDiskPercent = f.MinFreeDiskPercent
	}
	if md.IsDefined("dispatch", "min_mem_available_mb") {
		d.MinMemAvailableMB = f.MinMemAvailableMB
	}
	if md.IsDefined("dispatch", "max_unreviewed") {
		d.MaxUnreviewed = f.MaxUnreviewed
	}
	if md.IsDefined("dispatch", "monthly_usd") {
		d.MonthlyUSD = f.MonthlyUSD
	}
	if md.IsDefined("dispatch", "project_daily_usd") {
		d.ProjectDailyUSD = f.ProjectDailyUSD
	}
	if md.IsDefined("dispatch", "adaptive_caps") {
		d.AdaptiveCaps = f.AdaptiveCaps
	}
	if md.IsDefined("dispatch", "review_cap_usd") {
		d.ReviewCapUSD = f.ReviewCapUSD
	}
	if md.IsDefined("dispatch", "review_fix_runs") {
		d.ReviewFixRuns = f.ReviewFixRuns
	}
	if md.IsDefined("dispatch", "fix_runs") {
		d.FixRuns = f.FixRuns
	}
	if md.IsDefined("dispatch", "lessons") {
		d.Lessons = f.Lessons
	}
	for _, k := range []struct {
		key string
		dst *int
		src int
	}{
		{"project_failures", &d.Breaker.ProjectFailures, f.Breaker.ProjectFailures},
		{"project_skip_min", &d.Breaker.ProjectSkipMin, f.Breaker.ProjectSkipMin},
		{"infra_failures", &d.Breaker.InfraFailures, f.Breaker.InfraFailures},
		{"window_min", &d.Breaker.WindowMin, f.Breaker.WindowMin},
		{"probe_min", &d.Breaker.ProbeMin, f.Breaker.ProbeMin},
		{"probe_max_min", &d.Breaker.ProbeMaxMin, f.Breaker.ProbeMaxMin},
		{"retry_min_min", &d.Breaker.RetryMinMin, f.Breaker.RetryMinMin},
		{"retry_max_min", &d.Breaker.RetryMaxMin, f.Breaker.RetryMaxMin},
		{"retry_max", &d.Breaker.RetryMax, f.Breaker.RetryMax},
	} {
		if md.IsDefined("dispatch", "breaker", k.key) {
			*k.dst = k.src
		}
	}
	setStr(&d.TimeZone, strings.TrimSpace(f.TimeZone))
	for k, v := range f.CapUSD {
		d.CapUSD[strings.ToLower(k)] = v
	}
	for k, v := range f.TimeoutMin {
		d.TimeoutMin[strings.ToLower(k)] = v
	}
}

// mergeEgress applies the [egress] keys present in the file.
func mergeEgress(e *Egress, f Egress, md toml.MetaData) {
	if md.IsDefined("egress", "enabled") {
		e.Enabled = f.Enabled
	}
	if md.IsDefined("egress", "allow_forgejo") {
		e.AllowForgejo = f.AllowForgejo
	}
	setStr(&e.Listen, strings.TrimSpace(f.Listen))
	if md.IsDefined("egress", "allow") {
		e.Allow = slices.Clone(f.Allow)
	}
}

func setStr(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}

func mergeUnique(a, b []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(a)+len(b))
	for _, s := range append(append([]string(nil), a...), b...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ownerNameRe is a Forgejo user or organisation name as Baton accepts it in a
// repo key: it starts with a letter or digit, so it never looks like a flag
// and never contains a path separator.
var ownerNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,39}$`)

// RepoNameRe is a Forgejo repo name as Baton accepts it in a repo key.
var RepoNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// ValidRepoName reports whether name is a plain repo name (no ".git" suffix).
func ValidRepoName(name string) bool {
	return RepoNameRe.MatchString(name) && !strings.HasSuffix(name, ".git")
}

// ValidOwnerName reports whether name is usable as a Forgejo repo owner.
func ValidOwnerName(name string) bool {
	return ownerNameRe.MatchString(name) && !strings.HasSuffix(name, ".git")
}

// validateAdoptOwners checks server.forgejo_adopt_owners: valid owner names,
// no duplicates (Forgejo names are case-insensitive) and not forgejo_owner
// itself, which is the create path.
func validateAdoptOwners(sv ServerCfg) error {
	for _, r := range sv.ForgejoReviewers {
		if !ValidOwnerName(r) {
			return fmt.Errorf("server.forgejo_reviewers: %q is not a Forgejo user name", r)
		}
	}
	seen := map[string]bool{strings.ToLower(sv.ForgejoOwner): true}
	for _, o := range sv.ForgejoAdoptOwners {
		switch {
		case !ValidOwnerName(o):
			return fmt.Errorf("server.forgejo_adopt_owners: %q is not a Forgejo owner name", o)
		case strings.EqualFold(o, sv.ForgejoOwner):
			return fmt.Errorf("server.forgejo_adopt_owners: %q is server.forgejo_owner; list other organisations only", o)
		case seen[strings.ToLower(o)]:
			return fmt.Errorf("server.forgejo_adopt_owners: %q is listed twice", o)
		}
		seen[strings.ToLower(o)] = true
	}
	return nil
}

var (
	gitEmailRe    = regexp.MustCompile(`^[^\s<>@]+@[^\s<>@]+$`)
	placeholderRe = regexp.MustCompile(`^@[A-Z_]+@$`)
)

// validateGit checks [git]: both keys or neither, an address that cannot
// break a commit header, and no unfilled deploy placeholder.
var nameRuleMatchRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func validateGit(g GitCfg) error {
	for i, r := range g.NameRules {
		if !nameRuleMatchRe.MatchString(r.Match) {
			return fmt.Errorf("git.name_rule[%d].match %q: want a project name of letters, digits and - _ . only", i, r.Match)
		}
		if strings.TrimSpace(r.Name) == "" || strings.ContainsAny(r.Name, "<>\r\n") {
			return fmt.Errorf("git.name_rule[%d].name %q: want a plain name", i, r.Name)
		}
	}
	if g.Name == "" && g.Email == "" {
		return nil
	}
	if g.Name == "" || g.Email == "" {
		return errors.New("git.name and git.email go together: set both or neither")
	}
	if placeholderRe.MatchString(g.Name) || strings.ContainsAny(g.Name, "<>\r\n") {
		return fmt.Errorf("git.name %q: want a plain name", g.Name)
	}
	if !gitEmailRe.MatchString(g.Email) {
		return fmt.Errorf("git.email %q: want name@host", g.Email)
	}
	return nil
}
