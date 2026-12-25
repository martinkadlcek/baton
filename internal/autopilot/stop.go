package autopilot

import (
	"errors"
	"fmt"
	"strings"

	"baton/internal/events"
	"baton/internal/plugins"
	"baton/internal/settings"
	"baton/internal/state"
)

// The kill switch. "Stop all" in the browser and /stop in Telegram set autopilot_off and pause the
// dispatcher (the caller also cancels the running runs, Dispatcher.StopAll). While autopilot_off is
// set nothing automatic starts or lands: Telegram's /run, auto-merge, routines and the dispatcher's
// own start of tasks all refuse; only the owner's Run in the browser works. Stopping removes authority,
// so it needs no passkey; resuming the autopilot gives authority back and needs a passkey session.

// Off reports whether the kill switch is set.
func Off(db *state.DB) bool {
	return settings.Bool(db, settings.KeyAutopilotOff, false)
}

// Stop sets the kill switch and pauses the dispatcher. byTelegram marks a pause that Telegram's
// /resume may undo (when the dispatcher was not paused already: a pause of the owner's stays his).
func Stop(db *state.DB, who string, byTelegram bool) error {
	var errs []error
	set := func(key, value string) bool {
		err := settings.Set(db, key, value)
		errs = append(errs, err)
		return err == nil
	}
	// every switch is tried, whatever happens to the others
	done := []string{}
	if set(settings.KeyAutopilotOff, "true") {
		done = append(done, "autopilot off")
	}
	paused := settings.Bool(db, settings.KeyDispatchPaused, false)
	if paused || set(settings.KeyDispatchPaused, "true") {
		done = append(done, "dispatcher paused")
	}
	switch {
	case !byTelegram:
		// a Stop all from the browser makes the pause the owner's own, whoever paused before: Telegram's
		// /resume must not lift it
		set(settings.KeyTelegramPaused, "false")
	case !paused:
		set(settings.KeyTelegramPaused, "true")
	}
	if set(settings.KeyTelegramReviews, "false") {
		done = append(done, "reviews from Telegram off")
	}
	// Plugins stay off after a resume: the owner turns each one on again (their approval is kept).
	if n, err := (&plugins.Store{DB: db}).StopAll(who); err != nil {
		errs = append(errs, err)
	} else if n > 0 {
		done = append(done, fmt.Sprintf("%d plugin(s) off", n))
	}
	_ = events.Record(db, "autopilot", "", fmt.Sprintf("STOP ALL by %s: %s; running runs are cancelled", who, strings.Join(done, ", ")))
	return errors.Join(errs...)
}

// Resume clears the kill switch and the dispatcher pause (passkey session; the caller checks).
func Resume(db *state.DB, who string) error {
	if err := settings.Set(db, settings.KeyAutopilotOff, "false"); err != nil {
		return err
	}
	if err := settings.SetDispatchPaused(db, false); err != nil {
		return err
	}
	_ = settings.Set(db, settings.KeyTelegramPaused, "false")
	_ = events.Record(db, "autopilot", "", fmt.Sprintf("autopilot resumed by %s (kill switch cleared, dispatcher resumed)", who))
	return nil
}
