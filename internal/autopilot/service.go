package autopilot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/spending"
	"baton/internal/state"
)

// Reviewer runs the independent review agent (dispatch.Dispatcher.RunRoutine).
type Reviewer interface {
	RunRoutine(ctx context.Context, job dispatch.RoutineJob) (dispatch.RoutineResult, error)
}

// Outcome is what the autopilot reports to the owner: an auto-merge, or a run that needs him.
type Outcome struct {
	// Outcome is one of the Outcome* constants.
	Outcome   string
	ProjectID string
	Project   string
	ItemID    string
	Title     string
	// Summary is the run's own one-line summary (an auto-merge's "what").
	Summary string
	// Detail says why a run needs the owner (denied paths, the limit, the merge error).
	Detail   string
	Findings []string
	// ReviewID and MergeCommit identify an auto-merge so it can be reverted (Telegram's button).
	ReviewID    int64
	MergeCommit string
}

// objectionTimeout bounds one call of Service.Objection.
const objectionTimeout = 20 * time.Second

// MergeGuard is what a merge must keep to: the branch tip that was judged, and a check of what the
// merge is about to commit.
type MergeGuard struct {
	Tip    string
	Staged func(ctx context.Context, root string) error
}

// Service judges finished runs and merges the ones that pass every gate.
type Service struct {
	DB       *state.DB
	Cfg      config.Config
	Reviewer Reviewer
	// Merge is the Merge button's code (review.Merge with the server's sync and push, Who "autopilot").
	// guard pins what lands to what was judged (review.Deps.ExpectTip and VerifyStaged). It returns
	// the merge commit's sha when it made one.
	Merge func(ctx context.Context, projectID, itemID string, guard MergeGuard) (sha string, err error)
	// Objection says why the owner's review elsewhere holds a run back from an automatic merge
	// ("" = nothing does; an error holds it too); nil = there is no such place.
	Objection func(ctx context.Context, r dispatch.Run) (string, error)
	// SendBack is review.SendBack (nil = results never go back on their own, see rounds.go).
	SendBack func(ctx context.Context, projectID, itemID, feedback string) error
	// RevertMerge is review.Revert with the same sync and push; nil = reverting is not possible here.
	RevertMerge func(ctx context.Context, projectID, sha, who string) error
	// Report tells the owner (Telegram) about an auto-merge or a run that needs him; nil = none.
	Report func(Outcome)
	Now    func() time.Time
	Log    *slog.Logger
	// Every is the scan interval (0 = 30 s).
	Every time.Duration

	mu        sync.Mutex      // one scan at a time
	conflicts map[string]bool // merge conflicts by base tip and branch tip, see rounds.go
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

// Run scans until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(s.every())
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick considers every run waiting for review in a project with auto-merge on, and (switch "AI review
// for every project", default on) reviews without merging the runs of the other server projects
// (T-73). It does nothing while the dispatcher is disabled or paused (a Telegram /pause stops the
// autopilot too).
func (s *Service) Tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Cfg.Role != config.RoleServer || s.paused() {
		return
	}
	runs, err := dispatch.ListRuns(s.DB, dispatch.StateReview)
	if err != nil {
		s.log().Warn("autopilot: runs", "err", err)
		return
	}
	for _, r := range runs {
		if ctx.Err() != nil || s.paused() {
			return
		}
		if dispatch.IsRoutineItem(r.ItemID) {
			continue
		}
		if prev, ok := GetReview(s.DB, r.ID); ok && prev.Final {
			// judged for good; a review-only approval is looked at again once auto-merge is on (T-73)
			if s.anotherRound(ctx, r, prev) {
				continue
			}
			if prev.Outcome != OutcomeApproved || !s.mergeOn(r.ProjectID) {
				continue
			}
		}
		s.consider(ctx, r)
	}
}

// Acts reports whether the autopilot is able to act on a finished run of the project right now: its
// auto-merge is on, the project is eligible (agents allowed) and nothing is paused or stopped. When it is
// not, nobody else announces a run that is ready, so the Telegram informer must.
func (s *Service) Acts(projectID string) bool {
	if s.Cfg.Role != config.RoleServer || s.paused() {
		return false
	}
	cfg, err := GetProject(s.DB, projectID)
	if err != nil {
		return false
	}
	p, err := projects.Get(s.DB, projectID)
	return err == nil && s.eligible(p, cfg)
}

func (s *Service) paused() bool {
	return !s.Cfg.Dispatch.Enabled || settings.Bool(s.DB, settings.KeyDispatchPaused, false) || Off(s.DB)
}

// eligible reports whether the autopilot may act on a project at all (nothing is recorded when
// not): a tracked git project homed on the server whose profile is not the work profile, whose agents are
// allowed and whose auto-merge is on.
func (s *Service) eligible(p projects.Project, cfg Project) bool {
	if !cfg.AutoMerge || p.Track != projects.TrackTracked || !p.Git || s.Cfg.IsWork(p.Profile) {
		return false
	}
	// the same answer the dispatcher and Telegram's autostart get: a project that is not homed on the
	// server, or whose home cannot be read, is held (fail closed)
	return !satellite.AgentsHeld(s.DB, p.ID)
}

// consider runs the gates for one run in order and acts on the first that fails.
func (s *Service) consider(ctx context.Context, r dispatch.Run) {
	p, err := projects.Get(s.DB, r.ProjectID)
	if err != nil {
		return
	}
	cfg, err := GetProject(s.DB, p.ID)
	if err != nil {
		cfg = Project{ProjectID: p.ID} // no autopilot settings: the defaults, auto-merge off
	}
	if !s.eligible(p, cfg) {
		if ReviewAllOn(s.DB) && s.reviewable(p) {
			s.reviewOnly(ctx, p, r, cfg)
		}
		return
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return
	}
	it := doc.Find(r.ItemID)
	if it == nil || it.Status != backlog.InReview || it.Kind != backlog.KindTask {
		return // moved by hand: nothing to merge
	}
	out := Outcome{ProjectID: p.ID, Project: p.Name, ItemID: it.ID, Title: it.Title, Summary: oneLine(r.Summary, 200)}
	rev := Review{RunID: r.ID, ProjectID: p.ID, ItemID: it.ID, At: s.now()}
	fail := func(outcome string, final bool, detail string, findings []string) {
		out.Outcome, out.Detail, out.Findings = outcome, detail, findings
		rev.Outcome, rev.Final, rev.Detail, rev.Findings = outcome, final, detail, findings
		s.record(p, r, rev, out)
	}

	// A production line merges only after the owner's second confirmation naming this very branch.
	ci := PushCI(ctx, p.Path, r.BaseBranch)
	if !cfg.Confirmed(r.BaseBranch, len(ci) > 0) {
		why := fmt.Sprintf("%s is a production line: confirm in the Autopilot view that Baton may merge into it without asking", r.BaseBranch)
		if len(ci) > 0 {
			why += fmt.Sprintf(" (a push runs a pipeline there: %s)", listPaths(ci))
		}
		s.waiting(r, rev, out, OutcomeNeedsConfirm, why)
		return
	}
	if dispatch.GateOutcome(r) != "passed" {
		fail(OutcomeGate, true, "the gate did not pass or did not run", nil)
		return
	}
	if dispatch.NoNewWork(r) {
		fail(OutcomeGate, true, "the run made no commit of its own (the work was already on the branch): the owner reviews it", nil)
		return
	}
	if dispatch.NeedsLook(r) {
		fail(OutcomeGate, true, "the run changed files the TLS scan could not read (too large or binary): the owner looks at them", nil)
		return
	}
	if tags := riskyTags(it.Tags); len(tags) > 0 {
		fail(OutcomeRisky, true, "tagged #"+strings.Join(tags, " #"), nil)
		return
	}
	globs, maxLines, maxFiles, dailyCap := cfg.Effective()
	// Everything below is judged at one commit of the run's branch, and only that commit may land.
	tip, err := branchTip(ctx, p.Path, r)
	if err != nil {
		s.log().Warn("autopilot: diff", "project", p.Name, "item", it.ID, "err", err)
		return // the branch may be gone or git busy: tried again at the next scan
	}
	rev.ReviewedTip = tip
	switch {
	case r.GatedSHA == "":
		fail(OutcomeGate, true, "gated before T-69, review by hand", nil)
		return
	case tip != r.GatedSHA:
		fail(OutcomeGate, true, "the run branch is not the commit the gate passed on: the owner reviews it", nil)
		return
	}
	if err := checkBase(ctx, p.Path, r, tip); err != nil {
		fail(OutcomeDenied, true, oneLine(err.Error(), 200), nil)
		return
	}
	files, err := changedFiles(ctx, p.Path, r, tip)
	if err != nil {
		s.log().Warn("autopilot: diff", "project", p.Name, "item", it.ID, "err", err)
		return
	}
	if outcome, why := judge(files, globs, maxLines, maxFiles); outcome != "" {
		fail(outcome, true, why, nil)
		return
	}
	if why := s.capReached(p.ID, dailyCap); why != "" {
		s.waiting(r, rev, out, OutcomeCapped, why)
		return
	}
	diff, cut, err := diffText(ctx, p.Path, r, tip)
	if err != nil {
		s.log().Warn("autopilot: diff", "project", p.Name, "item", it.ID, "err", err)
		return
	}
	if cut {
		fail(OutcomeTooBig, true, "the diff is too long for the reviewer", nil)
		return
	}

	var v Verdict
	if prev, had := GetReview(s.DB, r.ID); had && prev.ApprovedTip != "" && prev.ApprovedTip == tip {
		// approved at this very commit, and a later step was refused for a passing reason: the
		// reviewer is not paid again
		v = Verdict{Verdict: VerdictApprove, Findings: prev.Findings}
		rev.ReviewerRun, rev.USD = prev.ReviewerRun, prev.USD
	} else {
		var res dispatch.RoutineResult
		var rerr error
		v, res, rerr = s.review(ctx, p, r, *it, diff)
		rev.ReviewerRun, rev.USD = res.Run.ID, res.Run.USD
		switch {
		case errors.Is(rerr, dispatch.ErrBusy):
			return // no free slot: tried again at the next scan
		case errors.Is(rerr, dispatch.ErrNotNow):
			s.waiting(r, rev, out, OutcomeWaiting, strings.TrimPrefix(rerr.Error(), dispatch.ErrNotNow.Error()+": "))
			return
		case rerr != nil && (ctx.Err() != nil || s.paused() || res.Run.Reason == dispatch.ReasonInterrupted):
			// Stop all (or a shutdown) cancelled the review: that says nothing about the change, so
			// it is reviewed again once the autopilot is resumed
			return
		case rerr != nil && !errors.Is(rerr, ErrBadVerdict):
			fail(OutcomeReviewFail, true, oneLine(rerr.Error(), 300), nil)
			return
		case rerr != nil: // an answer that is not the verdict is never an approval
			fail(OutcomeNotApproved, true, "the reviewer did not give a valid verdict", []string{oneLine(res.Text, 200)})
			return
		case v.Verdict != VerdictApprove:
			fail(OutcomeNotApproved, true, detailChanges, v.Findings)
			return
		}
	}
	rev.ApprovedTip = tip
	out.Findings, rev.Findings = v.Findings, v.Findings

	if why := s.objection(ctx, r); why != "" {
		s.waiting(r, rev, out, OutcomeWaiting, why)
		return
	}

	// The review took minutes: look again at everything that can have changed before landing it.
	if !s.stillOK(ctx, p, r, tip) {
		s.waiting(r, rev, out, OutcomeWaiting, "the conditions changed while the reviewer worked (paused, held, moved or capped)")
		return
	}
	guard := MergeGuard{Tip: tip, Staged: func(ctx context.Context, root string) error {
		return s.verifyStaged(ctx, p.ID, root, files)
	}}
	sha, merr := s.Merge(ctx, p.ID, it.ID, guard)
	switch {
	case merr != nil && transientMerge(merr):
		// main moved, the tree is busy or the branch moved: nothing was changed, so try again
		// at the next scan (a moved branch is judged afresh)
		s.waiting(r, rev, out, OutcomeMergeFailed, oneLine(merr.Error(), 300))
	case merr == nil || errors.Is(merr, review.ErrFollowUp):
		rev.Outcome, rev.Final, rev.Merged, rev.MergeCommit = OutcomeMerged, true, true, sha
		if merr != nil {
			rev.Detail = oneLine(merr.Error(), 300)
		}
		out.Outcome = OutcomeMerged
		s.record(p, r, rev, out)
	default:
		fail(OutcomeMergeFailed, true, oneLine(merr.Error(), 300), v.Findings)
	}
}

// objection asks Objection, within a time limit; what cannot be asked holds the merge.
func (s *Service) objection(ctx context.Context, r dispatch.Run) string {
	if s.Objection == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, objectionTimeout)
	defer cancel()
	why, err := s.Objection(ctx, r)
	if err != nil {
		return "its review could not be read: " + oneLine(err.Error(), 200)
	}
	return why
}

// review runs the independent reviewer on the diff and parses its verdict strictly.
func (s *Service) review(ctx context.Context, p projects.Project, r dispatch.Run, it backlog.Item, diff string) (Verdict, dispatch.RoutineResult, error) {
	if s.Reviewer == nil {
		return Verdict{}, dispatch.RoutineResult{}, errors.New("no review agent on this machine")
	}
	size := "m"
	if it.Size == "l" {
		size = "l"
	}
	prompt := ReviewPrompt(p.Name, r.BaseBranch, it.ID, it.Title, it.Body, diff)
	res, err := s.Reviewer.RunRoutine(ctx, dispatch.RoutineJob{ProjectID: p.ID, Name: "Autopilot review of " + it.ID,
		ItemID: "R-review-" + it.ID, Size: size, Prompt: prompt, NoTools: true})
	if err != nil {
		return Verdict{}, res, err
	}
	if res.Run.State != dispatch.StateDone {
		return Verdict{}, res, fmt.Errorf("the review run %s: %s", res.Run.State, res.Run.Reason)
	}
	v, err := ParseVerdict(res.Text)
	return v, res, err
}

// stillOK re-checks the gates that can change while the reviewer runs.
func (s *Service) stillOK(ctx context.Context, p projects.Project, r dispatch.Run, tip string) bool {
	if s.paused() {
		return false
	}
	cur, err := GetProject(s.DB, p.ID)
	if err != nil || !s.eligible(p, cur) || !cur.Confirmed(r.BaseBranch, len(PushCI(ctx, p.Path, r.BaseBranch)) > 0) {
		return false
	}
	latest, err := dispatch.GetRun(s.DB, p.ID, r.ItemID)
	if err != nil || latest.ID != r.ID || latest.State != dispatch.StateReview || latest.GatedSHA != tip {
		return false
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return false
	}
	it := doc.Find(r.ItemID)
	if it == nil || it.Status != backlog.InReview || len(riskyTags(it.Tags)) > 0 {
		return false
	}
	if now, err := branchTip(ctx, p.Path, r); err != nil || now != tip {
		return false
	}
	if checkBase(ctx, p.Path, r, tip) != nil {
		return false
	}
	globs, maxLines, maxFiles, dailyCap := cur.Effective()
	files, err := changedFiles(ctx, p.Path, r, tip)
	if err != nil {
		return false
	}
	if outcome, _ := judge(files, globs, maxLines, maxFiles); outcome != "" {
		return false
	}
	return s.capReached(p.ID, dailyCap) == ""
}

// verifyStaged is the last look, inside the merge: what the merge is about to commit must be the
// very change that was judged (same files, statuses and modes) and meet every rule again.
func (s *Service) verifyStaged(ctx context.Context, projectID, root string, judged []fileChange) error {
	cur, err := GetProject(s.DB, projectID)
	if err != nil {
		return err
	}
	staged, err := stagedFiles(ctx, root)
	if err != nil {
		return err
	}
	globs, maxLines, maxFiles, _ := cur.Effective()
	if outcome, why := judge(staged, globs, maxLines, maxFiles); outcome != "" {
		return fmt.Errorf("the merge result is refused: %s", why)
	}
	if !sameChange(judged, staged) {
		return errors.New("the merge result differs from the change that was reviewed")
	}
	return nil
}

// transientMerge reports a merge refusal that changed nothing and can pass later: main moved on
// Forgejo, the main tree is busy or on another branch, or the run's branch moved (and is judged again).
func transientMerge(err error) bool {
	return errors.Is(err, review.ErrMainMoved) || errors.Is(err, review.ErrDirtyTree) || errors.Is(err, review.ErrWrongBranch) ||
		errors.Is(err, review.ErrBranchMoved) || errors.Is(err, review.ErrPreflight)
}

// capReached says why the project's daily cap forbids another auto-merge ("" = it may merge).
func (s *Service) capReached(projectID string, dailyCap int) string {
	if n := MergedSince(s.DB, projectID, DayStart(s.DB, s.Cfg, s.now())); n >= dailyCap {
		return fmt.Sprintf("the daily cap of %d auto-merges is reached", dailyCap)
	}
	return ""
}

// DayStart is midnight of now's day in dispatch.time_zone: the start of the day the daily cap counts.
func DayStart(db *state.DB, cfg config.Config, now time.Time) time.Time {
	loc := spending.Location(db, cfg)
	y, m, d := now.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// waiting records a non-final outcome and reports it once (not again while it stays the same).
func (s *Service) waiting(r dispatch.Run, rev Review, out Outcome, outcome, detail string) {
	prev, had := GetReview(s.DB, r.ID)
	rev.Outcome, rev.Final, rev.Detail = outcome, false, detail
	out.Outcome, out.Detail = outcome, detail
	if err := saveReview(s.DB, rev); err != nil {
		s.log().Warn("autopilot: save", "run", r.ID, "err", err)
	}
	if had && prev.Outcome == outcome {
		return
	}
	_ = events.Record(s.DB, "autopilot", r.ProjectID, fmt.Sprintf("%s %s waits: %s (%s)", r.ItemID, outcome, detail, "autopilot"))
	if s.Report != nil {
		s.Report(out)
	}
}

// record stores a final outcome, audits it and tells the owner.
func (s *Service) record(p projects.Project, r dispatch.Run, rev Review, out Outcome) {
	rev.At = s.now()
	if err := saveReview(s.DB, rev); err != nil {
		s.log().Warn("autopilot: save", "run", r.ID, "err", err)
	}
	if saved, ok := GetReview(s.DB, r.ID); ok {
		out.ReviewID, out.MergeCommit = saved.ID, saved.MergeCommit
	}
	text := fmt.Sprintf("%s %s: %s", r.ItemID, rev.Outcome, rev.Detail)
	if rev.Merged {
		text = fmt.Sprintf("%s merged into %s by autopilot", r.ItemID, r.BaseBranch)
		if cfg, err := GetProject(s.DB, p.ID); err == nil && cfg.ProductionFor(r.BaseBranch, len(PushCI(context.Background(), p.Path, r.BaseBranch)) > 0) {
			text += fmt.Sprintf(" (production line; %s's exception confirmed by %s on %s)", s.Cfg.OwnerName(), cfg.ProductionAckBy, cfg.ProductionAckAt.Format(time.DateOnly))
		}
	}
	_ = events.Record(s.DB, "autopilot", p.ID, oneLine(text+" (who: autopilot)", 300))
	if s.anotherRound(context.Background(), r, rev) {
		return // it is back with its agent: nothing for the owner to do
	}
	if s.Report != nil {
		s.Report(out)
	}
}

// riskyTags are the tags that keep a task from ever landing without the owner (#needs-owner: a plan
// routine found the task needs a path or a size the autopilot never merges on its own, T-72).
// RiskyTags are the tags of an item the autopilot never merges on its own (#security, #prod, #data,
// and any #needs-*), lower-cased.
func RiskyTags(tags []string) []string { return riskyTags(tags) }

func riskyTags(tags []string) []string {
	var out []string
	for _, t := range tags {
		switch l := strings.ToLower(t); {
		case l == "security" || l == "prod" || l == "data" || backlog.IsNeedsTag(l):
			out = append(out, l)
		}
	}
	return out
}

func listPaths(paths []string) string {
	const show = 5
	if len(paths) <= show {
		return strings.Join(paths, ", ")
	}
	return strings.Join(paths[:show], ", ") + " and " + strconv.Itoa(len(paths)-show) + " more"
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// Errors of Service.Revert.
var (
	ErrNoSuchMerge     = errors.New("autopilot: that is not an auto-merge that can be reverted")
	ErrNotHere         = errors.New("autopilot: reverting is not possible on this machine")
	ErrAlreadyReverted = errors.New("autopilot: that merge is already reverted")
)

// Revert undoes the auto-merge with review id reviewID on its base branch (a revert commit through
// the Merge button's path: sync, no force, push), for who. Only a merge the autopilot made, with
// its recorded commit, can be reverted here; a work project never. It works while the autopilot
// is stopped: undoing is the safe direction. It is audited and recorded on the review.
func (s *Service) Revert(ctx context.Context, reviewID int64, who string) error {
	if s.RevertMerge == nil {
		return ErrNotHere
	}
	rv, ok := ReviewByID(s.DB, reviewID)
	if !ok || !rv.Merged || rv.MergeCommit == "" {
		return ErrNoSuchMerge
	}
	if !rv.RevertedAt.IsZero() {
		return ErrAlreadyReverted
	}
	p, err := projects.Get(s.DB, rv.ProjectID)
	if err != nil || s.Cfg.IsWork(p.Profile) {
		return ErrNoSuchMerge
	}
	switch err := s.RevertMerge(ctx, p.ID, rv.MergeCommit, who); {
	case err == nil, errors.Is(err, review.ErrFollowUp):
	case errors.Is(err, review.ErrAlreadyReverted):
		_, _ = markReverted(s.DB, rv.ID, who, s.now())
		return ErrAlreadyReverted
	default:
		_ = events.Record(s.DB, "autopilot", p.ID, oneLine(fmt.Sprintf("revert of %s %s by %s refused: %v", rv.ItemID, rv.MergeCommit[:min(10, len(rv.MergeCommit))], who, err), 300))
		return err
	}
	_, _ = markReverted(s.DB, rv.ID, who, s.now())
	_ = events.Record(s.DB, "autopilot", p.ID, fmt.Sprintf("%s merge %s REVERTED by %s", rv.ItemID, rv.MergeCommit[:min(10, len(rv.MergeCommit))], who))
	return nil
}
