package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/routing"
	"baton/internal/settings"
	"baton/internal/state"
)

// Transient failure kinds (never a gate or test failure). A timeout is the
// task's (too big for one run) and is not retried; every other kind is an infrastructure failure: the platform, not the
// task, failed, so the item goes back to Ready for a delayed retry and the circuit breaker counts it.
const (
	TransientTimeout   = "timeout"
	TransientRateLimit = "rate limit"
	TransientNetwork   = "network"
	// TransientCrash is an engine that ended before any commit with a sign of the platform failing (engineCrash).
	TransientCrash = "engine crash"
	// TransientAPI is a 5xx or overload answer of the engine's API.
	TransientAPI = "api error"
	// TransientHostOOM is the kernel killing the agent's processes without the run's own memory limit
	// being the cause (the host or the runner unit ran out of memory).
	TransientHostOOM = "host out of memory"
	// TransientRunner is a runner call that failed after the agent may have started: infrastructure,
	// counted by the breaker, but the item is blocked (the agent may still be running there).
	TransientRunner = "runner"
)

// IsInfra reports whether a transient kind is an infrastructure failure.
func IsInfra(kind string) bool { return kind != "" && kind != TransientTimeout }

// requeueable reports whether an infrastructure failure of this kind may put the item back to Ready.
func requeueable(kind string) bool { return IsInfra(kind) && kind != TransientRunner }

// retriedNote ends the reason of a run that was retried automatically.
const retriedNote = " (retried automatically)"

// afterRetryNote ends the Blocked note of a retry that failed again.
const afterRetryNote = " (after one automatic retry)"

var (
	// notTransientRe: plan or usage limits (planlimits waits for the reset),
	// the run's spending cap or turn limit, and auth or setup errors. A retry
	// would fail the same way.
	notTransientRe = regexp.MustCompile(`(?i)usage limit|limit reached|quota|max_budget|budget exceeded|max_turns|` +
		`\b401\b|unauthori[sz]ed|not logged in|invalid (x-)?api[ _-]?key|authenticat|executable file not found|permission denied|` +
		`claude token|credential`)
	rateLimitRe = regexp.MustCompile(`(?i)\b429\b|\b529\b|rate[ _-]?limit|overloaded|too many requests`)
	networkRe   = regexp.MustCompile(`(?i)connection reset|connection refused|broken pipe|unexpected eof|\beof\b|i/o timeout|` +
		`temporarily unavailable|temporary failure|no such host|tls handshake timeout|network is unreachable|stream disconnected|` +
		`server closed the connection|could not resolve host|unable to access|failed to connect|econnreset|etimedout|enotfound|socket hang up|econnrefused|` +
		`unable to connect to api|api error: (connection error|request timed out|fetch failed)`)
	// engineNetRe: the same said by an engine as a whole line of its own; inside a sentence it may be the agent's text.
	engineNetRe = regexp.MustCompile(`(?im)^\s*(error: )?(connection error|request timed out|fetch failed|typeerror: fetch failed)\.?\s*$`)
	apiErrorRe  = regexp.MustCompile(`(?i)\b50[0234]\b|internal server error|bad gateway|service unavailable|gateway time-?out|api error: 5`)
	// hostOOMRe: processes killed by the kernel. A run that hit its own memory limit says so (runner.noteOOM)
	// and is a task failure.
	hostOOMRe   = regexp.MustCompile(`(?i)signal: killed|out of memory|cannot allocate memory|oom-kill`)
	ownMemoryRe = regexp.MustCompile(`(?i)the run hit its memory limit`)
	// signalExitRe: the engine was ended by a signal (engines.ExitError says -1, a shell wrapper 128+n
	// for SIGILL, SIGABRT, SIGBUS, SIGKILL, SIGSEGV and SIGTERM).
	signalExitRe = regexp.MustCompile(`exited with (-1|132|134|135|137|138|139|143)\b`)
	// logRe are provider phrases that are safe to look for in an agent's log
	// tail (the agent's own text may mention budgets or limits freely).
	logLimitRe = regexp.MustCompile(`(?i)usage limit reached|you've hit your usage limit`)
	logRateRe  = regexp.MustCompile(`(?i)rate_limit_error|overloaded_error|429 too many requests`)
	// dialRe: the runner's socket could not be reached, so the run never
	// started there (any other runner error may leave the agent running).
	dialRe = regexp.MustCompile(`(?i)dial unix|connect: (connection refused|no such file or directory)`)
)

// transientKind classifies a failed run: one of the Transient* kinds, or ""
// when the failure is not transient. err is the runner's error, summary the
// agent's final text, logTail the end of its log, committed whether the run
// left a commit on its branch.
func transientKind(err error, summary, logTail string, committed bool) string {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	text := err.Error() + "\n" + summary
	logTail = withoutAgentText(logTail)
	if notTransientRe.MatchString(text) || logLimitRe.MatchString(logTail) || ownMemoryRe.MatchString(text) {
		return "" // (the run's own memory limit is the task's: a retry would hit it again)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return TransientTimeout
	}
	if strings.HasPrefix(err.Error(), "runner: ") {
		// Remote: only a failed dial is known not to have started the agent; any other runner
		// error is still the platform's (the runner could not be asked or answer).
		if dialRe.MatchString(err.Error()) {
			return TransientNetwork
		}
		return TransientRunner
	}
	switch {
	case rateLimitRe.MatchString(text) || logRateRe.MatchString(logTail):
		return TransientRateLimit
	case apiErrorRe.MatchString(text):
		return TransientAPI
	case hostOOMRe.MatchString(text):
		return TransientHostOOM
	case networkRe.MatchString(text) || engineNetRe.MatchString(text):
		return TransientNetwork
	case !committed && engineCrash(err.Error(), logTail):
		return TransientCrash
	}
	return ""
}

// withoutAgentText drops the whole JSON log lines that carry what the agent said, ran or read (Claude's
// assistant and user messages, Codex's items): the limits they name are the agent's subject, not the
// engine's state.
func withoutAgentText(logTail string) string {
	var keep []string
	for _, l := range strings.Split(logTail, "\n") {
		var ev struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(l), &ev) == nil && (ev.Type == "assistant" || ev.Type == "user" || strings.HasPrefix(ev.Type, "item.")) {
			continue
		}
		keep = append(keep, l)
	}
	return strings.Join(keep, "\n")
}

// engineCrash reports whether an agent that ended without a commit shows a sign of the platform
// failing: a signal ended the engine, or what it printed last (the plain lines of the log and Codex's
// own error events; other JSON lines carry the agent's text) has an infrastructure error. Any other exit is the task's failure.
func engineCrash(errText, logTail string) bool {
	if signalExitRe.MatchString(errText) {
		return true
	}
	for _, l := range strings.Split(logTail, "\n") {
		if l = strings.TrimSpace(l); l != "" && l[0] == '{' {
			l = engineEvent(l)
		}
		if apiErrorRe.MatchString(l) || hostOOMRe.MatchString(l) || networkRe.MatchString(l) || engineNetRe.MatchString(l) {
			return true
		}
	}
	return false
}

// engineEvent is the message of an engine's own error event in a JSON log line (Codex: "error" and
// "turn.failed"), "" for every other line.
func engineEvent(line string) string {
	var ev struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(line), &ev) != nil {
		return ""
	}
	switch ev.Type {
	case "error":
		return ev.Message + "\n" + ev.Error.Message
	case "turn.failed":
		return ev.Error.Message
	}
	return ""
}

// logTailBytes is how much of the end of agent.log the classifier reads.
const logTailBytes = 4 << 10

// logTail returns the last logTailBytes of a run's agent.log ("" when it
// cannot be read, e.g. a remote run's log Baton cannot open).
func logTail(dir string) string {
	f, err := os.Open(filepath.Join(dir, "agent.log"))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	cut := false
	if fi, err := f.Stat(); err == nil && fi.Size() > logTailBytes {
		cut = true
		if _, err := f.Seek(fi.Size()-logTailBytes, io.SeekStart); err != nil {
			return ""
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, logTailBytes))
	if err != nil {
		return ""
	}
	if cut {
		// The first line is only the end of one, so whose text it is cannot be told: with a streamed log
		// it is usually what the agent just read. Engines report their own errors in short lines, and a
		// long final answer is in the run's summary.
		_, rest, _ := bytes.Cut(b, []byte("\n"))
		return string(rest)
	}
	return string(b)
}

// committed reports whether the run left at least one commit on its branch.
func (d *Dispatcher) committed(r live) bool {
	n, err := Git(context.Background(), r.env, r.root, "rev-list", "--count", r.startSHA+"..refs/heads/"+r.Branch)
	return err == nil && n != "" && n != "0"
}

// retryTransient retries a run that failed transiently, once: the failed
// run ends with its reason and retriedNote, and a new run of the same item
// (retry_of = the failed run) starts at once on the item's branch. It
// returns false when the failure is not retried (the caller blocks the
// item as usual). When a retry was due but cannot start, it blocks the
// item itself, saying why, and returns true.
func (d *Dispatcher) retryTransient(r live, res RunResult, reason string) bool {
	if d.NoAutoRetry || r.RetryOf != "" || r.ctx == nil || r.ctx.Err() != nil || (r.remote != nil && r.remote.importErr != nil) {
		return false
	}
	kind := transientKind(res.Err, res.Summary, logTail(r.logDir), d.committed(r))
	if kind == "" || kind == TransientTimeout {
		return false // a run that used all its time would only do so again (T-113)
	}
	if kind == TransientRunner && d.Draining() {
		// A forced deploy restarts the runner before Baton, which kills the agents: the runner
		// connection dies while the drain is on. That is the deploy interrupting the run (requeued
		// once, never counted by the breaker), not the platform failing.
		return d.requeueInterrupted(r, "run interrupted (the runner was restarted by a deploy)")
	}
	if IsInfra(kind) {
		// A rate limit with another engine ready moves the work there at once (the failed target is
		// avoided); every other infrastructure failure waits for a delayed retry, so an outage does not
		// burn the budget and empty the queue into Blocked.
		if kind == TransientRateLimit && d.fallbackReady(r) {
			r.infra = kind
			d.countFailure(r, failReason(res.Err, 0))
			return d.retryNow(r, res, reason, kind)
		}
		return d.requeueInfra(r, res, reason, kind)
	}
	return d.retryNow(r, res, reason, kind)
}

// fallbackReady reports whether a rate-limited run can go to another ready target of its chain.
func (d *Dispatcher) fallbackReady(r live) bool {
	if d.Router == nil || r.proj.ID == "" {
		return false
	}
	doc, err := backlog.OpenStore(r.proj.Path).Load()
	if err != nil {
		return false
	}
	it := doc.Find(r.ItemID)
	if it == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	was := routing.Target{Engine: r.Tool, Profile: r.Profile, Model: r.Model}
	_, why := d.routeAvoiding(candidate(d.Cfg, r.proj, *it), d.now(), func(t routing.Target) bool {
		return t.Engine == was.Engine && t.Profile == was.Profile && (t.Model == "" || t.Model == was.Model)
	})
	return why == ""
}

// ReasonAgentsHeld: the project's agents are on hold (Projects view), so nothing starts on its own.
const ReasonAgentsHeld = "the project's agents are on hold"

// Kinds of an automatic retry that is not a transient failure's.
const (
	// kindCapRetry: the run was stopped at an adaptive cap; the retry gets the size's cap (T-71).
	kindCapRetry = "cost cap"
	// kindGateFix: the run's gates failed; the retry is a fix run with the gate output (T-70).
	kindGateFix = "gate fix"
)

// retryPlan is how an automatic retry differs from its failed run: kind (a Transient* kind,
// kindCapRetry or kindGateFix), a cap of its own (0 = the usual cap) and the text of its
// "Previous attempt" prompt section ("" = previousAttempt's).
type retryPlan struct {
	kind     string
	capUSD   float64
	previous string
	// countIfNotStarted: a retry that cannot start leaves a task failure, which the breaker counts.
	countIfNotStarted bool
}

// retryNow runs the one immediate automatic retry of a failed run.
func (d *Dispatcher) retryNow(r live, res RunResult, reason, kind string) bool {
	return d.retryNowWith(r, res, reason, retryPlan{kind: kind})
}

// retryNowWith is retryNow with a plan.
func (d *Dispatcher) retryNowWith(r live, res RunResult, reason string, plan retryPlan) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.endFailed(r, reason+retriedNote, "") {
		return true
	}
	next, err := d.startRetry(r, reason, plan)
	if err != nil {
		why := oneLine(err.Error(), 200)
		_, _ = d.DB.Exec(`UPDATE runs SET reason = ? WHERE id = ?`, reason+" (automatic retry not started: "+why+")", r.ID)
		if plan.countIfNotStarted {
			d.countFailure(r, reason)
		}
		d.blockItem(r, reason+"; automatic retry not started: "+why, agentMessage(r.Summary))
		return true
	}
	_ = events.Record(d.DB, "run_retry", r.ProjectID,
		fmt.Sprintf("%s retried automatically after %s (run %s -> %s)", r.ItemID, reason, r.ID, next.ID))
	return true
}

// startRetry starts the retry of r (d.mu held). The item is still In
// progress; start keeps it there and continues on its branch.
func (d *Dispatcher) startRetry(r live, reason string, plan retryPlan) (Run, error) {
	doc, err := backlog.OpenStore(r.proj.Path).Load()
	if err != nil {
		return Run{}, err
	}
	it := doc.Find(r.ItemID)
	if it == nil || it.Status != backlog.InProgress {
		return Run{}, errors.New("the item was moved meanwhile")
	}
	if why := d.skip(r.ProjectID); why != "" {
		return Run{}, errors.New(why)
	}
	// An automatic retry (a transient failure's, a cost cap's, a gate fix) is an automatic start:
	// the drain, the global breaker and the project's agent Hold stop it like any other.
	if d.Draining() {
		return Run{}, errors.New(ReasonDrain)
	}
	if g := d.br().State(); g.Tripped {
		return Run{}, errors.New(ReasonBreaker + ": " + g.Reason)
	}
	if d.Hold != nil && d.Hold(r.ProjectID) {
		return Run{}, errors.New(ReasonAgentsHeld)
	}
	switch {
	case settings.Bool(d.DB, settings.KeyDispatchPaused, false):
		return Run{}, errors.New(ReasonPaused)
	case d.automaticOff():
		return Run{}, errors.New(ReasonAutopilotOff)
	}
	c, why := d.retryRoute(candidate(d.Cfg, r.proj, *it), r.Run, plan.kind)
	if why != "" {
		return Run{}, errors.New(why)
	}
	c.retryOf = r.ID
	c.cap = plan.capUSD
	c.previous = plan.previous
	if c.previous == "" {
		c.previous = previousAttempt(r.ID, reason, agentMessage(r.Summary))
	}
	return d.start(r.ctx, c)
}

// retryRoute picks the target of an automatic retry. After a rate limit it
// is the next ready target of the chain other than the one that was rate
// limited (the engines fallback), when there is one; otherwise, and after
// other transient failures, the chain's usual choice. Route then names the
// engine the retry left.
func (d *Dispatcher) retryRoute(c Candidate, failed Run, kind string) (Candidate, string) {
	now := d.now()
	was := routing.Target{Engine: failed.Tool, Profile: failed.Profile, Model: failed.Model}
	if kind == TransientRateLimit && d.Router != nil {
		if cc, why := d.routeAvoiding(c, now, func(t routing.Target) bool {
			return t.Engine == was.Engine && t.Profile == was.Profile && (t.Model == "" || t.Model == was.Model)
		}); why == "" {
			cc.Route = "retry after a rate limit on " + was.String() + " (moved to " + routing.Target{Engine: cc.Tool, Profile: cc.Profile, Model: cc.Model}.String() + ")"
			return cc, ""
		}
	}
	return d.route(c, now)
}

// previousAttempt is the prompt section text about the failed attempt.
func previousAttempt(runID, reason, message string) string {
	s := fmt.Sprintf("The previous run of this item (%s) failed with: %s. Baton retried it once automatically; "+
		"commits of that run, if any, are already on this branch.", runID, reason)
	if message != "" {
		s += "\nIts last message: " + message
	}
	return s
}

// RetriedAs returns the id of the automatic retry of a failed run ("" when
// it was not retried).
func RetriedAs(db *state.DB, runID string) string {
	var id string
	if err := db.QueryRow(`SELECT id FROM runs WHERE retry_of = ? ORDER BY started DESC LIMIT 1`, runID).Scan(&id); err != nil {
		return ""
	}
	return id
}

// WasRetried reports whether a failed run ended with an automatic retry.
func WasRetried(r Run) bool { return strings.HasSuffix(r.Reason, retriedNote) }
