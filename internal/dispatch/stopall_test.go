package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/settings"
)

// StopAll cancels a running in-process run (a task run and a routine run) and returns how many it
// signalled; the runs end through the normal path.
func TestStopAllCancelsRunningRuns(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	started := make(chan string, 2)
	r := &fakeRunner{fn: func(ctx context.Context, s RunSpec) RunResult {
		started <- s.RunID
		<-ctx.Done()
		return RunResult{Err: ctx.Err()}
	}}
	d := f.dispatcher(r, true)
	d.Cfg.Dispatch.Concurrency, d.Cfg.Dispatch.PerProject = 3, 3
	run, err := d.RunNow(context.Background(), p.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	routineDone := make(chan error, 1)
	go func() {
		_, err := d.RunRoutine(context.Background(), routineJob(p))
		routineDone <- err
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("a run did not start")
		}
	}
	n, err := d.StopAll(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("StopAll = %d, %v", n, err)
	}
	d.Wait()
	if err := <-routineDone; err != nil {
		t.Fatalf("routine: %v", err)
	}
	got, err := GetRun(f.db, p.ID, "T-1")
	if err != nil || got.ID != run.ID || got.State == StateRunning {
		t.Fatalf("run after StopAll = %+v %v", got, err)
	}
	if running, _ := listRuns(f.db, `WHERE state = ?`, StateRunning); len(running) != 0 {
		t.Fatalf("still running: %+v", running)
	}
	// nothing running: nothing to signal
	if n, err := d.StopAll(context.Background()); err != nil || n != 0 {
		t.Fatalf("second StopAll = %d, %v", n, err)
	}
}

// With autopilot_off set the dispatcher's own Tick and routine runs start nothing; the owner's Run does.
func TestAutopilotOffStopsAutomaticStarts(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult { return RunResult{Summary: "ok"} }}
	d := f.dispatcher(r, true)
	if err := settings.Set(f.db, settings.KeyAutopilotOff, "true"); err != nil {
		t.Fatal(err)
	}
	if started, err := d.Tick(context.Background()); err != nil || len(started) != 0 {
		t.Fatalf("Tick started %v, %v", started, err)
	}
	if _, err := d.RunRoutine(context.Background(), routineJob(p)); !errors.Is(err, ErrNotNow) {
		t.Fatalf("routine err = %v", err)
	}
	if len(r.Specs()) != 0 {
		t.Fatal("an agent started while autopilot is off")
	}
	// the owner's own Run still works
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	d.Wait()
	// and clearing the flag lets routines run again
	if err := settings.Set(f.db, settings.KeyAutopilotOff, "false"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RunRoutine(context.Background(), routineJob(p)); err != nil {
		t.Fatalf("routine after clearing: %v", err)
	}
}

// m1: StopAll waits for a Tick that is starting runs (d.mu), so what a Tick had begun is cancelled.
func TestStopAllWaitsForARunningTick(t *testing.T) {
	f := newFixture(t)
	d := f.dispatcher(&fakeRunner{fn: func(context.Context, RunSpec) RunResult { return RunResult{} }}, true)
	d.mu.Lock()
	done := make(chan struct{})
	go func() {
		_, _ = d.StopAll(context.Background())
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("StopAll did not wait for d.mu")
	case <-time.After(200 * time.Millisecond):
	}
	d.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StopAll never returned")
	}
}

// m1: a Tick that is starting several runs stops at the next one when the autopilot is stopped (or the
// dispatcher paused) meanwhile.
func TestTickStopsStartingWhenStoppedMidway(t *testing.T) {
	for _, key := range []string{settings.KeyAutopilotOff, settings.KeyDispatchPaused} {
		t.Run(key, func(t *testing.T) {
			f := newFixture(t)
			f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
			f.repo("beta", projects.TrackTracked, backlogMD("- [ ] T-2 Small job @agent size:s"))
			r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult { return RunResult{Summary: "ok"} }}
			d := f.dispatcher(r, true)
			d.Cfg.Dispatch.Concurrency = 4
			d.BeforeStart = func(context.Context, projects.Project) error { return settings.Set(f.db, key, "true") }
			started, err := d.Tick(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if len(started) != 1 || len(r.Specs()) != 1 {
				t.Fatalf("started %d runs, the agent ran %d times; the second start should have seen the stop", len(started), len(r.Specs()))
			}
		})
	}
}

// m1: an automatic retry is not started while the dispatcher is paused or the autopilot stopped.
func TestRetryRefusedWhilePausedOrStopped(t *testing.T) {
	for _, tc := range []struct{ key, want string }{
		{settings.KeyAutopilotOff, ReasonAutopilotOff},
		{settings.KeyDispatchPaused, ReasonPaused},
	} {
		t.Run(tc.key, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
			commit := commitRunner(t).fn
			r := attempts(t, func(ctx context.Context, s RunSpec) RunResult {
				// the stop arrives while the first attempt runs; its gate then fails
				_ = settings.Set(f.db, tc.key, "true")
				return commit(ctx, s)
			})
			d := f.dispatcher(r, false)
			if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if len(r.Specs()) != 1 {
				t.Fatalf("the agent ran %d times: a retry started while stopped", len(r.Specs()))
			}
			if n := note(f.item(p, "T-1"), backlog.KeyBlocked); !strings.Contains(n, "automatic retry not started") || !strings.Contains(n, tc.want) {
				t.Fatalf("Blocked note = %q", n)
			}
		})
	}
}

// The T-51 stop/pause checks and T-55's resource gate both apply to Tick and RunRoutine: either one
// alone keeps an agent from starting, and a routine start leaves the dispatcher's lock free for StopAll.
func TestStopAndResourceGateBothApply(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult { return RunResult{Summary: "ok"} }}
	d := f.dispatcher(r, true)
	d.Resources = &Resources{Paths: []string{f.dir}, MinFreeDiskPercent: 10, Probe: probe(3, nil, 0, false)}
	check := func(label, wantReason string) {
		t.Helper()
		started, err := d.Tick(context.Background())
		if err != nil || len(started) != 0 {
			t.Fatalf("%s: Tick started %d (%v)", label, len(started), err)
		}
		_, err = d.RunRoutine(context.Background(), routineJob(p))
		if !errors.Is(err, ErrNotNow) || !strings.Contains(err.Error(), wantReason) {
			t.Fatalf("%s: RunRoutine = %v, want %q", label, err, wantReason)
		}
		if len(r.Specs()) != 0 {
			t.Fatalf("%s: an agent started", label)
		}
	}
	check("full disk", "3% free")
	d.Resources.Probe = probe(50, nil, 0, false)
	if err := settings.Set(f.db, settings.KeyAutopilotOff, "true"); err != nil {
		t.Fatal(err)
	}
	check("stopped", ReasonAutopilotOff)
	if err := settings.Set(f.db, settings.KeyAutopilotOff, ""); err != nil {
		t.Fatal(err)
	}
	// both clear: a routine runs, and StopAll right after does not wait on a lock left behind
	if _, err := d.RunRoutine(context.Background(), routineJob(p)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _, _ = d.StopAll(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StopAll hangs after a routine start")
	}
}
