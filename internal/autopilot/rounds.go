package autopilot

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/review"
)

// A result that only needs another round goes back to its agent without the owner (T-113): once with the AI
// reviewer's findings, and once when nothing but a conflict with the base branch keeps it from landing.
// What comes back a second time waits for him.

// detailChanges is the detail of a review whose reviewer gave a valid verdict other than approve.
const detailChanges = "the reviewer asked for changes"

const (
	roundFindings = "findings"
	roundRebase   = "rebase"
	// maxFindingsRunes bounds the findings in the Feedback note.
	maxFindingsRunes = 1500
	maxConflictCache = 1000
)

// round says which round the judged run gets on its own ("" = none, the owner looks).
func (s *Service) round(ctx context.Context, r dispatch.Run, rev Review) string {
	if s.SendBack == nil || s.Cfg.Role != config.RoleServer || s.Cfg.Dispatch.ReviewFixRuns < 1 || !rev.Final || rev.Merged || s.paused() {
		return ""
	}
	kind, cause := "", ""
	switch rev.Outcome {
	case OutcomeNotApproved:
		if rev.Detail == detailChanges && FindingsNote(rev.Findings) != "" {
			kind, cause = roundFindings, dispatch.CauseAIReview
		}
	case OutcomeApproved, OutcomeMergeFailed:
		kind, cause = roundRebase, dispatch.CauseRebase
	}
	if kind == "" {
		return ""
	}
	p, err := projects.Get(s.DB, r.ProjectID)
	if err != nil || !s.reviewable(p) || (!ReviewAllOn(s.DB) && !s.mergeOn(p.ID)) {
		return ""
	}
	if n, err := dispatch.SentBackFor(s.DB, r.ProjectID, r.ItemID, cause); err != nil || n > 0 {
		return ""
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return ""
	}
	it := doc.Find(r.ItemID)
	// a held task would wait in Ready for nobody, and the tags that need the owner keep the run with him
	if it == nil || it.Status != backlog.InReview || it.Kind != backlog.KindTask || len(riskyTags(it.Tags)) > 0 || slices.Contains(it.Tags, backlog.TagHeld) {
		return ""
	}
	if kind == roundRebase && !s.conflicting(ctx, p, r) {
		return ""
	}
	return kind
}

// anotherRound sends the run back when it gets a round of its own.
func (s *Service) anotherRound(ctx context.Context, r dispatch.Run, rev Review) bool {
	kind := s.round(ctx, r, rev)
	if kind == "" {
		return false
	}
	feedback, cause, why := review.RebaseFeedback, dispatch.CauseRebase, "its branch conflicts with the base branch"
	if kind == roundFindings {
		feedback, cause, why = FindingsNote(rev.Findings), dispatch.CauseAIReview, "the AI reviewer asked for changes"
	}
	// The round is written down first: whatever stops Baton in between, it is never given twice.
	if err := dispatch.SetCause(s.DB, r.ID, cause); err != nil {
		s.log().Warn("autopilot: send back", "run", r.ID, "err", err)
		return false
	}
	if err := s.SendBack(ctx, r.ProjectID, r.ItemID, feedback); err != nil {
		s.log().Warn("autopilot: send back", "run", r.ID, "err", err)
		if err := dispatch.SetCause(s.DB, r.ID, ""); err != nil {
			s.log().Warn("autopilot: send back", "run", r.ID, "err", err)
		}
		return false
	}
	_ = events.Record(s.DB, "autopilot", r.ProjectID, fmt.Sprintf("%s goes back to its agent once: %s (who: autopilot)", r.ItemID, why))
	return true
}

// FindingsNote is the Feedback note that carries the AI reviewer's findings, marked as a model's text.
func FindingsNote(findings []string) string {
	var parts []string
	for _, f := range findings {
		if f = strings.Join(strings.Fields(backlog.StripControl(f)), " "); f != "" {
			parts = append(parts, fmt.Sprintf("(%d) %s", len(parts)+1, f))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return dispatch.AIFeedbackPrefix + oneLine(strings.Join(parts, " "), maxFindingsRunes)
}

// conflicting reports whether the run's branch conflicts with its base (kept per pair of commits).
func (s *Service) conflicting(ctx context.Context, p projects.Project, r dispatch.Run) bool {
	base := r.BaseBranch
	if base == "" {
		base = "main"
	}
	baseTip, tip, err := review.Tips(ctx, p.Path, base, r.Branch)
	if err != nil {
		return false
	}
	key := baseTip + " " + tip
	if c, ok := s.conflicts[key]; ok {
		return c
	}
	c, err := review.Conflicts(ctx, p.Path, base, r.Branch)
	if err != nil {
		return false
	}
	if s.conflicts == nil || len(s.conflicts) >= maxConflictCache {
		s.conflicts = map[string]bool{}
	}
	s.conflicts[key] = c
	return c
}
