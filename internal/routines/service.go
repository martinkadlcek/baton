package routines

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"baton/internal/actions"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/safego"
	"baton/internal/spending"
	"baton/internal/state"
)

// AgentRunner runs the agent of a report or plan routine (dispatch.Dispatcher).
type AgentRunner interface {
	RunRoutine(ctx context.Context, job dispatch.RoutineJob) (dispatch.RoutineResult, error)
}

// Service owns the routines: their CRUD, the scheduler and what each kind does.
type Service struct {
	DB  *state.DB
	Cfg config.Config
	// Runner runs report and plan agents; nil makes them fail with "no agent runner".
	Runner AgentRunner
	// Actions files the tasks of a plan routine (actions.Add, the Board's path).
	Actions actions.Deps
	// Vault is the brain a plan routine reads the project's Status and roadmap from (zero = none).
	Vault brain.Vault
	// Send delivers one message to the owner (the notifier of the role; Telegram in the server role,
	// already limited to 500 characters); nil = none. Link is the URL of the Routines view that ends a message.
	Send func(title, body string) error
	Link string
	// Spent is today's pooled spend for the digest (the dispatcher's status); nil = this machine's runs.
	Spent func(now time.Time) float64
	Now   func() time.Time
	Log   *slog.Logger
	// Every is the scan interval (0 = 30 s).
	Every time.Duration

	mu       sync.Mutex
	running  map[int64]bool // routines with a firing in this process
	spreadMu sync.Mutex     // one SpreadApply at a time
	wg       sync.WaitGroup
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Service) every() time.Duration {
	if s.Every > 0 {
		return s.Every
	}
	return 30 * time.Second
}

// loc is the zone schedules and the daily cap count in (dispatch.time_zone).
func (s *Service) loc() *time.Location { return spending.Location(s.DB, s.Cfg) }

// Wait blocks until the firings this service started have ended.
func (s *Service) Wait() { s.wg.Wait() }

// Errors of the service the web layer maps to status codes.
var (
	ErrRunning = errors.New("routine: it is running already")
	ErrBuiltin = errors.New("routine: a built-in routine cannot be deleted or change what it does")
	ErrTooMany = fmt.Errorf("routine: at most %d routines", MaxRoutines)
	// ErrSkipped: Run now did not start the routine (no free agent slot, the dispatcher is off, a cap is reached); a skipped firing is recorded.
	ErrSkipped = errors.New("routine: not started")
	// ErrNotStarted: Run now failed before the dispatcher admitted the run; the failed firing is recorded.
	ErrNotStarted = errors.New("routine: could not start")
	errNoRunner   = errors.New("no agent runner on this machine")
)

// List returns every routine.
func (s *Service) List() ([]Routine, error) { return listRoutines(s.DB) }

// Get returns one routine.
func (s *Service) Get(id int64) (Routine, error) { return getRoutine(s.DB, id) }

// Runs returns the latest firings of a routine, newest first.
func (s *Service) Runs(id int64, limit int) ([]Run, error) {
	if _, err := getRoutine(s.DB, id); err != nil {
		return nil, err
	}
	return Runs(s.DB, id, limit)
}

// checkProject refuses a project a routine cannot run in.
func (s *Service) checkProject(id string) (projects.Project, error) {
	p, err := projects.Get(s.DB, id)
	if err != nil {
		return projects.Project{}, invalid("unknown project")
	}
	if p.Track != projects.TrackTracked || !p.Git {
		return projects.Project{}, invalid("%s is not a tracked git project", p.Name)
	}
	return p, nil
}

func (s *Service) audit(who, projectID, text string) {
	_ = events.Record(s.DB, "routine", projectID, text+" by "+who)
}

// checkCaps refuses a daily cap below the cap of one run: the routine could never run. A run cap of 0
// means the size's cap from the spending limits.
func (s *Service) checkCaps(in Input) error {
	if in.CapDayUSD <= 0 {
		return nil
	}
	runCap := in.CapRunUSD
	if runCap <= 0 {
		runCap = dispatch.Limits(s.DB, s.Cfg).Cap(in.Size)
	}
	if in.CapDayUSD < runCap {
		return invalid("the per-day cap ($%.2f) is below the cap of one run ($%.2f)", in.CapDayUSD, runCap)
	}
	return nil
}

// Create stores a new routine for who (the owner's identity; the web layer has checked the session).
func (s *Service) Create(who string, in Input) (Routine, error) {
	in.Normalize()
	if err := s.fillSpreadTime(&in, 0); err != nil {
		return Routine{}, err
	}
	if err := in.Validate(); err != nil {
		return Routine{}, err
	}
	if _, err := s.checkProject(in.ProjectID); err != nil {
		return Routine{}, err
	}
	if err := s.checkCaps(in); err != nil {
		return Routine{}, err
	}
	if n, err := countRoutines(s.DB); err != nil {
		return Routine{}, err
	} else if n >= MaxRoutines {
		return Routine{}, ErrTooMany
	}
	now := s.now()
	r := Routine{Name: in.Name, Kind: in.Kind, ProjectID: in.ProjectID, Schedule: in.Schedule, Size: in.Size, Model: in.Model,
		Instructions: in.Instructions, ReadyTarget: in.ReadyTarget, MaxNew: in.MaxNew, Autostart: in.Autostart, MaxSize: in.MaxSize,
		CapRunUSD: in.CapRunUSD, CapDayUSD: in.CapDayUSD, Created: now, Updated: now, CreatedBy: who}
	r.NextRun = r.Schedule.Next(now, s.loc())
	r, err := insertRoutine(s.DB, r)
	if err != nil {
		return Routine{}, err
	}
	s.audit(who, r.ProjectID, fmt.Sprintf("routine %d %q created (%s, %s)", r.ID, r.Name, r.Kind, r.Schedule.Describe()))
	return r, nil
}

// Update replaces the editable fields of a routine. The built-in digest takes only its schedule.
func (s *Service) Update(who string, id int64, in Input) (Routine, error) {
	cur, err := getRoutine(s.DB, id)
	if err != nil {
		return Routine{}, err
	}
	if cur.Builtin != "" {
		if err := in.Schedule.Validate(); err != nil {
			return Routine{}, invalid("%v", err)
		}
		cur.Schedule = in.Schedule
	} else {
		in.Normalize()
		if err := s.fillSpreadTime(&in, id); err != nil {
			return Routine{}, err
		}
		if err := in.Validate(); err != nil {
			return Routine{}, err
		}
		if _, err := s.checkProject(in.ProjectID); err != nil {
			return Routine{}, err
		}
		if err := s.checkCaps(in); err != nil {
			return Routine{}, err
		}
		cur.Name, cur.Kind, cur.ProjectID, cur.Schedule, cur.Size, cur.Model = in.Name, in.Kind, in.ProjectID, in.Schedule, in.Size, in.Model
		cur.Instructions, cur.ReadyTarget, cur.MaxNew, cur.Autostart, cur.MaxSize = in.Instructions, in.ReadyTarget, in.MaxNew, in.Autostart, in.MaxSize
		cur.CapRunUSD, cur.CapDayUSD = in.CapRunUSD, in.CapDayUSD
	}
	now := s.now()
	cur.Updated = now
	cur.NextRun = time.Time{}
	if !cur.Paused {
		cur.NextRun = cur.Schedule.Next(now, s.loc())
	}
	if err := updateRoutine(s.DB, cur); err != nil {
		return Routine{}, err
	}
	s.audit(who, cur.ProjectID, fmt.Sprintf("routine %d %q changed (%s, %s)", cur.ID, cur.Name, cur.Kind, cur.Schedule.Describe()))
	return cur, nil
}

// SetPaused pauses or resumes a routine. Resuming schedules from now: the paused time is never replayed.
func (s *Service) SetPaused(who string, id int64, paused bool) (Routine, error) {
	cur, err := getRoutine(s.DB, id)
	if err != nil {
		return Routine{}, err
	}
	now := s.now()
	cur.Paused, cur.Updated, cur.NextRun = paused, now, time.Time{}
	if !paused {
		cur.NextRun = cur.Schedule.Next(now, s.loc())
	}
	if err := updateRoutine(s.DB, cur); err != nil {
		return Routine{}, err
	}
	word := map[bool]string{true: "paused", false: "resumed"}[paused]
	s.audit(who, cur.ProjectID, fmt.Sprintf("routine %d %q %s", cur.ID, cur.Name, word))
	return cur, nil
}

// Delete removes a routine and its history.
func (s *Service) Delete(who string, id int64) error {
	cur, err := getRoutine(s.DB, id)
	if err != nil {
		return err
	}
	if cur.Builtin != "" {
		return ErrBuiltin
	}
	if _, err := s.DB.Exec(`DELETE FROM routines WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete routine: %w", err)
	}
	s.audit(who, cur.ProjectID, fmt.Sprintf("routine %d %q deleted", cur.ID, cur.Name))
	return nil
}

// SeedBuiltins creates the built-in routines that are missing. The digest is on by default where a
// phone can receive it (digestOn: the server role) and paused elsewhere, where nobody reads it.
func (s *Service) SeedBuiltins(digestOn bool) error {
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM routines WHERE builtin = ?`, BuiltinDigest).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	now := s.now()
	r := Routine{Name: "Daily digest", Builtin: BuiltinDigest, Kind: KindDigest, Schedule: Schedule{Kind: Daily, Time: DigestTime},
		Size: defaultSize, MaxSize: defaultSize, Paused: !digestOn, Created: now, Updated: now, CreatedBy: "baton"}
	if digestOn {
		r.NextRun = r.Schedule.Next(now, s.loc())
	}
	_, err := insertRoutine(s.DB, r)
	return err
}

// Reconcile fails the firings a previous process left running: nothing here is running them any more.
func (s *Service) Reconcile() error {
	rows, err := s.DB.Query(`SELECT id, run_id FROM routine_runs WHERE state = ?`, RunRunning)
	if err != nil {
		return err
	}
	type orphan struct {
		id    int64
		runID string
	}
	var orphans []orphan
	for rows.Next() {
		var o orphan
		if rows.Scan(&o.id, &o.runID) == nil {
			orphans = append(orphans, o)
		}
	}
	_ = rows.Close()
	now := s.now()
	for _, o := range orphans {
		_, err := s.DB.Exec(`UPDATE routine_runs SET state = ?, ended = ?, reason = ? WHERE id = ? AND state = ?`,
			RunFailed, now.Unix(), "Baton restarted while it ran", o.id, RunRunning)
		if err != nil {
			return err
		}
	}
	return nil
}

// Loop reconciles, then scans for due routines until ctx ends.
func (s *Service) Loop(ctx context.Context) {
	if err := s.Reconcile(); err != nil {
		s.log().Warn("routines: reconcile", "err", err)
	}
	t := time.NewTicker(s.every())
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			s.Wait()
			return
		case <-t.C:
		}
	}
}

// missedAfter: a firing later than this behind its slot counts as one that was missed (Baton was down).
func (s *Service) missedAfter() time.Duration { return 2*s.every() + time.Minute }

// Tick fires every due routine once. A routine that was due while Baton was down is due now and
// fires once: the next slot is computed from now, never from the missed one, so downtime never
// queues up runs.
func (s *Service) Tick(ctx context.Context) {
	now := s.now()
	rs, err := listRoutines(s.DB)
	if err != nil {
		s.log().Warn("routines: list", "err", err)
		return
	}
	for _, r := range rs {
		if r.Paused || r.NextRun.IsZero() || r.NextRun.After(now) {
			continue
		}
		next := r.Schedule.Next(now, s.loc())
		if next.IsZero() || !claim(s.DB, r.ID, r.NextRun, next) {
			continue
		}
		origin := OriginSchedule
		if now.Sub(r.NextRun) > s.missedAfter() {
			origin = OriginMissed
		}
		s.fire(ctx, r, origin, &deferral{id: r.ID, claimed: next, was: r.NextRun})
	}
}

// deferral lets a firing that found no free agent slot put the schedule back, so the routine is
// due again at the next tick instead of waiting for its next slot.
type deferral struct {
	id           int64
	claimed, was time.Time
}

// RunNow fires a routine on the owner's request and returns once it is known whether it started: an
// agent routine has been admitted by the dispatcher (the run goes on in the background), or the
// digest has finished. A firing that cannot start is recorded as skipped and returned as ErrSkipped
// with the reason ("no free agent slot", the dispatcher is off, a cap is reached). A firing that
// failed before it was admitted is returned as ErrNotStarted; a later failure is only recorded.
func (s *Service) RunNow(ctx context.Context, who string, id int64) error {
	r, err := getRoutine(s.DB, id)
	if err != nil {
		return err
	}
	if !s.markRunning(id) {
		return ErrRunning
	}
	s.audit(who, r.ProjectID, fmt.Sprintf("routine %d %q run requested", r.ID, r.Name))
	ack := make(chan error, 1)
	var once sync.Once
	s.launch(ctx, r, OriginManual, nil, func(err error) { once.Do(func() { ack <- err }) })
	return <-ack
}

func (s *Service) markRunning(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running == nil {
		s.running = map[int64]bool{}
	}
	if s.running[id] {
		return false
	}
	s.running[id] = true
	return true
}

func (s *Service) unmarkRunning(id int64) {
	s.mu.Lock()
	delete(s.running, id)
	s.mu.Unlock()
}

// fire starts a scheduled firing, or records a skip when the routine is still running.
func (s *Service) fire(ctx context.Context, r Routine, origin string, d *deferral) {
	if !s.markRunning(r.ID) {
		id, err := startRun(s.DB, r.ID, origin, s.now())
		if err == nil {
			_ = endRun(s.DB, id, Run{State: RunSkipped, Reason: "the previous run is still running"}, s.now())
		}
		return
	}
	s.launch(ctx, r, origin, d, nil)
}

// launch runs the firing in its own goroutine (the routine is already marked running). When the
// firing found no free agent slot the routine is unmarked first and only then put back to due, so
// the next tick can neither skip it as "still running" nor miss it.
func (s *Service) launch(ctx context.Context, r Routine, origin string, d *deferral, ack func(error)) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		var deferred bool
		safego.Do("routine "+strconv.FormatInt(r.ID, 10), func() { deferred = s.execute(ctx, r, origin, ack) })
		s.unmarkRunning(r.ID)
		if deferred && d != nil {
			claim(s.DB, d.id, d.claimed, d.was) // due again at the next tick
		}
	}()
}

// noSlot is the reason of a firing that found no free agent slot.
const noSlot = "no free agent slot"

// execute records the firing, does the routine's work and closes the record. ack (may be nil) is told
// as soon as the outcome of starting is known. deferred is true for a scheduled firing that found no
// free agent slot: nothing is recorded and the caller puts the schedule back.
func (s *Service) execute(ctx context.Context, r Routine, origin string, ack func(error)) (deferred bool) {
	if ack == nil {
		ack = func(error) {}
	}
	acked := false
	tell := func(err error) {
		if !acked {
			acked = true
			ack(err)
		}
	}
	defer func() { tell(nil) }()
	started := s.now()
	rid, err := startRun(s.DB, r.ID, origin, started)
	if err != nil {
		s.log().Warn("routines: record", "routine", r.ID, "err", err)
		tell(fmt.Errorf("routine: could not record the run: %w", err))
		return false
	}
	prev := lastRunState(s.DB, r.ID)
	var out Run
	switch r.Kind {
	case KindDigest:
		out = s.runDigest(r)
	case KindUnused:
		out = s.runUnused(ctx)
	default:
		var busy bool
		out, busy = s.runAgent(ctx, r, func() { tell(nil) })
		if busy {
			if origin != OriginManual {
				dropRun(s.DB, rid)
				return true
			}
			out = Run{State: RunSkipped, Reason: noSlot}
		}
	}
	if err := endRun(s.DB, rid, out, s.now()); err != nil {
		s.log().Warn("routines: close", "routine", r.ID, "err", err)
	}
	switch out.State {
	case RunSkipped:
		tell(fmt.Errorf("%w: %s", ErrSkipped, out.Reason))
	case RunFailed:
		// Heard only if the run failed before it was admitted: an admitted run was already told.
		tell(fmt.Errorf("%w: %s", ErrNotStarted, out.Reason))
	}
	out.ID, out.RoutineID, out.Origin, out.Started = rid, r.ID, origin, started
	_ = events.Record(s.DB, "routine", r.ProjectID, fmt.Sprintf("routine %d %q %s%s", r.ID, r.Name, out.State, reasonSuffix(out.Reason)))
	s.notify(r, out, prev)
	return false
}

func reasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return ": " + oneLine(reason, maxReason)
}

// maxReason bounds a stored reason.
const maxReason = 300

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n-1]) + "…"
	}
	return s
}
