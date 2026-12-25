package autopilot

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"baton/internal/state"
)

// Defaults and bounds of the per-project limits.
const (
	DefaultMaxDiffLines = 400
	DefaultMaxFiles     = 20
	DefaultDailyCap     = 5
	MaxDiffLinesLimit   = 5000
	MaxFilesLimit       = 200
	MaxDailyCapLimit    = 50
	maxGlobs            = 50
	maxGlobLen          = 120
)

// Project is a project's auto-merge settings.
type Project struct {
	ProjectID string
	AutoMerge bool
	// DenyGlobs are the project's own additions to DefaultDenyGlobs (which always apply); the Max*
	// are 0 for the defaults.
	DenyGlobs                        []string
	MaxDiffLines, MaxFiles, DailyCap int
	EnabledBy                        string
	EnabledAt                        time.Time
	// Production is the owner's explicit setting (nil = derived from the base branch, see
	// IsProduction); ProductionAck is the branch he confirmed Baton may merge into without asking.
	Production      *bool
	ProductionAck   string
	ProductionAckBy string
	ProductionAckAt time.Time
}

// IsProductionBranch is the default of the production flag: every base branch except main and dev
// is a production line (Lead Engine's server-production-state, say). An unknown base is one too.
func IsProductionBranch(base string) bool {
	switch strings.TrimSpace(base) {
	case "main", "dev":
		return false
	}
	return true
}

// ProductionFor reports whether a merge into base counts as a merge into a production line for this
// project: the owner's explicit "yes", a branch with a pipeline that runs on push (ci, see PushCI;
// pushing the merge would start it, so the merge may deploy) whatever the flag says, else his explicit
// "no", else the default of the branch.
func (p Project) ProductionFor(base string, ci bool) bool {
	switch {
	case p.Production != nil && *p.Production, ci:
		return true // a "no" does not hide a pipeline: confirming costs one click
	case p.Production != nil:
		return false
	}
	return IsProductionBranch(base)
}

// Confirmed reports whether the project may merge into base: it is no production line, or the owner
// confirmed exactly this branch (so a changed base branch stops the autopilot until he confirms again).
func (p Project) Confirmed(base string, ci bool) bool {
	return !p.ProductionFor(base, ci) || (base != "" && p.ProductionAck == base && p.ProductionAckBy != "")
}

// Effective returns the globs and limits in force (the defaults where the project sets none).
func (p Project) Effective() (globs []string, lines, files, cap int) {
	globs = append(slices.Clone(DefaultDenyGlobs), p.DenyGlobs...)
	lines, files, cap = p.MaxDiffLines, p.MaxFiles, p.DailyCap
	if lines <= 0 {
		lines = DefaultMaxDiffLines
	}
	if files <= 0 {
		files = DefaultMaxFiles
	}
	if cap <= 0 {
		cap = DefaultDailyCap
	}
	return globs, lines, files, cap
}

// Input is what the owner edits per project. DenyGlobs are additions to the defaults, which cannot be removed.
type Input struct {
	AutoMerge    bool     `json:"auto_merge"`
	DenyGlobs    []string `json:"deny_globs"`
	MaxDiffLines int      `json:"max_diff_lines"`
	MaxFiles     int      `json:"max_files"`
	DailyCap     int      `json:"daily_cap"`
	// Production sets the project's production flag (null = derive it from the base branch).
	Production *bool `json:"production"`
	// ConfirmProduction is the second confirmation of a production line: the base branch's name,
	// typed back by the UI's explicit sentence. It is checked, never stored from here.
	ConfirmProduction string `json:"confirm_production"`
}

// ErrNeedsConfirmation refuses turning auto-merge on for a production line without the second
// confirmation naming its base branch.
var ErrNeedsConfirmation = errors.New("autopilot: the base branch is a production line; confirm that Baton may merge into it without asking")

// ErrInvalid wraps every refusal of what the owner entered.
var ErrInvalid = errors.New("autopilot: invalid")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Normalize trims the globs and drops empty and repeated ones.
func (in *Input) Normalize() {
	var out []string
	seen := map[string]bool{}
	for _, g := range in.DenyGlobs {
		g = strings.TrimSpace(g)
		if g == "" || seen[strings.ToLower(g)] {
			continue
		}
		seen[strings.ToLower(g)] = true
		out = append(out, g)
	}
	in.DenyGlobs = out
}

// Validate checks the limits and the globs. Call Normalize first.
func (in Input) Validate() error {
	switch {
	case in.MaxDiffLines < 0 || in.MaxDiffLines > MaxDiffLinesLimit:
		return invalid("the diff limit is 0 (default %d) to %d changed lines", DefaultMaxDiffLines, MaxDiffLinesLimit)
	case in.MaxFiles < 0 || in.MaxFiles > MaxFilesLimit:
		return invalid("the file limit is 0 (default %d) to %d files", DefaultMaxFiles, MaxFilesLimit)
	case in.DailyCap < 0 || in.DailyCap > MaxDailyCapLimit:
		return invalid("the daily cap is 0 (default %d) to %d merges", DefaultDailyCap, MaxDailyCapLimit)
	case len(in.DenyGlobs) > maxGlobs:
		return invalid("at most %d deny patterns", maxGlobs)
	}
	for _, g := range in.DenyGlobs {
		if len([]rune(g)) > maxGlobLen || strings.ContainsAny(g, "\n\r\x00") {
			return invalid("a deny pattern is at most %d characters on one line", maxGlobLen)
		}
	}
	return nil
}

func scanProject(sc interface{ Scan(...any) error }) (Project, error) {
	var p Project
	var on int
	var globs string
	var at, ackAt int64
	var prod sql.NullInt64
	if err := sc.Scan(&p.ProjectID, &on, &globs, &p.MaxDiffLines, &p.MaxFiles, &p.DailyCap, &p.EnabledBy, &at,
		&prod, &p.ProductionAck, &p.ProductionAckBy, &ackAt); err != nil {
		return Project{}, err
	}
	if prod.Valid {
		v := prod.Int64 != 0
		p.Production = &v
	}
	if ackAt > 0 {
		p.ProductionAckAt = time.Unix(ackAt, 0)
	}
	p.AutoMerge = on != 0
	for g := range strings.SplitSeq(globs, "\n") {
		if g = strings.TrimSpace(g); g != "" {
			p.DenyGlobs = append(p.DenyGlobs, g)
		}
	}
	if at > 0 {
		p.EnabledAt = time.Unix(at, 0)
	}
	return p, nil
}

const projectCols = `project_id, auto_merge, deny_globs, max_diff_lines, max_files, daily_cap, enabled_by, enabled_at, production, production_ack, production_ack_by, production_ack_at`

// GetProject returns a project's settings; a project without a row has auto-merge off.
func GetProject(db *state.DB, projectID string) (Project, error) {
	p, err := scanProject(db.QueryRow(`SELECT `+projectCols+` FROM autopilot_projects WHERE project_id = ?`, projectID))
	if errors.Is(err, sql.ErrNoRows) {
		return Project{ProjectID: projectID}, nil
	}
	if err != nil {
		return Project{}, fmt.Errorf("autopilot: %w", err)
	}
	return p, nil
}

// AutoMergeOn reports whether the project's auto-merge is on; unreadable is off (fail closed).
func AutoMergeOn(db *state.DB, projectID string) bool {
	p, err := GetProject(db, projectID)
	return err == nil && p.AutoMerge
}

// ListProjects returns the settings of every project that has a row, by project id.
func ListProjects(db *state.DB) (map[string]Project, error) {
	rows, err := db.Query(`SELECT ` + projectCols + ` FROM autopilot_projects`)
	if err != nil {
		return nil, fmt.Errorf("autopilot: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, fmt.Errorf("autopilot: %w", err)
		}
		out[p.ProjectID] = p
	}
	return out, rows.Err()
}

// SetProject stores a project's settings. base is the project's base branch now (ProjectBase).
// Turning auto-merge on records who and when; on a production line (the project's flag, else the
// branch's default) it also needs in.ConfirmProduction to name base, and records that confirmation
// (who, when, which branch). Turning it off keeps the limits and drops the confirmation. The caller
// has checked the passkey session (on, or any change of limits) or the identity (off) and that the
// project may be covered.
//
// ci says the base branch has a pipeline that runs on push (PushCI): such a branch is a production line.
func SetProject(db *state.DB, projectID string, in Input, who string, now time.Time, base string, ci bool) error {
	in.Normalize()
	if err := in.Validate(); err != nil {
		return err
	}
	on := 0
	if in.AutoMerge {
		on = 1
	}
	var prod any
	if in.Production != nil {
		prod = 0
		if *in.Production {
			prod = 1
		}
	}
	ack, ackBy, ackAt := "", "", int64(0)
	if in.AutoMerge {
		// the same rule the autopilot applies before every merge: an explicit "no" cannot hide a pipeline
		if (Project{Production: in.Production}).ProductionFor(base, ci) {
			if base == "" || strings.TrimSpace(in.ConfirmProduction) != base {
				return ErrNeedsConfirmation
			}
			ack, ackBy, ackAt = base, who, now.Unix()
		}
	}
	_, err := db.Exec(`INSERT INTO autopilot_projects (project_id, auto_merge, deny_globs, max_diff_lines, max_files, daily_cap, enabled_by, enabled_at,
		  production, production_ack, production_ack_by, production_ack_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET auto_merge = excluded.auto_merge, deny_globs = excluded.deny_globs,
		  max_diff_lines = excluded.max_diff_lines, max_files = excluded.max_files, daily_cap = excluded.daily_cap,
		  enabled_by = excluded.enabled_by, enabled_at = excluded.enabled_at, production = excluded.production,
		  production_ack = excluded.production_ack, production_ack_by = excluded.production_ack_by, production_ack_at = excluded.production_ack_at`,
		projectID, on, strings.Join(in.DenyGlobs, "\n"), in.MaxDiffLines, in.MaxFiles, in.DailyCap, who, now.Unix(), prod, ack, ackBy, ackAt)
	if err != nil {
		return fmt.Errorf("autopilot: %w", err)
	}
	return nil
}

// TurnOff turns a project's auto-merge off, keeping its limits and flag but dropping the production
// confirmation, so turning it on again asks again (identity only, the safe direction).
func TurnOff(db *state.DB, projectID string) error {
	if _, err := db.Exec(`UPDATE autopilot_projects SET auto_merge = 0, production_ack = '', production_ack_by = '', production_ack_at = 0 WHERE project_id = ?`, projectID); err != nil {
		return fmt.Errorf("autopilot: %w", err)
	}
	return nil
}

// Outcomes of judging a run.
const (
	OutcomeMerged      = "merged"
	OutcomeRisky       = "risky"        // #security or #prod
	OutcomeDenied      = "denied"       // a deny glob matched
	OutcomeTooBig      = "too_big"      // diff or file limit, binary file, diff cut
	OutcomeGate        = "gate"         // the gate did not pass
	OutcomeNotApproved = "not_approved" // the reviewer asked for changes, or answered badly
	OutcomeReviewFail  = "review_failed"
	OutcomeMergeFailed = "merge_failed"
	OutcomeCapped      = "capped" // not final: judged again when the cap frees
	// OutcomeNeedsConfirm: a production line without the owner's confirmation of this branch; not
	// final, judged again once he confirms.
	OutcomeNeedsConfirm = "needs_confirmation"
	OutcomeWaiting      = "waiting" // not final: the dispatcher cannot start the reviewer now
)

// Review is the autopilot's judgement of one run.
type Review struct {
	RunID, ProjectID, ItemID string
	Outcome                  string
	Final                    bool
	Detail                   string
	Findings                 []string
	ReviewerRun              string
	USD                      float64
	Merged                   bool
	At                       time.Time
	// MergeCommit is the commit of an auto-merge; RevertedAt/RevertedBy say it was reverted.
	MergeCommit string
	RevertedAt  time.Time
	RevertedBy  string
	// ReviewedTip is the branch tip the run was judged at, ApprovedTip the tip the reviewer approved
	// (a merge lands only that tip, and a later attempt at the same tip does not ask the reviewer again).
	ReviewedTip, ApprovedTip string
	// ID is the row id (a Telegram button carries it); 0 before the first save.
	ID int64
}

const reviewCols = `run_id, project_id, item_id, outcome, final, detail, findings, reviewer_run, usd, merged, at, merge_commit, reverted_at, reverted_by, rowid, reviewed_tip, approved_tip`

func scanReview(sc interface{ Scan(...any) error }) (Review, error) {
	var r Review
	var final, merged int
	var findings string
	var at, revertedAt int64
	if err := sc.Scan(&r.RunID, &r.ProjectID, &r.ItemID, &r.Outcome, &final, &r.Detail, &findings, &r.ReviewerRun, &r.USD, &merged, &at,
		&r.MergeCommit, &revertedAt, &r.RevertedBy, &r.ID, &r.ReviewedTip, &r.ApprovedTip); err != nil {
		return Review{}, err
	}
	r.Final, r.Merged, r.At = final != 0, merged != 0, time.Unix(at, 0)
	if revertedAt > 0 {
		r.RevertedAt = time.Unix(revertedAt, 0)
	}
	_ = json.Unmarshal([]byte(findings), &r.Findings)
	if r.Findings == nil {
		r.Findings = []string{}
	}
	return r, nil
}

// GetReview returns the judgement of a run, ok false when there is none.
func GetReview(db *state.DB, runID string) (Review, bool) {
	r, err := scanReview(db.QueryRow(`SELECT `+reviewCols+` FROM autopilot_reviews WHERE run_id = ?`, runID))
	return r, err == nil
}

// LatestReview returns the latest judgement of an item's runs, ok false when there is none.
func LatestReview(db *state.DB, projectID, itemID string) (Review, bool) {
	r, err := scanReview(db.QueryRow(`SELECT `+reviewCols+` FROM autopilot_reviews WHERE project_id = ? AND item_id = ? ORDER BY at DESC, rowid DESC LIMIT 1`, projectID, itemID))
	return r, err == nil
}

// RecentReviews returns the latest judgements of a project, newest first.
func RecentReviews(db *state.DB, projectID string, limit int) ([]Review, error) {
	rows, err := db.Query(`SELECT `+reviewCols+` FROM autopilot_reviews WHERE project_id = ? ORDER BY at DESC, rowid DESC LIMIT ?`, projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("autopilot: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Review
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, fmt.Errorf("autopilot: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// saveReview inserts or replaces the judgement of a run.
func saveReview(db *state.DB, r Review) error {
	findings, _ := json.Marshal(r.Findings)
	if r.Findings == nil {
		findings = []byte("[]")
	}
	final, merged := 0, 0
	if r.Final {
		final = 1
	}
	if r.Merged {
		merged = 1
	}
	_, err := db.Exec(`INSERT INTO autopilot_reviews (run_id, project_id, item_id, outcome, final, detail, findings, reviewer_run, usd, merged, at, merge_commit, reviewed_tip, approved_tip)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET outcome = excluded.outcome, final = excluded.final, detail = excluded.detail,
		  findings = excluded.findings, reviewer_run = excluded.reviewer_run, usd = excluded.usd, merged = excluded.merged, at = excluded.at,
		  merge_commit = excluded.merge_commit, reviewed_tip = excluded.reviewed_tip, approved_tip = excluded.approved_tip
		WHERE autopilot_reviews.merged = 0 OR excluded.merged = 1`, // a recorded merge keeps its commit, for Revert
		r.RunID, r.ProjectID, r.ItemID, r.Outcome, final, r.Detail, string(findings), r.ReviewerRun, r.USD, merged, r.At.Unix(), r.MergeCommit,
		r.ReviewedTip, r.ApprovedTip)
	if err != nil {
		return fmt.Errorf("autopilot: %w", err)
	}
	return nil
}

// MergedSince counts the project's auto-merges since t.
func MergedSince(db *state.DB, projectID string, t time.Time) int {
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM autopilot_reviews WHERE project_id = ? AND merged = 1 AND outcome = 'merged' AND at >= ?`, projectID, t.Unix()).Scan(&n)
	return n
}

// SetMergeCommit records the merge commit of a run the owner merged at its approved commit from Telegram, so
// Revert finds it. The outcome stays approved: it is not the autopilot's merge and not in its daily cap.
func SetMergeCommit(db *state.DB, runID, sha string) error {
	_, err := db.Exec(`UPDATE autopilot_reviews SET merged = 1, merge_commit = ? WHERE run_id = ? AND outcome = ? AND merged = 0`, sha, runID, OutcomeApproved)
	return err
}

// ReviewByID returns the judgement with row id id, ok false when there is none.
func ReviewByID(db *state.DB, id int64) (Review, bool) {
	r, err := scanReview(db.QueryRow(`SELECT `+reviewCols+` FROM autopilot_reviews WHERE rowid = ?`, id))
	return r, err == nil
}

// markReverted records that an auto-merge was reverted; false when it already was.
func markReverted(db *state.DB, id int64, who string, at time.Time) (bool, error) {
	res, err := db.Exec(`UPDATE autopilot_reviews SET reverted_at = ?, reverted_by = ? WHERE rowid = ? AND merged = 1 AND reverted_at = 0`, at.Unix(), who, id)
	if err != nil {
		return false, fmt.Errorf("autopilot: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}
