package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"baton/internal/autopilot"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/reviewqueue"
	"baton/internal/satellite"
)

// Review queue (T-73): the In review runs of this machine's projects with the AI review's verdict
// and whether the branch went stale. Merging an approved run lands exactly the commit the reviewer
// approved, through review.Merge, on the owner's identity (never a device token). A stale run (its merge conflicts, or it waits longer than staleAfter) can go back to its
// agent to bring the branch up to date ("Rebase via agent") or be discarded (the review Discard).
//
//	GET  /api/review-queue          the queue
//	POST /api/review-queue/merge    {items: [{project_id, item_id, tip}]}: merges each approved run at tip
//	POST /api/review-queue/rebase   {project_id, item_id}: sends the run back with review.RebaseFeedback
func (s *Server) registerReviewQueue(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/review-queue", s.reviewQueueGet)
	mux.HandleFunc("POST /api/review-queue/merge", s.reviewQueueMerge)
	mux.HandleFunc("POST /api/review-queue/rebase", s.reviewQueueRebase)
}

// mergeAllMax bounds one Merge all approved.
const mergeAllMax = 50

func (s *Server) reviewQueueGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.who(r); !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	tracked := projects.TrackTracked
	ps, err := projects.List(s.DB, projects.Filter{Track: &tracked})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out, err := s.ReviewQueue().List(r.Context(), ps)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	approved := 0
	for _, q := range out {
		if q.AI == reviewqueue.AIApproved {
			approved++
		}
	}
	writeJSON(w, map[string]any{"items": out, "approved": approved, "stale_days": int(reviewqueue.StaleAfter / (24 * time.Hour)),
		"review_all": autopilot.ReviewAllOn(s.DB)})
}

type queueMergeResult struct {
	ProjectID string `json:"project_id"`
	ItemID    string `json:"item_id"`
	OK        bool   `json:"ok"`
	Warning   string `json:"warning,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (s *Server) reviewQueueMerge(w http.ResponseWriter, r *http.Request) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	var req struct {
		Items []reviewqueue.MergeItem `json:"items"`
	}
	if err := readJSON(r, &req); err != nil || len(req.Items) == 0 || len(req.Items) > mergeAllMax {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("items: 1 to %d runs to merge", mergeAllMax))
		return
	}
	extendWriteDeadline(w, reviewWriteBound*time.Duration(len(req.Items)))
	ctx := context.WithoutCancel(r.Context())
	results := make([]queueMergeResult, 0, len(req.Items))
	merged := 0
	for _, it := range req.Items {
		res := queueMergeResult{ProjectID: it.ProjectID, ItemID: it.ItemID}
		if warn, err := s.mergeApproved(ctx, it, who, len(req.Items) > 1); err != nil {
			res.Error = err.Error()
		} else {
			res.OK, res.Warning = true, warn
			merged++
		}
		results = append(results, res)
	}
	writeJSON(w, map[string]any{"merged": merged, "results": results})
}

// ReviewQueue is the queue with the server's merge wiring; Telegram's review cards use it too (T-113).
func (s *Server) ReviewQueue() *reviewqueue.Queue {
	return &reviewqueue.Queue{DB: s.DB, Cfg: s.Cfg, Vault: s.Vault, Now: s.Now, Sync: s.ReviewSync, Push: s.ReviewPush,
		Preflight: s.ReviewPreflight, Caches: &s.queueCaches}
}

// mergeApproved merges one run of a project of this machine at exactly the approved commit.
func (s *Server) mergeApproved(ctx context.Context, it reviewqueue.MergeItem, who string, bulk bool) (string, error) {
	if _, ok := s.macProject(it.ProjectID); ok {
		return "", errors.New("a Mac's run is merged on the Mac")
	}
	p, err := s.writable(it.ProjectID)
	if err != nil {
		return "", err
	}
	return s.ReviewQueue().Merge(ctx, p, it, who, bulk, nil)
}

func (s *Server) reviewQueueRebase(w http.ResponseWriter, r *http.Request) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	var req struct {
		ProjectID string `json:"project_id"`
		ItemID    string `json:"item_id"`
	}
	if err := readJSON(r, &req); err != nil || req.ProjectID == "" || req.ItemID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("project_id and item_id are required"))
		return
	}
	if _, ok := s.macProject(req.ProjectID); ok {
		writeErr(w, http.StatusConflict, errors.New("a Mac's run is sent back on the Mac"))
		return
	}
	p, err := s.writable(req.ProjectID)
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	it := doc.Find(req.ItemID)
	if it == nil || it.Status != backlog.InReview {
		writeErr(w, http.StatusConflict, review.ErrNotInReview)
		return
	}
	// the dispatcher never starts a #security or #prod task: sent back, it would wait for nobody
	for _, t := range it.Tags {
		if strings.EqualFold(t, "security") || strings.EqualFold(t, "prod") || backlog.IsNeedsTag(t) {
			writeErr(w, http.StatusConflict, fmt.Errorf("%s is tagged #%s: no agent starts it on its own; open the review, Send back and press Run yourself", req.ItemID, strings.ToLower(t)))
			return
		}
	}
	extendWriteDeadline(w, reviewWriteBound)
	ctx := context.WithoutCancel(r.Context())
	d := review.Deps{DB: s.DB, Cfg: s.Cfg, Vault: s.Vault, Now: s.Now, Sync: s.ReviewSync, Push: s.ReviewPush, Preflight: s.ReviewPreflight}
	run, runErr := dispatch.GetRun(s.DB, p.ID, req.ItemID) // before it goes back: its next run may start at once
	if err := review.SendBack(ctx, d, p.ID, req.ItemID, review.RebaseFeedback); err != nil {
		writeErr(w, reviewCode(err), err)
		return
	}
	if runErr == nil {
		runErr = dispatch.MarkRebase(s.DB, run.ID)
	}
	if runErr != nil {
		s.warn("rebase: the metrics will count it as sent back", runErr)
	}
	_ = events.Record(s.DB, "review", p.ID, strings.TrimSpace(fmt.Sprintf("%s sent back to bring its branch up to date by %s", req.ItemID, who)))
	out := map[string]any{"ok": true}
	if satellite.AgentsHeld(s.DB, p.ID) && s.Cfg.Role == config.RoleServer {
		out["warning"] = fmt.Sprintf("the agents of %s are held: %s waits in Ready until you press Run", p.Name, req.ItemID)
	}
	writeJSON(w, out)
}
