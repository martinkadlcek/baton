package web

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"baton/internal/agents"
	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/dispatch"
	"baton/internal/notify"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/settings"
)

// AuthState is the server login's state for the Setup checklist.
type AuthState struct {
	Passkeys     int
	TOTP         bool
	RecoveryLeft int
}

// Setup step states.
const (
	StepDone     = "done"
	StepTodo     = "todo"
	StepAttn     = "attention" // set up but failing
	StepOptional = "optional"  // not needed to run agents; recommended
)

// stepAction is a step's one primary button. Kind says what the UI does:
// "go" opens Route (a view, with Anchor), "command" shows Command with a
// Copy button, "connectors" opens the step's connector cards inline,
// "add-device" starts the Add device flow, "link" opens Href.
type stepAction struct {
	Kind    string `json:"kind"`
	Label   string `json:"label"`
	Route   string `json:"route,omitempty"`
	Anchor  string `json:"anchor,omitempty"`
	Command string `json:"command,omitempty"`
	Href    string `json:"href,omitempty"`
}

type setupStep struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	// Required steps count towards completion; optional ones never block it.
	Required bool   `json:"required"`
	Detail   string `json:"detail"`
	// Connectors are the connector cards the step shows inline.
	Connectors []string   `json:"connectors,omitempty"`
	Action     stepAction `json:"action"`
	// Secondary is a second, quieter button (e.g. the Models view).
	Secondary *stepAction `json:"secondary,omitempty"`
	// Command is an extra copy-ready terminal command for this step.
	Command string `json:"command,omitempty"`
}

// setup is GET /api/setup: the checklist from a fresh install to the
// first agent run, with each step's live state and one primary action.
func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	var steps []setupStep
	ctx := r.Context()
	switch s.Cfg.Role {
	case config.RoleServer:
		steps = s.serverSteps(ctx)
	case config.RoleSatellite:
		steps = s.satelliteSteps(ctx)
	default:
		steps = s.localSteps(ctx)
	}
	done, total, complete := 0, 0, true
	for _, st := range steps {
		if !st.Required {
			continue
		}
		total++
		if st.Status == StepDone {
			done++
		} else {
			complete = false
		}
	}
	writeJSON(w, map[string]any{"role": roleOf(s.Cfg), "steps": steps, "done": done, "total": total, "complete": complete})
}

func roleOf(c config.Config) string {
	if c.Role == "" {
		return config.RoleLocal
	}
	return c.Role
}

func (s *Server) serverSteps(ctx context.Context) []setupStep {
	conns := map[string]connectors.Status{}
	var engines []string
	if s.Connectors != nil {
		for _, c := range s.Connectors.List() {
			conns[c.Name] = c
			if c.Guide != nil && c.Guide.Category == "engine" {
				engines = append(engines, c.Name)
			}
		}
	}
	steps := []setupStep{s.loginStep()}
	steps = append(steps, s.engineStep(ctx, connectorStep("engine", "At least one engine ready", true, conns, engines, true,
		"An engine is the agent CLI that does the work (Claude Code, Codex, Gemini, OpenCode...).")))
	steps = append(steps, connectorStep("forgejo", "Forgejo: API token, SSH key, pinned host key", true, conns, []string{"forgejo"}, false,
		"Where the server keeps its repos and pushes agent branches."))
	steps = append(steps, s.runnerStep())
	steps = append(steps, connectorStep("brain", "Brain vault and Syncthing", false, conns, []string{"brain", "syncthing"}, false,
		"Agents read the project's brain note; Syncthing keeps the vault in step with your computer."))
	steps = append(steps, s.devicesStep())
	steps = append(steps, s.protectionStep())
	steps = append(steps, connectorStep("notify", "Notifications (Telegram, Discord, Slack, Mattermost, ntfy, Gotify, Matrix, webhook)", false, conns,
		append([]string{"telegram"}, notify.ChannelKinds...), true,
		"A message when a run waits for review or a decision waits for you."))
	steps = append(steps, connectorStep("backup", "Encrypted backups", false, conns, []string{"backup"}, false,
		"Nightly encrypted copy of the database and credentials."))
	steps = append(steps, s.firstRunStep())
	return steps
}

func (s *Server) loginStep() setupStep {
	st := setupStep{ID: "login", Title: "Sign-in: passkey, TOTP fallback, recovery codes", Required: true,
		Action: stepAction{Kind: "go", Label: "Open security settings", Route: "settings", Anchor: "set-security"}}
	if s.Auth == nil {
		st.Status, st.Detail = StepTodo, "login state unavailable"
		return st
	}
	a, err := s.Auth()
	if err != nil {
		st.Status, st.Detail = StepAttn, "login state unreadable: "+err.Error()
		return st
	}
	passkeyMode := s.Cfg.Server.IdentityMode() == config.IdentityPasskey
	st.Detail = fmt.Sprintf("%d passkey(s), TOTP %s, %d recovery code(s) left", a.Passkeys, map[bool]string{true: "on", false: "off"}[a.TOTP], a.RecoveryLeft)
	if passkeyMode {
		// without Cloudflare Access an authenticator code does not sign in (T-54): nothing to ask for
		st.Title = "Sign-in: passkeys and recovery codes"
		st.Detail = fmt.Sprintf("%d passkey(s), %d recovery code(s) left", a.Passkeys, a.RecoveryLeft)
	}
	switch {
	case a.Passkeys == 0:
		st.Status, st.Action.Label = StepTodo, "Add a passkey"
	case !a.TOTP && !passkeyMode:
		st.Status = StepTodo
		st.Action = stepAction{Kind: "command", Label: "Copy the TOTP reset command", Command: "sudo -u baton -H baton auth reset-totp"}
	case a.RecoveryLeft == 0:
		st.Status, st.Action.Label = StepAttn, "Generate recovery codes"
	default:
		st.Status = StepDone
	}
	return st
}

// connectorStep is done when every named connector (any, with anyOK) last
// tested ok; a connector that was tested and failed makes it attention.
func connectorStep(id, title string, required bool, conns map[string]connectors.Status, names []string, anyOK bool, why string) setupStep {
	st := setupStep{ID: id, Title: title, Required: required, Connectors: names,
		Action: stepAction{Kind: "connectors", Label: "Set up"}}
	var ok, failing []string
	for _, n := range names {
		switch conns[n].Status {
		case connectors.StatusOK:
			ok = append(ok, n)
		case connectors.StatusFailing:
			failing = append(failing, n)
		}
	}
	done := len(names) > 0 && len(ok) == len(names)
	if anyOK {
		done = len(ok) > 0
	}
	switch {
	case done:
		st.Status, st.Detail, st.Action.Label = StepDone, why+" Ready: "+strings.Join(ok, ", ")+".", "Review"
	case len(failing) > 0:
		st.Status, st.Detail, st.Action.Label = StepAttn, why+" Failing: "+strings.Join(failing, ", ")+".", "Fix"
	case !required:
		st.Status, st.Detail = StepOptional, why+" Not set up yet."
	default:
		st.Status, st.Detail = StepTodo, why+" Not set up yet."
	}
	if len(names) == 0 {
		st.Detail = why + " No connector of this kind is registered."
	}
	return st
}

func (s *Server) runnerStep() setupStep {
	st := setupStep{ID: "runner", Title: "Agent runner (agents run as their own user)", Required: true,
		Action: stepAction{Kind: "command", Label: "Copy the start command", Command: "sudo systemctl enable --now baton-runner.socket baton-runner"}}
	state, detail := s.runnerStatus(s.now())
	st.Detail = "baton-runner executes every agent as user baton-agent, away from Baton's secrets. " + detail
	switch state {
	case RunnerOn:
		st.Status, st.Detail = StepDone, "baton-runner answers."
		st.Action = stepAction{Kind: "go", Label: "See running agents", Route: "agents"}
	case RunnerOff:
		st.Status = StepTodo
	default:
		st.Status = StepAttn
		st.Action.Command = "sudo systemctl restart baton-runner.socket baton-runner && journalctl -u baton-runner -n 50"
		st.Action.Label = "Copy the restart command"
	}
	return st
}

func (s *Server) devicesStep() setupStep {
	st := setupStep{ID: "devices", Title: "Your computers (satellites)", Required: false,
		Action: stepAction{Kind: "add-device", Label: "Add device"}}
	devs, err := (&satellite.Server{DB: s.DB}).Devices()
	if err != nil {
		st.Status, st.Detail = StepAttn, "devices unreadable: "+err.Error()
		return st
	}
	active, online := 0, 0
	for _, d := range devs {
		if d.Revoked {
			continue
		}
		active++
		if d.LastSeen != nil && satellite.DeviceOnline(*d.LastSeen, s.now(), SatelliteOnline) {
			online++
		}
	}
	if active == 0 {
		st.Status, st.Detail = StepOptional, "Pair a computer so its projects, costs and decisions show up here and it runs its own agents."
	} else {
		st.Status, st.Detail = StepDone, fmt.Sprintf("%d paired, %d online now.", active, online)
	}
	if s.Cfg.Server.AccessServiceClientID == "" && s.Cfg.Server.IdentityMode() != config.IdentityPasskey {
		// behind Cloudflare Access a device needs a service token; without Access (T-54) its device token is enough
		st.Status = StepAttn
		st.Detail = "server.access_service_client_id is not set, so Cloudflare Access lets no device through. Create a service token " +
			"(Zero Trust, Access, Service Auth), add it to the Access application's Service Auth policy, put its Client ID in config.toml and restart baton."
	}
	return st
}

func (s *Server) firstRunStep() setupStep {
	st := setupStep{ID: "first-run", Title: "First agent run", Required: true,
		Action: stepAction{Kind: "go", Label: "Open the board", Route: "board"}}
	runs, err := dispatch.ListRuns(s.DB)
	if err != nil {
		st.Status, st.Detail = StepAttn, "runs unreadable: "+err.Error()
		return st
	}
	for _, r := range runs {
		if r.State == dispatch.StateReview || r.State == dispatch.StateMerged || r.State == dispatch.StateRunning {
			st.Status, st.Detail = StepDone, fmt.Sprintf("%d run(s) so far; the latest is %s.", len(runs), r.ID)
			st.Action = stepAction{Kind: "go", Label: "See runs", Route: "agents"}
			return st
		}
	}
	st.Status = StepTodo
	st.Detail = "Add a small item with owner agent and size s, move it to Ready and press Run. Review it, then Merge."
	if len(runs) > 0 {
		st.Status = StepAttn
		st.Detail = fmt.Sprintf("%d run(s), none reached review yet; open the board to see why and press Retry.", len(runs))
	}
	return st
}

func (s *Server) localSteps(ctx context.Context) []setupStep {
	steps := []setupStep{s.engineStep(ctx, s.localEngineStep()), s.hooksStep(), s.trackStep(), s.vaultStep(), s.dispatchStep(), s.firstRunStep()}
	return steps
}

func (s *Server) satelliteSteps(ctx context.Context) []setupStep {
	link := setupStep{ID: "server-link", Title: "Connected to the server", Required: true,
		Action:  stepAction{Kind: "command", Label: "Copy the join command", Command: "baton satellite join --server " + s.Cfg.Satellite.ServerURL + " --code <code from Add device>"},
		Command: "baton satellite access   # only when the server is behind Cloudflare Access: service token id and secret on stdin, one per line"}
	l := satellite.Link(s.DB)
	switch {
	case l.Connected:
		link.Status, link.Detail = StepDone, "The server answers this computer's pushes."
		link.Action, link.Command = stepAction{Kind: "go", Label: "See the network", Route: "network"}, ""
	case !l.LastFail.IsZero():
		link.Status, link.Detail = StepAttn, "The server does not answer: "+l.Error
	default:
		link.Status, link.Detail = StepTodo, "On the server: Settings, Devices, Add device. Then run the two commands here."
	}
	steps := []setupStep{link, s.engineStep(ctx, s.localEngineStep()), s.hooksStep(), s.trackStep(), s.dispatchStep()}
	return steps
}

// engineStep settles the engine step with the Models view's readiness
// (EnginesReady): done when an enabled engine can run, with the Models view
// as the place to see why not. base is the role's step without it.
func (s *Server) engineStep(ctx context.Context, base setupStep) setupStep {
	if s.EnginesReady == nil {
		return base
	}
	models := &stepAction{Kind: "go", Label: "Open Models", Route: "models"}
	if ready := s.EnginesReady(ctx); len(ready) > 0 {
		base.Status = StepDone
		base.Detail = "Ready and enabled: " + strings.Join(ready, ", ") + ". Routing and fallbacks are in Models."
		base.Action, base.Secondary, base.Command = *models, nil, ""
		return base
	}
	if base.Status == StepDone {
		base.Status = StepTodo
	}
	base.Detail += " Models shows which engines are enabled and what each one still needs."
	if base.Action.Kind == "connectors" {
		base.Secondary = models
	} else {
		base.Secondary, base.Action = &base.Action, *models
	}
	return base
}

func (s *Server) localEngineStep() setupStep {
	st := setupStep{ID: "engine", Title: "At least one engine installed and logged in", Required: true}
	var found []string
	for _, bin := range []string{"claude", "codex"} {
		if _, err := exec.LookPath(bin); err == nil {
			found = append(found, bin)
		}
	}
	if len(found) > 0 {
		st.Status = StepDone
		st.Detail = "On PATH: " + strings.Join(found, ", ") + ". Baton runs them with their own login."
		st.Action = stepAction{Kind: "command", Label: "Copy the login check", Command: "claude -p ok --max-budget-usd 0.05"}
		return st
	}
	st.Status = StepTodo
	st.Detail = "Install Claude Code or Codex and log in once in a terminal."
	st.Action = stepAction{Kind: "command", Label: "Copy the install command", Command: "npm install -g @anthropic-ai/claude-code && claude"}
	st.Command = "npm install -g @openai/codex && codex login"
	return st
}

func (s *Server) hooksStep() setupStep {
	st := setupStep{ID: "hooks", Title: "Claude Code hooks (live agent state, costs)", Required: false,
		Action: stepAction{Kind: "command", Label: "Copy the install command", Command: "baton hooks install"}}
	hs, err := agents.ClaudeHooksStatus(s.claudeSettings())
	if err == nil && len(hs.Missing) == 0 {
		st.Status, st.Detail = StepDone, "Installed in Claude Code's settings."
		return st
	}
	st.Status, st.Detail = StepOptional, "Without them Baton sees Claude sessions only after they end."
	return st
}

func (s *Server) trackStep() setupStep {
	st := setupStep{ID: "track", Title: "Projects tracked", Required: true,
		Action: stepAction{Kind: "go", Label: "Choose projects", Route: "settings", Anchor: "set-new"}}
	tr := projects.TrackTracked
	list, err := projects.List(s.DB, projects.Filter{Track: &tr})
	if err != nil {
		st.Status, st.Detail = StepAttn, "projects unreadable: "+err.Error()
		return st
	}
	if len(list) == 0 {
		st.Status = StepTodo
		st.Detail = "Track at least one git project under your roots; `baton init <path>` adds BACKLOG.md and the pre-commit hook."
		st.Command = "baton init ~/path/to/project"
		return st
	}
	st.Status, st.Detail = StepDone, fmt.Sprintf("%d tracked.", len(list))
	return st
}

func (s *Server) vaultStep() setupStep {
	st := setupStep{ID: "brain", Title: "Brain vault", Required: false,
		Action: stepAction{Kind: "go", Label: "Open the brain", Route: "brain"}}
	if s.Cfg.VaultPath == "" {
		st.Status, st.Detail = StepOptional, "Set vault_path in ~/.config/baton/config.toml to your Obsidian vault."
		return st
	}
	if s.vaultAbsentButOptional() {
		st.Status, st.Detail = StepOptional, "No brain vault on this computer, and none is needed to run Baton. To use an Obsidian vault, set vault_path in ~/.config/baton/config.toml and restart baton serve."
		return st
	}
	if fi, err := os.Stat(s.Cfg.VaultPath); err != nil || !fi.IsDir() {
		st.Status, st.Detail = StepAttn, s.Cfg.VaultPath+" is not a folder on this computer."
		return st
	}
	st.Status, st.Detail = StepDone, s.Cfg.VaultPath
	return st
}

func (s *Server) dispatchStep() setupStep {
	st := setupStep{ID: "dispatch", Title: "Dispatcher on (agents pick up Ready @agent items)", Required: false,
		Action: stepAction{Kind: "go", Label: "Open dispatch settings", Route: "settings", Anchor: "set-dispatch"}}
	if !s.Cfg.Dispatch.Enabled {
		st.Status = StepOptional
		st.Detail = "Off in config: Run starts items by hand. To let agents start on their own, set [dispatch] enabled = true in ~/.config/baton/config.toml and restart baton serve."
		return st
	}
	st.Status, st.Detail = StepDone, "On."
	if st2, err := s.dispatchState(s.now()); err == nil && st2.Paused {
		st.Status, st.Detail = StepAttn, "Paused: press Resume."
		if note := settings.Get(s.DB, settings.KeyDispatchPauseNote, ""); note != "" {
			st.Detail = "Paused (" + note + "). The budgets are in Settings, Spending; Resume is in the dispatch panel there and in Activity, Agents."
		}
	}
	return st
}
