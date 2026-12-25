package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/engines"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/routing"
)

func TestTransientKind(t *testing.T) {
	timeout := fmt.Errorf("claude: %w", context.DeadlineExceeded)
	for _, tc := range []struct {
		name      string
		err       error
		summary   string
		log       string
		committed bool
		want      string
	}{
		{name: "no error", want: ""},
		{name: "shutdown", err: fmt.Errorf("claude: %w", context.Canceled), want: ""},
		{name: "timeout", err: timeout, want: TransientTimeout},
		{name: "timeout with commits", err: timeout, committed: true, want: TransientTimeout},
		{name: "rate limit in error", err: errors.New("codex exited with 1: 429 Too Many Requests"), want: TransientRateLimit},
		{name: "overloaded in summary", err: errors.New("claude: error_during_execution"), summary: "API Error: overloaded_error", want: TransientRateLimit},
		{name: "rate limit in log", err: errors.New("claude exited with 1"), log: `{"type":"error","error":{"type":"rate_limit_error"}}`, committed: true, want: TransientRateLimit},
		{name: "usage limit is a plan limit", err: errors.New("claude exited with 1"), summary: "Claude AI usage limit reached", want: ""},
		{name: "usage limit in log", err: errors.New("codex exited with 1"), log: "You've hit your usage limit. Try again later.", want: ""},
		{name: "quota", err: errors.New("429 quota exceeded"), want: ""},
		{name: "spending cap", err: errors.New("claude: error_max_budget_usd"), want: ""},
		{name: "network", err: errors.New("claude exited with 1: read tcp: connection reset by peer"), committed: true, want: TransientNetwork},
		{name: "dns", err: errors.New("dial tcp: lookup api.example: no such host"), committed: true, want: TransientNetwork},
		{name: "crash before commit", err: errors.New("claude exited with 139"), want: TransientCrash},
		{name: "crash by a signal", err: errors.New("claude exited with -1"), want: TransientCrash},
		{name: "plain exit without a commit is the task's", err: errors.New("claude exited with 1"), summary: "I could not find the file", want: ""},
		{name: "engine error in the log", err: errors.New("codex exited with 1"), log: "{\"type\":\"start\"}\nError: connect ETIMEDOUT 192.0.2.1:443", want: TransientCrash},
		{name: "agent text in the log names a network error", err: errors.New("claude exited with 1"),
			log: `{"type":"assistant","text":"the test fails with connection refused"}`, want: ""},
		{name: "claude cannot connect", err: errors.New("claude exited with 1"), summary: "API Error: Connection error.", want: TransientNetwork},
		{name: "claude connection refused", err: errors.New("claude exited with 1"), summary: "Unable to connect to API (ConnectionRefused)", want: TransientNetwork},
		{name: "claude timed out", err: errors.New("claude exited with 1"), summary: "Request timed out.", want: TransientNetwork},
		{name: "fetch failed", err: errors.New("claude exited with 1"), summary: "TypeError: fetch failed", want: TransientNetwork},
		{name: "agent text names a failed fetch", err: errors.New("claude exited with 1"), summary: "The page says fetch failed when the cart is empty", want: ""},
		{name: "codex error event", err: errors.New("codex exited with 1"), log: `{"type":"error","message":"stream disconnected before completion"}`, want: TransientCrash},
		{name: "codex failed turn", err: errors.New("codex exited with 1"), log: `{"type":"turn.failed","error":{"message":"503 Service Unavailable"}}`, want: TransientCrash},
		{name: "codex failed turn of the task", err: errors.New("codex exited with 1"), log: `{"type":"turn.failed","error":{"message":"bad patch"}}`, want: ""},
		{name: "terminated", err: errors.New("codex exited with 143"), want: TransientCrash},
		{name: "crash after commit", err: errors.New("claude exited with 139"), committed: true, want: ""},
		{name: "auth", err: errors.New("claude exited with 1"), summary: "Invalid API key · Please run /login", want: ""},
		{name: "not logged in", err: errors.New("codex exited with 1: Not logged in"), want: ""},
		{name: "binary missing", err: errors.New(`start claude: exec: "claude": executable file not found in $PATH`), want: ""},
		{name: "missing token", err: errors.New("claude token (credential claude-token; set it with `baton connector set claude`): empty"), want: ""},
		{name: "runner dial failure", err: errors.New("runner: dial unix /run/baton/runner.sock: connect: connection refused"), want: TransientNetwork},
		{name: "runner lost mid-run", err: errors.New("runner: unexpected EOF"), want: TransientRunner},
		{name: "api 500", err: errors.New("claude exited with 1"), summary: "API Error: 500 Internal server error", want: TransientAPI},
		{name: "api 503", err: errors.New("claude exited with 1"), summary: "503 Service Unavailable", want: TransientAPI},
		{name: "host out of memory", err: errors.New("claude: signal: killed"), want: TransientHostOOM},
		{name: "own memory limit is the task's", err: errors.New("claude: signal: killed (the run hit its memory limit of 3072 MB: 2 process(es) killed by the kernel)"), want: ""},
		{name: "git cannot reach forgejo", err: errors.New("claude exited with 1"), summary: "fatal: unable to access 'https://git.example/x.git/'", committed: true, want: TransientNetwork},
		{name: "agent text mentions budget", err: errors.New("claude exited with 1"), log: "I changed the budget settings page", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transientKind(tc.err, tc.summary, tc.log, tc.committed); got != tc.want {
				t.Fatalf("transientKind = %q, want %q", got, tc.want)
			}
		})
	}
}

// attempts returns a runner whose n-th call (from 0) runs fns[n]; calls past
// the list commit like commitRunner.
func attempts(t *testing.T, fns ...func(context.Context, RunSpec) RunResult) *fakeRunner {
	commit := commitRunner(t).fn
	r := &fakeRunner{}
	r.fn = func(ctx context.Context, s RunSpec) RunResult {
		n := len(r.Specs()) - 1
		if n < len(fns) && fns[n] != nil {
			return fns[n](ctx, s)
		}
		return commit(ctx, s)
	}
	return r
}

func fails(err error, summary string, usd float64) func(context.Context, RunSpec) RunResult {
	return func(context.Context, RunSpec) RunResult { return RunResult{Err: err, Summary: summary, USD: usd} }
}

func TestAutomaticRetry(t *testing.T) {
	timeout := fmt.Errorf("claude: %w", context.DeadlineExceeded)
	commitThenCrash := func(t *testing.T) func(context.Context, RunSpec) RunResult {
		commit := commitRunner(t).fn
		return func(ctx context.Context, s RunSpec) RunResult {
			commit(ctx, s)
			return RunResult{Err: errors.New("claude exited with 139")}
		}
	}
	for _, tc := range []struct {
		name     string
		fns      func(t *testing.T) []func(context.Context, RunSpec) RunResult
		pass     bool
		runs     int
		status   backlog.Status
		note     string // must be in the Blocked note
		reason0  string // first run's reason (prefix)
		noRetry  bool
		retryEvt bool
	}{
		// T-113: started again unchanged, a run that used all its time only did so again.
		{name: "timeout is not retried",
			fns:  func(*testing.T) []func(context.Context, RunSpec) RunResult { return fns(fails(timeout, "", 0)) },
			pass: true, runs: 1, status: backlog.Blocked, note: "too big for one run", reason0: "timeout after", noRetry: true},
		{name: "rate limit without another engine goes back to Ready for a delayed retry",
			fns: func(*testing.T) []func(context.Context, RunSpec) RunResult {
				return fns(fails(errors.New("claude exited with 1: 429 Too Many Requests"), "", 0))
			},
			pass: true, runs: 1, status: backlog.Ready, note: "infrastructure failure (rate limit), retrying after", reason0: "agent error", noRetry: true},
		{name: "auth error is not retried",
			fns: func(*testing.T) []func(context.Context, RunSpec) RunResult {
				return fns(fails(errors.New("claude exited with 1"), "Invalid API key · Please run /login", 0))
			},
			pass: true, runs: 1, status: backlog.Blocked, noRetry: true},
		// A gate failure gets no transient retry; its one fix run (T-70) fails the gate too and blocks.
		{name: "gates failed are not retried, only fixed once",
			fns:  func(*testing.T) []func(context.Context, RunSpec) RunResult { return nil },
			pass: false, runs: 2, status: backlog.Blocked, note: "gates failed", retryEvt: true},
		{name: "crash after a commit is not retried",
			fns:  func(t *testing.T) []func(context.Context, RunSpec) RunResult { return fns(commitThenCrash(t)) },
			pass: true, runs: 1, status: backlog.Blocked, noRetry: true},
		{name: "retry blocked by the budget falls back to block",
			fns: func(t *testing.T) []func(context.Context, RunSpec) RunResult {
				commit := commitRunner(t).fn
				return fns(func(ctx context.Context, s RunSpec) RunResult {
					res := commit(ctx, s)
					res.USD = 49
					return res
				})
			},
			pass: false, runs: 1, status: backlog.Blocked, note: "automatic retry not started: ", reason0: "gates failed", noRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
			r := attempts(t, tc.fns(t)...)
			d := f.dispatcher(r, tc.pass)
			if _, err := d.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if got := len(r.Specs()); got != tc.runs {
				t.Fatalf("agent ran %d times, want %d", got, tc.runs)
			}
			it := f.item(p, "T-1")
			if it.Status != tc.status {
				t.Fatalf("item status = %v (notes %+v), want %v", it.Status, it.Notes, tc.status)
			}
			if tc.note != "" && !strings.Contains(note(it, backlog.KeyBlocked), tc.note) {
				t.Fatalf("Blocked note %q lacks %q", note(it, backlog.KeyBlocked), tc.note)
			}
			runs, err := listRuns(f.db, "WHERE project_id = ? AND item_id = 'T-1'", p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != tc.runs {
				t.Fatalf("%d runs stored, want %d", len(runs), tc.runs)
			}
			firstRun := runs[0]
			for _, x := range runs {
				if x.RetryOf == "" {
					firstRun = x
				}
			}
			if tc.reason0 != "" && !strings.HasPrefix(firstRun.Reason, tc.reason0) {
				t.Fatalf("first run reason = %q, want prefix %q", firstRun.Reason, tc.reason0)
			}
			if tc.noRetry {
				if WasRetried(firstRun) || RetriedAs(f.db, firstRun.ID) != "" {
					t.Fatalf("run retried: %+v", firstRun)
				}
				return
			}
			first, second := runs[0], runs[1]
			if first.RetryOf != "" { // same started second: order by retry link
				first, second = second, first
			}
			if !WasRetried(first) || first.State != StateFailed || second.RetryOf != first.ID || RetriedAs(f.db, first.ID) != second.ID {
				t.Fatalf("runs = %+v / %+v", first, second)
			}
			if second.Branch != first.Branch {
				t.Fatalf("retry on branch %q, first on %q", second.Branch, first.Branch)
			}
			if p2 := r.Specs()[1].Prompt; !strings.Contains(p2, "## Previous attempt") || !strings.Contains(p2, first.ID) {
				t.Fatalf("retry prompt lacks the previous attempt:\n%s", p2)
			}
			if strings.Contains(r.Specs()[0].Prompt, "## Previous attempt") {
				t.Fatal("first prompt has a previous attempt")
			}
			evs, err := events.List(f.db, day.AddDate(-1, 0, 0), 0)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, e := range evs {
				found = found || (e.Kind == "run_retry" && strings.Contains(e.Text, first.ID+" -> "+second.ID))
			}
			if found != tc.retryEvt {
				t.Fatalf("run_retry event found = %v", found)
			}
		})
	}
}

func fns(f ...func(context.Context, RunSpec) RunResult) []func(context.Context, RunSpec) RunResult {
	return f
}

func TestManualRetry(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
	r := attempts(t, fails(errors.New("claude exited with 1"), "Invalid API key", 0))
	d := f.dispatcher(r, true)
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if st := f.item(p, "T-1").Status; st != backlog.Blocked {
		t.Fatalf("status = %v, want Blocked", st)
	}
	if _, err := d.Retry(context.Background(), p.ID, "T-9"); err == nil {
		t.Fatal("retry of an unknown item started")
	}
	branch := note(f.item(p, "T-1"), backlog.KeyBranch)
	run, err := d.Retry(context.Background(), p.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	d.Wait()
	it := f.item(p, "T-1")
	if it.Status != backlog.InReview || note(it, backlog.KeyBlocked) != "" {
		t.Fatalf("after retry: %v %+v", it.Status, it.Notes)
	}
	if run.Branch != branch || run.RetryOf != "" {
		t.Fatalf("retry run = %+v, want branch %s and no retry_of", run, branch)
	}
	if _, err := d.Retry(context.Background(), p.ID, "T-1"); !errors.Is(err, ErrNotBlocked) {
		t.Fatalf("retry of an In review item: err = %v", err)
	}
}

func TestManualRetryNotStartedRestoresBlocked(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
	r := attempts(t, fails(errors.New("claude exited with 1"), "Invalid API key", 49))
	d := f.dispatcher(r, true)
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	before := note(f.item(p, "T-1"), backlog.KeyBlocked)
	if _, err := d.Retry(context.Background(), p.ID, "T-1"); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("retry over budget: err = %v", err)
	}
	it := f.item(p, "T-1")
	if it.Status != backlog.Blocked || note(it, backlog.KeyBlocked) != before {
		t.Fatalf("item after refused retry: %v %q (want %q)", it.Status, note(it, backlog.KeyBlocked), before)
	}
}

// After a rate limit the automatic retry goes to the next ready target of
// the engines chain (the fallback) and says so in its Route; with no other
// ready target it retries the same engine.
func TestRetryAfterRateLimitUsesFallback(t *testing.T) {
	tSonnet := routing.Target{Engine: engines.Claude, Model: "claude-sonnet-5-5"}
	for _, tc := range []struct {
		name      string
		why       map[string]string
		wantTools []string
		wantRoute string
	}{
		{name: "fallback ready", wantTools: []string{engines.Claude, engines.OpenCode},
			wantRoute: "retry after a rate limit on " + tSonnet.String() + " (moved to " + tOpenCode.String() + ")"},
		{name: "no other target ready: the item waits for a delayed retry", why: map[string]string{tOpenCode.String(): "no openrouter-api-key"},
			wantTools: []string{engines.Claude}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
			r := attempts(t, fails(errors.New("claude exited with 1: 429 Too Many Requests"), "", 0))
			d := f.dispatcher(r, true)
			var tools []string
			d.Runner = func(tool string) Runner { tools = append(tools, tool); return r }
			d.Router = &fakeRouter{chains: map[string][]routing.Target{"s/implementer": {tSonnet, tOpenCode}}, why: tc.why}
			if _, err := d.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if !slices.Equal(tools, tc.wantTools) {
				t.Fatalf("engines = %v, want %v", tools, tc.wantTools)
			}
			if len(tc.wantTools) == 1 {
				if st := f.item(p, "T-1").Status; st != backlog.Ready {
					t.Fatalf("item = %v, want Ready (delayed retry)", st)
				}
				return
			}
			runs, err := listRuns(f.db, "WHERE project_id = ? AND item_id = 'T-1' AND retry_of != ''", p.ID)
			if err != nil || len(runs) != 1 {
				t.Fatalf("retry runs %+v %v", runs, err)
			}
			if runs[0].Tool != tc.wantTools[1] || runs[0].Route != tc.wantRoute {
				t.Fatalf("retry run tool %q route %q, want %q %q", runs[0].Tool, runs[0].Route, tc.wantTools[1], tc.wantRoute)
			}
		})
	}
}
