package web

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"baton/internal/telegram"
)

// registerTelegram adds the Telegram card's data (server role): which notifications are on, whether
// Baton listens, and how many updates from other chats or users it ignored. Both routes need
// The owner's browser identity, like Ask: a device token cannot read or change them.
//
//	GET /api/telegram         the panel
//	PUT /api/telegram/notify  {kind, on} turns one notification kind on or off
//	PUT /api/telegram/quiet   {hours} mutes all but urgent notifications for 1-72 hours, {off: true}
//	                          ends it (only reduces what Baton sends: his identity, no passkey; audited)
//	PUT /api/telegram/autostart {on} turns "Tasks from Telegram may start on their own" on or off
//	                          (a session signed in with a passkey; audited; an alert on Telegram)
//	PUT /api/telegram/reviews {on} turns "Reviews from Telegram" on (a passkey check from the last 5 minutes
//	                          and a recorded Telegram user) or off (his identity); audited; an alert
func (s *Server) registerTelegram(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/telegram", s.telegramGet)
	mux.HandleFunc("PUT /api/telegram/notify", s.telegramNotify)
	mux.HandleFunc("PUT /api/telegram/quiet", s.telegramQuiet)
	mux.HandleFunc("PUT /api/telegram/autostart", s.telegramAutostart)
	mux.HandleFunc("PUT /api/telegram/reviews", s.telegramReviews)
}

func (s *Server) telegramWho(w http.ResponseWriter, r *http.Request) (string, bool) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return "", false
	}
	return who, true
}

func (s *Server) telegramGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.telegramWho(w, r); !ok {
		return
	}
	writeJSON(w, telegram.PanelOf(s.DB))
}

func (s *Server) telegramNotify(w http.ResponseWriter, r *http.Request) {
	who, ok := s.telegramWho(w, r)
	if !ok {
		return
	}
	var req struct {
		Kind string `json:"kind"`
		On   *bool  `json:"on"`
	}
	if err := readJSON(r, &req); err != nil || req.On == nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"kind": "...", "on": true|false}`))
		return
	}
	if err := telegram.SetKindBy(s.DB, req.Kind, *req.On, who); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, telegram.PanelOf(s.DB))
}

// telegramQuiet is PUT /api/telegram/quiet {"hours": 1-72} or {"off": true}: the browser's /quiet.
func (s *Server) telegramQuiet(w http.ResponseWriter, r *http.Request) {
	who, ok := s.telegramWho(w, r)
	if !ok {
		return
	}
	var req struct {
		Hours int  `json:"hours"`
		Off   bool `json:"off"`
	}
	if err := readJSON(r, &req); err != nil || (!req.Off && (req.Hours < 1 || req.Hours > telegram.MaxQuietHours)) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf(`body must be {"hours": 1-%d} or {"off": true}`, telegram.MaxQuietHours))
		return
	}
	var err error
	if req.Off {
		_, err = telegram.EndQuiet(s.DB, who)
	} else {
		err = telegram.SetQuiet(s.DB, s.now().Add(time.Duration(req.Hours)*time.Hour).Truncate(time.Second), who)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, telegram.PanelOf(s.DB))
}

// telegramAutostart is PUT /api/telegram/autostart {"on": true|false}. The switch is the owner's
// authority to run work, given in advance: with it on, a task filed from Telegram into a server
// project whose agents are allowed is not held and the dispatcher starts it. Turning it ON
// therefore needs a session signed in with a passkey (never TOTP or a recovery code), like allowing
// agents; turning it OFF takes authority away and needs only his browser identity, like Hold. Either
// way it is recorded as an event and announced on Telegram.
func (s *Server) telegramAutostart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	if err := readJSON(r, &req); err != nil || req.On == nil {
		// the identity is still required to learn anything about the route
		if _, ok := s.telegramWho(w, r); ok {
			writeErr(w, http.StatusBadRequest, errors.New(`body must be {"on": true|false}`))
		}
		return
	}
	var who string
	var ok bool
	if *req.On {
		who, ok = s.allowFresh(w, r, "telegram", "turning on the autostart switch")
	} else {
		who, ok = s.telegramWho(w, r)
	}
	if !ok {
		return
	}
	if telegram.AutostartOn(s.DB) != *req.On {
		if err := telegram.SetAutostart(s.DB, *req.On, who); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		state := "off: tasks already filed keep their state; use Hold agents in the Projects view to stop them"
		if *req.On {
			state = "on: tasks from Telegram may start on their own in server projects whose agents are allowed"
		}
		s.alertAsync("Baton: Telegram autostart changed", fmt.Sprintf("Baton: autostart for tasks from Telegram was turned %s (by %s).", state, who))
	}
	writeJSON(w, telegram.PanelOf(s.DB))
}

// errNoTelegramUser refuses "Reviews from Telegram" while Baton does not know whose presses to obey.
var errNoTelegramUser = errors.New("no Telegram user is recorded with the chat: pick your chat again on this card, then turn this on")

// telegramReviews is PUT /api/telegram/reviews {"on": true|false}: the owner's authority to merge approved
// results and to send work back from Telegram (T-113). On needs a passkey assertion from the last five minutes
// and a user recorded with the chat; off needs only his identity.
func (s *Server) telegramReviews(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	if err := readJSON(r, &req); err != nil || req.On == nil {
		if _, ok := s.telegramWho(w, r); ok {
			writeErr(w, http.StatusBadRequest, errors.New(`body must be {"on": true|false}`))
		}
		return
	}
	var who string
	var ok bool
	if *req.On {
		who, ok = s.allowFresh(w, r, "telegram", "turning on reviews from Telegram")
	} else {
		who, ok = s.telegramWho(w, r)
	}
	if !ok {
		return
	}
	if *req.On && (s.TelegramUser == nil || s.TelegramUser() == 0) {
		writeErr(w, http.StatusConflict, errNoTelegramUser)
		return
	}
	if telegram.ReviewsOn(s.DB) != *req.On {
		if err := telegram.SetReviews(s.DB, *req.On, who); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		state := "off"
		if *req.On {
			state = "on: approved results may be merged and work sent back from this chat"
		}
		s.alertAsync("Baton: reviews from Telegram changed", fmt.Sprintf("Baton: reviews from Telegram were turned %s (by %s).", state, who))
	}
	writeJSON(w, telegram.PanelOf(s.DB))
}
