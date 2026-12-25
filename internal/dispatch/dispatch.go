// Package dispatch runs @agent backlog items unattended: each run gets a git
// worktree and branch, a Claude Code or Codex agent, the quality gates, and
// ends with the item In review (or Blocked with the reason). Nothing is ever
// pushed; merging is review's job and only on the owner's click.
package dispatch

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/breaker"
	"baton/internal/checkrun"
	"baton/internal/config"
	"baton/internal/engines"
	"baton/internal/events"
	"baton/internal/gate"
	"baton/internal/gitident"
	"baton/internal/planlimits"
	"baton/internal/projects"
	"baton/internal/safego"
	"baton/internal/settings"
	"baton/internal/spending"
	"baton/internal/state"
	"baton/internal/usage"
)

// Run states stored in runs.state.
const (
	StateRunning   = "running"
	StateReview    = "review"
	StateFailed    = "failed"
	StateMerged    = "merged"
	StateDiscarded = "discarded"
	StateSentBack  = "sent_back"
)

// Reasons shown in Status.Reason.
const (
	ReasonDisabled = "disabled"
	ReasonPaused   = "paused"
	// ReasonAutopilotOff: "Stop all" or /stop was used; only the owner's own Run works until a passkey
	// session resumes the autopilot.
	ReasonAutopilotOff = "stopped (autopilot off)"
	ReasonBudget       = "budget reached"
	// ReasonMonthly is the monthly budget's hard stop.
	ReasonMonthly = "monthly budget reached"
	// ReasonHeld prefixes the projects held at MaxUnreviewed.
	ReasonHeld = "project held"
)

// ReasonInterrupted is the failure reason of a run whose process vanished.
const ReasonInterrupted = "run interrupted"

// ReasonStopped is the failure reason of a task run the owner stopped (StopAll). A routine run he
// stopped keeps ReasonInterrupted, which the autopilot reads as "review it again".
const ReasonStopped = "stopped by the owner"

// Causes (runs.cause): why a run ended without a verdict on the agent's work ("" = none of these).
const (
	CauseRequeued    = "requeued"     // Baton put the item back to Ready; its next run continues this one
	CauseStopped     = "stopped"      // the owner stopped it (set while it runs, see StopAll)
	CauseAlreadyDone = "already_done" // the work was on the base branch already
	CauseRebase      = "rebase"       // sent back only to bring its branch up to date
	CauseAIReview    = "ai_review"    // sent back by the autopilot with the AI reviewer's findings
)

// KnownCause returns c when it is one of the causes, else "".
func KnownCause(c string) string {
	switch c {
	case CauseRequeued, CauseStopped, CauseAlreadyDone, CauseRebase, CauseAIReview:
		return c
	}
	return ""
}

// ReasonItemMoved fails a run whose item was moved by hand while it ran.
const ReasonItemMoved = "item moved by hand while running"

// CheckTimeout bounds the gate run after an agent finished.
const CheckTimeout = 30 * time.Minute

// recoverSlack is added to a run's agent timeout and CheckTimeout before
// recovery treats a running run as abandoned whatever its pids say (git and
// backlog steps around the agent, a reused pid after a reboot).
const recoverSlack = 15 * time.Minute

// errItemMoved vetoes a backlog write: the item is no longer In progress.
var errItemMoved = errors.New("item is no longer In progress")

// ErrNoRun is returned by GetRun when the item never ran.
var ErrNoRun = errors.New("dispatch: no run for this item")

// Run is one row of the runs table.
type Run struct {
	ID, ProjectID, ItemID, Tool, Model, Size, Branch, BaseBranch, Worktree, Session, State, Reason, Summary, Gates string
	Started, Ended                                                                                                 time.Time
	USD, CapUSD                                                                                                    float64
	// RetryOf is the run this one repeats after a transient failure ("" =
	// a first attempt); such a run is never retried automatically again.
	RetryOf string
	// Profile is the provider profile of a Claude run ("" = none); Route
	// says why a fallback ran ("" = the first choice). Tool is the engine.
	Profile, Route string
	// GatedSHA is the commit the run's gate passed on ("" = none): Baton's secret and TLS scans ran
	// on it, and only it may be merged.
	GatedSHA string
	// Cause is why the run ended without a verdict on the work (Cause*); StateAt is when its state
	// changed after it had ended (zero = never).
	Cause   string
	StateAt time.Time
}

// Status is the dispatcher's state for the UI and CLI.
type Status struct {
	Enabled, Paused       bool
	SpentUSD, BudgetUSD   float64
	CodexRuns, CodexLimit int
	// MonthSpentUSD is the pooled spend this month; MonthBudgetUSD 0 = no
	// monthly budget.
	MonthSpentUSD, MonthBudgetUSD float64
	// ReservedUSD is the caps of the runs still running on this side.
	ReservedUSD float64
	// PlanWaits are the tools waiting for a plan-limit reset.
	PlanWaits []planlimits.Wait
	Running   []Run
	Queue     []Candidate
	Reason    string
	// Draining: a deploy has stopped new starts. Breaker is the failure circuit breaker's state
	// (the global trip and the projects it skips). BudgetError is why spend could not be read ("" = fine).
	Draining    bool
	Breaker     BreakerStatus
	BudgetError string
}

// Dispatcher starts and finishes runs. Use it by pointer; Wait blocks until
// the runs it started have finished.
type Dispatcher struct {
	DB    *state.DB
	Cfg   config.Config
	Vault brain.Vault
	// Runner returns the runner for a tool; nil = ClaudeRunner/CodexRunner.
	Runner func(tool string) Runner
	// Check, when set (tests), replaces the project checks of an in-process run's gate (nil = Baton's
	// gate against the run's base, T-69). It never replaces the security scans: localGate runs
	// SecurityScan whatever Check says, and only a commit that passed it is recorded as gated.
	Check func(ctx context.Context, root string) (passed bool, report string)
	Now   func() time.Time
	// External is the other side's spend of the shared daily pool (server
	// or satellite) for day (YYYY-MM-DD); nil = no pool.
	External func(day string) (usd float64, codexRuns int)
	// ExternalMonth is the other side's spend this month (YYYY-MM),
	// including what it reserved today; nil = no pool.
	ExternalMonth func(month, day string) float64
	// OnReview runs after a run reached In review (notifications).
	OnReview func(run Run)
	// AfterRun runs after a run reached In review, after OnReview (server
	// role: push the agent branch to Forgejo).
	AfterRun func(run Run)
	// Prices prices the usage rows of a run that reported no cost; nil =
	// the table at config.PricesPath().
	Prices func() (usage.Prices, error)
	// Skip returns why a project is never dispatched on this machine, not
	// even on request ("" = it may be; satellite role: a server-homed
	// project). nil = none skipped.
	Skip func(projectID string) string
	// Hold reports whether the dispatcher must not start a project's agents
	// on its own (server role: a moved project until the owner allows agents
	// in the browser). RunNow still starts a run the owner asks for. nil = none.
	Hold func(projectID string) bool
	// BeforeStart runs before a run's branch is cut from the main tree
	// (server role: sync main with Forgejo and push pending bookkeeping). An
	// error is logged and the run starts from the local main. nil = none.
	BeforeStart func(ctx context.Context, p projects.Project) error
	// BaseGuard, when set, is asked with the branch checked out in the main
	// tree just before a run (or a routine run) is cut from it; an error
	// refuses the run. The server role uses it to hold a project to its
	// recorded base branch: a clone left on another branch (an old master
	// line) is never a run's base.
	BaseGuard func(p projects.Project, head string) error
	// Remote runs every agent in the runner service as user baton-agent
	// (server role): the runner clones, runs the agent and the gate, and
	// returns a bundle of the branch. nil = in process (local, satellite).
	Remote Remote
	// GoModules fetches the Go modules of a base commit before a remote run (gomodcache.Cache; nil = none).
	GoModules interface {
		Fill(ctx context.Context, repo, sha string) (int, error)
	}
	// Token returns the Claude OAuth token sent with a remote Claude run
	// (credential claude-token); nil sends none.
	Token func() (string, error)
	// NoAutoRetry turns the automatic retry of transient failures off
	// (tests of what a first failure leaves behind).
	NoAutoRetry bool
	// CancelPollEvery and CancelPollMax bound the wait for a cancelled
	// remote run to end before its bundle is imported; 0 = 500ms and 2 min.
	CancelPollEvery, CancelPollMax time.Duration
	// Router picks each run's engine, profile and model (internal/routing);
	// nil = the candidate's own tool and model, as before engines.
	Router Router
	// LimitsOK is the plan-limit hook per engine and profile: false (with
	// why) skips that target for the next fallback. nil = no limit here
	// (the plan-limit wait of the dispatcher's budget check still applies).
	LimitsOK func(engine, profile string, now time.Time) (bool, string)
	// EngineEnv returns the variables of an engine/profile run from its own
	// connector (secrets included); nil = none.
	EngineEnv func(engine, profile, model string) ([]string, error)
	// Breaker is the failure circuit breaker (nil = one over DB and Cfg.Dispatch.Breaker, made on
	// first use). Probe is the cheap health probe of the engine and the runner that ends a global
	// trip (nil = the wait alone does); Report and Resolve raise and clear the ops alert (one
	// Telegram message) of a trip. Notify sends the budget alerts; one that fails is sent again later.
	Breaker         *breaker.Service
	Probe           func(ctx context.Context) error
	Report, Resolve func(name, message string)
	Notify          func(title, body string) error
	// Egress, when set (server role, [egress] on), gives every run the allowlisting proxy at
	// EgressAddr (host:port on loopback) and withholds WebFetch and WebSearch unless the project opted in.
	Egress     EgressGrantor
	EgressAddr string
	// AgentTools, when set (server role), gives every remote Claude or Codex run with tools Baton's
	// per-run MCP server (brain read, held follow-up tasks, decisions; T-74).
	AgentTools AgentToolsGrantor
	// vaultState is the last vault-allowlist answer (0 none yet, 1 masked, 2 alert raised): the ops alert
	// is raised and cleared on a change only, not at every start.
	vaultState atomic.Int32

	// Resources is the host check before a start: while Low returns a
	// reason no run is started on its own (Tick) and the status shows it. nil
	// = no check. The owner's own Run still starts (he sees the status).
	Resources *Resources

	resMu  sync.Mutex
	resWhy string // the last resource reason noteResources saw
	brOnce sync.Once
	// notifyAfter is when a budget alert may be tried again after a failed send (guarded by mu).
	notifyAfter time.Time

	mu     sync.Mutex // serialises starts (Tick, RunNow)
	wg     sync.WaitGroup
	active sync.Map // run id -> true while this process owns the run
	// cancels holds the cancel function of each run this process runs (run id -> CancelFunc), for StopAll.
	cancels sync.Map
}

// StopAll cancels every run that is running (Stop all, /stop): an in-process agent's context is
// cancelled and the server role's runner is asked to kill the agent, so the run ends through the
// normal path (its work so far is kept on its branch for review). It returns how many runs it
// signalled; it does not wait for them to end.
func (d *Dispatcher) StopAll(ctx context.Context) (int, error) {
	// A Tick starts runs with d.mu held; taking it here means every run a Tick had begun is
	// registered (and so cancelled below) and the Tick after it sees the stop.
	d.mu.Lock()
	defer d.mu.Unlock()
	runs, err := listRuns(d.DB, `WHERE state = ?`, StateRunning)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range runs {
		// Marked before the signal, in the database: the run may end at once, or in another process.
		if _, err := d.DB.Exec(`UPDATE runs SET cause = ? WHERE id = ? AND state = ?`, CauseStopped, r.ID, StateRunning); err != nil {
			slog.Error("dispatch: mark a stopped run", "run", r.ID, "err", err)
		}
		signalled := false
		if c, ok := d.cancels.Load(r.ID); ok {
			c.(context.CancelFunc)()
			signalled = true
		}
		if d.Remote != nil {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			if err := d.Remote.Cancel(cctx, r.ID); err != nil {
				slog.Warn("dispatch: runner cancel", "run", r.ID, "err", err)
			} else {
				signalled = true
			}
			cancel()
		}
		if signalled {
			n++
		} else {
			_, _ = d.DB.Exec(`UPDATE runs SET cause = '' WHERE id = ? AND state = ?`, r.ID, StateRunning)
		}
	}
	return n, nil
}

// automaticOff reports whether the dispatcher may not start work on its own or for a routine:
// "Stop all" was used. The owner's own Run (RunNow) ignores it.
func (d *Dispatcher) automaticOff() bool { return settings.Bool(d.DB, settings.KeyAutopilotOff, false) }

func (d *Dispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Dispatcher) prices() usage.Prices {
	if d.Prices != nil {
		p, err := d.Prices()
		if err != nil {
			return nil
		}
		return p
	}
	return loadPrices()
}

// loadPrices returns the configured price table, nil when it is unreadable
// (runs are then charged their cap).
func loadPrices() usage.Prices {
	p, err := usage.LoadPrices(config.PricesPath())
	if err != nil {
		slog.Warn("dispatch: price table unreadable, charging run caps", "error", err)
		return nil
	}
	return p
}

func (d *Dispatcher) runner(tool string) Runner {
	if d.Runner != nil {
		return d.Runner(tool)
	}
	return DefaultRunner(tool)
}

// DefaultCheck runs `baton check --full` semantics (checkrun) in root. The
// checks are agent-editable (make check), so they run with the push guard.
func DefaultCheck(db *state.DB, cfg config.Config) func(ctx context.Context, root string) (bool, string) {
	return func(ctx context.Context, root string) (bool, string) {
		env, err := PushGuardEnv(ctx, os.Environ(), root)
		if err != nil {
			return false, "push guard: " + err.Error()
		}
		results, _, err := checkrun.RunEnv(ctx, db, cfg, root, gate.ModeFull, env)
		if err != nil {
			return false, err.Error()
		}
		return gate.ExitCode(results) == 0, strings.TrimSpace(gate.Format(results) + gate.Details(results))
	}
}

// worktreeGate runs the project's checks (tests, linters) of a finished in-process run in its
// worktree at tip, against the commit its work started from (T-69), with the gate configuration of
// that commit. The secret and TLS scans are not among them: localGate runs those on Baton's copy.
func (d *Dispatcher) worktreeGate(ctx context.Context, r live, tip string) ([]gate.Result, error) {
	env, err := PushGuardEnv(ctx, os.Environ(), r.Worktree)
	if err != nil {
		return nil, fmt.Errorf("push guard: %w", err)
	}
	var baseCfg *string
	if r.gateBase != "" {
		text, err := baseGateConfig(ctx, r.root, r.gateBase)
		if err != nil {
			return nil, fmt.Errorf("the gate configuration of the base: %w", err)
		}
		baseCfg = &text
	}
	results, _, err := checkrun.RunBase(ctx, d.DB, d.Cfg, r.Worktree, r.gateBase, tip, baseCfg, env)
	return results, err
}

// Wait blocks until all runs started by d have finished.
func (d *Dispatcher) Wait() { d.wg.Wait() }

// Tick starts eligible items up to the concurrency limits and the budget.
// It also fails runs of other (dead) processes. Runs continue in goroutines
// bound to ctx; Tick returns the runs it started.
func (d *Dispatcher) Tick(ctx context.Context) ([]Run, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if _, err := d.recover(now); err != nil {
		return nil, err
	}
	if err := reconcileReview(d.DB, now); err != nil {
		return nil, err
	}
	if !d.Cfg.Dispatch.Enabled || settings.Bool(d.DB, settings.KeyDispatchPaused, false) || d.automaticOff() {
		return nil, nil
	}
	if why := d.automaticBlocked(ctx); why != "" {
		return nil, nil
	}
	low, unavailable := d.checkResources()
	d.noteResources(low, unavailable)
	if low != "" {
		return nil, nil
	}
	d.br().HealthyTick()
	d.watchBudget(now)
	cands, err := Eligible(d.DB, d.Cfg, now)
	if err != nil {
		return nil, err
	}
	cands = d.automatic(cands)
	running, err := listRuns(d.DB, `WHERE state = ?`, StateRunning)
	if err != nil {
		return nil, err
	}
	perProject := map[string]int{}
	for _, r := range running {
		perProject[r.ProjectID]++
	}
	total := len(running)
	var started []Run
	var errs []error
	for _, c := range cands {
		if total >= d.Cfg.Dispatch.Concurrency {
			break
		}
		if perProject[c.ProjectID] >= d.Cfg.Dispatch.PerProject {
			continue
		}
		if !d.Cfg.Dispatch.Enabled || settings.Bool(d.DB, settings.KeyDispatchPaused, false) || d.automaticOff() || d.Draining() || d.br().Tripped() {
			break // paused, stopped, draining or tripped while this Tick was starting runs
		}
		c, why := d.route(c, now)
		if why != "" {
			d.noteHalt(c, why, now)
			continue
		}
		run, err := d.start(ctx, c)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", c.Project, c.ItemID, err))
			continue
		}
		started = append(started, run)
		total++
		perProject[c.ProjectID]++
	}
	return started, errors.Join(errs...)
}

// Beat records that the dispatcher's tick ran, for `baton health`.
func (d *Dispatcher) Beat() {
	_ = settings.Set(d.DB, settings.KeyDispatchTick, strconv.FormatInt(d.now().Unix(), 10))
}

// checkResources is why the host is too full to start a run ("" = fine) and the checks
// that could not be done.
func (d *Dispatcher) checkResources() (low string, unavailable []string) {
	if d.Resources == nil {
		return "", nil
	}
	return d.Resources.Check()
}

// noteResources logs when the resource check starts or stops holding the dispatcher
// back, or when a check becomes (un)available: not on every tick.
func (d *Dispatcher) noteResources(low string, unavailable []string) {
	key := strings.Join(append([]string{low}, unavailable...), "|")
	d.resMu.Lock()
	changed := key != d.resWhy
	was := d.resWhy
	d.resWhy = key
	d.resMu.Unlock()
	if !changed {
		return
	}
	if len(unavailable) > 0 {
		slog.Warn("dispatch: a host check cannot run, starting runs without it", "checks", strings.Join(unavailable, "; "))
	}
	switch {
	case low != "":
		slog.Warn("dispatch: not starting runs", "why", low)
	case strings.HasPrefix(was, ReasonResources):
		slog.Info("dispatch: host resources recovered, starting runs again")
	}
}

func (d *Dispatcher) skip(projectID string) string {
	if d.Skip == nil {
		return ""
	}
	return d.Skip(projectID)
}

// automatic drops the candidates of skipped and held projects: what the
// dispatcher may start on its own.
func (d *Dispatcher) automatic(cands []Candidate) []Candidate {
	return slices.DeleteFunc(cands, func(c Candidate) bool {
		if _, skipped := d.br().ProjectSkip(c.ProjectID); skipped {
			return true // the circuit breaker holds the project back (Status shows why)
		}
		return d.skip(c.ProjectID) != "" || (d.Hold != nil && d.Hold(c.ProjectID))
	})
}

// worktreesDir is where run worktrees go: server.worktrees_dir in the
// server role, <data dir>/worktrees otherwise.
func worktreesDir(cfg config.Config) string {
	if cfg.Role == config.RoleServer && cfg.Server.WorktreesDir != "" {
		return cfg.Server.WorktreesDir
	}
	return filepath.Join(cfg.DataDir, "worktrees")
}

// RunNow starts one item on the owner's request: the @agent, #prod/#security,
// pause and concurrency rules do not apply; the project must be tracked and
// a git repo, the item Ready without a running run, and the budget must allow it.
func (d *Dispatcher) RunNow(ctx context.Context, projectID, itemID string) (Run, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.runNow(ctx, projectID, itemID)
}

// ErrWaiting refuses a run of an item that names (After T-1, Depends: T-1) a
// task that is not Done yet. There is no override: finish or drop the
// dependency, or edit the item's text.
var ErrWaiting = errors.New("waiting for a task that is not Done")

// waitingErr is the refusal of an item that waits for unfinished tasks (nil
// when it does not).
func waitingErr(p projects.Project, doc *backlog.Document, it *backlog.Item) error {
	w := doc.Waiting(it)
	if len(w) == 0 {
		return nil
	}
	cycle := ""
	if doc.InCycle(it) {
		cycle = " (possible cycle)"
	}
	return fmt.Errorf("dispatch: %s %s waits for %s (not Done)%s: %w", p.Name, it.ID, strings.Join(w, ", "), cycle, ErrWaiting)
}

// ErrNotBlocked refuses Retry of an item that is not a Blocked task.
var ErrNotBlocked = errors.New("dispatch: only a Blocked task can be retried")

// Retry runs a Blocked task again on the owner's request: the item goes back
// to Ready (its Blocked note cleared, its branch kept, so the run continues
// on it) and starts at once like RunNow. When the run cannot start, the item
// is put back to Blocked with its old note and the error is returned.
func (d *Dispatcher) Retry(ctx context.Context, projectID, itemID string) (Run, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Draining() {
		return Run{}, ErrDraining // before the item moves: nothing changes while a deploy waits
	}
	p, err := projects.Get(d.DB, projectID)
	if err != nil {
		return Run{}, err
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return Run{}, err
	}
	it := doc.Find(itemID)
	if it == nil {
		return Run{}, fmt.Errorf("dispatch: %s: no item %s", p.Name, itemID)
	}
	if it.Status != backlog.Blocked || it.Kind != backlog.KindTask {
		return Run{}, fmt.Errorf("%w (%s %s is %s)", ErrNotBlocked, p.Name, itemID, it.Status)
	}
	if err := waitingErr(p, doc, it); err != nil {
		return Run{}, err // before any write: a refused retry leaves the file alone
	}
	oldNote := noteText(*it, backlog.KeyBlocked)
	if _, err := setItem(d.DB, p, itemID, backlog.Ready, func(cur *backlog.Item) error {
		if cur.Status != backlog.Blocked {
			return fmt.Errorf("%w (%s)", ErrNotBlocked, cur.Status)
		}
		return nil
	}, map[string]string{backlog.KeyBlocked: ""}); err != nil {
		return Run{}, err
	}
	run, err := d.runNow(ctx, p.ID, itemID)
	if err != nil {
		if _, rerr := setItem(d.DB, p, itemID, backlog.Blocked, func(cur *backlog.Item) error {
			if cur.Status != backlog.Ready {
				return fmt.Errorf("%w (%s)", errItemMoved, cur.Status)
			}
			return nil
		}, map[string]string{backlog.KeyBlocked: oldNote}); rerr != nil && !errors.Is(rerr, errItemMoved) {
			slog.Warn("dispatch: retry not started and the item could not go back to Blocked", "project", p.Name, "item", itemID, "err", rerr)
		}
		return Run{}, err
	}
	return run, nil
}

// Requeue puts a Blocked task back to Ready (its branch kept) without starting it: the dispatcher picks it up
// under every limit (hold, tags, budget, pause, drain, breaker), unlike the owner's own Retry.
func Requeue(db *state.DB, projectID, itemID string) error {
	p, err := projects.Get(db, projectID)
	if err != nil {
		return err
	}
	_, err = setItem(db, p, itemID, backlog.Ready, func(cur *backlog.Item) error {
		if cur.Status != backlog.Blocked || cur.Kind != backlog.KindTask {
			return fmt.Errorf("%w (%s)", ErrNotBlocked, cur.Status)
		}
		return nil
	}, map[string]string{backlog.KeyBlocked: ""})
	return err
}

// runNow is RunNow with d.mu held.
func (d *Dispatcher) runNow(ctx context.Context, projectID, itemID string) (Run, error) {
	if d.Draining() {
		return Run{}, ErrDraining
	}
	p, err := projects.Get(d.DB, projectID)
	if err != nil {
		return Run{}, err
	}
	if p.Track != projects.TrackTracked || !p.Git {
		return Run{}, fmt.Errorf("dispatch: %s is not a tracked git project", p.Name)
	}
	if why := d.skip(p.ID); why != "" {
		return Run{}, fmt.Errorf("dispatch: %s is not run here: %s", p.Name, why)
	}
	if op := operationInProgress(p.Path); op != "" {
		return Run{}, fmt.Errorf("dispatch: %s: %s", p.Name, op)
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return Run{}, err
	}
	it := doc.Find(itemID)
	if it == nil {
		return Run{}, fmt.Errorf("dispatch: %s: no item %s", p.Name, itemID)
	}
	if it.Status != backlog.Ready || it.Kind != backlog.KindTask {
		return Run{}, fmt.Errorf("dispatch: %s %s is not a Ready task (%s)", p.Name, itemID, it.Status)
	}
	if err := waitingErr(p, doc, it); err != nil {
		return Run{}, err
	}
	active, err := activeItems(d.DB)
	if err != nil {
		return Run{}, err
	}
	if active[p.ID+"/"+it.ID] {
		return Run{}, fmt.Errorf("dispatch: %s %s already has a running run", p.Name, itemID)
	}
	c, why := d.route(candidate(d.Cfg, p, *it), d.now())
	if why != "" {
		return Run{}, fmt.Errorf("dispatch: %s", why)
	}
	return d.start(ctx, c)
}

// live is a run this process started.
type live struct {
	Run
	root, startSHA, logDir string
	proj                   projects.Project
	env                    []string
	// ctx bounds the run (the serve lifetime); an automatic retry starts
	// with it.
	ctx context.Context
	// remote is set when the runner ran the agent (server role).
	remote *remoteOutcome
	// infra is the transient kind of an infrastructure failure of this run ("" = a task failure),
	// set before the run is blocked so the circuit breaker counts it as the platform's.
	infra string
	// gateBase is the commit the item's work started from (the base branch's commit the branch
	// forked at): the gate blocks only on what came after it (T-69). "" = gate everything.
	gateBase string
}

// start moves the item to In progress, prepares the worktree and launches
// the agent in a goroutine. Errors before the agent starts block the item.
func (d *Dispatcher) start(ctx context.Context, c Candidate) (Run, error) {
	now := d.now()
	p, it := c.proj, c.item
	// The runner commits as this identity: the repo's, else [git] in the
	// config. Never the runner's own fallback. Resolved first: a run that
	// cannot start must not sync with Forgejo or touch anything.
	var id gitident.Identity
	if d.Remote != nil {
		var err error
		if id, err = gitident.Resolve(ctx, d.Cfg.Git, p.Path); err != nil {
			return Run{}, fmt.Errorf("dispatch: %w", err)
		}
	}
	if d.BeforeStart != nil {
		if err := d.BeforeStart(ctx, p); err != nil {
			slog.Warn("dispatch: sync before the run failed; starting from the local main", "project", p.Name, "item", it.ID, "err", err)
		}
	}
	env, err := PushGuardEnv(ctx, os.Environ(), p.Path)
	if err != nil {
		return Run{}, err
	}
	baseBranch, err := Git(ctx, env, p.Path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return Run{}, fmt.Errorf("main tree has no current branch: %w", err)
	}
	if d.BaseGuard != nil {
		if err := d.BaseGuard(p, baseBranch); err != nil {
			return Run{}, fmt.Errorf("dispatch: %w", err)
		}
	}
	baseSHA, err := Git(ctx, env, p.Path, "rev-parse", "HEAD")
	if err != nil {
		return Run{}, err
	}
	wtRoot := filepath.Join(worktreesDir(d.Cfg), p.ID)
	remote := d.Remote != nil
	r := live{proj: p, root: p.Path, env: env, startSHA: baseSHA, ctx: ctx}
	r.ID = newRunID(now)
	r.RetryOf = c.retryOf
	r.ProjectID, r.ItemID, r.Tool, r.Model, r.Size = p.ID, it.ID, c.Tool, c.Model, c.Size
	r.BaseBranch, r.State, r.Started, r.CapUSD = baseBranch, StateRunning, now, d.runCap(Limits(d.DB, d.Cfg), c)
	r.logDir = filepath.Join(d.Cfg.DataDir, "runs", r.ID)
	if c.Tool == ToolClaude {
		r.Session = newUUID()
	}
	r.Profile, r.Route = c.Profile, c.Route

	// Send back or a rerun after a failure: continue on the item's branch (and
	// its worktree if still there) instead of leaking a new -n branch.
	reuse := ""
	if br := noteText(it, backlog.KeyBranch); br != "" && branchExists(ctx, p.Path, br) {
		r.Branch = br
		if prev, err := GetRun(d.DB, p.ID, it.ID); err == nil && prev.Branch == br {
			r.BaseBranch = prev.BaseBranch
			// A remote run's clone is gone, and Baton never runs git there.
			if !remote && !AgentPath(d.Cfg, prev.Worktree) && worktreeBranch(ctx, prev.Worktree) == br {
				reuse = prev.Worktree
			}
		}
		if r.startSHA, err = Git(ctx, env, p.Path, "rev-parse", "refs/heads/"+br); err != nil {
			return Run{}, err
		}
	}
	r.gateBase = gateBaseOf(ctx, env, p.Path, baseSHA, r.startSHA)
	switch {
	case remote:
		// The runner clones into <agent home>/work/<run>/repo (next to the
		// run's own HOME) and logs to <agent home>/logs/<run>; Baton makes
		// neither.
		if r.Branch == "" {
			r.Branch, _ = pickBranch(ctx, p.Path, wtRoot, it.ID, it.Title)
		}
		r.Worktree = filepath.Join(d.Cfg.Server.AgentHome, "work", r.ID, "repo")
		r.logDir = filepath.Join(d.Cfg.Server.AgentHome, "logs", r.ID)
	case reuse != "":
		r.Worktree = reuse
	case r.Branch != "":
		_, r.Worktree = pickBranch(ctx, p.Path, wtRoot, it.ID, it.Title)
	default:
		r.Branch, r.Worktree = pickBranch(ctx, p.Path, wtRoot, it.ID, it.Title)
	}

	if err := insertRun(d.DB, r.Run); err != nil {
		return Run{}, err
	}
	moved, err := setItem(d.DB, p, it.ID, backlog.InProgress, func(cur *backlog.Item) error {
		if c.retryOf != "" && cur.Status == backlog.InProgress {
			return nil // an automatic retry: the item never left In progress
		}
		if cur.Status != backlog.Ready {
			return fmt.Errorf("item is %s, not Ready", cur.Status)
		}
		return nil
	}, map[string]string{backlog.KeyBranch: r.Branch, backlog.KeyRun: r.ID, backlog.KeyBlocked: "", backlog.KeyEvidence: ""})
	if err != nil {
		d.endRun(r.ID, StateRunning, StateFailed, "could not start: "+err.Error())
		return Run{}, err
	}
	_ = events.Record(d.DB, "run_started", p.ID, fmt.Sprintf("%s %s (%s %s, run %s)%s", it.ID, it.Title, engineName(r.Run), displayModel(r.Model), r.ID, routeNote(r.Route)))

	if reuse == "" && !remote {
		if err := os.MkdirAll(wtRoot, 0o700); err != nil {
			return Run{}, d.failStart(r, "worktree: "+err.Error())
		}
		_, _ = Git(ctx, env, p.Path, "worktree", "prune")
		args := []string{"worktree", "add", r.Worktree, r.Branch}
		if !branchExists(ctx, p.Path, r.Branch) {
			args = []string{"worktree", "add", "-b", r.Branch, r.Worktree, baseSHA}
		}
		if _, err := Git(ctx, env, p.Path, args...); err != nil {
			return Run{}, d.failStart(r, "worktree: "+err.Error())
		}
	}
	if _, err := d.DB.Exec(`INSERT OR REPLACE INTO worktrees (path, project_id, item_id, run_id) VALUES (?,?,?,?)`,
		r.Worktree, p.ID, it.ID, r.ID); err != nil {
		return Run{}, d.failStart(r, "worktree row: "+err.Error())
	}
	if _, err := d.DB.Exec(`UPDATE runs SET worktree = ?, branch = ?, base_branch = ?, start_sha = ? WHERE id = ?`,
		r.Worktree, r.Branch, r.BaseBranch, r.startSHA, r.ID); err != nil {
		return Run{}, d.failStart(r, "run row: "+err.Error())
	}
	if !remote {
		if err := os.MkdirAll(r.logDir, 0o700); err != nil {
			return Run{}, d.failStart(r, "run log dir: "+err.Error())
		}
	}

	brainNote, brainFile := p.BrainNote, ""
	if brainNote != "" && d.Vault.Root != "" {
		if _, _, err := d.Vault.Status(brainNote); err != nil {
			brainNote = "" // note gone or unreadable: do not send the agent looking for it
		} else if remote {
			// The runner's agents read the note from the vault, which is group-readable for
			// baton-agent; only in the folders agents may read, not for a run on a provider profile,
			// and only while the runner shows the vault allowlist (T-74).
			if brainFile, err = d.Vault.File(brainNote); err != nil || !remoteBrainNote(brainNote, r.Profile) || !d.vaultMasked(ctx) {
				brainNote, brainFile = "", ""
			}
		}
	}
	engineEnv, err := d.engineEnv(r)
	if err != nil {
		return Run{}, d.failStart(r, "engine credentials: "+err.Error())
	}
	gateIn, gateErr := d.gateInputs(ctx, r)
	if gateErr != nil && remote {
		return Run{}, d.failStart(r, "gate configuration: "+gateErr.Error())
	}
	agentEnv := AgentEnv(env, "")
	if !remote && gateErr == nil {
		// The runner writes the remote run's gate tool itself, as the agent user.
		if exe, err := os.Executable(); err != nil {
			slog.Warn("dispatch: no gate tool for the agent", "run", r.ID, "err", err)
		} else if bin, err := WriteGateTool(r.logDir, exe, gateIn); err != nil {
			slog.Warn("dispatch: no gate tool for the agent", "run", r.ID, "err", err)
		} else {
			agentEnv = AgentEnv(env, bin)
		}
	}
	spec := RunSpec{Profile: r.Profile, EngineEnv: engineEnv, Price: watchPrice(d.prices(), r.Run),
		RunID: r.ID, Tool: r.Tool, Model: r.Model, Worktree: r.Worktree, SessionID: r.Session, LogDir: r.logDir,
		CapUSD: r.CapUSD, Timeout: time.Duration(d.Cfg.Dispatch.TimeoutMin[r.Size]) * time.Minute, Env: agentEnv,
		Prompt: BuildPrompt(PromptInput{Project: p, Item: moved, Branch: r.Branch, Worktree: r.Worktree,
			BrainNote: brainNote, BrainFile: brainFile, Tool: r.Tool, Model: r.Model, Previous: c.previous}),
		OnStart: func(pid int) { _, _ = d.DB.Exec(`UPDATE runs SET pid = ? WHERE id = ?`, pid, r.ID) },
	}
	d.active.Store(r.ID, true)
	d.wg.Add(1)
	if remote {
		req := RemoteRequest{RunID: r.ID, Project: p.Name, Repo: p.Path, Branch: r.Branch, StartSHA: r.startSHA,
			Tool: r.Tool, Model: r.Model, Prompt: spec.Prompt, SessionID: r.Session, CapUSD: r.CapUSD,
			TimeoutSec: int64(spec.Timeout / time.Second), Profile: r.Profile, EngineEnv: engineEnv, Price: spec.Price}
		req.AuthorName, req.AuthorEmail = id.Name, id.Email
		req.Gate = gateIn
		rctx, cancel := context.WithCancel(ctx)
		d.cancels.Store(r.ID, cancel)
		go func() {
			defer d.wg.Done()
			defer d.active.Delete(r.ID)
			defer d.cancels.Delete(r.ID)
			defer cancel()
			safego.Do("dispatch run "+r.ID, func() { d.runRemote(rctx, r, req, moved.Title) }, d.panicked(r))
		}()
		return r.Run, nil
	}
	rctx, cancel := context.WithCancel(ctx)
	d.cancels.Store(r.ID, cancel)
	go func() {
		defer d.wg.Done()
		defer d.active.Delete(r.ID)
		defer d.cancels.Delete(r.ID)
		defer cancel()
		safego.Do("dispatch run "+r.ID, func() {
			res := d.runner(r.Tool).Run(rctx, spec)
			d.finish(r, res, moved.Title)
		}, d.panicked(r))
	}()
	return r.Run, nil
}

// gateInputs are the inputs of a run's gate: the project's policy and baselines, the gate
// configuration of the run's base commit (never a copy an agent wrote, not even an earlier run's on
// the item's branch) and the base itself. Without a base there is no gate configuration to trust.
func (d *Dispatcher) gateInputs(ctx context.Context, r live) (checkrun.Inputs, error) {
	in, err := checkrun.LoadInputs(d.DB, d.Cfg, r.ProjectID)
	if err != nil {
		slog.Warn("dispatch: gate inputs unreadable; the gate uses the default policy", "run", r.ID, "err", err)
	}
	if r.gateBase == "" {
		return checkrun.Inputs{}, errors.New("the run's base commit is unknown (no merge base of the branch and its base branch)")
	}
	cfgText, err := baseGateConfig(ctx, r.root, r.gateBase)
	if err != nil {
		return checkrun.Inputs{}, err
	}
	in.BaseConfig = &cfgText
	in.Base = r.gateBase
	return in, nil
}

// ReasonPanic is the Blocked reason of a run whose goroutine panicked.
const ReasonPanic = "internal error (panic); see the log"

// panicked is what a run's goroutine does after a recovered panic: the run
// is failed and its item blocked (a run another process already ended is
// left as it is), so nothing stays "running" until the next restart.
func (d *Dispatcher) panicked(r live) func(any) {
	return func(any) { d.block(r, ReasonPanic) }
}

func (d *Dispatcher) owns(runID string) bool {
	_, ok := d.active.Load(runID)
	return ok
}

// failStart blocks the item of a run that could not reach the agent.
func (d *Dispatcher) failStart(r live, reason string) error {
	d.block(r, reason)
	return fmt.Errorf("dispatch: %s", reason)
}

// finish verifies the branch, runs the gates and moves the item. A run that
// another process ended meanwhile (recovery) is left as it is.
func (d *Dispatcher) finish(r live, res RunResult, title string) {
	summary := res.Summary
	if len(summary) > 8000 {
		summary = summary[:8000]
	}
	if res.Usage != nil {
		recordUsage(d.DB, r.Run, res.Usage)
	}
	if strings.TrimSpace(summary) == "" && res.Err == nil {
		// The runner caught no result (or the agent stopped without one in its
		// stdout): the log may still end in a result event.
		summary = lastResultText(filepath.Join(r.logDir, "agent.log"))
		if len(summary) > 8000 {
			summary = summary[:8000]
		}
	}
	usd := d.runUSD(r, res)
	_, _ = d.DB.Exec(`UPDATE runs SET usd = ?, summary = ? WHERE id = ?`, usd, summary, r.ID)
	r.USD, r.Summary = usd, summary
	bg := context.Background() // the run's ctx may be done; finishing must still work
	if res.Err == nil {
		d.br().EngineOK() // the agent ran to its end: the platform works, whatever the gates say
	}
	if res.Err != nil {
		if d.endStopped(r) {
			return
		}
		reason := failReason(res.Err, d.Cfg.Dispatch.TimeoutMin[r.Size])
		if reason == ReasonInterrupted && r.ctx != nil && r.ctx.Err() != nil && d.requeueInterrupted(r, reason) {
			return // Baton is shutting down (a deploy): the item goes back to Ready, once
		}
		if d.retryAtSizeCap(r, res, reason) || d.retryTransient(r, res, reason) {
			return
		}
		r.infra = infraKind(res, r, d)
		d.block(r, reason)
		return
	}
	if r.remote != nil && r.remote.importErr != nil {
		d.block(r, oneLine(r.remote.importErr.Error(), 300))
		return
	}
	n, err := Git(bg, r.env, r.root, "rev-list", "--count", r.startSHA+"..refs/heads/"+r.Branch)
	already := "" // the commit of an earlier run that holds the work, when the agent says so (T-70 c)
	if err != nil || n == "0" {
		if reason := DeniedReason(res.Denials); reason != "" {
			// Not the agent's own refusal: the engine denied its tools.
			d.blockWith(r, reason, agentMessage(summary))
			return
		}
		sha, onBase := "", false
		if err == nil {
			sha, onBase = d.claimedWork(bg, r, summary)
		}
		switch {
		case sha != "" && onBase:
			d.blockDone(r, sha, agentMessage(summary))
			return
		case sha == "":
			d.blockWith(r, "no commit on branch", agentMessage(summary))
			return
		case d.sentBackWork(r, r.startSHA):
			// the owner sent this very work back (or discarded it): "it is already done" is no answer to
			// his feedback, which stays on the item.
			d.blockWith(r, fmt.Sprintf("no commit: the branch is still the work you sent back (commit %s), and the agent says it is already done",
				shortSHA(r.startSHA)), agentMessage(summary))
			return
		}
		already = sha
	}
	var passed bool
	var report string
	var results []gate.Result
	gated := "" // the commit the gate judged: the only one that may be merged
	switch {
	case r.remote != nil:
		// The runner ran the project's checks in its sandbox; Baton scans the imported commit.
		if r.remote.gate != nil {
			results = r.remote.gate.Results
		} else {
			results = []gate.Result{failedCheck("gate", "the gate did not run in the runner")}
		}
		var sec []gate.Result
		gated, sec = d.remoteSecurity(bg, r)
		results = append(slices.Clone(results), sec...)
		passed, report = verdict(results)
	default:
		ctx, cancel := context.WithTimeout(bg, CheckTimeout)
		passed, report, results, gated = d.localGate(ctx, r)
		cancel()
	}
	notRecorded := false
	if passed {
		// Both paths above ran SecurityScan on gated: only such a commit is ever recorded, and a gate
		// that passed without a recorded commit is no pass (nothing would pin what gets merged).
		if err := d.recordGated(r.ID, gated); err != nil {
			passed, notRecorded = false, true
			report = strings.TrimSpace(report + "\n" + err.Error())
		}
	}
	d.fileExistingFindings(r, results)
	_, _ = d.DB.Exec(`UPDATE runs SET gates = ? WHERE id = ?`, report, r.ID)
	r.Gates = report
	if !passed {
		reason := "gates failed"
		if r.remote != nil && r.remote.gate == nil {
			reason = "the gate did not run in the runner"
		}
		if notRecorded {
			reason = "the gated commit was not recorded" // Baton's failure: no fix run
		}
		if reason == "gates failed" && already == "" && d.fixGate(r, res, report) {
			return
		}
		d.block(r, reason)
		return
	}
	files := 0
	if out, err := Git(bg, r.env, r.root, "diff", "--name-only", r.BaseBranch+"...refs/heads/"+r.Branch); err == nil && out != "" {
		files = len(strings.Split(out, "\n"))
	}
	endReason := ""
	if already != "" {
		endReason = ReasonAlreadyThere
	}
	if !d.endRun(r.ID, StateRunning, StateReview, endReason) {
		superseded(r.Run)
		return
	}
	evidence := fmt.Sprintf("gates passed, $%.2f, %d files (%s)", r.USD, files, r.ID)
	if already != "" {
		evidence = fmt.Sprintf("the work is already on the branch (commit %s, from an earlier run; this run committed nothing); %s", shortSHA(already), evidence)
	}
	if _, err := setItem(d.DB, r.proj, r.ItemID, backlog.InReview, stillInProgress,
		map[string]string{backlog.KeyEvidence: evidence, backlog.KeyFeedback: "", backlog.KeyBlocked: ""}); err != nil {
		reason := ReasonItemMoved
		if errors.Is(err, errItemMoved) {
			_ = events.Record(d.DB, "run_failed", r.ProjectID, fmt.Sprintf("%s %s (run %s)", r.ItemID, reason, r.ID))
		} else {
			reason = "backlog: " + oneLine(err.Error(), 200)
			backlogFailed(d.DB, r.Run, err)
		}
		d.endRun(r.ID, StateReview, StateFailed, reason)
		return
	}
	r.State, r.Ended = StateReview, d.now()
	d.br().RecordSuccess(r.ProjectID)
	d.br().ClearItem(r.ProjectID, r.ItemID)
	_ = events.Record(d.DB, "run_review", r.ProjectID, fmt.Sprintf("%s %s ready for review ($%.2f, run %s)", r.ItemID, title, r.USD, r.ID))
	if d.OnReview != nil {
		if run, err := getRunByID(d.DB, r.ID); err == nil {
			d.OnReview(run)
		}
	}
	if d.AfterRun != nil {
		if run, err := getRunByID(d.DB, r.ID); err == nil {
			d.AfterRun(run)
		}
	}
}

// block fails the run and moves the item to Blocked with the reason (only
// while it is still In progress: a hand move wins).
func (d *Dispatcher) block(r live, reason string) { d.blockWith(r, reason, "") }

// blockWith is block with the agent's final message (already trimmed, may be
// empty) appended to the Blocked note, so the owner sees why without the log.
func (d *Dispatcher) blockWith(r live, reason, message string) {
	if !d.endFailed(r, reason, "") {
		return
	}
	d.countFailure(r, reason)
	d.blockItem(r, reason, message)
}

// DeniedReason is the Blocked reason of a run that produced no commit after
// the engine denied tool calls (org policy or permission mode), so it is not
// mistaken for the agent's own refusal. MCP tool denials do not count (they
// would hide the real cause) and "" is returned when nothing else was denied.
// Each denial is clipped here, after the producers scrubbed credentials.
func DeniedReason(denials []string) string {
	var shown []string
	for _, d := range denials {
		if !engines.IsMCPDenial(d) && len(shown) < engines.MaxDenials {
			shown = append(shown, engines.ClipDenial(d))
		}
	}
	if len(shown) == 0 {
		return ""
	}
	return "permission denied for " + strings.Join(shown, "; ")
}

// blockItem moves the item of an ended run to Blocked with the reason, the
// agent's final message (may be empty) and, for an automatic retry, that it
// failed again after the retry.
func (d *Dispatcher) blockItem(r live, reason, message string) {
	note := fmt.Sprintf("%s (run %s, log %s)", reason, r.ID, filepath.Join(r.logDir, "agent.log"))
	if message != "" {
		note += ". Agent's last message: " + message
	}
	if r.RetryOf != "" {
		note += afterRetryNote
	}
	if _, err := setItem(d.DB, r.proj, r.ItemID, backlog.Blocked, stillInProgress, map[string]string{backlog.KeyBlocked: note}); err != nil &&
		!errors.Is(err, errItemMoved) {
		backlogFailed(d.DB, r.Run, err)
	}
	_ = events.Record(d.DB, "run_failed", r.ProjectID, fmt.Sprintf("%s %s (run %s)", r.ItemID, reason, r.ID))
}

// endRun moves run id from state from to st; false when the run was no
// longer in from (another process ended it).
func (d *Dispatcher) endRun(id, from, st, reason string) bool {
	return d.endRunAs(id, from, st, reason, "")
}

// ownerStopped reports whether StopAll marked the running run id.
func (d *Dispatcher) ownerStopped(id string) bool {
	r, err := getRunByID(d.DB, id)
	return err == nil && r.Cause == CauseStopped
}

// endRunAs is endRun with a cause (Cause*).
func (d *Dispatcher) endRunAs(id, from, st, reason, cause string) bool {
	res, err := d.DB.Exec(`UPDATE runs SET state = ?, reason = ?, cause = ?, ended = ? WHERE id = ? AND state = ?`, st, reason, cause, d.now().Unix(), id, from)
	if err != nil {
		slog.Error("dispatch: end run", "run", id, "state", st, "error", err)
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1
}

// endFailed ends a running task run as failed. It returns false when the run is not the caller's to
// go on with: another process ended it, or the owner stopped it after the caller last looked. A stop
// always holds: such a run is ended here as stopped and its item blocked, never retried or requeued.
func (d *Dispatcher) endFailed(r live, reason, cause string) bool {
	res, err := d.DB.Exec(`UPDATE runs SET state = ?, reason = ?, cause = ?, ended = ? WHERE id = ? AND state = ? AND cause != ?`,
		StateFailed, reason, cause, d.now().Unix(), r.ID, StateRunning, CauseStopped)
	if err != nil {
		slog.Error("dispatch: end run", "run", r.ID, "state", StateFailed, "error", err)
		return false
	}
	if n, err := res.RowsAffected(); err == nil && n == 1 {
		return true
	}
	if !d.endStopped(r) {
		superseded(r.Run)
	}
	return false
}

// endStopped ends a running task run the owner stopped, whatever error the killed agent left: no
// retry, no requeue, no breaker. It returns false when the run is not one.
func (d *Dispatcher) endStopped(r live) bool {
	if !d.ownerStopped(r.ID) || !d.endRunAs(r.ID, StateRunning, StateFailed, ReasonStopped, CauseStopped) {
		return false
	}
	d.blockItem(r, ReasonStopped, "")
	return true
}

// superseded logs a finishing run that another process already ended.
func superseded(r Run) {
	slog.Warn("dispatch: run was ended by another process; leaving it and its item as they are", "run", r.ID, "item", r.ItemID)
}

// backlogFailed reports a backlog write that failed even after a retry: the
// item may be stuck In progress without a run, so the owner must see it.
func backlogFailed(db *state.DB, r Run, err error) {
	slog.Error("dispatch: backlog write failed", "run", r.ID, "project", r.ProjectID, "item", r.ItemID, "error", err)
	_ = events.Record(db, "run_failed", r.ProjectID,
		fmt.Sprintf("%s BACKLOG.md write failed, move the item by hand: %s (run %s)", r.ItemID, oneLine(err.Error(), 200), r.ID))
}

func stillInProgress(cur *backlog.Item) error {
	if cur.Status != backlog.InProgress {
		return fmt.Errorf("%w (%s)", errItemMoved, cur.Status)
	}
	return nil
}

// agentMessageMax caps the agent's final message in a Blocked note.
const agentMessageMax = 1500

// agentMessage is the agent's final result text on one line, cut to
// agentMessageMax bytes on a rune boundary ("..." marks a cut).
func agentMessage(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= agentMessageMax {
		return s
	}
	cut := agentMessageMax - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// lastResultText returns the text of the last {"type":"result"} event in an
// agent log ("" when there is none). The log holds one JSON object (Claude's
// --output-format json) or one per line (stream-json), maybe after noise.
func lastResultText(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		var ev struct {
			Type   string `json:"type"`
			Result string `json:"result"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(lines[i])), &ev) == nil && ev.Type == "result" {
			return strings.TrimSpace(ev.Result)
		}
	}
	return ""
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// runCost is what a run that reported no cost (killed, timed out, crashed,
// Codex) is charged: the priced usage rows of its agent session, or its cap
// when no rows are ingested yet or prices are unknown, so the daily budget
// never counts such a run as free.
func runCost(db *state.DB, prices usage.Prices, r Run) float64 {
	if prices == nil {
		return r.CapUSD
	}
	var sessions []string
	switch r.Tool {
	case ToolCodex:
		rows, err := db.Query(`SELECT session FROM agent_sessions WHERE tool = ? AND origin = ?`, ToolCodex, "dispatch:"+r.ID)
		if err != nil {
			return r.CapUSD
		}
		for rows.Next() {
			var s string
			if rows.Scan(&s) == nil {
				sessions = append(sessions, s)
			}
		}
		_ = rows.Close()
	case ToolClaude:
		if r.Session != "" {
			sessions = []string{r.Session}
		}
	default:
		sessions = []string{r.ID} // new engines: the run's own usage row (recordUsage)
	}
	total, found := 0.0, 0
	for _, s := range sessions {
		usd, n, err := usage.SessionUSD(db, r.Tool, s, prices)
		if err != nil {
			return r.CapUSD
		}
		total, found = total+usd, found+n
	}
	if found == 0 {
		return r.CapUSD
	}
	return total
}

func failReason(err error, timeoutMin int) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("timeout after %d min: too big for one run, split it or retry it", timeoutMin)
	case errors.Is(err, context.Canceled):
		return ReasonInterrupted
	}
	msg := strings.Join(strings.Fields(err.Error()), " ")
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return "agent error: " + msg
}

// updateBacklog writes a project's BACKLOG.md; a variable so tests can
// inject a conflict.
var updateBacklog = func(root string, fn func(*backlog.Document) error) error {
	return backlog.OpenStore(root).Update(fn)
}

// setItem moves an item and sets notes ("" removes a note) in one backlog
// write; check (optional) can veto based on the current item. A write that
// lost a race with another writer (ErrConflict) is retried once.
func setItem(db *state.DB, p projects.Project, id string, to backlog.Status, check func(*backlog.Item) error, notes map[string]string) (backlog.Item, error) {
	out, err := setItemOnce(p, id, to, check, notes)
	if errors.Is(err, backlog.ErrConflict) {
		out, err = setItemOnce(p, id, to, check, notes)
	}
	if err != nil {
		return out, err
	}
	_ = events.Record(db, "item_moved", p.ID, fmt.Sprintf("%s %s -> %s", id, out.Title, to.Title()))
	return out, nil
}

func setItemOnce(p projects.Project, id string, to backlog.Status, check func(*backlog.Item) error, notes map[string]string) (backlog.Item, error) {
	var out backlog.Item
	err := updateBacklog(p.Path, func(doc *backlog.Document) error {
		cur := doc.Find(id)
		if cur == nil {
			return fmt.Errorf("%s: no item %s", p.Name, id)
		}
		if check != nil {
			if err := check(cur); err != nil {
				return err
			}
		}
		if err := doc.Move(id, to); err != nil {
			return err
		}
		if to == backlog.InProgress {
			// A run is starting (the owner pressed Run): the hold from Telegram has done its job and
			// must not linger on the item through review and send-back.
			if err := doc.RemoveTag(id, backlog.TagHeld); err != nil {
				return err
			}
			// The start time (T-79) is used up too: it must not hold back a send-back or a retry.
			if err := doc.SetNote(id, backlog.KeyStartAt, ""); err != nil {
				return err
			}
		}
		for _, k := range []string{backlog.KeyEvidence, backlog.KeyBlocked, backlog.KeyBranch, backlog.KeyRun, backlog.KeyFeedback} {
			if v, ok := notes[k]; ok {
				if err := doc.SetNote(id, k, v); err != nil {
					return err
				}
			}
		}
		out = *doc.Find(id)
		return nil
	})
	return out, err
}

func noteText(it backlog.Item, key string) string {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

func displayModel(m string) string {
	if m == "" {
		return "default model"
	}
	return m
}

// Recover fails runs left "running" by a process that is gone (serve crash,
// restart): run state failed with ReasonInterrupted, item Blocked (if still
// In progress), worktree kept, cost per runCost. A run is left alone while
// its owning baton process is alive (agent or gate phase) or its agent, a
// process group leader, still runs; runs without pids younger than two
// minutes too. Past its deadline (agent timeout + CheckTimeout + slack) a run
// is failed whatever its pids say and a surviving agent group is killed.
// Returns how many runs were failed.
func Recover(db *state.DB, cfg config.Config, now time.Time) (int, error) {
	return recoverRuns(db, cfg, now, func(string) bool { return false }, loadPrices, nil, nil,
		&breaker.Service{DB: db, Cfg: cfg.Dispatch.Breaker, Now: func() time.Time { return now }})
}

// Recover is the package Recover for d's runs: a run this process owns is
// left alone, and with a Remote a run without a local agent pid is alive
// while the runner says so (it is cancelled there past its deadline).
func (d *Dispatcher) Recover(now time.Time) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.recover(now)
}

func (d *Dispatcher) recover(now time.Time) (int, error) {
	var cancel func(string)
	if d.Remote != nil {
		cancel = d.cancelRemote
	}
	n, err := recoverRuns(d.DB, d.Cfg, now, d.owns, d.prices, d.aliveRuns(), cancel, d.br())
	if err == nil && d.Remote != nil {
		d.salvageBundles()
	}
	return n, err
}

// recoverRuns: alive (nil = no runner) lists the runner's runs; cancel
// kills one there.
func recoverRuns(db *state.DB, cfg config.Config, now time.Time, owned func(string) bool, prices func() usage.Prices,
	alive func() map[string]bool, cancel func(string), br *breaker.Service) (int, error) {
	runs, err := listRuns(db, `WHERE state = ?`, StateRunning)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range runs {
		if owned(r.ID) {
			continue
		}
		var pid, owner int
		_ = db.QueryRow(`SELECT pid, owner_pid FROM runs WHERE id = ?`, r.ID).Scan(&pid, &owner)
		agent := pid > 0 && groupLeaderAlive(pid)
		inRunner := pid == 0 && alive != nil && alive()[r.ID]
		hung := now.After(runDeadline(cfg, r)) // past its deadline: stuck, not a victim of a restart
		if !hung {
			if owner > 0 && processAlive(owner) {
				continue // the owner is still running the agent or the gates
			}
			if agent || inRunner {
				continue // orphaned agent still working; killed at the deadline
			}
			if pid == 0 && owner == 0 && now.Sub(r.Started) < 2*time.Minute {
				continue
			}
		}
		if agent {
			_ = syscall.Kill(-pid, syscall.SIGKILL) // the agent leads its own group
		}
		if inRunner && cancel != nil {
			cancel(r.ID)
		}
		usd := r.USD
		if usd <= 0 {
			usd = runCost(db, prices(), r)
		}
		stopped := r.Cause == CauseStopped && !IsRoutineItem(r.ItemID)
		reason := ReasonInterrupted
		if stopped {
			reason = ReasonStopped
		}
		res, err := db.Exec(`UPDATE runs SET state = ?, reason = ?, ended = ?, usd = ? WHERE id = ? AND state = ?`,
			StateFailed, reason, now.Unix(), usd, r.ID, StateRunning)
		if err != nil {
			return n, err
		}
		if k, err := res.RowsAffected(); err != nil || k != 1 {
			continue // ended meanwhile by its owner
		}
		n++
		logPath := filepath.Join(cfg.DataDir, "runs", r.ID, "agent.log")
		if AgentPath(cfg, r.Worktree) {
			logPath = filepath.Join(cfg.Server.AgentHome, "logs", r.ID, "agent.log")
		}
		if p, err := projects.Get(db, r.ProjectID); err == nil && IsRoutineItem(r.ItemID) {
			removeStaleRoutineWorktree(cfg, p.Path, r.Worktree)
		} else if err == nil {
			// A run a restart interrupted goes back to Ready once (a deploy must not lose it); the second
			// interruption of the same item, or a run that hung past its deadline, blocks it.
			to, note := backlog.Blocked, fmt.Sprintf("%s (run %s, log %s)", reason, r.ID, logPath)
			switch {
			case hung, stopped:
			case br.RestartRequeue(r.ProjectID, r.ItemID):
				to, note = backlog.Ready, fmt.Sprintf("%s by a restart; requeued once (run %s, log %s)", ReasonInterrupted, r.ID, logPath)
			default:
				note = fmt.Sprintf("%s by a restart again; not requeued a second time (run %s, log %s)", ReasonInterrupted, r.ID, logPath)
			}
			if _, err := setItem(db, p, r.ItemID, to, stillInProgress, map[string]string{backlog.KeyBlocked: note}); err != nil &&
				!errors.Is(err, errItemMoved) {
				backlogFailed(db, r, err)
			}
			if to == backlog.Ready {
				_, _ = db.Exec(`UPDATE runs SET cause = ? WHERE id = ?`, CauseRequeued, r.ID)
				_ = events.Record(db, "run_requeued", r.ProjectID, fmt.Sprintf("%s interrupted by a restart; requeued (run %s)", r.ItemID, r.ID))
				continue
			}
		}
		_ = events.Record(db, "run_failed", r.ProjectID, fmt.Sprintf("%s %s (run %s)", r.ItemID, reason, r.ID))
	}
	return n, nil
}

// runDeadline is when a run must have ended: agent timeout of its size (the
// largest configured when unknown), the gate timeout and slack.
func runDeadline(cfg config.Config, r Run) time.Time {
	minutes := cfg.Dispatch.TimeoutMin[r.Size]
	if minutes <= 0 {
		for _, m := range cfg.Dispatch.TimeoutMin {
			minutes = max(minutes, m)
		}
	}
	return r.Started.Add(time.Duration(minutes)*time.Minute + CheckTimeout + recoverSlack)
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// groupLeaderAlive reports whether pid runs and leads its process group, as
// every agent started by runAgent does; a reused pid after a reboot is
// almost never a group leader.
func groupLeaderAlive(pid int) bool {
	pg, err := syscall.Getpgid(pid)
	return err == nil && pg == pid
}

// GetStatus reports the dispatcher state, today's spend and the queue.
func GetStatus(db *state.DB, cfg config.Config, now time.Time) (Status, error) {
	return getStatus(db, cfg, now, nil, nil)
}

// Status is GetStatus with the shared pool: today's spend includes the other
// side's (External), as the budget check does.
func (d *Dispatcher) Status(now time.Time) (Status, error) {
	st, err := getStatus(d.DB, d.Cfg, now, d.External, d.ExternalMonth)
	st.Queue = d.automatic(st.Queue)
	st.Breaker = d.breakerStatus(now)
	if st.Breaker.Tripped && st.Enabled && !st.Paused && !st.Draining {
		st.Reason = joinReasons(ReasonBreaker+": "+st.Breaker.Reason, st.Reason)
	}
	if len(st.Breaker.Skipped) > 0 && st.Enabled && !st.Paused && !st.Draining {
		for _, sk := range st.Breaker.Skipped {
			st.Reason = joinReasons(st.Reason, d.ProjectLabel(sk.ProjectID)+" skipped: "+sk.Text())
		}
	}
	if low, unavailable := d.checkResources(); st.Enabled && !st.Paused && (low != "" || len(unavailable) > 0) {
		var parts []string
		for _, p := range append([]string{st.Reason, low}, unavailable...) {
			if p != "" {
				parts = append(parts, p)
			}
		}
		st.Reason = strings.Join(parts, "; ")
	}
	return st, err
}

func joinReasons(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "; ")
}

// ProjectLabel is a project's name for a status line (its id when it is gone).
func (d *Dispatcher) ProjectLabel(id string) string {
	if p, err := projects.Get(d.DB, id); err == nil {
		return p.Name
	}
	return id
}

func getStatus(db *state.DB, cfg config.Config, now time.Time, external func(day string) (float64, int),
	externalMonth func(month, day string) float64) (Status, error) {
	lim := Limits(db, cfg)
	loc := spending.Location(db, cfg)
	now = now.In(loc)
	st := Status{
		Enabled:        cfg.Dispatch.Enabled,
		Paused:         settings.Bool(db, settings.KeyDispatchPaused, false),
		Draining:       settings.Bool(db, settings.KeyDrain, false),
		BudgetUSD:      lim.DailyUSD,
		CodexLimit:     lim.CodexRunsPerDay,
		MonthBudgetUSD: lim.MonthlyUSD,
	}
	var berr error
	if st.ReservedUSD, berr = ReservedUSDErr(db); berr == nil {
		st.SpentUSD, st.CodexRuns, berr = SpentTodayErr(db, now)
	}
	if berr != nil {
		st.BudgetError = berr.Error()
	}
	if external != nil {
		usd, runs := external(spending.DayOf(now, loc))
		st.SpentUSD, st.CodexRuns = st.SpentUSD+usd, st.CodexRuns+runs
	}
	st.MonthSpentUSD = monthSpent(db, now, loc, externalMonth)
	var err error
	if st.PlanWaits, err = planlimits.Waits(db, now); err != nil {
		return st, err
	}
	if st.Running, err = listRuns(db, `WHERE state = ?`, StateRunning); err != nil {
		return st, err
	}
	if st.Queue, err = Eligible(db, cfg, now); err != nil {
		return st, err
	}
	switch {
	case !st.Enabled:
		st.Reason = ReasonDisabled
	case st.Paused:
		st.Reason = ReasonPaused
		if note := settings.Get(db, settings.KeyDispatchPauseNote, ""); note != "" {
			st.Reason += ": " + note
		}
	case st.Draining:
		st.Reason = ReasonDrain
	case st.BudgetError != "":
		st.Reason = ReasonBudgetUnavailable
	case st.SpentUSD+st.ReservedUSD+lim.MinCap() > st.BudgetUSD:
		st.Reason = ReasonBudget
	case st.MonthBudgetUSD > 0 && st.MonthSpentUSD+st.ReservedUSD+lim.MinCap() > st.MonthBudgetUSD:
		st.Reason = ReasonMonthly
	default:
		held, err := heldProjects(db, cfg)
		if err != nil {
			return st, err
		}
		var parts []string
		if len(held) > 0 {
			parts = append(parts, ReasonHeld+": "+strings.Join(held, ", "))
		}
		for _, w := range st.PlanWaits {
			parts = append(parts, w.Text())
		}
		st.Reason = strings.Join(parts, "; ")
	}
	return st, nil
}

const runCols = `id, project_id, item_id, tool, model, size, branch, base_branch, worktree, session, state, reason, summary, gates, started, ended, usd, cap_usd, profile, route, retry_of, gated_sha, cause, state_at`

func scanRun(sc interface{ Scan(...any) error }) (Run, error) {
	var r Run
	var started, ended, stateAt int64
	err := sc.Scan(&r.ID, &r.ProjectID, &r.ItemID, &r.Tool, &r.Model, &r.Size, &r.Branch, &r.BaseBranch, &r.Worktree,
		&r.Session, &r.State, &r.Reason, &r.Summary, &r.Gates, &started, &ended, &r.USD, &r.CapUSD, &r.Profile, &r.Route, &r.RetryOf, &r.GatedSHA, &r.Cause, &stateAt)
	r.Started = time.Unix(started, 0)
	if ended > 0 {
		r.Ended = time.Unix(ended, 0)
	}
	if stateAt > 0 {
		r.StateAt = time.Unix(stateAt, 0)
	}
	return r, err
}

func listRuns(db *state.DB, where string, args ...any) ([]Run, error) {
	rows, err := db.Query(`SELECT `+runCols+` FROM runs `+where+` ORDER BY started, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListRuns returns runs in the given states (all when none), oldest first.
func ListRuns(db *state.DB, states ...string) ([]Run, error) {
	if len(states) == 0 {
		return listRuns(db, "")
	}
	q := `WHERE state IN (?` + strings.Repeat(",?", len(states)-1) + `)`
	args := make([]any, len(states))
	for i, s := range states {
		args[i] = s
	}
	return listRuns(db, q, args...)
}

// GateOutcome reduces a run's gate report to "passed", "failed" or ""
// (the gates did not run): finish blocks a run whose gates failed with one
// of these reasons; a run with a report and another reason passed them.
func GateOutcome(r Run) string {
	switch {
	case r.Gates == "":
		return ""
	case r.Reason == "gates failed", strings.HasPrefix(r.Reason, "the gate did not run"):
		return "failed"
	}
	return "passed"
}

// GetRun returns the latest run of an item, or ErrNoRun.
func GetRun(db *state.DB, projectID, itemID string) (Run, error) {
	r, err := scanRun(db.QueryRow(`SELECT `+runCols+` FROM runs WHERE project_id = ? AND item_id = ? ORDER BY started DESC, rowid DESC LIMIT 1`, projectID, itemID))
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, fmt.Errorf("%w: %s %s", ErrNoRun, projectID, itemID)
	}
	return r, err
}

func getRunByID(db *state.DB, id string) (Run, error) {
	return scanRun(db.QueryRow(`SELECT `+runCols+` FROM runs WHERE id = ?`, id))
}

// SetRunState updates a run's state (and ended time) for review.
func SetRunState(db *state.DB, id, st string, now time.Time) error {
	if _, err := db.Exec(`UPDATE runs SET state = ?, state_at = ?, ended = CASE WHEN ended = 0 THEN ? ELSE ended END WHERE id = ?`,
		st, now.Unix(), now.Unix(), id); err != nil {
		return fmt.Errorf("run %s: %w", id, err)
	}
	return nil
}

// MarkRebase records that a sent-back run went back only to bring its branch up to date.
func MarkRebase(db *state.DB, id string) error {
	if _, err := db.Exec(`UPDATE runs SET cause = ? WHERE id = ? AND state = ?`, CauseRebase, id, StateSentBack); err != nil {
		return fmt.Errorf("run %s: %w", id, err)
	}
	return nil
}

// SetCause records why run id is about to go back to its agent (CauseAIReview, CauseRebase; "" takes it back).
func SetCause(db *state.DB, id, cause string) error {
	if _, err := db.Exec(`UPDATE runs SET cause = ? WHERE id = ? AND state = ?`, cause, id, StateReview); err != nil {
		return fmt.Errorf("run %s: %w", id, err)
	}
	return nil
}

// SentBackFor counts the item's runs that went back, or were about to, for cause.
func SentBackFor(db *state.DB, projectID, itemID, cause string) (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM runs WHERE project_id = ? AND item_id = ? AND cause = ?`,
		projectID, itemID, cause).Scan(&n)
	return n, err
}

func insertRun(db *state.DB, r Run) error {
	_, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, session, state, started, cap_usd, owner_pid, profile, route, retry_of)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.ID, r.ProjectID, r.ItemID, r.Tool, r.Model, r.Size, r.Branch, r.BaseBranch,
		r.Worktree, r.Session, r.State, r.Started.Unix(), r.CapUSD, os.Getpid(), r.Profile, r.Route, r.RetryOf)
	if err != nil {
		return fmt.Errorf("insert run: %w", err)
	}
	return nil
}

func newRunID(now time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fmt.Sprintf("r-%d-%s", now.Unix(), hex.EncodeToString(b))
}

// newUUID returns a random RFC 4122 version 4 UUID.
func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// baseGateConfig returns the project's .baton.toml as it is at commit sha ("" = there is none).
func baseGateConfig(ctx context.Context, repo, sha string) (string, error) {
	if sha == "" {
		return "", errors.New("no start commit")
	}
	env, err := PushGuardEnv(ctx, os.Environ(), repo)
	if err != nil {
		return "", err
	}
	if _, err := GitRaw(ctx, env, repo, "cat-file", "-e", sha+":"+gate.RepoConfigFile); err != nil {
		return "", nil // not in that commit
	}
	return GitRaw(ctx, env, repo, "show", sha+":"+gate.RepoConfigFile)
}
