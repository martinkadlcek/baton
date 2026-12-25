// Package settings stores small runtime switches and cursors (dispatch pause,
// spool offsets, notification toggle) in the state database's settings table.
package settings

import (
	"fmt"
	"strconv"

	"baton/internal/state"
)

// Keys used across baton.
const (
	KeyDispatchPaused = "dispatch_paused"
	// KeyDispatchPauseNote is why the dispatcher was paused by Baton itself (a new install waiting for
	// the owner to check the budgets). It shows beside "paused" and is removed by every resume.
	KeyDispatchPauseNote = "dispatch_pause_note"
	KeyHookSpoolOffset   = "hook_spool_offset"
	KeyNotify            = "notify"
	// KeyTelegramAutostart is the switch "Tasks from Telegram may start on their own" (default off):
	// The owner's authority to run work, given in advance from a passkey session in the browser.
	KeyTelegramAutostart = "telegram_autostart"
	// KeyTelegramReviews is the switch "Reviews from Telegram" (default off): the owner's authority to merge
	// approved results and send work back from Telegram, given from a passkey session. Any stop clears it.
	KeyTelegramReviews = "telegram_reviews"
	// KeyTelegramPaused marks a dispatcher pause that Telegram's /pause set: /resume clears a pause
	// only when this is set, so a pause the owner set in the browser or the CLI stays his.
	KeyTelegramPaused = "telegram_paused"
	// KeyAutopilotOff is set by "Stop all" (browser) and /stop (Telegram): nothing automatic starts or
	// lands while it is set (Telegram /run, auto-merge, routines and the dispatcher's own start of
	// tasks); only the owner's own Run in the browser works. Clearing it needs a passkey session.
	KeyAutopilotOff = "autopilot_off"
	// KeyDrain is set by `baton drain on` (deploy.sh): no new run starts, whoever asks (the dispatcher,
	// routines, the autopilot, Telegram /run and the owner's Run); runs already going finish.
	KeyDrain = "drain"
	// KeyAutopilotReviewAll (default on): the autopilot's tool-less AI review also judges the In review
	// runs of projects without auto-merge; it only reviews there, the owner merges (T-73).
	KeyAutopilotReviewAll = "autopilot_review_all"
	// KeyTelegramCreate is the switch "Telegram may create projects" (default off): the owner's
	// authority to make new projects from the Telegram card, given in advance from a passkey session.
	KeyTelegramCreate = "telegram_create"
	// KeyTelegramCreateCap is how many projects may be created from Telegram per day (default 3).
	KeyTelegramCreateCap = "telegram_create_cap"
	// Heartbeats `baton health` reads (unix seconds; the serve process writes them): the last
	// dispatcher tick, the last fully successful Forgejo sync round, and how many rounds in a
	// row have failed since.
	KeyDispatchTick = "dispatch_tick_at"
	KeyForgejoOK    = "forgejo_sync_ok_at"
	KeyForgejoFails = "forgejo_sync_fails"
	// KeyCodexTailPrefix is followed by the rollout file path.
	KeyCodexTailPrefix = "codex_tail:"
)

// Get returns the value for key, or def when it is missing or unreadable.
func Get(db *state.DB, key, def string) string {
	var v string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v); err != nil {
		return def // sql.ErrNoRows or an unreadable DB: callers fall back to the default
	}
	return v
}

// Set stores value under key, replacing any previous value.
func Set(db *state.DB, key, value string) error {
	if _, err := db.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
		return fmt.Errorf("settings %s: %w", key, err)
	}
	return nil
}

// Bool returns key parsed with strconv.ParseBool, or def when it is missing
// or not a boolean.
func Bool(db *state.DB, key string, def bool) bool {
	v := Get(db, key, "")
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

// Delete removes key (no error when it is absent).
func Delete(db *state.DB, key string) error {
	if _, err := db.Exec(`DELETE FROM settings WHERE key = ?`, key); err != nil {
		return fmt.Errorf("settings %s: %w", key, err)
	}
	return nil
}

// PauseDispatchWithNote pauses the dispatcher and records why, for a pause Baton sets itself.
func PauseDispatchWithNote(db *state.DB, note string) error {
	if err := Set(db, KeyDispatchPauseNote, note); err != nil {
		return err
	}
	return Set(db, KeyDispatchPaused, "true")
}

// SetDispatchPaused pauses or resumes the dispatcher by hand (the UI, the CLI, the server's
// command). A resume also removes the pause note: it explained the pause that is now over.
func SetDispatchPaused(db *state.DB, paused bool) error {
	if err := Set(db, KeyDispatchPaused, fmt.Sprint(paused)); err != nil {
		return err
	}
	if !paused {
		return Delete(db, KeyDispatchPauseNote)
	}
	return nil
}
