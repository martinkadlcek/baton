package autopilot

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/state"
)

// OutcomeApproved is a review-only approval (T-73): the reviewer approved the run at ApprovedTip in
// a project without auto-merge; the owner merges it from the review queue (Merge all approved).
const OutcomeApproved = "approved"

// ReviewAllOn reports the switch "AI review for every project" (settings, default on): the AI review
// also judges the runs of projects without auto-merge.
func ReviewAllOn(db *state.DB) bool {
	return settings.Bool(db, settings.KeyAutopilotReviewAll, true)
}

// SetReviewAll turns the switch on or off and audits who did it.
func SetReviewAll(db *state.DB, on bool, who string) error {
	if err := settings.Set(db, settings.KeyAutopilotReviewAll, fmt.Sprint(on)); err != nil {
		return err
	}
	word := map[bool]string{true: "on", false: "off"}[on]
	_ = events.Record(db, "autopilot", "", "AI review for every project turned "+word+" by "+who)
	return nil
}

// reviewable reports whether the review-only pass may look at a project: a tracked git project homed
// on the server whose profile is not the work profile and whose agents are allowed (a hold means the owner wants
// nothing automatic there, and the review costs money).
func (s *Service) reviewable(p projects.Project) bool {
	if p.Track != projects.TrackTracked || !p.Git || s.Cfg.IsWork(p.Profile) {
		return false
	}
	return !satellite.AgentsHeld(s.DB, p.ID)
}

// mergeOn reports whether the project's runs would be merged by the autopilot now.
func (s *Service) mergeOn(projectID string) bool {
	cfg, err := GetProject(s.DB, projectID)
	if err != nil {
		return false
	}
	p, err := projects.Get(s.DB, projectID)
	return err == nil && s.eligible(p, cfg)
}

// reviewOnly runs the AI review of a run in a project without auto-merge (T-73). It never merges and
// reports nothing to Telegram: the outcome is recorded for the review queue in the browser, where
// The owner merges an approved run at exactly the approved commit. The deny globs and size limits do not
// stop it (the owner merges by hand), but what they would have refused is named in the detail.
func (s *Service) reviewOnly(ctx context.Context, p projects.Project, r dispatch.Run, cfg Project) {
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return
	}
	it := doc.Find(r.ItemID)
	if it == nil || it.Status != backlog.InReview || it.Kind != backlog.KindTask {
		return
	}
	rev := Review{RunID: r.ID, ProjectID: p.ID, ItemID: it.ID, At: s.now()}
	final := func(outcome, detail string, findings []string) {
		rev.Outcome, rev.Final, rev.Detail, rev.Findings = outcome, true, detail, findings
		s.recordQuiet(r, rev)
	}
	if dispatch.GateOutcome(r) != "passed" {
		final(OutcomeGate, "the gate did not pass or did not run", nil)
		return
	}
	tip, err := branchTip(ctx, p.Path, r)
	if err != nil {
		return // tried again at the next scan
	}
	rev.ReviewedTip = tip
	if err := checkBase(ctx, p.Path, r, tip); err != nil {
		final(OutcomeDenied, oneLine(err.Error(), 200), nil)
		return
	}
	files, err := changedFiles(ctx, p.Path, r, tip)
	if err != nil {
		return
	}
	globs, maxLines, maxFiles, _ := cfg.Effective()
	var notes []string
	if outcome, why := judge(files, globs, maxLines, maxFiles); outcome == OutcomeNotApproved {
		final(outcome, why, nil) // the run changed nothing
		return
	} else if outcome != "" {
		notes = append(notes, "needs your eye: "+why)
	}
	if tags := riskyTags(it.Tags); len(tags) > 0 {
		notes = append(notes, "tagged #"+strings.Join(tags, " #"))
	}
	diff, cut, err := diffText(ctx, p.Path, r, tip)
	if err != nil {
		return
	}
	if cut {
		final(OutcomeTooBig, "the diff is too long for the reviewer", nil)
		return
	}
	var v Verdict
	if prev, had := GetReview(s.DB, r.ID); had && prev.ApprovedTip != "" && prev.ApprovedTip == tip {
		v = Verdict{Verdict: VerdictApprove, Findings: prev.Findings}
		rev.ReviewerRun, rev.USD = prev.ReviewerRun, prev.USD
	} else {
		var res dispatch.RoutineResult
		var rerr error
		v, res, rerr = s.review(ctx, p, r, *it, diff)
		rev.ReviewerRun, rev.USD = res.Run.ID, res.Run.USD
		switch {
		case errors.Is(rerr, dispatch.ErrBusy):
			return
		case errors.Is(rerr, dispatch.ErrNotNow):
			s.waitQuiet(r, rev, strings.TrimPrefix(rerr.Error(), dispatch.ErrNotNow.Error()+": "))
			return
		case rerr != nil && (ctx.Err() != nil || s.paused() || res.Run.Reason == dispatch.ReasonInterrupted):
			return
		case rerr != nil && !errors.Is(rerr, ErrBadVerdict):
			final(OutcomeReviewFail, oneLine(rerr.Error(), 300), nil)
			return
		case rerr != nil:
			final(OutcomeNotApproved, "the reviewer did not give a valid verdict", []string{oneLine(res.Text, 200)})
			return
		case v.Verdict != VerdictApprove:
			final(OutcomeNotApproved, detailChanges, v.Findings)
			return
		}
	}
	rev.ApprovedTip = tip
	final(OutcomeApproved, strings.Join(notes, "; "), v.Findings)
}

// recordQuiet stores a review-only outcome and audits it; nothing goes to Telegram.
func (s *Service) recordQuiet(r dispatch.Run, rev Review) {
	rev.At = s.now()
	if err := saveReview(s.DB, rev); err != nil {
		s.log().Warn("autopilot: save", "run", r.ID, "err", err)
		return
	}
	text := fmt.Sprintf("%s reviewed (no auto-merge here, %s merges): %s", r.ItemID, s.Cfg.OwnerName(), rev.Outcome)
	if rev.Detail != "" {
		text += ": " + rev.Detail
	}
	_ = events.Record(s.DB, "autopilot", r.ProjectID, oneLine(text+" (who: autopilot)", 300))
}

// waitQuiet records that the review-only pass could not start the reviewer now (not final).
func (s *Service) waitQuiet(r dispatch.Run, rev Review, detail string) {
	prev, had := GetReview(s.DB, r.ID)
	rev.Outcome, rev.Final, rev.Detail = OutcomeWaiting, false, detail
	if err := saveReview(s.DB, rev); err != nil {
		s.log().Warn("autopilot: save", "run", r.ID, "err", err)
	}
	if !had || prev.Outcome != OutcomeWaiting {
		_ = events.Record(s.DB, "autopilot", r.ProjectID, oneLine(fmt.Sprintf("%s review waits: %s (who: autopilot)", r.ItemID, detail), 300))
	}
}
