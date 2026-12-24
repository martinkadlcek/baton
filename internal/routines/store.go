package routines

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"baton/internal/dispatch"
	"baton/internal/state"
)

// ErrNotFound is returned for an unknown routine.
var ErrNotFound = errors.New("routine: not found")

const routineCols = `id, name, builtin, kind, project_id, schedule, size, model, instructions, ready_target, max_new,
	autostart, max_size, cap_run_usd, cap_day_usd, paused, next_run, created, updated, created_by`

type scanner interface{ Scan(...any) error }

func scanRoutine(sc scanner) (Routine, error) {
	var r Routine
	var sched string
	var auto, paused int
	var next, created, updated int64
	if err := sc.Scan(&r.ID, &r.Name, &r.Builtin, &r.Kind, &r.ProjectID, &sched, &r.Size, &r.Model, &r.Instructions,
		&r.ReadyTarget, &r.MaxNew, &auto, &r.MaxSize, &r.CapRunUSD, &r.CapDayUSD, &paused, &next, &created, &updated, &r.CreatedBy); err != nil {
		return Routine{}, err
	}
	if err := json.Unmarshal([]byte(sched), &r.Schedule); err != nil {
		return Routine{}, fmt.Errorf("routine %d: schedule: %w", r.ID, err)
	}
	r.Autostart, r.Paused = auto != 0, paused != 0
	if next > 0 {
		r.NextRun = time.Unix(next, 0)
	}
	r.Created, r.Updated = time.Unix(created, 0), time.Unix(updated, 0)
	return r, nil
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// listRoutines returns every routine, the built-in ones first then by id.
func listRoutines(db *state.DB) ([]Routine, error) {
	rows, err := db.Query(`SELECT ` + routineCols + ` FROM routines ORDER BY builtin = '', id`)
	if err != nil {
		return nil, fmt.Errorf("routines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Routine
	for rows.Next() {
		r, err := scanRoutine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func getRoutine(db *state.DB, id int64) (Routine, error) {
	r, err := scanRoutine(db.QueryRow(`SELECT `+routineCols+` FROM routines WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Routine{}, ErrNotFound
	}
	return r, err
}

func countRoutines(db *state.DB) (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM routines WHERE builtin = ''`).Scan(&n)
	return n, err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// insertRoutine stores r (ID ignored) and returns it with its id.
func insertRoutine(db *state.DB, r Routine) (Routine, error) {
	sched, err := json.Marshal(r.Schedule)
	if err != nil {
		return Routine{}, err
	}
	res, err := db.Exec(`INSERT INTO routines (name, builtin, kind, project_id, schedule, size, model, instructions, ready_target, max_new,
		autostart, max_size, cap_run_usd, cap_day_usd, paused, next_run, created, updated, created_by) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.Name, r.Builtin, r.Kind, r.ProjectID, string(sched), r.Size, r.Model, r.Instructions, r.ReadyTarget, r.MaxNew,
		b2i(r.Autostart), r.MaxSize, r.CapRunUSD, r.CapDayUSD, b2i(r.Paused), unixOrZero(r.NextRun), r.Created.Unix(), r.Updated.Unix(), r.CreatedBy)
	if err != nil {
		return Routine{}, fmt.Errorf("insert routine: %w", err)
	}
	r.ID, err = res.LastInsertId()
	return r, err
}

// updateRoutine writes the editable fields, the pause flag and the next firing of r.
func updateRoutine(db *state.DB, r Routine) error {
	sched, err := json.Marshal(r.Schedule)
	if err != nil {
		return err
	}
	res, err := db.Exec(`UPDATE routines SET name = ?, kind = ?, project_id = ?, schedule = ?, size = ?, model = ?, instructions = ?,
		ready_target = ?, max_new = ?, autostart = ?, max_size = ?, cap_run_usd = ?, cap_day_usd = ?, paused = ?, next_run = ?, updated = ? WHERE id = ?`,
		r.Name, r.Kind, r.ProjectID, string(sched), r.Size, r.Model, r.Instructions, r.ReadyTarget, r.MaxNew, b2i(r.Autostart), r.MaxSize,
		r.CapRunUSD, r.CapDayUSD, b2i(r.Paused), unixOrZero(r.NextRun), r.Updated.Unix(), r.ID)
	if err != nil {
		return fmt.Errorf("update routine: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// claim moves next_run of an unpaused routine from from to to in one statement: of two ticks (or
// processes) that saw the routine due, exactly one wins and fires it.
func claim(db *state.DB, id int64, from, to time.Time) bool {
	res, err := db.Exec(`UPDATE routines SET next_run = ? WHERE id = ? AND paused = 0 AND next_run = ?`, unixOrZero(to), id, unixOrZero(from))
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1
}

const runCols = `id, routine_id, state, origin, started, ended, run_id, usd, reason, result, filed`

func scanRun(sc scanner) (Run, error) {
	var r Run
	var started, ended int64
	if err := sc.Scan(&r.ID, &r.RoutineID, &r.State, &r.Origin, &started, &ended, &r.RunID, &r.USD, &r.Reason, &r.Result, &r.Filed); err != nil {
		return Run{}, err
	}
	r.Started = time.Unix(started, 0)
	if ended > 0 {
		r.Ended = time.Unix(ended, 0)
	}
	return r, nil
}

// startRun records a running firing and returns its id.
func startRun(db *state.DB, routineID int64, origin string, now time.Time) (int64, error) {
	res, err := db.Exec(`INSERT INTO routine_runs (routine_id, state, origin, started) VALUES (?, ?, ?, ?)`,
		routineID, RunRunning, origin, now.Unix())
	if err != nil {
		return 0, fmt.Errorf("record routine run: %w", err)
	}
	return res.LastInsertId()
}

// endRun closes a running firing.
func endRun(db *state.DB, id int64, r Run, now time.Time) error {
	_, err := db.Exec(`UPDATE routine_runs SET state = ?, ended = ?, run_id = ?, usd = ?, reason = ?, result = ?, filed = ? WHERE id = ?`,
		r.State, now.Unix(), r.RunID, r.USD, r.Reason, r.Result, r.Filed, id)
	if err != nil {
		return fmt.Errorf("close routine run: %w", err)
	}
	return nil
}

// dropRun deletes a firing that never started (no agent slot was free).
func dropRun(db *state.DB, id int64) {
	_, _ = db.Exec(`DELETE FROM routine_runs WHERE id = ? AND state = ?`, id, RunRunning)
}

// Runs lists the latest firings of a routine, newest first.
func Runs(db *state.DB, routineID int64, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := db.Query(`SELECT `+runCols+` FROM routine_runs WHERE routine_id = ? ORDER BY id DESC LIMIT ?`, routineID, limit)
	if err != nil {
		return nil, fmt.Errorf("routine runs: %w", err)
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

// spentSince is what the routine's firings that started at or after since cost.
func spentSince(db *state.DB, routineID int64, since time.Time) float64 {
	var v float64
	// The dispatcher's runs table, not the firings: it holds a cost as soon as the run is closed (and a
	// recovered run's too), whatever happened to the firing record.
	_ = db.QueryRow(`SELECT COALESCE(SUM(usd), 0) FROM runs WHERE item_id = ? AND started >= ?`, fmt.Sprintf("%s%d", dispatch.RoutineItemPrefix, routineID), since.Unix()).Scan(&v)
	return v
}

// lastRunState is the state of the routine's latest finished firing that was not skipped ("" when
// none): a skipped firing is neither a success nor a failure, so it does not end a failure streak.
func lastRunState(db *state.DB, routineID int64) string {
	var s string
	_ = db.QueryRow(`SELECT state FROM routine_runs WHERE routine_id = ? AND state NOT IN (?, ?) ORDER BY id DESC LIMIT 1`, routineID, RunRunning, RunSkipped).Scan(&s)
	return s
}

// recentFiledTitles are the titles the plan routines of a project filed since a time (a task that
// is Done by now has left the backlog's open sections but must not be proposed again).
func recentFiledTitles(db *state.DB, projectID string, since time.Time) []string {
	rows, err := db.Query(`SELECT rr.filed FROM routine_runs rr JOIN routines r ON r.id = rr.routine_id
		WHERE r.project_id = ? AND rr.started >= ? AND rr.filed != ''`, projectID, since.Unix())
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var filed string
		if rows.Scan(&filed) != nil {
			continue
		}
		for _, line := range strings.Split(filed, "\n") {
			if _, title, ok := strings.Cut(line, " "); ok {
				out = append(out, title)
			}
		}
	}
	return out
}

// plannedTasks counts, by project id, the tasks plan routines filed in firings that ended since a time
// ("T-12 Title" per line in filed).
func plannedTasks(db *state.DB, since time.Time) (map[string]int, error) {
	rows, err := db.Query(`SELECT r.project_id, rr.filed FROM routine_runs rr JOIN routines r ON r.id = rr.routine_id
		WHERE r.kind = ? AND rr.ended >= ? AND rr.filed != ''`, KindPlan, since.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var pid, filed string
		if err := rows.Scan(&pid, &filed); err != nil {
			return nil, err
		}
		out[pid] += 1 + strings.Count(filed, "\n")
	}
	return out, rows.Err()
}

// List returns every routine (the built-in ones first, then by id) for readers outside the routine
// service: the Telegram facts.
func List(db *state.DB) ([]Routine, error) { return listRoutines(db) }
