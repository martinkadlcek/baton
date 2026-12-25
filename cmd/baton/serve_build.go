package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"baton/internal/alerts"
	"baton/internal/auth"
	"baton/internal/autopilot"
	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/gitsync"
	"baton/internal/lessons"
	"baton/internal/mcpserver"
	"baton/internal/notify"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/retro"
	"baton/internal/review"
	"baton/internal/routines"
	"baton/internal/safego"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/state"
	"baton/internal/telegram"
	"baton/internal/usage"
	"baton/internal/web"
)

// Intervals of the stage-3 loops.
const (
	syncEvery      = 60 * time.Second // Forgejo sync of server-homed projects
	exportEvery    = 15 * time.Second // satellite: local changes into the outbox
	syncthingEvery = 5 * time.Minute  // server: Syncthing connector check
)

// serveDeps are the collaborators tests replace; zero values mean the real
// ones.
type serveDeps struct {
	// Creds is the credential store; nil = credentials.Default(cfg).
	Creds credentials.Store
	// Runner and Check run agents and gates in process; nil = the real ones.
	// In the server role a Runner replaces the runner service (tests of the
	// in-process path) unless Remote is set too.
	Runner func(tool string) dispatch.Runner
	Check  func(ctx context.Context, root string) (bool, string)
	// Remote replaces the server role's runner client (tests run the
	// runner in process on a temp socket).
	Remote dispatch.Remote
	// HTTP is used for Cloudflare Access keys, the Forgejo API, Telegram,
	// connector tests and the satellite's calls; nil = package defaults.
	HTTP *http.Client
	// Notify replaces the role's notifier (osascript, or Telegram on the
	// server); nil = notify.For.
	Notify notify.Sender
	// Interval of the satellite push, poll and export loops; 0 = 15 s.
	Interval time.Duration
	// SyncEvery is the Forgejo sync interval; 0 = 60 s.
	SyncEvery time.Duration
	// InformEvery and InformCoalesce are the Telegram informer's scan interval and burst window;
	// 0 = 5 s and 15 s.
	InformEvery, InformCoalesce time.Duration
	// AutopilotEvery is the autopilot's scan interval; 0 = 30 s.
	AutopilotEvery time.Duration
	// LessonsEvery is how often finished runs are looked for to learn from; 0 = 2 min.
	LessonsEvery time.Duration
}

// serve is one assembled baton serve: the HTTP handler and the loops of its
// role.
type serve struct {
	cfg     config.Config
	web     *web.Server
	handler http.Handler
	d       *dispatch.Dispatcher
	rt      *web.Runtime
	loops   []func(context.Context)
	closers []func(context.Context) error
	// waits are waited for (bounded) after the loops, before the closers close the stores.
	waits   []func()
	running sync.WaitGroup // the loops started by start
	// onBacklog is told of every BACKLOG.md change (server role: the
	// Bookkeeper); nil = none.
	onBacklog func(projects.Project)

	// routines is the scheduler of routines (local and server role); nil in the satellite role.
	routines *routines.Service

	// autopilot judges finished runs and auto-merges the approved ones (server role); nil elsewhere.
	autopilot *autopilot.Service

	// Server role.
	tgBot    *telegram.Bot
	tgInform *telegram.Informer
	// tgMerges folds the autopilot's merge reports into one summary per window (T-66).
	tgMerges *telegram.MergeDigest
	auth     *auth.Store
	sat      *satellite.Server
	syncer   *gitsync.Syncer
	repos    *gitsync.Repos
	book     *gitsync.Bookkeeper
	// Satellite role.
	client   *satellite.Client
	exporter *satellite.Exporter
}

// buildServe assembles serve for the configured role. The local role is
// exactly the stage-2 serve; server and satellite add their parts.
func buildServe(ctx context.Context, e *env, log *slog.Logger, port int, deps serveDeps) (*serve, error) {
	cfg := e.cfg
	started := time.Now()
	rt := &web.Runtime{}
	refresh(ctx, e, log, rt)
	prices, err := usage.LoadPrices(config.PricesPath())
	if err != nil {
		return nil, err
	}
	pricesFn := func() (usage.Prices, error) { return prices, nil }
	v := brain.Open(cfg.VaultPath, cfg.BrainLockDir)
	rd := e.retroDeps()
	creds := deps.Creds
	if creds == nil && cfg.Role != config.RoleLocal {
		creds = credentials.Default(cfg)
	}
	var reg *connectors.Registry
	var tg notify.Sender
	if cfg.Role == config.RoleServer {
		reg = &connectors.Registry{Plugins: &connectors.PluginChannels{}, DB: e.db, Creds: creds, HTTP: deps.HTTP, Defaults: connectors.DefaultsFromConfig(cfg), Log: log,
			NoAccess: cfg.Role == config.RoleServer && cfg.Server.IdentityMode() == config.IdentityPasskey}
		f := reg.Fanout(reg.Notifier(cfg.Server.PublicHost), cfg.Server.PublicHost, cfg.Policy(), workNames(e.db, cfg), log)
		f.Background, f.Retry = true, []time.Duration{30 * time.Second, 5 * time.Minute, 30 * time.Minute}
		tg = f
	}
	sender := deps.Notify
	if sender == nil {
		sender = notify.For(cfg.Role, tg)
	}
	alert := notifier(e, log, sender)
	// An upgraded installation that still relies on the old built-in defaults is told so, once.
	reportUpgradeFindings(e, log, alerts.Service{DB: e.db, Send: sender, Log: log}, cfg.Role == config.RoleServer)
	// A recovered panic (safego) is an alert in the health strip and, when Telegram is set up,
	// a message; the stack goes to the log only.
	safego.SetReporter(func(r safego.Report) {
		if err := (alerts.Service{DB: e.db, Send: sender, Log: log}).Report(alerts.PanicKey(r.Name), r.Message()); err != nil {
			log.Warn("panic alert not recorded", "err", err)
		}
	})
	d := &dispatch.Dispatcher{DB: e.db, Cfg: cfg, Vault: v, Runner: dispatch.DefaultRunner,
		OnReview: func(r dispatch.Run) {
			alert("Agent run ready for review", fmt.Sprintf("%s %s ($%.2f)", projectName(e, r.ProjectID), r.ItemID, r.USD))
		}}
	d.Resources = dispatch.ResourcesFor(cfg)
	// The circuit breaker's trip is an ops alert (one Telegram message) until it resets; the budget
	// alerts (50/80/100 percent, a halt) go out whatever the notification toggle says.
	opsAlerts := alerts.Service{DB: e.db, Send: sender, Log: log}
	d.Report = func(name, msg string) {
		if err := opsAlerts.Report(name, msg); err != nil {
			log.Warn("breaker alert not recorded", "err", err)
		}
	}
	d.Resolve = func(name, msg string) {
		if _, err := opsAlerts.Resolve(name, msg); err != nil {
			log.Warn("breaker alert not cleared", "err", err)
		}
	}
	d.Notify = sender.Send
	d.Probe = breakerProbe(func() dispatch.Remote { return d.Remote }, deps.HTTP)
	// Server role: every agent runs in baton-runner.service as user
	// baton-agent; Claude runs get the stored token with the request.
	wireRemote(cfg, d, creds)
	eng := wireEngines(cfg, e.db, d, creds, reg, log)
	if deps.Runner != nil {
		d.Runner, d.Remote = deps.Runner, nil
	}
	if deps.Remote != nil {
		d.Remote = deps.Remote
	}
	if deps.Check != nil {
		d.Check = deps.Check
	}
	// After a restart: fail the runs whose process is gone; with the runner,
	// a run it still executes is left to finish or reach its deadline.
	if n, err := d.Recover(time.Now()); err != nil {
		log.Warn("dispatch recover", "err", err)
	} else if n > 0 {
		log.Info("dispatch recover: interrupted runs failed", "runs", n)
	}
	dispatchHomes(e, d)
	ws := &web.Server{DB: e.db, Cfg: cfg, Vault: v, Prices: prices, OnDecide: e.deps().OnDecide, Log: log, Port: port,
		BeforeDecide: func(sha string) func(projects.Project, backlog.Item, string) error { return retro.DecideHook(rd, sha) },
		Dispatcher:   d, RunCtx: ctx, Started: started, Version: version, Runtime: rt}
	if auditStore != nil {
		ws.Audit = auditStore(e)
	}
	ws.Routes = append(ws.Routes, eng.api.Routes)
	ws.EnginesReady = eng.api.ReadyEngines
	s := &serve{cfg: cfg, web: ws, d: d, rt: rt}
	live := &web.Live{DB: e.db, Prices: prices, Notify: alert, Policy: e.cfg.Policy()}
	switch cfg.Role {
	case config.RoleServer:
		ws.LogSecrets = web.ConnectorSecrets(creds)
		if err := s.wireEgress(ctx, e, log, deps); err != nil {
			return nil, err
		}
		if err := s.wireAgentTools(e, log, deps, creds, reg, sender); err != nil {
			return nil, err
		}
		s.onBacklog = s.wireServer(ctx, e, log, deps, creds, reg, sender)
	case config.RoleSatellite:
		s.wireSatellite(ctx, e, log, deps, creds, pricesFn)
	}
	if err := s.wireRoutines(e, log, sender); err != nil {
		return nil, err
	}
	s.wireReminders(e, log, sender, reg, deps.Notify != nil)
	s.loops = append([]func(context.Context){
		func(ctx context.Context) { loop(ctx, e, log, rt, s.onBacklog) },
		func(ctx context.Context) { agentLoop(ctx, e, log, live, rt) },
		func(ctx context.Context) { dispatchLoop(ctx, d, log) },
	}, s.loops...)
	s.handler = ws.Handler()
	return s, nil
}

// investigationSweepEvery is how often serve looks for investigation runs whose end nobody
// delivered (a restart cut them off).
const investigationSweepEvery = 5 * time.Minute

// loopShutdownWait bounds how long close waits for the loops after ctx
// ended (a local git command they run is not cancelled, see gitsync.RunGit).
const loopShutdownWait = time.Minute

// start runs every loop in its own goroutine until ctx ends.
func (s *serve) start(ctx context.Context) {
	for i, l := range s.loops {
		s.running.Add(1)
		go func() {
			defer s.running.Done()
			// A panicking loop is reported and started again with a growing delay.
			safego.Loop(ctx, fmt.Sprintf("serve loop %d", i), l)
		}()
	}
}

// close waits for the loops (their ctx must be done) and then flushes what
// they hold (pending bookkeeping commits).
func (s *serve) close(log *slog.Logger) {
	done := make(chan struct{})
	go func() {
		s.running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(loopShutdownWait):
		log.Warn("serve loops still busy at shutdown; flushing anyway")
	}
	// An investigation's goroutine records its answer (or that it was interrupted) when its run
	// ends with the loops' context; the stores stay open for it, within a bound.
	for _, w := range s.waits {
		if !boundedWait(w, clientShutdownWait) {
			log.Warn("an investigation is still finishing at shutdown; the next start reports it")
		}
	}
	// A home move the server asked for runs in the background (its context is cancelled with the
	// loops': the push stops); give it a moment to record its result before the stores close.
	if s.client != nil && !boundedWait(s.client.Wait, clientShutdownWait) {
		log.Warn("a background command is still finishing at shutdown; the next start marks it interrupted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, c := range s.closers {
		if err := c(ctx); err != nil {
			log.Warn("shutdown", "err", err)
		}
	}
}

// homedOnServer reports whether a project's home is the server.
func homedOnServer(e *env, projectID string) bool {
	h, err := satellite.GetHome(e.db, projectID)
	return err == nil && h.Home == satellite.HomeServer
}

// dispatchHomes applies the project homes to a dispatcher (serve and the
// CLI): a satellite never dispatches a project homed on the server, not even
// on request (the server runs its agents); the server starts no agent of a
// held project on its own (a moved project until the owner allows agents in
// the browser). An unreadable home skips or holds: fail closed.
func dispatchHomes(e *env, d *dispatch.Dispatcher) {
	switch e.cfg.Role {
	case config.RoleSatellite:
		d.Skip = func(projectID string) string {
			h, err := satellite.GetHome(e.db, projectID)
			switch {
			case err != nil:
				return "project home unreadable: " + err.Error()
			case h.Home == satellite.HomeServer:
				return "homed on the server"
			}
			return ""
		}
	case config.RoleServer:
		d.Hold = func(projectID string) bool { return satellite.AgentsHeld(e.db, projectID) }
		// A run is cut from the base branch of its project, never from whatever the clone has checked out.
		d.BaseGuard = serverBaseGuard(e.db)
	}
}

// serverBaseGuard is the dispatcher's BaseGuard on the server: a project homed on the server runs only
// from its recorded base branch. It fails closed: a home or base that cannot be read refuses the run.
func serverBaseGuard(db *state.DB) func(p projects.Project, head string) error {
	return func(p projects.Project, head string) error {
		h, err := satellite.GetHome(db, p.ID)
		if err != nil {
			return fmt.Errorf("%s: cannot read the project's home to check its base branch (%w); no run starts", p.Name, err)
		}
		if h.Home != satellite.HomeServer {
			return nil
		}
		base := h.BaseBranch
		if base == "" {
			return fmt.Errorf("%s: the project has no recorded base branch; no run starts", p.Name)
		}
		if head != base {
			return fmt.Errorf("%s: the server clone is on %q but its base branch is %q; check %s out again before a run starts", p.Name, head, base, base)
		}
		return nil
	}
}

// serverGate is what vouches for a request in the server role (server.identity, T-54): Cloudflare Access, or
// in passkey mode the owner of a live Baton session.
func serverGate(cfg config.Config, hc *http.Client) auth.Gate {
	g := auth.Gate{TrustedProxy: strings.TrimSpace(cfg.Server.TrustedProxy)}
	if cfg.Server.IdentityMode() == config.IdentityPasskey {
		g.Owner = strings.TrimSpace(cfg.Server.AllowedEmail)
		return g
	}
	g.Access = &auth.Access{Team: cfg.Server.AccessTeamName(), Aud: cfg.Server.AccessAud, Allowed: cfg.Server.AllowedEmail,
		ServiceClientID: cfg.Server.AccessServiceClientID, HTTP: hc}
	return g
}

// wireServer adds the server role: Cloudflare Access (or Baton's own passkey login) plus Baton login on
// every request, connectors, the satellite API with the MCP proxy and home
// moves, Forgejo sync with bookkeeping commits, pushes of agent branches and
// of main after Merge, and Telegram. It returns the BACKLOG.md change hook.
func (s *serve) wireServer(ctx context.Context, e *env, log *slog.Logger, deps serveDeps, creds credentials.Store,
	reg *connectors.Registry, sender notify.Sender) func(projects.Project) {
	cfg := e.cfg
	gate := serverGate(cfg, deps.HTTP)
	gate.Log = log
	switch {
	case gate.Access == nil:
		log.Info("identity: Baton's own passkey login, no Cloudflare Access (server.identity = passkey)")
	case cfg.Server.AccessServiceClientID == "":
		// Access then refuses every service token: /api/sat/* is unusable.
		log.Info("satellite link off: server.access_service_client_id not set")
	}
	s.auth = &auth.Store{DB: e.db, Creds: creds, PublicHost: cfg.Server.PublicHost, PasskeyOnly: gate.Access == nil, OnLockout: func(missed int) {
		// A security alert: sent whatever the notification toggle says, at most once an hour.
		body := "5 failed sign-ins within 15 minutes; code sign-in is locked for 15 minutes."
		if gate.Access != nil {
			body = "5 failed sign-ins within 15 minutes; login is locked for 15 minutes."
		}
		if missed > 0 {
			body += fmt.Sprintf(" %d more lockout(s) since the last alert were not sent separately.", missed)
		}
		if err := sender.Send("Baton login locked", body); err != nil {
			log.Warn("notify lockout", "err", err)
		}
	}, OnSecurity: func(title, body string) {
		// Who can sign in changed, or a break-glass code was used: sent whatever the toggles say.
		if err := sender.Send(title, body); err != nil {
			log.Warn("notify security", "title", title, "err", err)
		}
	}}
	s.syncer = &gitsync.Syncer{DB: e.db, Cfg: cfg, Alert: func(title, body string) {
		// A project whose base branch vanished from Forgejo needs the owner: sent whatever the toggles say.
		if err := sender.Send(title, body); err != nil {
			log.Warn("notify sync paused", "err", err)
		}
	}}
	s.book = &gitsync.Bookkeeper{Syncer: s.syncer, OnError: func(p projects.Project, err error) {
		log.Warn("bookkeeping commit", "project", p.Name, "err", err)
	}}
	// With server.forgejo_pulls a run branch in review gets a pull request on Forgejo; a review there
	// sends the item back (T-77).
	s.syncer.Pulls = &gitsync.Pulls{Forgejo: forgejoClient(cfg, creds, deps.HTTP),
		SendBack: func(ctx context.Context, projectID, itemID, note string) error {
			p, err := projects.Get(e.db, projectID)
			if err != nil {
				return err
			}
			if err := review.SendBack(ctx, e.reviewDeps(), projectID, itemID, note); err != nil {
				return err
			}
			s.book.Touch(p)
			return nil
		}}
	repos := &gitsync.Repos{Syncer: s.syncer, Forgejo: forgejoClient(cfg, creds, deps.HTTP), WorkNames: macWorkNames(e.db, cfg)}
	s.repos = repos
	mcpOpts := mcpserver.Options{DB: e.db, Config: cfg, Version: version, Logger: log}
	s.sat = &satellite.Server{DB: e.db, Cfg: cfg, Logger: log, Repos: repos,
		ForgejoHosts: func() []string { return forgejoHosts(cfg, reg) },
		Ingest: func(tx *sql.Tx, device string, it satellite.BatchItem) error {
			return satellite.StoreBatchItem(tx, e.cfg.WorkProfile(), device, it, time.Now())
		},
		Backlog: func(ctx context.Context, op, projectID string, args json.RawMessage) (json.RawMessage, string, error) {
			return mcpserver.HandleBacklog(ctx, mcpOpts, op, projectID, args)
		}}
	s.d.External = satellite.External(e.db)
	s.d.ExternalMonth = satellite.ExternalMonth(e.db)
	// Spec: sync before each run, so the run's branch is cut from main as
	// Forgejo has it, with pending bookkeeping committed and pushed first.
	s.d.BeforeStart = func(ctx context.Context, p projects.Project) error {
		if !homedOnServer(e, p.ID) {
			return nil
		}
		ferr := s.book.Flush(ctx, p)
		_, serr := s.syncer.Sync(ctx, p)
		return errors.Join(ferr, serr)
	}
	s.d.AfterRun = func(r dispatch.Run) {
		if !homedOnServer(e, r.ProjectID) {
			return
		}
		if err := s.syncer.PushRunBranch(ctx, r.ProjectID, r.Branch); err != nil {
			log.Warn("push agent branch", "run", r.ID, "branch", r.Branch, "err", err)
		}
	}
	ws := s.web
	ws.Adopter = repos
	// Ask, the one chat: its model call runs in the request's goroutine and
	// takes no dispatcher lock; "File and run" starts the run on the serve
	// context like the Board's Run now.
	ws.Ask = &orchestrator.Service{DB: e.db, Cfg: cfg, Vault: ws.Vault, Actions: e.deps(), Sat: s.sat, Projects: repos, Log: log,
		Agent: orchestrator.ClaudeAgent(func() (string, error) { return creds.Get("claude-token") }),
		Run: func(_ context.Context, projectID, itemID string) (string, error) {
			run, err := s.d.RunNow(ctx, projectID, itemID)
			return run.ID, err
		}}
	if cfg.Role != config.RoleSatellite {
		// T-67: a read-only investigation run through the routine report-run path, on the serve
		// context; a satellite has no routine runs, so it has no investigations either. The sweep
		// delivers the end of a run a restart cut off; close waits for the running ones.
		ask := ws.Ask
		ask.Investigate, ask.Lifetime = s.d.RunRoutine, ctx
		s.loops = append(s.loops, func(ctx context.Context) {
			t := time.NewTicker(investigationSweepEvery)
			defer t.Stop()
			for {
				ask.SweepInvestigations(ctx)
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		})
		s.waits = append(s.waits, ask.WaitInvestigations)
	}
	s.wireTelegram(e, log, deps, reg, sender)
	ws.Routes = append(ws.Routes, (&auth.Handlers{Store: s.auth, Role: cfg.Role, Identity: cfg.Server.IdentityMode(), Log: log, TrustedProxy: gate.TrustedProxy}).Register, reg.Routes, s.sat.Routes)
	ws.Wrap = auth.MiddlewareFor(gate, s.auth, auth.DefaultPublicPaths)
	ws.Identity = func(r *http.Request) (string, bool) {
		id, ok := auth.IdentityFrom(r.Context())
		if !ok || id.Service || id.Email == "" {
			return "", false
		}
		return id.Email, true
	}
	s.sat.Identity = ws.Identity
	// Writes that change trust (connectors, devices) need a passkey session:
	// a phished TOTP or recovery code must not be enough.
	passkey := func(r *http.Request) bool {
		id, ok := auth.IdentityFrom(r.Context())
		return ok && !id.Service && id.LoginMethod == auth.MethodPasskey
	}
	s.sat.Passkey = passkey
	ws.Sat = s.sat
	// Authority to run work on the VM (allowing agents, the Telegram autostart switch, routines) is
	// given only in a session signed in with a passkey.
	ws.Passkey = passkey
	// The autopilot's switches need a passkey assertion from the last five minutes on top (step-up).
	ws.PasskeyFresh = func(r *http.Request) bool {
		id, ok := auth.IdentityFrom(r.Context())
		return ok && !id.Service && id.LoginMethod == auth.MethodPasskey && id.PasskeyFresh(time.Now())
	}
	ws.Protection, _ = s.sat.Repos.(satellite.ProtectionChecker)
	ws.Connectors = reg
	// Connector writes (settings, write-only secrets) need the same identity.
	reg.Identity = ws.Identity
	// ...in a session signed in with a passkey, and the owner hears of each secret change.
	reg.Passkey = passkey
	// A security alert like the lockout: sent whatever the notification toggle says.
	reg.Alert = func(title, body string) {
		if err := sender.Send(title, body); err != nil {
			log.Warn("notify connector change", "err", err)
		}
	}
	// ...and a request to move a private project from the Mac to the server.
	ws.Alert = sender.Send
	ws.Auth = func() (web.AuthState, error) {
		ps, err := s.auth.Passkeys()
		if err != nil {
			return web.AuthState{}, err
		}
		left, err := s.auth.RecoveryLeft()
		if err != nil {
			return web.AuthState{}, err
		}
		return web.AuthState{Passkeys: len(ps), TOTP: s.auth.HasTOTP(), RecoveryLeft: left}, nil
	}
	ws.ReviewSync = func(ctx context.Context, p projects.Project) error {
		if !homedOnServer(e, p.ID) {
			return nil
		}
		_, err := s.syncer.Sync(ctx, p)
		return err
	}
	// Before a merge: the base branch must still be on Forgejo (ls-remote), else nothing is merged.
	ws.ReviewPreflight = func(ctx context.Context, p projects.Project, branch string) error {
		if !homedOnServer(e, p.ID) {
			return nil
		}
		return s.syncer.CheckBaseUpstream(ctx, p, branch)
	}
	// Push runs under the BACKLOG.md lock Merge holds: push only, never Sync.
	ws.ReviewPush = func(ctx context.Context, p projects.Project, _ string) error {
		if !homedOnServer(e, p.ID) {
			return nil
		}
		return s.syncer.PushMain(ctx, p)
	}
	s.wireAutopilot(e, log, deps, sender)
	// Lessons after every run (T-78): proposals only, as decisions in baton's own backlog.
	learn := &lessons.Service{Reader: s.d, Retro: e.retroDeps(), Secrets: web.ConnectorSecrets(creds), Log: log, Every: deps.LessonsEvery}
	s.loops = append(s.loops, learn.Run)
	every := deps.SyncEvery
	if every <= 0 {
		every = syncEvery
	}
	s.loops = append(s.loops,
		func(ctx context.Context) { s.touchDirty(ctx, log) },
		func(ctx context.Context) { syncLoop(ctx, e, s.syncer, s.rt, log, every) },
		func(ctx context.Context) { syncthingLoop(ctx, reg, log) },
	)
	s.closers = append(s.closers, s.book.Close)
	return func(p projects.Project) {
		if homedOnServer(e, p.ID) {
			s.book.Touch(p)
		}
	}
}

// wireTelegram adds the two-way Telegram chat: the long-poll loop that reads what the owner writes to
// the bot (only when the connector has a token and a chat; never a webhook) and the informer that
// tells him about runs, decisions and Mac commands. The informer replaces the review notification
// the dispatcher sent on its own, so a run is announced once and its switch lives on the card.
func (s *serve) wireTelegram(e *env, log *slog.Logger, deps serveDeps, reg *connectors.Registry, sender notify.Sender) {
	cfg := e.cfg
	ask := s.web.Ask
	bot := &telegram.Bot{DB: e.db, Svc: ask, Facts: telegram.FactsSource{DB: e.db, Svc: ask, Cfg: cfg},
		Link: func() (telegram.Link, error) {
			l, err := reg.TelegramLink()
			return telegram.Link{Token: l.Token, Chat: l.Chat, User: l.User}, err
		},
		WordActive: reg.TelegramWordActive, Base: reg.TelegramBase, HTTP: deps.HTTP, Host: cfg.Server.PublicHost, Log: log}
	inf := &telegram.Informer{DB: e.db, Send: sender.Send, Enabled: func() bool { return notify.Enabled(e.db, cfg) },
		Log: log, Every: deps.InformEvery, Coalesce: deps.InformCoalesce, Pol: cfg.Policy()}
	if cfg.Server.PublicHost != "" {
		inf.Link = "https://" + cfg.Server.PublicHost + "/#/board"
	}
	inf.Lang = bot.Language
	inf.Announce = announcer(func(text string, m *telegram.Markup) error { return bot.Announce(context.Background(), text, m) },
		func(text string) { sendToOthers(sender, log, "Baton", text) })
	s.web.TelegramUser = func() int64 {
		l, err := reg.TelegramLink()
		if err != nil {
			return 0
		}
		return l.User
	}
	s.d.OnReview = nil
	s.tgBot, s.tgInform = bot, inf
	// An investigation started from Telegram sends its answer to the chat (T-67).
	ask.Notify = func(ctx context.Context, text string) error { return bot.Announce(ctx, text, nil) }
	s.loops = append(s.loops, bot.Run, inf.Run)
}

// wireSatellite adds the satellite role to the local behaviour: the outbox
// with its exporter, the push and command loops, commands applied with the
// Mac's own actions, and the shared budget pool.
func (s *serve) wireSatellite(ctx context.Context, e *env, log *slog.Logger, deps serveDeps, creds credentials.Store,
	prices func() (usage.Prices, error)) {
	outbox := &satellite.Outbox{DB: e.db}
	applier := &satellite.Applier{DB: e.db, Cfg: e.cfg, Vault: s.web.Vault, Deps: e.deps(), Dispatcher: s.d, RunCtx: ctx}
	s.client = &satellite.Client{DB: e.db, Cfg: e.cfg, Creds: creds, HTTP: deps.HTTP, Apply: applier.Apply, Outbox: outbox,
		Prices: prices, Interval: deps.Interval, Logger: log}
	outbox.OnEnqueue = s.client.Notify
	s.web.Mover = &satellite.Mover{DB: e.db, Server: s.client, Cfg: e.cfg}
	s.client.Mover = s.web.Mover // the server's home_preview and home_move commands, one move at a time with the local endpoint
	problems := newUpgradeCache(e)
	problems.Warm()
	s.exporter = &satellite.Exporter{DB: e.db, Cfg: e.cfg, Sink: outbox, Prices: prices, Setup: problems.Names}
	s.d.External = satellite.External(e.db)
	s.d.ExternalMonth = satellite.ExternalMonth(e.db)
	every := deps.Interval
	if every <= 0 {
		every = exportEvery
	}
	wd := &satellite.Watchdog{DB: e.db, After: time.Duration(e.cfg.Satellite.WatchdogMin) * time.Minute,
		Paired: func() bool { return creds.Has(satellite.CredDeviceToken) }, Alerts: watchdogAlerts(e.cfg, creds), Logger: log}
	s.loops = append(s.loops,
		s.client.PushLoop,
		s.client.PollLoop,
		wd.Run,
		func(ctx context.Context) { exportLoop(ctx, s.exporter, log, every) },
	)
}

// touchDirty (server role, once at start) schedules a bookkeeping commit for
// every server-homed project with uncommitted BACKLOG.md or archive edits,
// written before a crash or stop and never committed.
func (s *serve) touchDirty(ctx context.Context, log *slog.Logger) {
	list, err := gitsync.ServerProjects(s.syncer.DB)
	if err == nil {
		err = s.book.TouchDirty(ctx, list)
	}
	if err != nil {
		log.Warn("bookkeeping at start", "err", err)
	}
}

// pullsRoundBudget bounds the pull request step of one sync round.
var pullsRoundBudget = 30 * time.Second

// syncRound syncs every server-homed project with Forgejo once and pushes
// the agent branches of its In-review runs that Forgejo lacks (a push after
// a run that failed). prev holds each project's last error for logging.
func syncRound(ctx context.Context, e *env, syncer *gitsync.Syncer, prev map[string]error, log *slog.Logger) error {
	list, err := gitsync.ServerProjects(e.db)
	errs := []error{err}
	review, rerr := dispatch.ListRuns(e.db, dispatch.StateReview)
	errs = append(errs, rerr)
	pullsLeft := pullsRoundBudget
	for _, p := range list {
		if ctx.Err() != nil {
			break
		}
		var pulls []gitsync.PullRun
		_, err := syncer.Sync(ctx, p)
		if err == nil {
			var branches []string
			for _, r := range review {
				if r.ProjectID == p.ID {
					branches = append(branches, r.Branch)
					pulls = append(pulls, gitsync.PullRun{RunID: r.ID, ItemID: r.ItemID, Branch: r.Branch, Base: r.BaseBranch})
				}
			}
			err = syncer.PushMissingBranches(ctx, p, branches)
		}
		// Merged and discarded run branches leave Forgejo (a failure stays queued, never fails the round).
		// Only after a sync that worked: the remote-tracking refs it decides on are then current.
		if err == nil {
			if derr := syncer.ProcessBranchDeletes(ctx, p); derr != nil {
				log.Warn("forgejo branch cleanup", "project", p.Name, "err", derr)
			}
		}
		// A failure never fails the round: the sync itself worked. A hanging Forgejo costs one round
		// at most pullsRoundBudget for all projects together.
		if err == nil && pullsLeft > pullsRoundBudget/10 {
			pctx, cancel := context.WithTimeout(ctx, pullsLeft)
			start := time.Now()
			perr := syncer.ReviewPulls(pctx, p, pulls)
			cancel()
			pullsLeft -= time.Since(start)
			logChange(log, "forgejo pull requests "+p.Name, prev["pulls "+p.ID], perr)
			prev["pulls "+p.ID] = perr
		}
		logChange(log, "forgejo sync "+p.Name, prev[p.ID], err)
		prev[p.ID] = err
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// syncLoop syncs every server-homed project with Forgejo every interval.
func syncLoop(ctx context.Context, e *env, syncer *gitsync.Syncer, rt *web.Runtime, log *slog.Logger, every time.Duration) {
	prev := map[string]error{}
	round := func() {
		err := syncRound(ctx, e, syncer, prev, log)
		if ctx.Err() == nil {
			rt.Synced(time.Now(), err)
			recordSyncRound(e.db, time.Now(), err)
		}
	}
	round()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			round()
		}
	}
}

// syncthingLoop tests the Syncthing connector (a local API call) so the
// health strip and `baton health` show the vault sync state (/healthz
// itself carries no detail).
func syncthingLoop(ctx context.Context, reg *connectors.Registry, log *slog.Logger) {
	check := func() {
		st, err := reg.Get("syncthing")
		if err != nil || !st.SecretSet {
			return
		}
		if st = reg.Test(ctx, "syncthing"); st.Status == connectors.StatusFailing {
			log.Warn("syncthing", "detail", st.Detail)
		}
	}
	check()
	t := time.NewTicker(syncthingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			check()
		}
	}
}

// exportLoop feeds the satellite outbox from the local tables.
func exportLoop(ctx context.Context, x *satellite.Exporter, log *slog.Logger, every time.Duration) {
	var prev error
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		err := x.Export()
		logChange(log, "satellite export", prev, err)
		prev = err
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// workNames lists the names that must not leave through a notification channel: every work project
// registered here and those the Macs report.
func workNames(db *state.DB, cfg config.Config) func() ([]string, error) {
	return func() ([]string, error) {
		out, err := macWorkNames(db, cfg)()
		if err != nil {
			return nil, err
		}
		rows, err := db.Query(`SELECT name, COALESCE(profile, '') FROM projects`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name, profile string
			if err := rows.Scan(&name, &profile); err != nil {
				return nil, err
			}
			if cfg.IsWork(profile) {
				out = append(out, name)
			}
		}
		return out, rows.Err()
	}
}

// macWorkNames lists the work projects the Macs report by name (uploads on): the names an adopted
// repo must not carry. A work project with uploads off is only a pseudonym here.
func macWorkNames(db *state.DB, cfg config.Config) func() ([]string, error) {
	return func() ([]string, error) {
		list, err := satellite.MacProjects(db, cfg)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, p := range list {
			if cfg.IsWork(p.Profile) && !p.TotalsOnly {
				out = append(out, p.Name)
			}
		}
		return out, nil
	}
}

// forgejoClient returns the Forgejo API client factory: the token is read at
// call time, so setting the forgejo connector's secret needs no restart.
func forgejoClient(cfg config.Config, creds credentials.Store, hc *http.Client) func() (gitsync.Forgejo, error) {
	secret, _ := connectors.SecretFor("forgejo")
	return func() (gitsync.Forgejo, error) {
		tok, err := creds.Get(secret)
		if err != nil {
			return gitsync.Forgejo{}, fmt.Errorf("credential %s: %w (set it with `baton connector set forgejo`)", secret, err)
		}
		return gitsync.Forgejo{URL: cfg.Server.ForgejoURL, Owner: cfg.Server.ForgejoOwner, Token: tok, HTTP: hc}, nil
	}
}

// forgejoHosts are the host names the Mac may see in a remote of the server's
// Forgejo: the host of forgejo_url and the SSH host of the connector.
func forgejoHosts(cfg config.Config, reg *connectors.Registry) []string {
	var out []string
	if u, err := url.Parse(cfg.Server.ForgejoURL); err == nil && u.Hostname() != "" {
		out = append(out, u.Hostname())
	}
	if h := reg.ForgejoHost(); h != "" && !slices.Contains(out, h) {
		out = append(out, h)
	}
	return out
}

// recordSyncRound keeps what `baton health` reads of a Forgejo sync round: the time of
// the last fully successful one and how many rounds in a row failed since.
func recordSyncRound(db *state.DB, now time.Time, err error) {
	if err == nil {
		_ = settings.Set(db, settings.KeyForgejoOK, strconv.FormatInt(now.Unix(), 10))
		_ = settings.Set(db, settings.KeyForgejoFails, "0")
		return
	}
	n, _ := strconv.Atoi(settings.Get(db, settings.KeyForgejoFails, "0"))
	_ = settings.Set(db, settings.KeyForgejoFails, strconv.Itoa(n+1))
}
