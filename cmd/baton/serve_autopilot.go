package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"baton/internal/autopilot"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/notify"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/state"
	"baton/internal/telegram"
)

// wireAutopilot adds the autopilot (T-51, server role): the loop that judges finished runs of
// projects with auto-merge on and lands the approved ones with the Merge button's code, and the
// Telegram reports of what it merged (one summary per window, a Revert button per merge) and of every
// run that needs the owner (not while he muted the chat). It must run after
// wireTelegram (it quiets the informer's generic review line for those projects) and after
// ws.ReviewSync / ws.ReviewPush are set (the merge syncs and pushes like the button).
func (s *serve) wireAutopilot(e *env, log *slog.Logger, deps serveDeps, sender notify.Sender) {
	cfg := e.cfg
	ws := s.web
	link := ""
	if cfg.Server.PublicHost != "" {
		link = "https://" + cfg.Server.PublicHost + "/#/board"
	}
	// Merge reports are collected into one summary per window (T-66), each merge with its Revert.
	merges := &telegram.MergeDigest{DB: e.db, Window: cfg.Telegram.MergeReportWindow(), Link: link, Log: log, Pol: cfg.Policy(),
		Lang: func() orchestrator.Lang { return s.tgBot.Language() },
		Announce: func(ctx context.Context, text string, m *telegram.Markup) error {
			if !notify.Enabled(e.db, cfg) {
				return nil // notifications were turned off since the merge: the summary is dropped
			}
			return s.tgBot.Announce(ctx, text, m)
		},
		Also: func(title, body string) {
			if notify.Enabled(e.db, cfg) {
				sendToOthers(sender, log, title, body)
			}
		},
		Fallback: func(title, body string) error {
			if !notify.Enabled(e.db, cfg) {
				return nil
			}
			return sender.Send(title, body)
		}}
	svc := &autopilot.Service{DB: e.db, Cfg: cfg, Reviewer: s.d, Log: log, Every: deps.AutopilotEvery,
		Merge: func(ctx context.Context, projectID, itemID string, g autopilot.MergeGuard) (string, error) {
			sha := ""
			d := review.Deps{DB: e.db, Cfg: cfg, Vault: ws.Vault, Now: ws.Now, Who: "autopilot", Sync: ws.ReviewSync, Push: ws.ReviewPush, Preflight: ws.ReviewPreflight,
				ExpectTip: g.Tip, VerifyStaged: g.Staged, OnMerged: func(s string) { sha = s }}
			// Git work must not stop half-way when Baton is told to stop.
			err := review.Merge(context.WithoutCancel(ctx), d, projectID, itemID)
			return sha, err
		},
		SendBack: func(ctx context.Context, projectID, itemID, feedback string) error {
			d := review.Deps{DB: e.db, Cfg: cfg, Vault: ws.Vault, Now: ws.Now, Who: "autopilot"}
			return review.SendBack(context.WithoutCancel(ctx), d, projectID, itemID, feedback)
		},
		// An open "Request changes" on the run's pull request holds the merge (T-77).
		Objection: func(ctx context.Context, r dispatch.Run) (string, error) {
			return s.syncer.ReviewObjection(ctx, r.ProjectID, r.ID, r.Branch)
		},
		RevertMerge: func(ctx context.Context, projectID, sha, who string) error {
			d := review.Deps{DB: e.db, Cfg: cfg, Vault: ws.Vault, Now: ws.Now, Who: who, Sync: ws.ReviewSync, Push: ws.ReviewPush, Preflight: ws.ReviewPreflight,
				ProjectBase: func(ctx context.Context, p projects.Project) string {
					return autopilot.ProjectBase(ctx, e.db, p.ID, p.Path)
				}}
			return review.Revert(context.WithoutCancel(ctx), d, projectID, sha)
		},
		Report: autopilotReporter{db: e.db, cfg: cfg, merges: merges, send: sender.Send, link: link, log: log,
			lang: func() orchestrator.Lang { return s.tgBot.Language() }}.report,
	}
	s.autopilot, s.tgMerges = svc, merges
	s.tgBot.RevertMerge = svc.Revert
	s.tgBot.Reviews = &telegram.Reviews{DB: e.db, Cfg: cfg, Queue: ws.ReviewQueue(),
		SendBack: func(ctx context.Context, projectID, itemID, feedback, who string) error {
			d := review.Deps{DB: e.db, Cfg: cfg, Vault: ws.Vault, Now: ws.Now, Who: who}
			return review.SendBack(context.WithoutCancel(ctx), d, projectID, itemID, feedback)
		},
		Requeue: func(_ context.Context, projectID, itemID string) error {
			return dispatch.Requeue(e.db, projectID, itemID)
		}}
	ws.AutopilotRevert = svc.Revert
	s.tgBot.StopRuns = func(ctx context.Context) (int, error) { return s.d.StopAll(ctx) }
	s.tgBot.ResetBreaker = s.d.ResetBreaker
	// the informer stays quiet only while the autopilot can announce the run itself (m8)
	s.tgInform.Quiet = svc.Acts
	s.loops = append(s.loops, svc.Run, merges.Run)
}

// sendToOthers sends a message that Telegram already has, with its buttons, to the other notification channels.
func sendToOthers(sender notify.Sender, log *slog.Logger, title, body string) {
	f, ok := sender.(notify.Fanout)
	if !ok {
		return
	}
	f.First = notify.Named{}
	f.RetryAll = true // nobody repeats it
	if err := f.Send(title, body); err != nil {
		log.Warn("notify: not sent to the other channels", "err", err)
	}
}

// announcer sends a message with buttons to Telegram and its text to the other channels. When nothing reached
// Telegram (telegram.ErrNotDelivered) the informer sends the message plainly to every channel. When that is not
// known, the others get it now, once, and the informer tries only Telegram again. One goroutine calls it.
func announcer(chat func(string, *telegram.Markup) error, others func(string)) func(string, *telegram.Markup) error {
	told := ""
	return func(text string, m *telegram.Markup) error {
		err := chat(text, m)
		undelivered := errors.Is(err, telegram.ErrNotDelivered)
		if !undelivered && told != text {
			others(text)
			told = text
		}
		if err == nil || undelivered { // this message is over: the same text later is a new one
			told = ""
		}
		return err
	}
}

// autopilotReporter routes the autopilot's reports to Telegram: a merge into the merge summary (with
// its Revert button), anything else, and a merge that could not be queued, as one message, except while
// The owner muted the chat (/quiet), when such a message is not sent: the run waits on the Board.
type autopilotReporter struct {
	db     *state.DB
	cfg    config.Config
	merges interface {
		Add(now time.Time, e telegram.MergeEntry) error
	}
	send func(title, body string) error
	lang func() orchestrator.Lang
	link string
	log  *slog.Logger
	now  func() time.Time
}

func (r autopilotReporter) report(o autopilot.Outcome) {
	if !notify.Enabled(r.db, r.cfg) {
		return
	}
	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
	pol := r.cfg.Policy()
	restricted := false
	if p, err := projects.Get(r.db, o.ProjectID); err != nil || pol.IsWork(p.Profile) {
		restricted = true // unreadable: say nothing
	}
	rep := telegram.AutopilotReport{Outcome: o.Outcome, Project: o.Project, ItemID: o.ItemID,
		Title: o.Title, Summary: o.Summary, Detail: o.Detail, Findings: o.Findings, Restricted: restricted, Policy: pol}
	// A merge with its commit goes into the next summary, with a Revert button (T-66).
	if o.Outcome == autopilot.OutcomeMerged && o.ReviewID > 0 && o.MergeCommit != "" {
		line, ok := telegram.MergeLine(rep)
		if !ok {
			return
		}
		err := r.merges.Add(now, telegram.MergeEntry{ReviewID: o.ReviewID, Project: o.Project, Item: o.ItemID, Line: line})
		if err == nil {
			return
		}
		r.log.Warn("autopilot merge report not queued, sending it alone", "err", err)
	}
	if telegram.Quieted(r.db, now) {
		return // muted by the owner: the merge or the run that needs him is on the Board
	}
	l := orchestrator.LangEN
	if r.lang != nil {
		l = r.lang()
	}
	title, body, ok := telegram.AutopilotMessage(rep, l, r.link)
	if !ok {
		return
	}
	if err := r.send(title, body); err != nil {
		r.log.Warn("autopilot report not sent", "err", err)
	}
}
