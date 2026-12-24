package routines

import (
	"fmt"
	"strings"

	"baton/internal/projects"
	"baton/internal/restrict"
)

// excerptRunes is how much of a result goes into a message.
const excerptRunes = 220

// messageLimit keeps a message under the 500 characters the sender allows, with room for its link.
const messageLimit = 440

// notify tells the owner when a routine finished (Telegram in the server role). A report always; a
// plan only when it failed (two dozen plans in one morning are two dozen messages); the digest always; a failure only when the firing before
// it did not fail (an hourly routine that breaks must not page every hour); a skipped firing never.
// A work project's routine never sends anything: what leaves Baton for a third party must not name it.
func (s *Service) notify(r Routine, out Run, prev string) {
	if s.Send == nil {
		return
	}
	pol := s.Cfg.Policy()
	var project projects.Project
	if r.ProjectID != "" {
		p, err := projects.Get(s.DB, r.ProjectID)
		if err != nil || pol.Hidden(p.Profile, p.Name) {
			return
		}
		project = p
	}
	subject := "Routine: " + r.Name
	if pol.Mentions(r.Name) {
		subject = fmt.Sprintf("Routine %d", r.ID) // the name is not sent
	}
	if project.Name != "" {
		subject += " (" + project.Name + ")"
	}
	var body string
	switch {
	case out.State == RunSkipped || out.State == RunRunning:
		return
	case out.State == RunFailed:
		if prev == RunFailed {
			return
		}
		body = "failed: " + oneLine(out.Reason, 160)
		if pol.Mentions(out.Reason) {
			body = "failed, see the browser"
		}
	case r.Kind == KindDigest:
		subject, body = "", out.Result
	case r.Kind == KindUnused:
		return // each decision it filed is told as a decision
	case r.Kind == KindPlan:
		return // the daily digest counts the tasks, and those that wait for the owner
	default:
		body = "report ready: " + excerptOf(pol, out.Result)
	}
	msg := strings.TrimSpace(subject + "\n" + body)
	if r.Kind == KindDigest {
		msg = body
	}
	msg = clipMessage(msg, s.limit())
	if s.Link != "" {
		msg += "\n" + s.Link
	}
	if err := s.Send("Baton", msg); err != nil {
		s.log().Warn("routines: notification not sent", "routine", r.ID, "err", err)
	}
}

// excerptOf is the start of a result for a message; a result that names a restricted term is not quoted.
func excerptOf(pol restrict.Policy, result string) string {
	if pol.Mentions(result) {
		return "details in the browser"
	}
	return oneLine(result, excerptRunes)
}

// limit is how long a message body may be so that the body, a newline and the link stay under the sender's 500.
func (s *Service) limit() int {
	if s.Link == "" {
		return messageLimit
	}
	return max(200, min(messageLimit, 499-len([]rune(s.Link))))
}

// clipMessage keeps whole lines from the top while they fit (a digest puts its facts first); a first
// line or a single line that is too long is cut with an ellipsis.
func clipMessage(msg string, limit int) string {
	if len([]rune(msg)) <= limit {
		return msg
	}
	var kept []string
	used := 0
	for _, line := range strings.Split(msg, "\n") {
		n := len([]rune(line))
		if used+n+1 > limit && len(kept) > 0 {
			break
		}
		kept = append(kept, line)
		used += n + 1
	}
	out := strings.Join(kept, "\n")
	if runes := []rune(out); len(runes) > limit {
		out = string(runes[:limit-1]) + "…"
	}
	return out
}
