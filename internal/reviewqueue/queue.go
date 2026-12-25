// Package reviewqueue is the list of finished runs that wait for the owner and the rules for merging one: which
// the AI reviewer approved, which need his deliberate look and why. The browser's Board and Telegram's review
// cards use the same rules (T-73, T-113).
package reviewqueue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"baton/internal/autopilot"
	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/state"
)

// Caches keep what the queue learned about immutable commits; one per process, shared by its users.
type Caches struct {
	conflicts cache[bool]   // whether a branch tip conflicts with a base tip
	eyes      cache[string] // what an approved diff touches, per base tip, approved tip and rules
}

// Queue reads and merges the runs in review. Sync, Push and Preflight are review.Deps' (nil = none).
type Queue struct {
	DB        *state.DB
	Cfg       config.Config
	Vault     brain.Vault
	Now       func() time.Time
	Sync      func(ctx context.Context, p projects.Project) error
	Push      func(ctx context.Context, p projects.Project, branch string) error
	Preflight func(ctx context.Context, p projects.Project, branch string) error
	Caches    *Caches
}

func (s *Queue) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func rfc(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	v := t.UTC().Format(time.RFC3339)
	return &v
}

// StaleAfter is how long a run may wait in review before the queue calls it stale.
const StaleAfter = 3 * 24 * time.Hour

// AI review states the queue shows.
const (
	AIApproved   = "approved"     // approved at the branch's current tip: Merge applies
	AIChanges    = "changes"      // the reviewer asked for changes or refused the run
	AIPending    = "pending"      // not reviewed yet, or waiting for a slot
	AIOutdated   = "outdated"     // approved, but the branch moved since
	AINotChecked = "not_reviewed" // the AI review does not look at this project
	AIGate       = "gate"         // the gate did not pass: no review
	AITooBig     = "too_big"      // over the size limits, or the diff was too long for the reviewer
	AIDenied     = "denied"       // a protected path, a symlink, a deleted test
	AIRisky      = "risky"        // #security, #prod or #needs-owner: never auto-merged
	AIFailed     = "review_failed"
	AIOther      = "other" // merge failed, capped or confirmation needed: see ai_detail
)

// aiOfOutcome maps a final autopilot outcome that is not an approval to the queue's state.
var aiOfOutcome = map[string]string{
	autopilot.OutcomeNotApproved: AIChanges,
	autopilot.OutcomeGate:        AIGate,
	autopilot.OutcomeTooBig:      AITooBig,
	autopilot.OutcomeDenied:      AIDenied,
	autopilot.OutcomeRisky:       AIRisky,
	autopilot.OutcomeReviewFail:  AIFailed,
}

type Item struct {
	ProjectID string   `json:"project_id"`
	Project   string   `json:"project"`
	ItemID    string   `json:"item_id"`
	Title     string   `json:"title"`
	USD       float64  `json:"usd"`
	Summary   string   `json:"summary"`
	Ended     *string  `json:"ended"`
	AgeDays   int      `json:"age_days"`
	AI        string   `json:"ai"`
	AIDetail  string   `json:"ai_detail,omitempty"`
	Findings  []string `json:"findings"`
	// Tip is the approved commit (set only when AI is approved): what Merge sends back.
	Tip      string `json:"tip,omitempty"`
	Conflict bool   `json:"conflict"`
	Stale    bool   `json:"stale"`
	// StaleWhy says why in one phrase.
	StaleWhy string `json:"stale_why,omitempty"`
	// BaseBranch is where Merge lands the run.
	BaseBranch string `json:"base_branch"`
	// NeedsLook are the reasons the run needs the owner's deliberate look (a production line, a risky
	// tag, protected paths or size): never in Merge all approved, and a single Merge confirms the base.
	NeedsLook []string `json:"needs_look"`
	// LookKey is a digest of NeedsLook: a single Merge sends it back, and the server refuses when its
	// fresh reasons differ from what the dialog showed.
	LookKey string `json:"look_key,omitempty"`
}

// cache keeps answers about immutable commits (merge-tree conflicts per base and branch tip,
// what an approved diff touches per base tip, approved tip and rules): an answer never goes out of
// date; the map is emptied when it grows past its bound.
type cache[V any] struct {
	mu sync.Mutex
	m  map[string]V
}

const cacheMax = 2000

func (c *cache[V]) get(k string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[k]
	return v, ok
}

func (c *cache[V]) put(k string, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= cacheMax {
		c.m = map[string]V{}
	}
	c.m[k] = v
}

// List lists the runs in review of this machine's git projects (a Mac's runs are merged on the
// Mac and are not here), oldest first.
func (s *Queue) List(ctx context.Context, ps []projects.Project) ([]Item, error) {
	runs, err := dispatch.ListRuns(s.DB, dispatch.StateReview)
	if err != nil {
		return nil, err
	}
	byID := map[string]projects.Project{}
	for _, p := range ps {
		if p.Git {
			byID[p.ID] = p
		}
	}
	docs := map[string]*backlog.Document{}
	prodLine := map[string]bool{} // per project and base, for this listing
	now := s.now()
	out := []Item{}
	for _, run := range runs {
		p, ok := byID[run.ProjectID]
		if !ok {
			continue
		}
		doc, seen := docs[p.ID]
		if !seen {
			if d, err := backlog.OpenStore(p.Path).Load(); err == nil {
				doc = d
			}
			docs[p.ID] = doc
		}
		if doc == nil {
			continue
		}
		it := doc.Find(run.ItemID)
		if it == nil || it.Status != backlog.InReview {
			continue
		}
		base := runBase(run)
		q := Item{ProjectID: p.ID, Project: p.Name, ItemID: run.ItemID, Title: it.Title, USD: run.USD, Summary: run.Summary,
			Ended: rfc(run.Ended), Findings: []string{}, BaseBranch: base}
		if !run.Ended.IsZero() {
			q.AgeDays = int(now.Sub(run.Ended) / (24 * time.Hour))
		}
		baseTip, tip, tipErr := review.Tips(ctx, p.Path, base, run.Branch)
		s.judgeForQueue(&q, run, tip, tipErr)
		pk := p.ID + " " + base
		prod, seenProd := prodLine[pk]
		if !seenProd {
			prod = s.ProductionLine(ctx, p, base)
			prodLine[pk] = prod
		}
		q.NeedsLook = s.needsLook(ctx, p, run, it.Tags, prod, baseTip, false)
		q.LookKey = lookKey(q.NeedsLook)
		if tipErr == nil {
			key := baseTip + " " + tip
			c, ok := s.Caches.conflicts.get(key)
			if !ok {
				if c, err = review.Conflicts(ctx, p.Path, base, run.Branch); err == nil {
					s.Caches.conflicts.put(key, c)
				}
			}
			q.Conflict = c
		}
		switch {
		case q.Conflict:
			q.Stale, q.StaleWhy = true, "conflicts with "+base
		case !run.Ended.IsZero() && now.Sub(run.Ended) > StaleAfter:
			q.Stale, q.StaleWhy = true, fmt.Sprintf("waiting %d days", q.AgeDays)
		}
		out = append(out, q)
	}
	return out, nil
}

// runBase is the branch a run merges into.
func runBase(run dispatch.Run) string {
	if run.BaseBranch == "" {
		return "main"
	}
	return run.BaseBranch
}

// ProductionLine reports whether base is a production line of the project, as the autopilot judges it:
// The owner's flag, a branch other than main or dev, or a pipeline that runs on a push to it. A setting
// that cannot be read counts as a production line (fail closed).
func (s *Queue) ProductionLine(ctx context.Context, p projects.Project, base string) bool {
	cfg, err := autopilot.GetProject(s.DB, p.ID)
	if err != nil {
		return true
	}
	return cfg.ProductionFor(base, len(autopilot.PushCI(ctx, p.Path, base)) > 0)
}

// lookTags are the tags that make a run need the owner's deliberate look: the autopilot's risky tags
// (#security, #prod, #data, any #needs-*).
func lookTags(tags []string) []string { return dedupe(autopilot.RiskyTags(tags)) }

// errDiffUnchecked is the reason given when what an approved diff touches cannot be read (fail closed).
const errDiffUnchecked = "the diff could not be checked"

// needsLook lists why a run needs the owner's deliberate look; empty when Merge all approved may take it.
// What the approved diff touches is read from the diff itself under the project's current rules
// (cached per base tip, approved tip and rules unless fresh); the approval's own detail is one more
// reason. Each reason is named once.
func (s *Queue) needsLook(ctx context.Context, p projects.Project, run dispatch.Run, tags []string, prod bool, baseTip string, fresh bool) []string {
	var out []string
	if prod {
		out = append(out, "production line "+runBase(run))
	}
	if t := lookTags(tags); len(t) > 0 {
		out = append(out, "tagged #"+strings.Join(t, " #"))
	}
	if rv, ok := autopilot.GetReview(s.DB, run.ID); ok && rv.Outcome == autopilot.OutcomeApproved {
		if run.GatedSHA == "" {
			// review.Merge refuses such a run (gated before T-69) without a confirmation naming the
			// commit, so it is never in a bulk merge and the single Merge's dialog names it.
			out = append(out, "no commit is recorded as the one its checks passed on, so you confirm "+rv.ApprovedTip[:min(10, len(rv.ApprovedTip))])
		}
		out = append(out, s.diffReason(ctx, p, run, rv.ApprovedTip, baseTip, fresh)...)
		if rv.Detail != "" {
			out = append(out, rv.Detail)
		}
	}
	return dedupe(out)
}

// diffReason is what the approved diff touches that the autopilot would refuse, as reasons.
func (s *Queue) diffReason(ctx context.Context, p projects.Project, run dispatch.Run, approvedTip, baseTip string, fresh bool) []string {
	cfg, err := autopilot.GetProject(s.DB, p.ID)
	if err != nil {
		return []string{errDiffUnchecked}
	}
	globs, lines, files, _ := cfg.Effective()
	key := fmt.Sprintf("%s %s %s %d %d", baseTip, approvedTip, strings.Join(globs, "\x00"), lines, files)
	if !fresh && baseTip != "" {
		if why, ok := s.Caches.eyes.get(key); ok {
			return nonEmpty(why)
		}
	}
	why, err := autopilot.NeedsEye(ctx, p.Path, run, approvedTip, cfg)
	if err != nil {
		return []string{errDiffUnchecked}
	}
	if baseTip != "" {
		s.Caches.eyes.put(key, why)
	}
	return nonEmpty(why)
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// dedupe keeps the first of each reason, in order; never nil.
func dedupe(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, r := range in {
		if r = strings.TrimSpace(r); r != "" && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

// lookKey is a short digest of the reasons ("" when there are none).
func lookKey(why []string) string {
	if len(why) == 0 {
		return ""
	}
	h := sha256.Sum256([]byte(strings.Join(why, "\n")))
	return hex.EncodeToString(h[:8])
}

// judgeForQueue fills the AI review's state for the run whose branch is at tip now.
func (s *Queue) judgeForQueue(q *Item, run dispatch.Run, tip string, tipErr error) {
	rv, ok := autopilot.GetReview(s.DB, run.ID)
	if !ok {
		q.AI = AIPending
		if s.Cfg.Role != config.RoleServer {
			q.AI = AINotChecked
		}
		return
	}
	q.AIDetail = rv.Detail
	if rv.Findings != nil {
		q.Findings = rv.Findings
	}
	switch {
	case rv.Outcome == autopilot.OutcomeApproved && tipErr == nil && rv.ApprovedTip == tip:
		q.AI, q.Tip = AIApproved, rv.ApprovedTip
	case rv.Outcome == autopilot.OutcomeApproved:
		q.AI = AIOutdated
	case rv.Outcome == autopilot.OutcomeWaiting || !rv.Final:
		q.AI = AIPending
	default:
		ai, known := aiOfOutcome[rv.Outcome]
		if !known {
			ai = AIOther
		}
		q.AI = ai
		if q.AIDetail == "" {
			q.AIDetail = strings.ReplaceAll(rv.Outcome, "_", " ")
		}
	}
}

type MergeItem struct {
	ProjectID string `json:"project_id"`
	ItemID    string `json:"item_id"`
	Tip       string `json:"tip"`
	// ConfirmedBase is the base branch the owner confirmed for a run that needs his look.
	ConfirmedBase string `json:"confirmed_base"`
	// LookKey is the digest of the reasons the dialog showed (Item.LookKey).
	LookKey string `json:"look_key"`
}

// ErrNotApproved: the run's latest AI review is not an approval of the commit the browser showed.
var ErrNotApproved = errors.New("the AI review did not approve this commit (it moved or was reviewed again): look at it again")

// ErrNeedsLook: the run is not one a bulk merge or an unconfirmed single merge may take.
var ErrNeedsLook = errors.New("needs your look")

// Merge merges one run at exactly the approved commit. A run that needs the owner's deliberate
// look is refused in a bulk merge, and merged alone only with its base branch confirmed.
func (s *Queue) Merge(ctx context.Context, p projects.Project, it MergeItem, who string, bulk bool, onMerged func(sha string)) (string, error) {
	run, err := dispatch.GetRun(s.DB, p.ID, it.ItemID)
	if err != nil {
		return "", err
	}
	rv, ok := autopilot.GetReview(s.DB, run.ID)
	if !ok || rv.Outcome != autopilot.OutcomeApproved || rv.ApprovedTip == "" || it.Tip == "" || rv.ApprovedTip != it.Tip {
		return "", ErrNotApproved
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return "", err
	}
	item := doc.Find(it.ItemID)
	if item == nil {
		return "", review.ErrNotInReview
	}
	base := runBase(run)
	// always fresh here: the diff is read again, never taken from the listing's cache
	if why := s.needsLook(ctx, p, run, item.Tags, s.ProductionLine(ctx, p, base), "", true); len(why) > 0 {
		reasons := strings.Join(why, "; ")
		switch {
		case bulk:
			return "", fmt.Errorf("%w (%s): merge it on its own", ErrNeedsLook, reasons)
		case it.ConfirmedBase != base:
			return "", fmt.Errorf("%w (%s): confirm the base branch %s", ErrNeedsLook, reasons, base)
		case it.LookKey != lookKey(why):
			return "", fmt.Errorf("what needs your look changed since you looked (now: %s): look at it again", reasons)
		}
	}
	d := review.Deps{DB: s.DB, Cfg: s.Cfg, Vault: s.Vault, Now: s.Now, Sync: s.Sync, Push: s.Push, Preflight: s.Preflight,
		ExpectTip: rv.ApprovedTip, Who: who, OnMerged: onMerged}
	if run.GatedSHA == "" {
		d.Ungated = rv.ApprovedTip // the owner confirmed this commit above (LookKey covers the reason naming it)
	}
	err = review.Merge(ctx, d, p.ID, it.ItemID)
	if err != nil && !errors.Is(err, review.ErrFollowUp) {
		return "", err
	}
	short := rv.ApprovedTip[:min(10, len(rv.ApprovedTip))]
	_ = events.Record(s.DB, "review", p.ID, fmt.Sprintf("%s merged at the AI-approved commit %s by %s", it.ItemID, short, who))
	if err != nil {
		return err.Error(), nil
	}
	return "", nil
}
