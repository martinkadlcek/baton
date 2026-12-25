package web

import (
	"baton/internal/safego"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"baton/internal/events"
	"baton/internal/satellite"
)

// Placement of a Mac project from the server's UI (T-37). The Mac runs
// headless, so the home move and the upload switch are satellite commands
// (satellite.CmdHomePreview, CmdHomeMove, CmdUpload): the browser routes of the
// Mac's own endpoints (home/preview, home/move, home/upload) queue one for a
// Mac project id and answer {"queued": true, "command": ...}; the UI polls
// GET /api/projects/{id}/home/commands/{cid} for the Mac's answer.
//
// Only the owner's browser session queues them (s.who, never a device token), a
// Mac that is offline is refused up front (a move must not run hours later,
// and the commands expire after satellite.PlacementTTL anyway), and a project
// the server knows only as <work>-N has nothing actionable: turning copying on
// is decided on the Mac.

// errNeedPasskeyMove is the refusal of a move request from a session that did
// not sign in with a passkey: a compromised server or a phished TOTP or
// recovery code must not be able to pull a private project off the Mac.
var errNeedPasskeyMove = errors.New("moving a project from the Mac to the server needs a session signed in with a passkey: sign out and sign in again with your passkey")

// errMacOffline is the plain refusal of a placement change while the Mac is away.
func errMacOffline(device string) error {
	return fmt.Errorf("%s is offline: placement changes need it online, try again when it is back", device)
}

// macPlacementGuard runs the checks every placement command shares and returns
// The owner's identity. It answers and returns false when the command is refused.
func (s *Server) macPlacementGuard(w http.ResponseWriter, r *http.Request, p satellite.MacProject) (string, bool) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return "", false
	}
	if s.Sat == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("satellite commands are not available here"))
		return "", false
	}
	if p.TotalsOnly {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s has uploads off, so the server knows it only as a pseudonym: change it on %s", p.Name, p.DeviceName))
		return "", false
	}
	if !s.macOnline(p) {
		writeErr(w, http.StatusConflict, errMacOffline(p.DeviceName))
		return "", false
	}
	return who, true
}

// alertTimeout bounds how long an alert may take before it is given up on (logged): a try at the quick channels
// and, when none has it, one at the plugins.
const alertTimeout = 25 * time.Second

// alertAsync tells the owner out of band without holding the request: the alert
// is sent in the background, an error or a timeout is logged.
func (s *Server) alertAsync(title, body string) {
	if s.Alert == nil {
		return
	}
	go safego.Do("alert", func() {
		res := make(chan error, 1)
		go func() {
			if safego.Do("alert send", func() { res <- s.Alert(title, body) }) {
				res <- errors.New("the alert sender panicked")
			}
		}()
		select {
		case err := <-res:
			if err != nil {
				s.warn("alert not sent: "+title, err)
			}
		case <-time.After(alertTimeout):
			s.warn("alert not sent: "+title, errors.New("timed out"))
		}
	})
}

// queuePlacement queues one placement command and answers with its state.
// onQueued runs once the command is queued and only when it is a new one
// (not the same change already waiting), before the answer is written.
func (s *Server) queuePlacement(w http.ResponseWriter, p satellite.MacProject, kind string, pl satellite.PlacementPayload, audit string, onQueued func()) {
	id, reused, err := s.Sat.QueueCommand(p.Device, p.Key(), kind, pl)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	if reused {
		audit = "" // the same change is already waiting
	} else if onQueued != nil {
		onQueued()
	}
	s.answerQueued(w, id, p.DeviceName, true, p.ID, audit)
}

// macHomePreview is POST /api/projects/{id}/home/preview for a Mac project:
// the Mac runs the preview and reports it.
func (s *Server) macHomePreview(w http.ResponseWriter, r *http.Request, p satellite.MacProject) {
	var req struct {
		Create bool `json:"create"`
	}
	// The body is optional, as on the Mac's own endpoint.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	who, ok := s.macPlacementGuard(w, r, p)
	if !ok {
		return
	}
	if s.Cfg.IsWork(p.Profile) {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s: work projects stay on the Mac", p.Name))
		return
	}
	s.queuePlacement(w, p, satellite.CmdHomePreview, satellite.PlacementPayload{Create: req.Create},
		fmt.Sprintf("%s home move preview queued for %s by %s", p.Name, p.DeviceName, who), nil)
}

// macHomeMove is POST /api/projects/{id}/home/move for a Mac project: the
// confirm command carrying the digest of the preview the owner saw. The Mac
// re-runs the preview and refuses on a mismatch.
func (s *Server) macHomeMove(w http.ResponseWriter, r *http.Request, p satellite.MacProject, digest string, create bool) {
	who, ok := s.macPlacementGuard(w, r, p)
	if !ok {
		return
	}
	if s.Cfg.IsWork(p.Profile) {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s: work projects stay on the Mac", p.Name))
		return
	}
	if !satellite.ValidDigest(digest) {
		writeErr(w, http.StatusBadRequest, errors.New("a home move needs the digest of the preview"))
		return
	}
	// The move takes a private project off the Mac: only a passkey session may ask (the
	// refusal is an event as well), and the owner is told on Telegram of every request.
	if s.Sat.Passkey == nil || !s.Sat.Passkey(r) {
		_ = events.Record(s.DB, "sat_command", p.ID, fmt.Sprintf("%s home move from %s refused for %s: the session is not signed in with a passkey", p.Name, p.DeviceName, who))
		writeErr(w, http.StatusForbidden, errNeedPasskeyMove)
		return
	}
	// The alert goes out only for a move that was queued (not when the queue refused it) and is
	// new (a double click reuses the waiting command), and never holds the request.
	s.queuePlacement(w, p, satellite.CmdHomeMove, satellite.PlacementPayload{Preview: digest, Create: create},
		fmt.Sprintf("%s home move queued for %s by %s (preview %s)", p.Name, p.DeviceName, who, digest),
		func() {
			s.alertAsync("Baton: project move requested", fmt.Sprintf("Baton: moving %s from the Mac to the server was requested by %s.", p.Name, who))
		})
}

// macHomeUpload is POST /api/projects/{id}/home/upload for a Mac project.
// Only "off" is queued: copying is switched on on the Mac, never from here.
func (s *Server) macHomeUpload(w http.ResponseWriter, r *http.Request, p satellite.MacProject, on bool) {
	who, ok := s.macPlacementGuard(w, r, p)
	if !ok {
		return
	}
	switch {
	case !s.Cfg.IsWork(p.Profile):
		writeErr(w, http.StatusConflict, fmt.Errorf("%s is not a work project: uploads apply to work projects only", p.Name))
		return
	case on:
		writeErr(w, http.StatusConflict, fmt.Errorf("%s: copying details is switched on on %s, not from the server", p.Name, p.DeviceName))
		return
	}
	s.queuePlacement(w, p, satellite.CmdUpload, satellite.PlacementPayload{On: &on},
		fmt.Sprintf("%s uploads off queued for %s by %s", p.Name, p.DeviceName, who), nil)
}

// macHomeCommand is GET /api/projects/{id}/home/commands/{cid}: the state of a
// placement command and, once the Mac answered, its preview or move outcome.
func (s *Server) macHomeCommand(w http.ResponseWriter, r *http.Request) {
	// By id, not through the project list: after a move or "stop copying" the Mac withdraws the
	// project's row (it is homed on the server now, or known only by a pseudonym), and the
	// answer to the command that did it must still be readable.
	device, local, ok := satellite.ParseMacProjectID(r.PathValue("id"))
	if !ok || s.Sat == nil {
		writeErr(w, http.StatusNotFound, errors.New("no such project on a satellite"))
		return
	}
	c, err := satellite.GetCommand(s.DB, r.PathValue("cid"))
	if err != nil || c.Device != device || c.ProjectKey != device+"/"+local || !satellite.PlacementKinds[c.Kind] {
		writeErr(w, http.StatusNotFound, errors.New("no such command for this project"))
		return
	}
	writeJSON(w, map[string]any{"command": s.placementCommand(c, s.deviceOnline(device))})
}

// placementPhase sets j (made from c) for a placement command the Mac has not
// answered: running, expired or lost. It reports whether it did.
func (s *Server) placementPhase(j *macCommandJSON, c satellite.CommandState) bool {
	running, expired := satellite.PlacementPhase(c, s.now())
	switch {
	case running:
		j.Waiting, j.Running = false, true
	case expired && c.Handed.IsZero():
		j.State, j.Waiting = satellite.CommandFailed, false
		j.Result = "expired: " + c.Kind + " was not taken by the Mac within 10 minutes and will not run"
	case expired:
		j.State, j.Waiting = satellite.CommandFailed, false
		j.Result = "error: the Mac took " + c.Kind + " but did not report back; check its state before asking again"
	default:
		return false
	}
	return true
}

// placementCommand is the command with its parsed outcome. Until the Mac
// answers: a command it was never handed within its validity shows as failed
// ("expired": the Mac refuses it that way when it comes back), one it was
// handed is running there (a move may push for half an hour) until the run
// window passes, and then it is lost (the Mac restarted or the ack never came).
func (s *Server) placementCommand(c satellite.CommandState, online bool) *macCommandJSON {
	j := toMacCommand(c, online)
	if s.placementPhase(j, c) {
		return j
	}
	if c.State != satellite.CommandApplied {
		return j
	}
	switch {
	case c.Kind == satellite.CmdHomePreview && strings.HasPrefix(c.Result, satellite.ResultPreview):
		var rep satellite.PreviewReport
		if json.Unmarshal([]byte(strings.TrimPrefix(c.Result, satellite.ResultPreview)), &rep) == nil {
			rep.Sanitize()
			j.Preview = &rep
		}
	case c.Kind == satellite.CmdHomeMove && strings.HasPrefix(c.Result, satellite.ResultMoved):
		var out satellite.MoveOutcome
		if json.Unmarshal([]byte(strings.TrimPrefix(c.Result, satellite.ResultMoved)), &out) == nil {
			if out.Warnings == nil {
				out.Warnings = []string{}
			}
			j.Move = &out
		}
	}
	return j
}

// placementSummary is the one-line result of a placement command in lists
// (the structured result stays out of them).
func placementSummary(kind, result string) string {
	switch {
	case strings.HasPrefix(result, satellite.ResultPreview):
		return "preview ready"
	case strings.HasPrefix(result, satellite.ResultMoved):
		var out satellite.MoveOutcome
		if json.Unmarshal([]byte(strings.TrimPrefix(result, satellite.ResultMoved)), &out) == nil && out.Message != "" {
			return out.Message
		}
		return "moved"
	}
	return result
}

// macHomeActions are the switches the Projects view offers for a Mac project
// seen from the server. The project is a private one (the move: preview on the
// Mac, then confirm) or a work one the server knows by name (uploads on:
// "Stop copying"). A project known only by its pseudonym offers nothing.
func (s *Server) macHomeActions(p satellite.MacProject) homeActionsJSON {
	out := homeActionsJSON{MoveCommand: satellite.HomeCommand(p.Name), WorkProfile: s.Cfg.IsWork(p.Profile)}
	switch {
	case s.Sat == nil:
		out.MoveNote = "placement changes are not available here"
	case p.TotalsOnly:
		out.MoveNote = "work projects stay on the Mac"
	case out.WorkProfile:
		out.MoveNote = "work projects stay on the Mac"
		out.CanSetUpload, out.Upload = p.Upload, p.Upload // by name only while uploads are on
	default:
		out.CanMove = true
	}
	return out
}
