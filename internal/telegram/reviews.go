package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"baton/internal/autopilot"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/reviewqueue"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/spending"
	"baton/internal/state"
)

// Reviews from Telegram (T-113): the runs in review as cards the owner asks for (/review or a button on the
// summary; they never come unasked). Looking is free; merging, sending back and retrying need the switch
// "Reviews from Telegram", which only a browser session with a fresh passkey check turns on. A merge follows
// the rules of the browser's "Merge all approved" (internal/reviewqueue), read again when it is confirmed.

// Button actions of the review cards. Their callback data is "<action>:1:<run id>[.<start of the commit>]".
const (
	actReview  = "r" // show the first card, or the one after the run named
	actCard    = "x" // back to the run's card
	actMerge   = "m" // ask to confirm
	actConfirm = "y"
	actBackTo  = "s" // send back: offer the findings or ask
	actUseAI   = "g" // send back with the AI reviewer's findings
	actOwnWord = "o" // send back with the owner's own words: ask for them
	actFiles   = "h"
	actRetry   = "t"
	actMute    = "q"
)

const (
	// maxTelegramMerges is how many merges a day may be started from Telegram.
	maxTelegramMerges = 20
	confirmFor        = 2 * time.Minute
	answerFor         = 15 * time.Minute
	tipOnButton       = 8
	cardRunes         = 480
	maxFeedback       = 1000
	maxWaiting        = 100 // open confirmations and questions kept in memory
	muteUntilHour     = 7
	eventMerge        = "telegram_merge"
)

// Reviews is what the review cards act with.
type Reviews struct {
	DB    *state.DB
	Cfg   config.Config
	Queue *reviewqueue.Queue
	// SendBack is review.SendBack for who.
	SendBack func(ctx context.Context, projectID, itemID, feedback, who string) error
	// Requeue puts a Blocked task back to Ready, where the dispatcher starts it within its limits.
	Requeue func(ctx context.Context, projectID, itemID string) error

	mergeMu  sync.Mutex // one merge at a time, so the day's limit counts
	mu       sync.Mutex
	confirms map[int64]waiting // by message id
	asked    map[int64]waiting
	merging  map[int64]bool // messages whose merge is going on
}

// waiting is a confirmation or a question that has not been answered yet.
type waiting struct {
	ref   string
	until time.Time
}

// ReviewsOn reports the switch "Reviews from Telegram" (default off).
func ReviewsOn(db *state.DB) bool { return settings.Bool(db, settings.KeyTelegramReviews, false) }

// SetReviews turns the switch on or off and records who did it. The caller has checked the passkey for "on",
// that a Telegram user is recorded, and sends the alert.
func SetReviews(db *state.DB, on bool, who string) error {
	if err := settings.Set(db, settings.KeyTelegramReviews, strconv.FormatBool(on)); err != nil {
		return err
	}
	word := map[bool]string{true: "on", false: "off"}[on]
	_ = events.Record(db, "telegram", "", fmt.Sprintf("reviews from Telegram turned %s by %s", word, who))
	return nil
}

// reviewAction reports whether a button belongs to the review cards. All but Mute read git or change something,
// so they run off the poll loop.
func reviewAction(a string) bool {
	switch a {
	case actReview, actCard, actMerge, actConfirm, actBackTo, actUseAI, actOwnWord, actFiles, actRetry, actMute:
		return true
	}
	return false
}

func put(m *map[int64]waiting, msg int64, w waiting, now time.Time) {
	if *m == nil {
		*m = map[int64]waiting{}
	}
	for k, v := range *m {
		if now.After(v.until) {
			delete(*m, k)
		}
	}
	if len(*m) < maxWaiting {
		(*m)[msg] = w
	}
}

// take returns and forgets what waits on message msg: it can be used once.
func take(m map[int64]waiting, msg int64) (waiting, bool) {
	w, ok := m[msg]
	delete(m, msg)
	return w, ok
}

// card is one run in review as Telegram may show it.
type card struct {
	p     projects.Project
	run   dispatch.Run
	entry reviewqueue.Item
	tags  []string
}

func (c card) ref() string { return c.run.ID + "." + c.entry.Tip[:min(tipOnButton, len(c.entry.Tip))] }

// visible reports whether a project may appear in Telegram at all.
func (r *Reviews) visible(p projects.Project) bool {
	return p.Git && p.Track == projects.TrackTracked && !r.Cfg.Policy().Hidden(p.Profile, p.Name) && satellite.RefuseHomed(r.DB, r.Cfg.Role, p) == nil
}

var errGone = errors.New("telegram: the run is not in review any more")

// load reads the run's card now; errGone when it is not (or no longer) one Telegram shows.
func (r *Reviews) load(ctx context.Context, runID string) (card, error) {
	run, err := dispatch.GetRunByID(r.DB, runID)
	if err != nil {
		return card{}, errGone
	}
	p, err := projects.Get(r.DB, run.ProjectID)
	if err != nil || !r.visible(p) {
		return card{}, errGone
	}
	list, err := r.Queue.List(ctx, []projects.Project{p})
	if err != nil {
		return card{}, err
	}
	// the item's latest run, not an earlier attempt an old card names
	if latest, err := dispatch.GetRun(r.DB, p.ID, run.ItemID); err != nil || latest.ID != run.ID {
		return card{}, errGone
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return card{}, err
	}
	it := doc.Find(run.ItemID)
	for _, e := range list {
		if e.ItemID == run.ItemID && it != nil {
			return card{p: p, run: run, entry: e, tags: it.Tags}, nil
		}
	}
	return card{}, errGone
}

// next is the first card after the run named (oldest first; "" = from the start) and how many follow it.
func (r *Reviews) next(ctx context.Context, after string) (c card, left int, ok bool, err error) {
	runs, err := dispatch.ListRuns(r.DB, dispatch.StateReview)
	if err != nil {
		return card{}, 0, false, err
	}
	less := func(a, b dispatch.Run) int {
		if d := a.Ended.Compare(b.Ended); d != 0 {
			return d
		}
		return strings.Compare(a.ID, b.ID)
	}
	var from *dispatch.Run
	if after != "" {
		if x, err := dispatch.GetRunByID(r.DB, after); err == nil {
			from = &x
		}
	}
	var rest []dispatch.Run
	seen := map[string]bool{}
	for _, x := range runs {
		vis, known := seen[x.ProjectID]
		if !known {
			p, err := projects.Get(r.DB, x.ProjectID)
			vis = err == nil && r.visible(p)
			seen[x.ProjectID] = vis
		}
		if vis && (from == nil || less(x, *from) > 0) {
			rest = append(rest, x)
		}
	}
	slices.SortFunc(rest, less)
	for i, x := range rest {
		c, err := r.load(ctx, x.ID)
		if errors.Is(err, errGone) {
			continue
		}
		if err != nil {
			return card{}, 0, false, err
		}
		return c, len(rest) - i - 1, true, nil
	}
	return card{}, 0, false, nil
}

// noMerge says why the run cannot be merged from Telegram ("" = it can, as far as the listing knows; the merge
// itself reads everything again).
func (r *Reviews) noMerge(c card, l orchestrator.Lang) string {
	e := c.entry
	switch {
	case e.AI == reviewqueue.AIChanges:
		return l.Tr("the AI reviewer asked for changes", "AI recenzent chce změny")
	case e.AI == reviewqueue.AIPending:
		return l.Tr("the AI review is not done yet", "AI recenze ještě není hotová")
	case e.AI != reviewqueue.AIApproved || e.Tip == "":
		return l.Tr("the AI review did not approve this commit", "AI recenze tento commit neschválila")
	case e.Conflict:
		return l.Tr("it conflicts with ", "je v konfliktu s ") + safeTitle(r.Cfg.Policy(), e.BaseBranch, 40)
	case len(e.NeedsLook) > 0:
		return safeTitle(r.Cfg.Policy(), strings.Join(e.NeedsLook, "; "), 120)
	}
	return ""
}

// noWork says why a run cannot be sent back or retried from Telegram ("" = it can).
func (r *Reviews) noWork(tags []string, l orchestrator.Lang) string {
	if t := autopilot.RiskyTags(tags); len(t) > 0 {
		return l.Tr("it is tagged #", "má tag #") + safeTitle(r.Cfg.Policy(), strings.Join(t, " #"), 60)
	}
	return ""
}

// itemLink opens the item on the Board.
func (b *Bot) itemLink(p projects.Project, itemID string) string {
	return b.link("board?project=" + url.QueryEscape(p.ID) + "&item=" + url.QueryEscape(itemID))
}

func (b *Bot) openButton(p projects.Project, itemID string, l orchestrator.Lang) []Button {
	if u := b.itemLink(p, itemID); u != "" {
		return []Button{{Text: l.Tr("Open", "Otevřít"), URL: u}}
	}
	return nil
}

// cardView is the card's text and buttons. note, when set, is one more line (what was just done).
func (b *Bot) cardView(ctx context.Context, c card, left int, note string, l orchestrator.Lang) (string, *Markup) {
	r := b.Reviews
	pol := r.Cfg.Policy()
	head := fmt.Sprintf("%s %s  %s", safeTitle(pol, c.p.Name, 40), c.entry.ItemID, safeTitle(pol, c.entry.Title, 80))
	var added, deleted int
	files, _ := review.FileStats(ctx, r.DB, c.p.ID, c.entry.ItemID)
	for _, f := range files {
		added, deleted = added+f.Added, deleted+f.Deleted
	}
	size := fmt.Sprintf(l.Tr("%d files, +%d -%d, $%.2f", "souborů: %d, +%d -%d, $%.2f"), len(files), added, deleted, c.entry.USD)
	why, on := r.noMerge(c, l), ReviewsOn(b.DB)
	lines := []string{head}
	if why == "" {
		lines = append(lines, l.Tr("Checks passed, AI review approved. ", "Kontroly prošly, AI recenze schválila. ")+size)
	} else {
		lines = append(lines, l.Tr("Not to merge from here: ", "Odtud nejde sloučit: ")+why+". "+size)
	}
	if !on {
		lines = append(lines, l.Tr("Merging and sending back from Telegram is off (Setup, Telegram).", "Slučování a vracení z Telegramu je vypnuté (Setup, Telegram)."))
	}
	if note != "" {
		lines = append(lines, note)
	}
	if left > 0 {
		lines = append(lines, fmt.Sprintf(l.Tr("%d more after this one.", "Zbývá dalších: %d."), left))
	}
	if s := safeTitle(pol, c.entry.Summary, 300); s != "" {
		if room := cardRunes - len([]rune(strings.Join(lines, "\n"))) - 1; room > 40 {
			lines = append(lines[:2:2], append([]string{clip(s, room)}, lines[2:]...)...)
		}
	}
	var act []Button
	if on && why == "" {
		act = append(act, Button{Text: l.Tr("Merge", "Sloučit"), Data: cbData(actMerge, 1, c.ref())})
	}
	if on && r.noWork(c.tags, l) == "" {
		act = append(act, Button{Text: l.Tr("Send back", "Vrátit k opravě"), Data: cbData(actBackTo, 1, c.run.ID)})
	}
	look := []Button{{Text: l.Tr("Changes", "Změny"), Data: cbData(actFiles, 1, c.run.ID)}}
	look = append(look, b.openButton(c.p, c.entry.ItemID, l)...)
	if left > 0 {
		look = append(look, Button{Text: l.Tr("Next", "Další"), Data: cbData(actReview, 1, c.run.ID)})
	}
	rows := [][]Button{look}
	if len(act) > 0 {
		rows = [][]Button{act, look}
	}
	return clip(strings.Join(lines, "\n"), cardRunes), &Markup{Rows: rows}
}

func nextButton(runID string, l orchestrator.Lang) []Button {
	return []Button{{Text: l.Tr("Next", "Další"), Data: cbData(actReview, 1, runID)}}
}

// reviewCommand is /review: the first card, as a new message.
func (b *Bot) reviewCommand(ctx context.Context, cl *Client, chat int64, l orchestrator.Lang) {
	b.showNext(ctx, cl, chat, 0, "", l)
}

// showNext shows the card after the run named: in message msg, or in a new one when msg is 0.
func (b *Bot) showNext(ctx context.Context, cl *Client, chat, msg int64, after string, l orchestrator.Lang) {
	if b.Reviews == nil {
		b.say(ctx, cl, chat, l.Tr("Reviews are not available here.", "Revize tu nejsou dostupné."), nil)
		return
	}
	c, left, ok, err := b.Reviews.next(ctx, after)
	switch {
	case err != nil:
		b.log().Warn("telegram: review", "err", clip(oneLine(err.Error()), 200))
		b.say(ctx, cl, chat, l.Tr("I could not read the results just now.", "Výsledky se teď nepodařilo načíst."), nil)
	case !ok && after == "":
		b.say(ctx, cl, chat, l.Tr("Nothing waits for review.", "Na revizi nic nečeká."), nil)
	case !ok:
		b.say(ctx, cl, chat, l.Tr("That was the last one. /review starts again.", "To byl poslední. /review začne znovu."), nil)
	default:
		text, mk := b.cardView(ctx, c, left, "", l)
		b.show(ctx, cl, chat, msg, text, mk)
	}
}

// show writes into message msg, or sends a new message when there is none to edit.
func (b *Bot) show(ctx context.Context, cl *Client, chat, msg int64, text string, m *Markup) {
	if msg != 0 {
		err := cl.Edit(ctx, chat, msg, text, m)
		if err == nil {
			return
		}
		b.log().Warn("telegram: edit failed", "err", clip(oneLine(err.Error()), 200))
	}
	b.say(ctx, cl, chat, text, m)
}

// mayAct reports whether from may merge, send back or retry from here: the switch is on and from is the user
// recorded with the chat. A chat without a recorded user can look only.
func (b *Bot) mayAct(from int64, l orchestrator.Lang) (string, bool) {
	link, err := b.Link()
	switch {
	case err != nil || link.User == 0 || link.User != from:
		return l.Tr("Pick your chat again in Setup, Telegram: no user is recorded.", "Vyber chat znovu v Setup, Telegram: není uložený uživatel."), false
	case !ReviewsOn(b.DB):
		return l.Tr("Reviews from Telegram are off (Setup, Telegram).", "Revize z Telegramu jsou vypnuté (Setup, Telegram)."), false
	}
	return "", true
}

// reviewButton handles a press on a review card, on the summary or on a failure.
func (b *Bot) reviewButton(ctx context.Context, cl *Client, cb *Callback, action, extra string) {
	chat, msg, l := cb.Message.Chat.ID, cb.Message.MessageID, b.threadLang()
	toast := func(s string) { _ = cl.AnswerCallback(ctx, cb.ID, s) }
	r := b.Reviews
	if r == nil {
		toast(l.Tr("Reviews are not available here.", "Revize tu nejsou dostupné."))
		return
	}
	runID, tip, _ := strings.Cut(extra, ".")
	r.mu.Lock()
	busy := r.merging[msg]
	r.mu.Unlock()
	if busy {
		toast(l.Tr("Merging, one moment.", "Slučuji, moment."))
		return
	}
	switch action {
	case actMute:
		until := muteUntil(b.now().In(spending.Location(r.DB, r.Cfg)))
		if err := SetQuiet(b.DB, until, who(cb.From.ID)); err != nil {
			b.log().Warn("telegram: quiet", "err", clip(oneLine(err.Error()), 200))
			toast(l.Tr("That did not work; see the Baton logs.", "Nepovedlo se; podívej se do logů Batonu."))
			return
		}
		toast(l.Tr("Muted until ", "Ztišeno do ") + until.Format("2.1. 15:04"))
		_ = cl.SetMarkup(ctx, chat, msg, withoutData(cb.Message.ReplyMarkup, cb.Data))
		return
	case actReview:
		toast("")
		if runID == "" || hasAction(cb.Message.ReplyMarkup, actRevert) {
			msg = 0 // the summary, and a merge with its Revert button, stay as they are
		}
		b.showNext(ctx, cl, chat, msg, runID, l)
		return
	case actRetry:
		b.retryButton(ctx, cl, cb, runID, l)
		return
	}
	acts := action != actCard && action != actFiles
	if acts {
		if why, ok := b.mayAct(cb.From.ID, l); !ok {
			toast(why)
			return
		}
	}
	c, err := r.load(ctx, runID)
	if err != nil {
		if errors.Is(err, errGone) {
			toast(l.Tr("It is not in review any more.", "Už není v revizi."))
			if action != actConfirm { // a late second tap must not take the Revert button away
				_ = cl.SetMarkup(ctx, chat, msg, &Markup{Rows: [][]Button{nextButton(runID, l)}})
			}
			return
		}
		b.log().Warn("telegram: review", "err", clip(oneLine(err.Error()), 200))
		toast(l.Tr("I could not read it just now.", "Teď se to nepodařilo načíst."))
		return
	}
	again := func(note string) {
		text, mk := b.cardView(ctx, c, r.after(c.run), note, l)
		b.show(ctx, cl, chat, msg, text, mk)
	}
	switch action {
	case actCard:
		r.mu.Lock()
		delete(r.confirms, msg)
		r.mu.Unlock()
		toast("")
		again("")
	case actFiles:
		toast("")
		files, err := review.FileStats(ctx, r.DB, c.p.ID, c.entry.ItemID)
		if err != nil {
			again(l.Tr("The changed files could not be read.", "Změněné soubory se nepodařilo načíst."))
			return
		}
		b.show(ctx, cl, chat, msg, filesText(r.Cfg, c, files, l), &Markup{Rows: [][]Button{
			append([]Button{{Text: l.Tr("Back", "Zpět"), Data: cbData(actCard, 1, c.run.ID)}}, b.openButton(c.p, c.entry.ItemID, l)...)}})
	case actMerge:
		if why := r.noMerge(c, l); why != "" || tip == "" || c.ref() != extra {
			toast(l.Tr("This result changed since the card was shown.", "Výsledek se od zobrazení karty změnil."))
			again("")
			return
		}
		toast("")
		r.mu.Lock()
		put(&r.confirms, msg, waiting{ref: extra, until: b.now().Add(confirmFor)}, b.now())
		r.mu.Unlock()
		_ = cl.SetMarkup(ctx, chat, msg, &Markup{Rows: [][]Button{{
			{Text: l.Tr("Yes, merge into ", "Ano, sloučit do ") + safeTitle(r.Cfg.Policy(), c.entry.BaseBranch, 20), Data: cbData(actConfirm, 1, extra)},
			{Text: l.Tr("Cancel", "Zrušit"), Data: cbData(actCard, 1, c.run.ID)}}}})
	case actConfirm:
		r.mu.Lock()
		w, ok := take(r.confirms, msg)
		if ok {
			if r.merging == nil {
				r.merging = map[int64]bool{}
			}
			r.merging[msg] = true
		}
		r.mu.Unlock()
		defer func() {
			if ok {
				r.mu.Lock()
				delete(r.merging, msg)
				r.mu.Unlock()
			}
		}()
		if !ok || w.ref != extra || tip == "" || b.now().After(w.until) {
			toast(l.Tr("The confirmation expired; press Merge again.", "Potvrzení vypršelo; stiskni Sloučit znovu."))
			if _, err := r.load(ctx, runID); err == nil { // not when another tap merged it meanwhile
				again("")
			}
			return
		}
		rv, warn, err := r.merge(context.WithoutCancel(ctx), c, tip, who(cb.From.ID), b.now())
		if err != nil {
			b.log().Warn("telegram: merge", "err", clip(oneLine(err.Error()), 300))
			toast(l.Tr("Not merged.", "Nesloučeno."))
			again(l.Tr("Not merged: ", "Nesloučeno: ") + mergeProblem(err, l) + ".")
			return
		}
		toast(l.Tr("Merged.", "Sloučeno."))
		b.audit(fmt.Sprintf("%s merged from a button by %s", c.entry.ItemID, who(cb.From.ID)))
		text := fmt.Sprintf(l.Tr("Merged into %s: %s %s  %s", "Sloučeno do %s: %s %s  %s"), safeTitle(r.Cfg.Policy(), c.entry.BaseBranch, 30),
			safeTitle(r.Cfg.Policy(), c.p.Name, 40), c.entry.ItemID, safeTitle(r.Cfg.Policy(), c.entry.Title, 80))
		if warn != "" {
			b.log().Warn("telegram: merge", "warning", clip(oneLine(warn), 300))
			text += l.Tr("\nA step after the merge failed; see the Board.", "\nKrok po sloučení selhal; podívej se na Board.")
		}
		var rows [][]Button
		if rv.Merged && rv.MergeCommit != "" {
			rows = RevertButton(rv.ID, l).Rows
		}
		b.show(ctx, cl, chat, msg, text, &Markup{Rows: append(rows, nextButton(c.run.ID, l))})
	case actBackTo, actUseAI, actOwnWord:
		if why := r.noWork(c.tags, l); why != "" {
			toast(l.Tr("Send it back in the browser: ", "Vrať to v prohlížeči: ") + why)
			return
		}
		findings := autopilot.FindingsNote(c.entry.Findings)
		if action == actUseAI {
			if findings == "" {
				toast(l.Tr("The reviewer named nothing.", "Recenzent nic neuvedl."))
				return
			}
			if err := r.SendBack(ctx, c.p.ID, c.entry.ItemID, findings, who(cb.From.ID)); err != nil {
				b.log().Warn("telegram: send back", "err", clip(oneLine(err.Error()), 200))
				toast(l.Tr("It could not be sent back.", "Vrátit se to nepodařilo."))
				return
			}
			toast(l.Tr("Sent back.", "Vráceno k opravě."))
			b.show(ctx, cl, chat, msg, b.sentBackText(c, l), &Markup{Rows: [][]Button{nextButton(c.run.ID, l)}})
			return
		}
		if action == actBackTo && findings != "" {
			toast("")
			_ = cl.SetMarkup(ctx, chat, msg, &Markup{Rows: [][]Button{
				{{Text: l.Tr("Use its findings", "Použít výhrady recenzenta"), Data: cbData(actUseAI, 1, c.run.ID)}},
				{{Text: l.Tr("Write my own", "Napsat vlastní"), Data: cbData(actOwnWord, 1, c.run.ID)}, {Text: l.Tr("Cancel", "Zrušit"), Data: cbData(actCard, 1, c.run.ID)}}}})
			return
		}
		toast("")
		q := b.say(ctx, cl, chat, fmt.Sprintf(l.Tr(askEN, askCS), safeTitle(r.Cfg.Policy(), c.p.Name, 40), c.entry.ItemID), &Markup{ForceReply: true})
		if q != 0 {
			r.mu.Lock()
			put(&r.asked, q, waiting{ref: c.run.ID, until: b.now().Add(answerFor)}, b.now())
			r.mu.Unlock()
		}
		again("")
	}
}

const (
	askEN = "What should change in %s %s? Reply to this message within 15 minutes."
	askCS = "Co se má změnit v %s %s? Odpověz na tuto zprávu do 15 minut."
)

// isQuestion recognises the bot's own question, also one from before a restart.
func isQuestion(text string) bool {
	return strings.HasPrefix(text, "What should change in ") || strings.HasPrefix(text, "Co se má změnit v ")
}

// answer handles a reply to a "what should change" question; false = the message is something else.
func (b *Bot) answer(ctx context.Context, cl *Client, m *Message, text string) bool {
	if b.Reviews == nil || m.ReplyTo == nil {
		return false
	}
	r, l := b.Reviews, b.msgLang(text)
	r.mu.Lock()
	w, ok := take(r.asked, m.ReplyTo.MessageID)
	r.mu.Unlock()
	say := func(s string) { b.say(ctx, cl, m.Chat.ID, s, nil) }
	if !ok || b.now().After(w.until) {
		if !ok && !isQuestion(m.ReplyTo.Text) {
			return false
		}
		say(l.Tr("That question expired; press Send back again.", "Otázka vypršela; stiskni Vrátit k opravě znovu."))
		return true
	}
	if why, ok := b.mayAct(m.From.ID, l); !ok {
		say(why)
		return true
	}
	if len([]rune(text)) > maxFeedback {
		say(fmt.Sprintf(l.Tr("At most %d characters; press Send back again.", "Nejvýš %d znaků; stiskni Vrátit k opravě znovu."), maxFeedback))
		return true
	}
	c, err := r.load(ctx, w.ref)
	if err != nil {
		say(l.Tr("It is not in review any more.", "Už není v revizi."))
		return true
	}
	if why := r.noWork(c.tags, l); why != "" {
		say(l.Tr("Send it back in the browser: ", "Vrať to v prohlížeči: ") + why)
		return true
	}
	if err := r.SendBack(ctx, c.p.ID, c.entry.ItemID, backlog.StripControl(text), who(m.From.ID)); err != nil {
		b.log().Warn("telegram: send back", "err", clip(oneLine(err.Error()), 200))
		say(l.Tr("It could not be sent back.", "Vrátit se to nepodařilo."))
		return true
	}
	b.audit(fmt.Sprintf("%s sent back from Telegram by %s", c.entry.ItemID, who(m.From.ID)))
	b.say(ctx, cl, m.Chat.ID, b.sentBackText(c, l), &Markup{Rows: [][]Button{nextButton(c.run.ID, l)}})
	return true
}

func (b *Bot) sentBackText(c card, l orchestrator.Lang) string {
	return fmt.Sprintf(l.Tr("Sent back: %s %s. It is in Ready; the dispatcher starts it within its limits.", "Vráceno k opravě: %s %s. Je ve stavu Ready; dispečer ho spustí v rámci limitů."),
		safeTitle(b.Reviews.Cfg.Policy(), c.p.Name, 40), c.entry.ItemID)
}

// retryButton puts the Blocked task of a failed run back to Ready.
func (b *Bot) retryButton(ctx context.Context, cl *Client, cb *Callback, runID string, l orchestrator.Lang) {
	r := b.Reviews
	toast := func(s string) { _ = cl.AnswerCallback(ctx, cb.ID, s) }
	if why, ok := b.mayAct(cb.From.ID, l); !ok {
		toast(why)
		return
	}
	drop := func() {
		_ = cl.SetMarkup(ctx, cb.Message.Chat.ID, cb.Message.MessageID, withoutData(cb.Message.ReplyMarkup, cb.Data))
	}
	p, itemID, why := r.retryable(runID, l)
	if why != "" {
		toast(why)
		drop()
		return
	}
	if err := r.Requeue(ctx, p.ID, itemID); err != nil {
		b.log().Warn("telegram: retry", "err", clip(oneLine(err.Error()), 200))
		toast(l.Tr("It could not be retried; see the Board.", "Zopakovat se to nepodařilo; podívej se na Board."))
		return
	}
	drop()
	toast(l.Tr("Back in Ready.", "Zpět ve stavu Ready."))
	b.audit(fmt.Sprintf("%s retried from a button by %s", itemID, who(cb.From.ID)))
	b.say(ctx, cl, cb.Message.Chat.ID, fmt.Sprintf(l.Tr("%s %s is back in Ready; the dispatcher starts it within its limits.", "%s %s je zpět ve stavu Ready; dispečer ho spustí v rámci limitů."),
		safeTitle(r.Cfg.Policy(), p.Name, 40), itemID), nil)
}

// retryable resolves a failed run to its Blocked task; why says why it cannot be retried from here.
func (r *Reviews) retryable(runID string, l orchestrator.Lang) (p projects.Project, itemID, why string) {
	gone := l.Tr("It is not blocked any more.", "Už není zablokovaný.")
	run, err := dispatch.GetRunByID(r.DB, runID)
	if err != nil {
		return p, "", gone
	}
	if p, err = projects.Get(r.DB, run.ProjectID); err != nil || !r.visible(p) {
		return p, "", gone
	}
	if latest, err := dispatch.GetRun(r.DB, p.ID, run.ItemID); err != nil || latest.ID != run.ID || latest.State != dispatch.StateFailed {
		return p, "", gone
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return p, "", l.Tr("I could not read it just now.", "Teď se to nepodařilo načíst.")
	}
	it := doc.Find(run.ItemID)
	if it == nil || it.Status != backlog.Blocked || it.Kind != backlog.KindTask || !blockedBy(it, run.ID) {
		return p, "", gone
	}
	if w := r.noWork(it.Tags, l); w != "" {
		return p, "", l.Tr("Retry it in the browser: ", "Zopakuj to v prohlížeči: ") + w
	}
	return p, run.ItemID, ""
}

// blockedBy reports whether the task's Blocked note is still the one this run left: a task the owner blocked or
// discarded since keeps his word.
func blockedBy(it *backlog.Item, runID string) bool {
	for _, n := range it.Notes {
		if n.Key == backlog.KeyBlocked {
			return strings.Contains(n.Text, runID)
		}
	}
	return false
}

// mergeProblem says in a fixed sentence why a merge did not happen. The error itself can carry paths, remotes
// and git's own words, so it stays in the log.
func mergeProblem(err error, l orchestrator.Lang) string {
	switch {
	case errors.Is(err, errDailyMerges):
		return fmt.Sprintf(l.Tr("the limit of %d merges a day from Telegram is reached", "denní limit %d sloučení z Telegramu je vyčerpán"), maxTelegramMerges)
	case errors.Is(err, review.ErrMergeConflict):
		return l.Tr("it conflicts with its base branch", "je v konfliktu se svou základní větví")
	case errors.Is(err, reviewqueue.ErrNotApproved), errors.Is(err, review.ErrBranchMoved), errors.Is(err, review.ErrNotInReview):
		return l.Tr("it changed since it was approved", "od schválení se změnil")
	case errors.Is(err, reviewqueue.ErrNeedsLook):
		return l.Tr("it needs your look on the Board", "potřebuje tvůj pohled na Boardu")
	case errors.Is(err, review.ErrMainMoved):
		return l.Tr("the base branch moved meanwhile; try again", "základní větev se mezitím posunula; zkus to znovu")
	}
	return l.Tr("see the Board", "podívej se na Board")
}

var errDailyMerges = fmt.Errorf("the limit of %d merges a day from Telegram is reached: merge on the Board", maxTelegramMerges)

// merge merges the card's run at the commit its button named, by the rules of "Merge all approved". The attempt
// is counted before it starts, so the day's limit holds whatever happens to it.
func (r *Reviews) merge(ctx context.Context, c card, tip, who string, now time.Time) (autopilot.Review, string, error) {
	r.mergeMu.Lock()
	defer r.mergeMu.Unlock()
	if !ReviewsOn(r.DB) {
		return autopilot.Review{}, "", errors.New("reviews from Telegram were turned off")
	}
	rv, ok := autopilot.GetReview(r.DB, c.run.ID)
	if !ok || len(tip) != tipOnButton || !strings.HasPrefix(rv.ApprovedTip, tip) {
		return rv, "", reviewqueue.ErrNotApproved
	}
	var n int
	if err := r.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = ? AND ts >= ?`, eventMerge, autopilot.DayStart(r.DB, r.Cfg, now).Unix()).Scan(&n); err != nil {
		return rv, "", fmt.Errorf("today's merges could not be counted: %w", err)
	}
	if n >= maxTelegramMerges {
		return rv, "", errDailyMerges
	}
	if err := events.Record(r.DB, eventMerge, c.p.ID, fmt.Sprintf("%s merge at %s asked by %s", c.entry.ItemID, tip, who)); err != nil {
		return rv, "", fmt.Errorf("the merge could not be recorded: %w", err)
	}
	warn, err := r.Queue.Merge(ctx, c.p, reviewqueue.MergeItem{ProjectID: c.p.ID, ItemID: c.entry.ItemID, Tip: rv.ApprovedTip}, who, true, func(sha string) {
		// kept with the approval, so the Revert button works as on the autopilot's own merges
		_ = autopilot.SetMergeCommit(r.DB, c.run.ID, sha)
	})
	if err != nil {
		return rv, "", err
	}
	rv, _ = autopilot.GetReview(r.DB, c.run.ID)
	return rv, warn, nil
}

// after counts the runs in review behind run (for "N more" and the Next button).
func (r *Reviews) after(run dispatch.Run) int {
	runs, err := dispatch.ListRuns(r.DB, dispatch.StateReview)
	if err != nil {
		return 0
	}
	n := 0
	for _, x := range runs {
		if d := x.Ended.Compare(run.Ended); d < 0 || d == 0 && x.ID <= run.ID {
			continue
		}
		if p, err := projects.Get(r.DB, x.ProjectID); err == nil && r.visible(p) {
			n++
		}
	}
	return n
}

// filesText lists the changed files with their line counts; no code leaves Baton through Telegram.
func filesText(cfg config.Config, c card, files []review.FileStat, l orchestrator.Lang) string {
	text := fmt.Sprintf(l.Tr("Files changed in %s %s:", "Změněné soubory v %s %s:"), safeTitle(cfg.Policy(), c.p.Name, 40), c.entry.ItemID)
	if len(files) == 0 {
		return text + l.Tr(" none", " žádné")
	}
	for i, f := range files {
		line := fmt.Sprintf("\n%s +%d -%d", safeTitle(cfg.Policy(), f.Path, 70), f.Added, f.Deleted)
		more := fmt.Sprintf(l.Tr("\n+%d more", "\n+%d dalších"), len(files)-i)
		if all := text + line + more; len([]rune(all))+2*strings.Count(all, ".") > cardRunes { // the sender writes a dot as "[.]"
			return text + more
		}
		text += line
	}
	return text
}

// muteUntil is the next 07:00 that is at least an hour away.
func muteUntil(now time.Time) time.Time {
	t := time.Date(now.Year(), now.Month(), now.Day(), muteUntilHour, 0, 0, 0, now.Location())
	if t.Before(now.Add(time.Hour)) {
		t = time.Date(now.Year(), now.Month(), now.Day()+1, muteUntilHour, 0, 0, 0, now.Location())
	}
	return t
}

// summaryButtons are the buttons under the summary of what waits.
func summaryButtons(l orchestrator.Lang) *Markup {
	return &Markup{Rows: [][]Button{{
		{Text: l.Tr("Review one by one", "Projít po jednom"), Data: cbData(actReview, 1, "")},
		{Text: l.Tr("Mute until tomorrow", "Ztišit do zítřka"), Data: cbData(actMute, 1, "")}}}}
}

func hasAction(kb *Markup, action string) bool {
	if kb == nil {
		return false
	}
	for _, row := range kb.Rows {
		for _, btn := range row {
			if a, _, _, ok := parseCB(btn.Data); ok && a == action {
				return true
			}
		}
	}
	return false
}

// withoutData is the keyboard without the one button pressed (withoutButton drops its whole row).
func withoutData(kb *Markup, data string) *Markup {
	if kb == nil {
		return nil
	}
	out := &Markup{}
	for _, row := range kb.Rows {
		var keep []Button
		for _, btn := range row {
			if btn.Data != data {
				keep = append(keep, btn)
			}
		}
		if len(keep) > 0 {
			out.Rows = append(out.Rows, keep)
		}
	}
	if len(out.Rows) == 0 {
		return nil
	}
	return out
}

// MarshalJSON writes the keyboard, or the reply prompt of a question.
func (m Markup) MarshalJSON() ([]byte, error) {
	if m.ForceReply {
		return []byte(`{"force_reply":true,"selective":true}`), nil
	}
	rows := m.Rows
	if rows == nil {
		rows = [][]Button{}
	}
	return json.Marshal(map[string]any{"inline_keyboard": rows})
}
