package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/breaker"
	"baton/internal/projects"
	"baton/internal/settings"
)

// clock is a settable time for a dispatcher.
type clock struct{ t atomic.Int64 }

func newClock(t time.Time) *clock { c := &clock{}; c.t.Store(t.UnixNano()); return c }
func (c *clock) Now() time.Time   { return time.Unix(0, c.t.Load()) }
func (c *clock) Add(d time.Duration) {
	c.t.Add(int64(d))
}

func tickWait(t *testing.T, d *Dispatcher) []Run {
	t.Helper()
	started, err := d.Tick(context.Background())
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	d.Wait()
	return started
}

func fourItems() string {
	return backlogMD("- [ ] T-1 One @agent size:s p1", "- [ ] T-2 Two @agent size:s p2", "- [ ] T-3 Three @agent size:s p2",
		"- [ ] T-4 Four @agent size:s p3")
}

// Three failed runs in a row (the gates fail) skip the project for an hour; the reason shows in the
// status, other projects keep running, and a success after the hour starts the count again.
func TestProjectBreakerSkipsAfterThreeFailures(t *testing.T) {
	f := newFixture(t)
	bad := f.repo("bad", projects.TrackTracked, fourItems())
	clk := newClock(day)
	r := commitRunner(t)
	d := f.dispatcher(r, true)
	d.Now = clk.Now
	failing := true
	d.Check = func(_ context.Context, root string) (bool, string) {
		return !failing || !strings.Contains(root, bad.ID), "gate"
	}
	for i := 0; i < 3; i++ {
		clk.Add(time.Minute)
		if got := tickWait(t, d); len(got) == 0 {
			t.Fatalf("tick %d started nothing", i)
		}
	}
	if st := f.item(bad, "T-4").Status; st != backlog.Ready {
		t.Fatalf("T-4 should still wait, is %v", st)
	}
	for _, id := range []string{"T-1", "T-2", "T-3"} {
		if st := f.item(bad, id).Status; st != backlog.Blocked {
			t.Fatalf("%s = %v, want Blocked (gates failed)", id, st)
		}
	}
	good := f.repo("good", projects.TrackTracked, backlogMD("- [ ] T-1 Fine @agent size:s p3"))
	before := len(r.Specs())
	st, err := d.Status(clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.Reason, "bad skipped: circuit breaker: 3 failures in a row") || len(st.Breaker.Skipped) != 1 {
		t.Fatalf("status reason %q, skipped %+v", st.Reason, st.Breaker.Skipped)
	}
	for _, c := range st.Queue {
		if c.ProjectID == bad.ID {
			t.Fatalf("a skipped project is not in the queue: %+v", c)
		}
	}
	if d.ProjectBreaker(bad.ID) == "" || d.ProjectBreaker(good.ID) != "" {
		t.Fatalf("ProjectBreaker bad %q good %q", d.ProjectBreaker(bad.ID), d.ProjectBreaker(good.ID))
	}
	clk.Add(time.Minute)
	tickWait(t, d)
	if len(r.Specs()) != before+1 || f.item(good, "T-1").Status != backlog.InReview {
		t.Fatalf("the other project ran, the skipped one did not: %d specs", len(r.Specs())-before)
	}
	if st := f.item(bad, "T-4").Status; st != backlog.Ready {
		t.Fatalf("T-4 ran while its project was skipped: %v", st)
	}
	// An hour later the project is back; a success ends the streak.
	clk.Add(61 * time.Minute)
	failing = false
	if got := tickWait(t, d); len(got) != 1 || got[0].ProjectID != bad.ID {
		t.Fatalf("after the hour: %+v", got)
	}
	if d.ProjectBreaker(bad.ID) != "" {
		t.Fatal("a success clears the skip")
	}
}

// An infrastructure failure puts the item back to Ready with a 5 to 15 minute delay (not Blocked),
// bounded by retry_max; the note says when it runs again.
func TestInfraFailureRequeuesWithDelayThenBlocks(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.Breaker.RetryMax = 2
	f.cfg.Dispatch.Breaker.InfraFailures = 99 // keep the global breaker out of this test
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	clk := newClock(day)
	r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult {
		return RunResult{Err: errors.New("claude exited with 1: 429 Too Many Requests")}
	}}
	d := f.dispatcher(r, true)
	d.Now = clk.Now
	d.Breaker = &breaker.Service{DB: f.db, Cfg: f.cfg.Dispatch.Breaker, Now: clk.Now, Rand: func() float64 { return 0.5 }}
	for attempt := 1; attempt <= 2; attempt++ {
		if got := tickWait(t, d); len(got) != 1 {
			t.Fatalf("attempt %d: started %d", attempt, len(got))
		}
		it := f.item(p, "T-1")
		wantAt := clk.Now().Add(10 * time.Minute).Format("15:04")
		if it.Status != backlog.Ready || !strings.Contains(note(it, backlog.KeyBlocked), "retrying after "+wantAt) ||
			!strings.Contains(note(it, backlog.KeyBlocked), fmt.Sprintf("attempt %d of 2", attempt)) {
			t.Fatalf("attempt %d: item %v %+v", attempt, it.Status, it.Notes)
		}
		if note(it, backlog.KeyBranch) == "" {
			t.Fatal("the branch note stays so the retry continues on it")
		}
		// Not before its time.
		clk.Add(9 * time.Minute)
		if got := tickWait(t, d); len(got) != 0 {
			t.Fatalf("started %d runs before the retry time", len(got))
		}
		st, _ := d.Status(clk.Now())
		if len(st.Breaker.Waiting) != 1 || len(st.Queue) != 0 {
			t.Fatalf("waiting %v queue %v", st.Breaker.Waiting, st.Queue)
		}
		clk.Add(2 * time.Minute)
	}
	// Third failure: no retries left.
	if got := tickWait(t, d); len(got) != 1 {
		t.Fatal("the last attempt must start")
	}
	it := f.item(p, "T-1")
	if it.Status != backlog.Blocked || !strings.Contains(note(it, backlog.KeyBlocked), "no retries left") {
		t.Fatalf("after the retries: %v %+v", it.Status, it.Notes)
	}
	runs, _ := listRuns(f.db, "WHERE project_id = ?", p.ID)
	if len(runs) != 3 {
		t.Fatalf("%d runs, want 3", len(runs))
	}
	for _, x := range runs {
		if x.State != StateFailed {
			t.Fatalf("run %+v", x)
		}
	}
}

// Infrastructure failures across projects trip the global breaker: nothing starts (tasks and
// routines), one alert goes out, the owner's own Run still works, a successful probe resets it after
// its backoff, and a manual reset works at once.
func TestGlobalBreakerStopsStartsAndResets(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.Concurrency = 5
	var ps []projects.Project
	for _, n := range []string{"a", "b", "c", "d"} {
		ps = append(ps, f.repo(n, projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s")))
	}
	clk := newClock(day)
	down := true
	r := &fakeRunner{fn: func(ctx context.Context, s RunSpec) RunResult {
		if down {
			return RunResult{Err: errors.New("claude exited with 1: API Error: 529 overloaded_error")}
		}
		return commitRunner(t).fn(ctx, s)
	}}
	d := f.dispatcher(r, true)
	d.Now = clk.Now
	var alerts []string
	d.Report = func(name, msg string) { alerts = append(alerts, name+": "+msg) }
	d.Resolve = func(name, msg string) { alerts = append(alerts, "resolved "+name) }
	var probes int
	d.Probe = func(context.Context) error {
		probes++
		if down {
			return errors.New("engine still down")
		}
		return nil
	}
	// All four projects fail at once; the third failure trips the breaker (the fourth is in flight).
	started := tickWait(t, d)
	if len(started) != 4 || !d.BreakerService().Tripped() {
		t.Fatalf("started %d, tripped %v", len(started), d.BreakerService().Tripped())
	}
	if len(alerts) != 1 || !strings.HasPrefix(alerts[0], "breaker: Baton stopped starting agents") {
		t.Fatalf("one alert on the trip: %v", alerts)
	}
	for _, p := range ps {
		if st := f.item(p, "T-1").Status; st != backlog.Ready {
			t.Fatalf("%s: infrastructure failures requeue, got %v", p.Name, st)
		}
	}
	// While tripped: no automatic start, the status says why.
	clk.Add(30 * time.Minute) // the item delays are over, the probe is due
	down = true
	if got := tickWait(t, d); len(got) != 0 || probes != 1 {
		t.Fatalf("tripped: started %d, probes %d", len(got), probes)
	}
	st, _ := d.Status(clk.Now())
	if !st.Breaker.Tripped || !strings.HasPrefix(st.Reason, ReasonBreaker) {
		t.Fatalf("status = %+v", st)
	}
	if _, err := d.RunRoutine(context.Background(), RoutineJob{RoutineID: 1, ProjectID: ps[0].ID, Name: "r", Size: "s", Prompt: "p"}); !errors.Is(err, ErrNotNow) ||
		!strings.Contains(err.Error(), ReasonBreaker) {
		t.Fatalf("a routine must not start while tripped: %v", err)
	}
	// the owner's own Run is his call.
	down = false
	if run, err := d.RunNow(context.Background(), ps[3].ID, "T-1"); err != nil {
		t.Fatalf("RunNow while tripped: %v", err)
	} else {
		d.Wait()
		if got, _ := getRunByID(f.db, run.ID); got.State != StateReview {
			t.Fatalf("run = %+v", got)
		}
	}
	// A probe that fails doubles the wait; one that works resets.
	g := d.BreakerService().State()
	clk.Add(time.Hour)
	if got := tickWait(t, d); len(got) == 0 || d.BreakerService().Tripped() {
		t.Fatalf("a working probe resets the breaker and work resumes: started %d tripped %v (%+v)", len(got), d.BreakerService().Tripped(), g)
	}
	if len(alerts) != 2 || alerts[1] != "resolved breaker" {
		t.Fatalf("alerts = %v", alerts)
	}
	// Manual reset.
	down = true
	for _, p := range ps[:3] {
		d.BreakerService().RecordFailure(p.ID, "x", breaker.KindInfra)
	}
	if !d.BreakerService().Tripped() {
		t.Fatal("not tripped")
	}
	if !d.ResetBreaker("Alex") || d.BreakerService().Tripped() {
		t.Fatal("manual reset")
	}
}

// A drain stops every automatic start and the owner's Run and Retry, says so in the status, and leaves
// the runs that are going alone.
func TestDrainStopsNewStarts(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s", "- [ ] T-2 Two @agent size:s  Blocked: x"))
	d := f.dispatcher(commitRunner(t), true)
	if err := settings.Set(f.db, settings.KeyDrain, "true"); err != nil {
		t.Fatal(err)
	}
	if !d.Draining() {
		t.Fatal("Draining")
	}
	if got := tickWait(t, d); len(got) != 0 {
		t.Fatalf("started %d while draining", len(got))
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); !errors.Is(err, ErrDraining) {
		t.Fatalf("RunNow: %v", err)
	}
	if _, err := d.Retry(context.Background(), p.ID, "T-2"); !errors.Is(err, ErrDraining) {
		t.Fatalf("Retry: %v", err)
	}
	if st := f.item(p, "T-2").Status; st != backlog.Ready && st != backlog.Blocked {
		t.Fatalf("a refused retry leaves the item alone: %v", st)
	}
	if _, err := d.RunRoutine(context.Background(), RoutineJob{RoutineID: 1, ProjectID: p.ID, Name: "r", Size: "s", Prompt: "p"}); !errors.Is(err, ErrNotNow) ||
		!strings.Contains(err.Error(), "draining") {
		t.Fatalf("RunRoutine: %v", err)
	}
	st, _ := d.Status(day)
	if !st.Draining || st.Reason != ReasonDrain {
		t.Fatalf("status = %+v", st)
	}
	if err := settings.Set(f.db, settings.KeyDrain, "false"); err != nil {
		t.Fatal(err)
	}
	if got := tickWait(t, d); len(got) == 0 {
		t.Fatal("drain off: work resumes")
	}
}

// Baton shutting down (a deploy restart) ends a run as "run interrupted": the item goes back to Ready,
// once; the second shutdown blocks it. Stop all (the run's own context) still blocks.
func TestShutdownRequeuesOnce(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	started := make(chan struct{}, 1)
	r := &fakeRunner{fn: func(ctx context.Context, _ RunSpec) RunResult {
		started <- struct{}{}
		<-ctx.Done()
		return RunResult{Err: ctx.Err()}
	}}
	for round, want := range []backlog.Status{backlog.Ready, backlog.Blocked} {
		d := f.dispatcher(r, true)
		serve, shutdown := context.WithCancel(context.Background())
		if _, err := d.Tick(serve); err != nil {
			t.Fatal(err)
		}
		<-started
		shutdown() // serve's context: the process is stopping
		d.Wait()
		it := f.item(p, "T-1")
		if it.Status != want {
			t.Fatalf("round %d: item %v %+v, want %v", round, it.Status, it.Notes, want)
		}
		if want == backlog.Ready {
			if !strings.Contains(note(it, backlog.KeyBlocked), "requeued once") {
				t.Fatalf("note %q", note(it, backlog.KeyBlocked))
			}
		}
		if run, _ := GetRun(f.db, p.ID, "T-1"); (run.Cause == CauseRequeued) != (want == backlog.Ready) || run.Reason != ReasonInterrupted {
			t.Fatalf("round %d: run cause %q reason %q", round, run.Cause, run.Reason)
		}
	}
	// Stop all cancels only the run's own context.
	f2 := newFixture(t)
	p2 := f2.repo("beta", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	d := f2.dispatcher(r, true)
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-started
	if n, err := d.StopAll(context.Background()); err != nil || n != 1 {
		t.Fatalf("StopAll = %d %v", n, err)
	}
	d.Wait()
	if st := f2.item(p2, "T-1").Status; st != backlog.Blocked {
		t.Fatalf("a stopped run is blocked: %v", st)
	}
}

// A routine's infrastructure failure counts toward the global breaker but never against a project.
func TestRoutineInfraFailureCountsGlobally(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult {
		return RunResult{Err: errors.New("claude exited with 1: connection reset by peer")}
	}}
	d := f.dispatcher(r, true)
	for i := 0; i < 3; i++ {
		res, err := d.RunRoutine(context.Background(), RoutineJob{RoutineID: int64(i + 1), ProjectID: p.ID, Name: "r", Size: "s", Prompt: "p"})
		if err != nil && i < 3 {
			t.Fatalf("routine %d: %v", i, err)
		}
		if res.Run.State != StateFailed {
			t.Fatalf("run = %+v", res.Run)
		}
	}
	if !d.BreakerService().Tripped() {
		t.Fatal("three infrastructure failures of routines trip the breaker")
	}
	if len(d.BreakerService().Skipped()) != 0 {
		t.Fatal("a routine never counts against its project")
	}
}

// A forced deploy restarts the runner while Baton still runs: the agent's connection dies with "runner: EOF".
// With the drain on that is the deploy interrupting the run, so the item goes back to Ready (once) and the
// breaker counts nothing.
func TestRunnerRestartDuringDrainRequeuesWithoutCountingFailures(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.Breaker.InfraFailures = 1 // one counted infrastructure failure would trip it
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult {
		if err := settings.Set(f.db, settings.KeyDrain, "true"); err != nil {
			t.Error(err)
		}
		return RunResult{Err: errors.New("runner: read unix @->/run/baton-runner.sock: EOF")}
	}}
	d := f.dispatcher(r, true)
	if got := tickWait(t, d); len(got) != 1 {
		t.Fatalf("started %d", len(got))
	}
	it := f.item(p, "T-1")
	if it.Status != backlog.Ready || !strings.Contains(note(it, backlog.KeyBlocked), "requeued once") {
		t.Fatalf("item %v %+v", it.Status, it.Notes)
	}
	if g := d.BreakerService().State(); g.Tripped {
		t.Fatalf("the breaker tripped on a deploy's restart: %+v", g)
	}
}

// During a forced deploy's drain a run killed by the runner restart that cannot be requeued (it was itself
// an automatic retry, or the item was requeued once already) is blocked, but never counted by the breaker.
func TestDrainBlocksWithoutCountingWhenNoRequeueIsLeft(t *testing.T) {
	drainOn := func(f *fixture) {
		if err := settings.Set(f.db, settings.KeyDrain, "true"); err != nil {
			t.Error(err)
		}
	}
	runnerGone := errors.New("runner: read unix @->/run/baton-runner.sock: EOF")
	cases := []struct {
		name string
		// round i runs the item once; its runner turns the drain on and returns the error (nil: none).
		rounds []func(f *fixture) error
		want   backlog.Status
	}{
		{"the failed run was itself a retry", []func(f *fixture) error{
			func(*fixture) error { return nil }, // its gate fails: a fix run at once, not counted
			func(f *fixture) error { drainOn(f); return runnerGone },
		}, backlog.Blocked},
		{"the item was requeued once already", []func(f *fixture) error{
			func(f *fixture) error { drainOn(f); return runnerGone }, // requeued
			func(f *fixture) error { drainOn(f); return runnerGone }, // no requeue left: blocked
		}, backlog.Blocked},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.Dispatch.Breaker.InfraFailures = 1 // one counted infrastructure failure would trip it
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
			calls := 0
			commit := commitRunner(t).fn
			r := &fakeRunner{fn: func(ctx context.Context, s RunSpec) RunResult {
				i := calls
				calls++
				if i >= len(c.rounds) {
					return RunResult{Err: errors.New("unexpected extra run")}
				}
				if err := c.rounds[i](f); err != nil {
					return RunResult{Err: err}
				}
				return commit(ctx, s)
			}}
			d := f.dispatcher(r, false)
			for i := 0; calls < len(c.rounds); i++ {
				if i > 3 {
					t.Fatalf("only %d of %d runs happened", calls, len(c.rounds))
				}
				if err := settings.Set(f.db, settings.KeyDrain, "false"); err != nil {
					t.Fatal(err)
				}
				tickWait(t, d)
			}
			if it := f.item(p, "T-1"); it.Status != c.want {
				t.Fatalf("item %v %+v, want %v", it.Status, it.Notes, c.want)
			}
			if g := d.BreakerService().State(); g.Tripped {
				t.Fatalf("the breaker counted a deploy's interruption: %+v", g)
			}
			if sk := d.BreakerService().Skipped(); len(sk) != 0 {
				t.Fatalf("the project was skipped: %+v", sk)
			}
		})
	}
}

// T-64: one item failing again and again for an infrastructure reason does not trip the global breaker.
func TestOneItemsRepeatsDoNotTripTheBreaker(t *testing.T) {
	f := newFixture(t)
	d := f.dispatcher(commitRunner(t), true)
	fail := func(item string) {
		d.countFailure(live{Run: Run{ProjectID: "p", ItemID: item}, infra: TransientNetwork}, "connection reset")
	}
	for range 4 {
		fail("T-1")
	}
	fail("T-2")
	if d.BreakerService().Tripped() {
		t.Fatal("two items tripped a breaker with a limit of three")
	}
	fail("T-3")
	if !d.BreakerService().Tripped() {
		t.Fatal("three items must trip it")
	}
}
