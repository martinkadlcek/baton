package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"baton/internal/events"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/restrict"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/state"
)

// Informer tells the owner on Telegram when something needs him: a run ready for review, a run blocked
// or failed, a new decision, a Mac command that failed (or, when its switch is on, worked). Routine
// and reviewer runs are never announced, and while the chat is muted (/quiet) only decisions are;
// what the quiet held back is counted and summed up in one line when it ends. It reads the events table (every place
// that records a run or an item already writes there) and the acknowledged satellite commands, so
// no other package calls it. What can wait (runs ready for review, proposed lessons) is one summary, see batch.go. Lines of a burst are coalesced into one message and at most MaxPerHour
// messages go out per hour; what cannot go out stays queued (bounded) and is sent when a slot frees.
type Informer struct {
	DB *state.DB
	// Send delivers one message (the Telegram notifier, already limited to 500 characters).
	Send func(title, body string) error
	// Announce sends a message with buttons to the owner's chat; nil, or an error, falls back to Send.
	Announce func(text string, m *Markup) error
	// Lang is the language of the buttons (nil = English).
	Lang func() orchestrator.Lang
	// Enabled is the master switch (the notify setting).
	Enabled func() bool
	Log     *slog.Logger
	// Every is the scan interval (0 = 5 s); Coalesce how long the first line of a burst waits for
	// company (0 = 15 s); MaxPerHour 0 = 20.
	Every, Coalesce time.Duration
	MaxPerHour      int
	// Quiet reports a project whose finished runs are announced by someone else (the autopilot, while it
	// can act on the project: auto-merge on, agents allowed, nothing paused or stopped): no "ready for
	// review" line goes out for it. nil = none.
	Quiet func(projectID string) bool
	// Link is the Board, ending the line that sums up what a quiet held back.
	Link string
	// Pol says which projects and text stay out of what is sent (config.Config.Policy).
	Pol restrict.Policy

	mu       sync.Mutex
	primed   bool
	cursor   int64
	ackAt    int64
	ackID    string // with ackAt: the last acknowledged command reported
	pending  []line
	first    time.Time
	sent     []time.Time
	dropped  int
	retryAt  time.Time
	lastFail string
	batch    batch // what waits for the summary, see batch.go
}

const (
	maxPending  = 25
	maxLineLen  = 110
	informLimit = 440
)

func (i *Informer) every() time.Duration {
	if i.Every > 0 {
		return i.Every
	}
	return 5 * time.Second
}

func (i *Informer) coalesce() time.Duration {
	if i.Coalesce > 0 {
		return i.Coalesce
	}
	return 15 * time.Second
}

func (i *Informer) maxPerHour() int {
	if i.MaxPerHour > 0 {
		return i.MaxPerHour
	}
	return 20
}

func (i *Informer) log() *slog.Logger {
	if i.Log != nil {
		return i.Log
	}
	return slog.Default()
}

// Run scans until ctx ends.
func (i *Informer) Run(ctx context.Context) {
	t := time.NewTicker(i.every())
	defer t.Stop()
	for {
		i.Tick(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick scans for new events and flushes what is due.
func (i *Informer) Tick(now time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.primed {
		i.prime(now)
	}
	i.scanEvents(now)
	i.scanCommands(now)
	i.quietEnded(now)
	i.flush(now) // what is urgent goes first
	i.batchDue(now, Quieted(i.DB, now))
}

// prime starts after the last event seen (stored across restarts), so nothing from before is replayed.
func (i *Informer) prime(now time.Time) {
	i.primed = true
	i.batch = i.loadBatch()
	if v := settings.Get(i.DB, keyCursor, ""); v != "" {
		i.cursor = getInt(i.DB, keyCursor)
	} else if max, err := events.MaxID(i.DB); err == nil {
		i.cursor = max
	}
	if getInt(i.DB, keyAckCursor) > 0 {
		i.ackAt = getInt(i.DB, keyAckCursor)
		i.ackID = settings.Get(i.DB, keyAckID, "")
	} else {
		i.ackAt = now.Unix()
	}
}

func (i *Informer) on(kind string) bool {
	if i.Enabled != nil && !i.Enabled() {
		return false
	}
	return KindOn(i.DB, kind)
}

// line is one update that waits to be sent; retry, when set, is the failed run a Retry button names.
type line struct{ text, retry, label string }

func (i *Informer) lang() orchestrator.Lang {
	if i.Lang != nil {
		return i.Lang()
	}
	return orchestrator.LangEN
}

func (i *Informer) enqueue(now time.Time, text string) { i.enqueueLine(now, line{text: text}) }

func (i *Informer) enqueueLine(now time.Time, l line) {
	if len(i.pending) == 0 {
		i.first = now
	}
	if len(i.pending) >= maxPending {
		i.pending = i.pending[1:]
		i.dropped++
	}
	l.text = clip(oneLine(l.text), maxLineLen)
	i.pending = append(i.pending, l)
}

var (
	runSuffixRE  = regexp.MustCompile(`\s*\((?:\$[0-9.]+, )?run [^)]*\)\s*$`)
	decisionIDRE = regexp.MustCompile(`^D-\d+ `)
	runIDRE      = regexp.MustCompile(`\brun (r-[0-9]+-[0-9a-f]+)`)
	itemTokenRE  = regexp.MustCompile(`^[DT]-\d+`)
)

func (i *Informer) scanEvents(now time.Time) {
	evs, err := events.After(i.DB, i.cursor, 200)
	if err != nil {
		i.log().Warn("telegram: events", "err", err)
		return
	}
	muted := Quieted(i.DB, now)
	var missed quietMissed
	var reviews []string // project ids
	lessons := 0
	for _, e := range evs {
		i.cursor = e.ID
		switch {
		case (e.Kind == "run_review" || e.Kind == "run_failed") && routineRun(e.Text):
			// A routine or reviewer run (R- items): the digest and the routine's own message cover it.
		case e.Kind == "run_review" && i.on(KindReview) && (i.Quiet == nil || !i.Quiet(e.ProjectID)):
			if muted {
				missed.Review++
				break
			}
			reviews = append(reviews, e.ProjectID)
		case e.Kind == "run_failed" && i.on(KindBlocked):
			if muted {
				missed.Failed++
				break
			}
			retry, label := i.retryRef(e)
			i.enqueueLine(now, line{text: "Run blocked or failed: " + i.describe(e), retry: retry, label: label})
		case e.Kind == "item_added" && lessonDecisionRE.MatchString(e.Text):
			if i.on(KindDecision) {
				lessons++
			}
		case e.Kind == "item_added" && decisionIDRE.MatchString(e.Text) && i.on(KindDecision):
			i.enqueue(now, "Decision waits for you: "+i.describe(e))
		}
	}
	i.addMissed(missed)
	i.addBatch(now, reviews, lessons)
	if len(evs) > 0 {
		_ = settings.Set(i.DB, keyCursor, strconv.FormatInt(i.cursor, 10))
	}
}

// retryRef is the run a Retry button may name for a failure: only with reviews from Telegram on, and never for a
// project Telegram does not name. The press checks everything again.
func (i *Informer) retryRef(e events.Event) (run, label string) {
	m := runIDRE.FindStringSubmatch(e.Text)
	if m == nil || !ReviewsOn(i.DB) {
		return "", ""
	}
	p, err := projects.Get(i.DB, e.ProjectID)
	if err != nil || i.Pol.Hidden(p.Profile, p.Name) {
		return "", ""
	}
	return m[1], clip(oneLine(p.Name), 20) + " " + itemTokenRE.FindString(e.Text)
}

// routineRun reports an event of a routine run or an autopilot reviewer run (item ids "R-...").
func routineRun(text string) bool { return strings.HasPrefix(strings.TrimSpace(text), "R-") }

// describe is "<project> <what>" for an event. A work project is named only by its item id: what
// is written here goes through a third party.
func (i *Informer) describe(e events.Event) string {
	name := e.ProjectID
	work := false
	if p, err := projects.Get(i.DB, e.ProjectID); err == nil {
		name, work = p.Name, i.Pol.IsWork(p.Profile)
	}
	text := runSuffixRE.ReplaceAllString(e.Text, "")
	if work {
		return "a work project " + itemTokenRE.FindString(text)
	}
	return name + " " + safeTitle(i.Pol, text, 80)
}

// scanCommands reports satellite commands that were acknowledged since the last scan. Only the kind
// and a short outcome go out, never the payload; for a project that is not known to be private (a
// work project, or one the Mac has not reported) only "done", "refused" or "error" goes out,
// because a result can carry titles, answers and branch names.
func (i *Informer) scanCommands(now time.Time) {
	rows, err := i.DB.Query(`SELECT id, device, project_key, kind, COALESCE(result, ''), acked FROM sat_commands
		WHERE COALESCE(acked, 0) > 0 AND (acked > ? OR (acked = ? AND id > ?)) ORDER BY acked, id LIMIT 200`,
		i.ackAt, i.ackAt, i.ackID)
	if err != nil {
		i.log().Warn("telegram: commands", "err", err)
		return
	}
	type ack struct {
		id, device, key, kind, result string
		at                            int64
	}
	var got []ack
	for rows.Next() {
		var a ack
		if rows.Scan(&a.id, &a.device, &a.key, &a.kind, &a.result, &a.at) == nil {
			got = append(got, a)
		}
	}
	_ = rows.Close()
	muted := Quieted(i.DB, now)
	for _, a := range got {
		i.ackAt, i.ackID = a.at, a.id
		kind := KindCommand // failed or refused
		if commandOutcome(a.result) == "done" {
			kind = KindCommandDone // the owner queued it and sees it where they did: off by default
		}
		switch {
		case !i.on(kind):
		case muted:
			i.addMissed(quietMissed{Command: 1})
		default:
			i.enqueue(now, i.commandLine(a.device, a.key, a.kind, a.result))
		}
	}
	if len(got) > 0 {
		_ = settings.Set(i.DB, keyAckCursor, strconv.FormatInt(i.ackAt, 10))
		_ = settings.Set(i.DB, keyAckID, i.ackID)
	}
}

// commandLine is the one line announcing an acknowledged command. A work project, a project the
// Mac has not reported and a device-wide command get the outcome only; a private project also gets
// a short result, except an error, whose text (paths, remotes) stays in the browser.
func (i *Informer) commandLine(device, key, kind, result string) string {
	outcome := commandOutcome(result)
	k := safeTitle(i.Pol, kind, 20)
	switch i.projectProfile(device, key) {
	case profileWork:
		return fmt.Sprintf("Mac command %s for a work project: %s", k, outcome)
	case profileUnknown:
		return fmt.Sprintf("Mac command %s: %s", k, outcome)
	}
	switch {
	case outcome == "error":
		return fmt.Sprintf("Mac command %s: error (details in the browser)", k)
	case strings.HasPrefix(result, satellite.ResultPreview): // a long report: it is in the browser
		return fmt.Sprintf("Mac command %s: preview ready", k)
	case strings.HasPrefix(result, satellite.ResultMoved):
		return fmt.Sprintf("Mac command %s: moved", k)
	}
	res := clip(oneLine(result), 60)
	if res == "" {
		res = "done"
	}
	return fmt.Sprintf("Mac command %s: %s", k, safeTitle(i.Pol, res, 60))
}

// commandOutcome reduces a command result to done, refused or error by its prefix.
func commandOutcome(result string) string {
	r := strings.ToLower(strings.TrimSpace(result))
	switch {
	case strings.HasPrefix(r, "error"):
		return "error"
	case strings.HasPrefix(r, "refused"), strings.HasPrefix(r, "expired"):
		return "refused"
	}
	return "done"
}

// What the informer knows about a command's project.
const (
	profileUnknown = iota // device-wide command, unreported project or unreadable report
	profileWork
	profilePrivate
)

// projectProfile classifies the command's project by the Mac's project report.
func (i *Informer) projectProfile(device, key string) int {
	local := strings.TrimPrefix(key, device+"/")
	if device == "" || local == "" || local == key {
		return profileUnknown
	}
	var payload string
	if err := i.DB.QueryRow(`SELECT payload FROM sat_state WHERE device = ? AND kind = ? AND key = ?`,
		device, satellite.KindProject, local).Scan(&payload); err != nil {
		return profileUnknown
	}
	var p satellite.ProjectPayload
	if json.Unmarshal([]byte(payload), &p) != nil || p.Profile == "" {
		return profileUnknown
	}
	if p.Work || i.Pol.IsWork(p.Profile) { // the Mac's own policy counts too
		return profileWork
	}
	return profilePrivate
}

// flush sends the pending lines as one message once the burst has settled, within the hourly limit.
func (i *Informer) flush(now time.Time) {
	if len(i.pending) == 0 || now.Sub(i.first) < i.coalesce() {
		return
	}
	body, used := i.compose()
	if !i.deliver(now, body, i.failureButtons(i.pending[:used])) {
		return // the lines wait
	}
	i.pending = i.pending[used:]
	i.dropped = 0
	if len(i.pending) > 0 {
		i.first = now
	}
}

// deliver sends one message, unless the last failure is too fresh or the hour's messages are used up.
func (i *Informer) deliver(now time.Time, body string, m *Markup) bool {
	if now.Before(i.retryAt) {
		return false
	}
	cut := now.Add(-time.Hour)
	for len(i.sent) > 0 && i.sent[0].Before(cut) {
		i.sent = i.sent[1:]
	}
	if len(i.sent) >= i.maxPerHour() {
		return false
	}
	send := func() error { return i.Send("Baton", body) }
	if m != nil && i.Announce != nil {
		if err := i.Announce(body, m); !errors.Is(err, ErrNotDelivered) {
			send = func() error { return err } // sent, or perhaps sent: never at once a second time
		} else {
			i.log().Warn("telegram: message with buttons not sent, sending it plain", "err", clip(oneLine(err.Error()), 200))
		}
	}
	if err := send(); err != nil {
		msg := clip(oneLine(err.Error()), 200)
		if msg != i.lastFail {
			i.lastFail = msg
			i.log().Warn("telegram: inform failed", "err", msg)
		}
		i.retryAt = now.Add(time.Minute)
		return false
	}
	i.lastFail = ""
	i.sent = append(i.sent, now)
	return true
}

// maxRetryButtons is how many Retry buttons one message carries.
const maxRetryButtons = 5

// failureButtons are Retry per failure and Open; nil when no line is a failure that can be retried.
func (i *Informer) failureButtons(lines []line) *Markup {
	l := i.lang()
	var rows [][]Button
	for _, x := range lines {
		if x.retry != "" && len(rows) < maxRetryButtons {
			rows = append(rows, []Button{{Text: l.Tr("Retry ", "Zopakovat ") + x.label, Data: cbData(actRetry, 1, x.retry)}})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	if i.Link != "" {
		rows = append(rows, []Button{{Text: l.Tr("Open", "Otevřít"), URL: i.Link}})
	}
	return &Markup{Rows: rows}
}

// compose writes as many pending lines as fit and returns how many it used.
func (i *Informer) compose() (string, int) {
	var b strings.Builder
	used := 0
	for _, l := range i.pending {
		add := l.text
		if b.Len() > 0 {
			add = "\n" + l.text
		}
		if b.Len()+len([]rune(add)) > informLimit-40 && used > 0 {
			break
		}
		b.WriteString(add)
		used++
	}
	if rest := len(i.pending) - used; rest > 0 {
		fmt.Fprintf(&b, "\n+%d more (the next message has them)", rest)
	}
	if i.dropped > 0 {
		fmt.Fprintf(&b, "\n(%d older updates were not sent)", i.dropped)
	}
	return b.String(), used
}

// quietMissed counts the lines a quiet held back, by kind (stored, so a restart keeps them).
type quietMissed struct {
	Review  int `json:"review,omitempty"`
	Failed  int `json:"failed,omitempty"`
	Command int `json:"command,omitempty"`
}

func (m quietMissed) total() int { return m.Review + m.Failed + m.Command }

func (i *Informer) loadMissed() quietMissed {
	var m quietMissed
	if v := settings.Get(i.DB, keyQuietMissed, ""); v != "" {
		_ = json.Unmarshal([]byte(v), &m) // unreadable: count from zero
	}
	return m
}

func (i *Informer) addMissed(add quietMissed) {
	if add.total() == 0 {
		return
	}
	m := i.loadMissed()
	m.Review += add.Review
	m.Failed += add.Failed
	m.Command += add.Command
	b, _ := json.Marshal(m)
	if err := settings.Set(i.DB, keyQuietMissed, string(b)); err != nil {
		i.log().Warn("telegram: quiet count", "err", err)
	}
}

// quietEnded queues the one line that sums up what a quiet held back, once it is over.
func (i *Informer) quietEnded(now time.Time) {
	if Quieted(i.DB, now) {
		return
	}
	m := i.loadMissed()
	if m.total() == 0 {
		return
	}
	var parts []string
	for _, p := range []struct {
		n    int
		what string
	}{{m.Review, "ready for review"}, {m.Failed, "failed or blocked"}, {m.Command, "Mac command(s) failed"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
		}
	}
	sum := fmt.Sprintf("%d updates while quiet (%s): see the board", m.total(), strings.Join(parts, ", "))
	if i.Link != "" {
		sum += " " + i.Link
	}
	if err := settings.Set(i.DB, keyQuietMissed, ""); err != nil {
		i.log().Warn("telegram: quiet count", "err", err)
		return // counted again next time rather than sent twice
	}
	i.pending = append(i.pending, line{text: sum}) // not clipped like the other lines: it carries the link
	if len(i.pending) == 1 {
		i.first = now
	}
}
