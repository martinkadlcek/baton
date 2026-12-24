package connectors

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Guide tells a person what a connector is for and how to set it up: the
// UI renders it on the connector's card, so a kind added to the registry
// shows up with its help without UI changes. Text may hold {key}
// placeholders, filled from the connector's effective config (a link whose
// placeholder has no value is dropped).
type Guide struct {
	// Title is the display name.
	Title string `json:"title"`
	// Category groups cards and Setup steps: engine, git, brain, notify,
	// network, access, device, backup.
	Category string `json:"category"`
	Purpose  string `json:"purpose"`
	// Steps say how to get the secret (or set the connector up).
	Steps  []string `json:"steps,omitempty"`
	Links  []Link   `json:"links,omitempty"`
	Scopes []string `json:"scopes,omitempty"`
	// SecretLabel names the value the paste field takes; SecretHint
	// describes its shape (never an example value).
	SecretLabel string `json:"secret_label,omitempty"`
	SecretHint  string `json:"secret_hint,omitempty"`
	// Login is an interactive login that cannot run in the web process.
	Login *Login `json:"login,omitempty"`
	// Helpers name the extra buttons the card offers (telegram-chat-id,
	// forgejo-ssh).
	Helpers []string `json:"helpers,omitempty"`
}

// Link is a labelled URL.
type Link struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// Login is a terminal login the user runs: the exact command and why the
// browser cannot do it.
type Login struct {
	Command string `json:"command"`
	Why     string `json:"why"`
}

// guides holds the built-in kinds' help. A kind without an entry gets a
// generic guide (see guideFor).
var guides = map[string]Guide{
	"cloudflare-access": {
		Title: "Cloudflare Access", Category: "access",
		Purpose: "Guards the public hostname: only your email (and the satellite's service token on /api/sat/*) gets through to Baton.",
		Steps: []string{
			"Zero Trust dashboard, Access, Applications: add a self-hosted application for the public hostname.",
			"Policy 1, Allow: include your email. Policy 2, Service Auth: include the satellite's service token.",
			"Copy the application's Audience (AUD) tag and the service token's Client ID into the server's config.toml (access_aud, access_service_client_id).",
		},
		Links: []Link{{Label: "Cloudflare Zero Trust dashboard", URL: "https://one.dash.cloudflare.com/"}},
	},
	"claude": {
		Title: "Claude Code", Category: "engine",
		Purpose:     "Runs Claude Code agents on this server with your Claude subscription. The token is sent to each Claude run only.",
		Steps:       []string{"On a computer where Claude Code is installed and logged in to your plan, run: claude setup-token", "Follow the browser login it opens.", "Copy the long-lived token it prints and paste it below. It is stored write-only and never shown again."},
		SecretLabel: "Claude Code OAuth token", SecretHint: "one line, starts with sk-ant-",
	},
	"codex": {
		Title: "Codex", Category: "engine",
		Purpose: "Runs OpenAI Codex agents with your ChatGPT plan.",
		Login: &Login{
			Command: `sudo -u baton-runner sh -eu
t="$(mktemp -d)"
printf 'cli_auth_credentials_store = "file"\n' >"$t/config.toml"
CODEX_HOME="$t" HOME="$t" codex login --device-auth
install -m 0600 "$t/auth.json" /var/lib/baton-runner/codex-auth.json.new
mv -f /var/lib/baton-runner/codex-auth.json.new /var/lib/baton-runner/codex-auth.json
rm -rf "$t"; exit`,
			Why: "The Codex login belongs to the agent runner (user baton-runner), which Baton's web process cannot write to by design: " +
				"a web bug must never be able to swap the agents' login. Run this in an SSH session on the server; codex prints a URL and a code to open in your browser.",
		},
	},
	"forgejo": {
		Title: "Forgejo", Category: "git",
		Purpose: "The server's git host: Baton creates repos there over the API and pushes agent branches and main over SSH.",
		Steps: []string{
			"Log in to Forgejo as the bot user Baton acts as (a member of the organisation, without admin rights).",
			"Settings, Applications, Generate new token, with the scopes below. Paste it here.",
			"Generate Baton's SSH key below and add its public key to the bot user (Settings, SSH / GPG keys; not a deploy key).",
			"Pin Forgejo's SSH host key: paste the SHA256 fingerprint Forgejo shows (Site administration, or ssh-keygen -lf on its host key; ed25519, ecdsa or rsa of at least 3072 bits) and confirm the port and key type that match.",
		},
		Links:       []Link{{Label: "Forgejo token page", URL: "{url}/user/settings/applications"}, {Label: "Forgejo SSH keys", URL: "{url}/user/settings/keys"}},
		Scopes:      []string{"write:repository", "write:organization", "read:user"},
		SecretLabel: "Forgejo API token", SecretHint: "40 hex characters",
		Helpers: []string{"forgejo-ssh"},
	},
	"tailscale": {
		Title: "Tailscale", Category: "network",
		Purpose:     "The private network between the server, Forgejo and your devices.",
		Steps:       []string{"Only needed to join a new machine to the tailnet. Admin console, Settings, Keys: generate an auth key (one-off, pre-approved)."},
		Links:       []Link{{Label: "Tailscale auth keys", URL: "https://login.tailscale.com/admin/settings/keys"}},
		SecretLabel: "Tailscale auth key", SecretHint: "starts with tskey-auth-",
	},
	"syncthing": {
		Title: "Syncthing", Category: "brain",
		Purpose:     "Keeps the brain vault in sync between your computer and the server.",
		Steps:       []string{"Open the Syncthing GUI of this server, Actions, Settings, General: copy the API key.", "Set folder_id to the vault folder's ID (for example vault)."},
		SecretLabel: "Syncthing GUI API key", SecretHint: "one line, letters and digits",
	},
	"brain": {
		Title: "Brain vault", Category: "brain",
		Purpose: "Your Obsidian vault: agents read the project's brain note, Baton writes decisions and logs to it.",
		Steps:   []string{"Set vault_path to the synced vault folder on this machine."},
	},
	"discord": {
		Title: "Discord", Category: "notify",
		Purpose:     "Sends Baton's messages to a Discord channel. It only sends: nothing written in Discord reaches Baton.",
		Steps:       []string{"In Discord open the channel's settings, Integrations, Webhooks, New Webhook.", "Press Copy Webhook URL and paste it below. Anyone in that channel can read the messages, security alerts among them: use a private channel."},
		Links:       []Link{{Label: "Discord: about webhooks", URL: "https://support.discord.com/hc/en-us/articles/228383668"}},
		SecretLabel: "Webhook URL", SecretHint: "starts with https://discord.com/api/webhooks/",
	},
	"slack": {
		Title: "Slack", Category: "notify",
		Purpose:     "Sends Baton's messages to a Slack channel. It only sends: nothing written in Slack reaches Baton.",
		Steps:       []string{"Create a Slack app for your workspace and turn on Incoming Webhooks.", "Press Add New Webhook to Workspace, pick a private channel (everyone in it reads the messages, security alerts among them), copy the URL and paste it below."},
		Links:       []Link{{Label: "Your Slack apps", URL: "https://api.slack.com/apps"}},
		SecretLabel: "Webhook URL", SecretHint: "starts with https://hooks.slack.com/services/",
	},
	"mattermost": {
		Title: "Mattermost", Category: "notify",
		Purpose:     "Sends Baton's messages to a channel on your Mattermost server. It only sends: nothing written in Mattermost reaches Baton.",
		Steps:       []string{"In Mattermost open the product menu, Integrations, Incoming Webhooks, Add Incoming Webhook (an administrator may have to allow it).", "Pick a private channel (everyone in it reads the messages, security alerts among them), copy the URL and paste it below."},
		Links:       []Link{{Label: "Mattermost: incoming webhooks", URL: "https://developers.mattermost.com/integrate/webhooks/incoming/"}},
		SecretLabel: "Webhook URL", SecretHint: "looks like https://<server>/hooks/<key>",
	},
	"ntfy": {
		Title: "ntfy", Category: "notify",
		Purpose:     "Push notifications on your phone or desktop through ntfy.sh or your own ntfy server. No account needed.",
		Steps:       []string{"Install the ntfy app and subscribe to a topic with a long random name: on ntfy.sh anyone who knows the name can read the messages, security alerts among them.", "Paste the topic's address below."},
		Links:       []Link{{Label: "ntfy", URL: "https://ntfy.sh/"}},
		SecretLabel: "Topic address", SecretHint: "the server and the topic, starts with https://",
	},
	"gotify": {
		Title: "Gotify", Category: "notify",
		Purpose:     "Push notifications through your own Gotify server.",
		Steps:       []string{"In Gotify open Apps, Create Application, and name it Baton.", "Set server (https://...), then paste that application's token below. Changing the server later removes the token: paste it again."},
		Links:       []Link{{Label: "Gotify: pushing messages", URL: "https://gotify.net/docs/pushmsg"}},
		SecretLabel: "Application token", SecretHint: "one line, from the Apps page",
	},
	"matrix": {
		Title: "Matrix", Category: "notify",
		Purpose:     "Sends Baton's messages to a Matrix room (Element and other clients). It only sends, and it does not encrypt: use a room without end-to-end encryption.",
		Steps:       []string{"Make a separate Matrix account for Baton and invite it to a private room; accept the invitation as that account.", "Set homeserver (https://...) and room_id (Room settings, Advanced, Internal room ID).", "Changing the homeserver later removes the token: paste it again. Copy that account's access token (Element: Settings, Help & About, Advanced) and paste it below."},
		SecretLabel: "Access token", SecretHint: "one line, of Baton's own Matrix account",
	},
	"webhook": {
		Title: "Webhook", Category: "notify",
		Purpose:     "Posts every message as JSON ({\"source\": \"baton\", \"text\": \"...\"}) to an address of yours, for example Home Assistant, n8n or a small script.",
		Steps:       []string{"Make an address that accepts a POST request, and paste it below. It must use https; http works only to this computer, where a program on the same port could read the messages."},
		SecretLabel: "Address", SecretHint: "starts with https://",
	},
	"telegram": {
		Title: "Telegram", Category: "notify",
		Purpose: "Two-way chat with Baton: it messages you when a run is blocked, a decision waits, a Mac command failed or a login is locked, sums up the runs ready for review, and you can write to it to ask for the status, propose work or file a task with /add. Tasks filed from Telegram wait for Run in the browser.",
		Steps: []string{
			"Open @BotFather in Telegram, send /newbot, pick a name and a username ending in bot.",
			"BotFather replies with the bot token: paste it below.",
			"Press Find my chat ID, send the one-time word it shows to your new bot (press Start first if asked), then press I sent it and pick your chat. Baton obeys only that chat and the person who sent the word.",
		},
		Links:       []Link{{Label: "Open @BotFather", URL: "https://t.me/BotFather"}},
		SecretLabel: "Bot token", SecretHint: "digits, a colon, then about 35 letters (from BotFather)",
		Helpers: []string{"telegram-chat-id", "telegram-twoway"},
	},
	"satellite": {
		Title: "Satellite", Category: "device",
		Purpose: "A computer of yours that runs agents for its own projects and reports to this server. Add one under Devices.",
	},
	"backup": {
		Title: "Backups", Category: "backup",
		Purpose: "Encrypted nightly backups of the database and credentials, pushed to a git repo only the server's backup key can write.",
		Steps: []string{
			"On your computer: age-keygen -pq=false -o baton-backup.key (-pq=false: age 1.4 makes post-quantum keys by default, which the server's age 1.2.1 cannot use; keep this private key off the server; deploy/backup-key.sh store puts it into Vaultwarden, check confirms it matches this public key).",
			"Paste the public key it prints (age1...) below. The server encrypts to it and can never decrypt.",
			"Clone the backup repo to dir with the backup deploy key and enable baton-backup.timer (see deploy/README.md, Backups).",
		},
		Links:       []Link{{Label: "age (file encryption)", URL: "https://github.com/FiloSottile/age"}},
		SecretLabel: "age public key", SecretHint: "starts with age1",
	},
}

// guideFor returns the guide of a connector with its placeholders filled.
func guideFor(k *kind, cfg map[string]string) *Guide {
	g, ok := guides[k.name]
	if !ok {
		g = Guide{Title: k.name, Category: "other", Purpose: "Connector " + k.name + "."}
		if k.secret != "" {
			g.SecretLabel = "Secret"
		}
	}
	g.Links = append([]Link(nil), g.Links...)
	links := g.Links[:0]
	for _, l := range g.Links {
		if u, ok := fill(l.URL, cfg); ok {
			l.URL = u
			links = append(links, l)
		}
	}
	g.Links = links
	return &g
}

var placeholder = regexp.MustCompile(`\{([a-z_]+)\}`)

// fill replaces {key} with cfg[key] (trailing slash trimmed); ok is false
// when a key has no value.
func fill(s string, cfg map[string]string) (string, bool) {
	ok := true
	out := placeholder.ReplaceAllStringFunc(s, func(m string) string {
		v := strings.TrimRight(cfg[m[1:len(m)-1]], "/")
		if v == "" {
			ok = false
		}
		return v
	})
	return out, ok
}

// secretChecks reject a pasted value that cannot be right, before it is
// stored. The message never holds the value.
var secretChecks = map[string]func(string) error{
	"telegram": matchOr(regexp.MustCompile(`^[0-9]{5,}:[A-Za-z0-9_-]{30,}$`), "a bot token looks like 123456789:AA... (digits, a colon, about 35 letters); copy it again from BotFather"),
	"backup":   matchOr(regexp.MustCompile(`^age1[0-9a-z]{50,}$`), "an age public key starts with age1; paste the public key, never the AGE-SECRET-KEY"),
}

func matchOr(re *regexp.Regexp, msg string) func(string) error {
	return func(s string) error {
		if !re.MatchString(s) {
			return errors.New(msg)
		}
		return nil
	}
}

// maxSecretBytes bounds a secret set through the API.
const maxSecretBytes = 8 << 10

// CheckSecret validates a value before SetSecret stores it: one line, no
// spaces or control characters, at most 8 KiB, and the kind's own format.
func CheckSecret(name, value string) error {
	k, ok := resolve(name)
	if !ok {
		return fmt.Errorf("%w %q", ErrUnknown, name)
	}
	return checkSecret(k.name, value)
}

// checkSecret is CheckSecret for a resolved kind name.
func checkSecret(kindName, value string) error {
	switch {
	case value == "":
		return fmt.Errorf("%w: the value is empty", ErrBadConfig)
	case len(value) > maxSecretBytes:
		return fmt.Errorf("%w: the value is longer than 8 KiB", ErrBadConfig)
	case strings.ContainsFunc(value, func(c rune) bool { return c <= ' ' || c == 0x7f }):
		return fmt.Errorf("%w: the value must be one line without spaces (check the copy)", ErrBadConfig)
	case strings.HasPrefix(value, "AGE-SECRET-KEY"):
		return fmt.Errorf("%w: that is a private key; paste only the public key", ErrBadConfig)
	}
	if chk := secretChecks[kindName]; chk != nil {
		if err := chk(value); err != nil {
			return fmt.Errorf("%w: %s", ErrBadConfig, err.Error())
		}
	}
	return nil
}

// backupFresh is how recent the newest backup must be for an ok test.
const backupFresh = 36 * time.Hour

// testBackup checks the recipient's shape, that dir is a clone, and the
// age of the newest encrypted backup in it.
func testBackup(r *Registry, _ context.Context, in *testInput) (bool, string) {
	if err := checkSecret("backup", in.secret); err != nil {
		return false, "recipient: " + strings.TrimPrefix(err.Error(), ErrBadConfig.Error()+": ")
	}
	dir := in.cfg["dir"]
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return false, "recipient set; " + dir + " is not a clone of the backup repo yet (see deploy/README.md, Backups)"
	}
	files, _ := filepath.Glob(filepath.Join(dir, "baton-*.age"))
	if len(files) == 0 {
		return false, "recipient set; no backup yet: start baton-backup.service or run baton backup --to " + dir
	}
	sort.Strings(files)
	newest := files[len(files)-1]
	fi, err := os.Stat(newest)
	if err != nil {
		return false, "newest backup unreadable: " + err.Error()
	}
	age := r.now().Sub(fi.ModTime()).Round(time.Minute)
	if age > backupFresh {
		return false, fmt.Sprintf("newest backup %s is %s old (is baton-backup.timer enabled?)", filepath.Base(newest), age)
	}
	return true, fmt.Sprintf("newest backup %s, %s old, %d kept", filepath.Base(newest), age, len(files))
}
