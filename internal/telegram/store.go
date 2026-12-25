package telegram

import (
	"fmt"
	"strconv"
	"time"

	"baton/internal/events"
	"baton/internal/settings"
	"baton/internal/state"
)

// Settings keys.
const (
	keyOffset      = "telegram_offset"
	keyIgnored     = "telegram_ignored"
	keyIgnoredLast = "telegram_ignored_last"
	keyState       = "telegram_state"
	keyStateAt     = "telegram_state_at"
	keyInformPref  = "telegram_inform_" // + kind
	keyCursor      = "telegram_inform_cursor"
	keyAckCursor   = "telegram_inform_ack_cursor"
	keyAckID       = "telegram_inform_ack_id"
	keyQuietUntil  = "telegram_quiet_until"
	// keyQuietMissed counts what a quiet held back (JSON quietMissed), summed up when it ends.
	keyQuietMissed = "telegram_quiet_missed"
	// keyBatch holds the finished runs and lessons that wait for one summary (JSON batch).
	keyBatch      = "telegram_batch"
	keyMergeQueue = "telegram_merge_pending"
	// keyMergeQueueUnreadable keeps a stored merge queue that could not be read, before a new one replaces it.
	keyMergeQueueUnreadable = keyMergeQueue + "_unreadable"
)

// Inform kinds, each with its own switch on the Telegram card.
const (
	KindReview   = "review"
	KindBlocked  = "blocked"
	KindDecision = "decision"
	KindCommand  = "command"
	// KindCommandDone is a Mac command that worked (T-66): off by default, since the owner queued it
	// himself and sees the result where he did.
	KindCommandDone = "command_done"
)

// Kinds lists the inform kinds in display order.
var Kinds = []string{KindReview, KindBlocked, KindDecision, KindCommand, KindCommandDone}

// KindLabels are the words the card shows.
var KindLabels = map[string]string{
	KindReview:      "Runs ready for review, as one summary (not when auto-merge decides)",
	KindBlocked:     "A run is blocked or failed",
	KindDecision:    "A new decision waits for you",
	KindCommand:     "A Mac command failed or was refused",
	KindCommandDone: "A Mac command worked",
}

// kindOff are the kinds that are off until the owner turns them on.
var kindOff = map[string]bool{KindCommandDone: true}

// KindOn reports whether the kind's switch is on (default on, except the kinds in kindOff).
func KindOn(db *state.DB, kind string) bool {
	return settings.Bool(db, keyInformPref+kind, !kindOff[kind])
}

// SetKind turns a kind's switch on or off.
func SetKind(db *state.DB, kind string, on bool) error { return SetKindBy(db, kind, on, "") }

// SetKindBy is SetKind with who changed it in the audit entry ("" = not known).
func SetKindBy(db *state.DB, kind string, on bool, who string) error {
	known := false
	for _, k := range Kinds {
		known = known || k == kind
	}
	if !known {
		return fmt.Errorf("telegram: unknown notification kind %q", kind)
	}
	if err := settings.Set(db, keyInformPref+kind, strconv.FormatBool(on)); err != nil {
		return err
	}
	by := ""
	if who != "" {
		by = " by " + who
	}
	_ = events.Record(db, "telegram", "", fmt.Sprintf("notification %q turned %s%s", kind, map[bool]string{true: "on", false: "off"}[on], by))
	return nil
}

// AutostartOn reports whether tasks filed from Telegram may start on their own (default off).
func AutostartOn(db *state.DB) bool { return settings.Bool(db, settings.KeyTelegramAutostart, false) }

// SetAutostart turns the switch on or off and records who did it. The caller has checked that the
// browser session is signed in with a passkey and sends the alert.
func SetAutostart(db *state.DB, on bool, who string) error {
	if err := settings.Set(db, settings.KeyTelegramAutostart, strconv.FormatBool(on)); err != nil {
		return err
	}
	word := map[bool]string{true: "on", false: "off"}[on]
	_ = events.Record(db, "telegram", "", fmt.Sprintf("autostart for tasks from Telegram turned %s by %s", word, who))
	return nil
}

// Pause is /pause: the dispatcher starts nothing new (and routine firings and the autopilot wait)
// until a resume. It returns false when the dispatcher was paused already: that pause is not
// Telegram's to undo, so the marker is not set. Pausing removes authority, so it needs no passkey.
func Pause(db *state.DB, who string) (changed bool, err error) {
	if settings.Bool(db, settings.KeyDispatchPaused, false) {
		return false, nil
	}
	if err := settings.Set(db, settings.KeyDispatchPaused, "true"); err != nil {
		return false, err
	}
	if err := settings.Set(db, settings.KeyTelegramPaused, "true"); err != nil {
		return false, err
	}
	_ = events.Record(db, "telegram", "", "dispatcher paused by "+who+" with /pause")
	return true, nil
}

// ErrNotTelegramPause: /resume found a pause that Telegram did not set (or none).
var ErrNotTelegramPause = fmt.Errorf("telegram: the dispatcher is not paused by Telegram")

// Resume is /resume: it undoes only a pause that /pause set. A pause set in the browser or the
// CLI stays until the owner clears it there.
func Resume(db *state.DB, who string) error {
	if !settings.Bool(db, settings.KeyDispatchPaused, false) || !settings.Bool(db, settings.KeyTelegramPaused, false) {
		return ErrNotTelegramPause
	}
	if err := settings.Set(db, settings.KeyDispatchPaused, "false"); err != nil {
		return err
	}
	if err := settings.Set(db, settings.KeyTelegramPaused, "false"); err != nil {
		return err
	}
	_ = events.Record(db, "telegram", "", "dispatcher resumed by "+who+" with /resume")
	return nil
}

func getInt(db *state.DB, key string) int64 {
	n, _ := strconv.ParseInt(settings.Get(db, key, "0"), 10, 64)
	return n
}

// bump adds one to a counter in one statement, so concurrent increments are not lost.
func bump(db *state.DB, key string) error {
	_, err := db.Exec(`INSERT INTO settings (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1`, key)
	if err != nil {
		return fmt.Errorf("telegram: counter %s: %w", key, err)
	}
	return nil
}

// Panel is what the Telegram card shows.
type Panel struct {
	// State is "listening", or why not ("waiting: ..."); StateAt when it was last set (RFC 3339).
	State   string `json:"state"`
	StateAt string `json:"state_at,omitempty"`
	// Ignored counts the updates from other chats or users, never answered; IgnoredLast is the latest.
	Ignored     int64           `json:"ignored"`
	IgnoredLast string          `json:"ignored_last,omitempty"`
	Switches    map[string]bool `json:"switches"`
	// Autostart is the switch "Tasks from Telegram may start on their own" (default off).
	Autostart bool `json:"autostart"`
	// Reviews is the switch "Reviews from Telegram" (default off).
	Reviews bool              `json:"reviews"`
	Labels  map[string]string `json:"labels"`
	Kinds   []string          `json:"kinds"`
	// QuietUntil is when the mute set with /quiet or the card ends (RFC 3339; empty = not muted).
	QuietUntil string `json:"quiet_until,omitempty"`
}

// PanelOf reads the card's data.
func PanelOf(db *state.DB) Panel {
	p := Panel{State: settings.Get(db, keyState, "not running"), Switches: map[string]bool{}, Kinds: Kinds, Labels: KindLabels,
		Ignored: getInt(db, keyIgnored), Autostart: AutostartOn(db), Reviews: ReviewsOn(db)}
	if at := getInt(db, keyStateAt); at > 0 {
		p.StateAt = time.Unix(at, 0).UTC().Format(time.RFC3339)
	}
	if at := getInt(db, keyIgnoredLast); at > 0 {
		p.IgnoredLast = time.Unix(at, 0).UTC().Format(time.RFC3339)
	}
	for _, k := range Kinds {
		p.Switches[k] = KindOn(db, k)
	}
	if u := QuietUntil(db); Quieted(db, time.Now()) {
		p.QuietUntil = u.UTC().Format(time.RFC3339)
	}
	return p
}

func setState(db *state.DB, now time.Time, st string) {
	if settings.Get(db, keyState, "") == st && now.Unix()-getInt(db, keyStateAt) < 300 {
		return
	}
	_ = settings.Set(db, keyState, st)
	_ = settings.Set(db, keyStateAt, strconv.FormatInt(now.Unix(), 10))
}
