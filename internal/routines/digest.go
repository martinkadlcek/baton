package routines

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"baton/internal/actions"
	"baton/internal/alerts"
	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// digestList caps how many names one digest line shows.
const digestList = 4

// digestFacts is what the daily digest reports. Projects kept out of Telegram (work projects) only ever add to the counters, and
// the digest never says why.
type digestFacts struct {
	Day                           string
	Review, Blocked, Decisions    []string // "<project> <id>"
	HiddenItems                   int      // review, blocked and decision items of projects kept out of what leaves Baton (counted only)
	FailedRuns                    []string // "<project> <id>"
	HiddenFailed                  int
	SpentUSD, BudgetUSD           float64
	Alerts                        []string
	MacsKnown, MacsOnline         int
	reviewN, blockedN, decisionsN int
	failedN                       int
	// OldDecisions are decisions open longer than oldDecision, oldest first, each "<project> <id>
	// <title>: <recommendation>"; Link is where the owner answers them ("" without a public host).
	OldDecisions []string
	// Planned is how many tasks the plan routines filed in the last 24 h; OwnerTasks how many Ready tasks
	// wait for the owner (#needs-owner: no agent starts or merges them alone). Hidden projects are left out.
	Planned, OwnerTasks int
	oldN                int
	Link                string
}

// oldDecision is how long a decision waits before the digest names it with its recommendation.
const oldDecision = 24 * time.Hour

// oldDecisionsShown and oldDecisionRunes keep the reminder inside one Telegram message.
const (
	oldDecisionsShown = 2
	oldDecisionRunes  = 110
)

// decisionsFiled maps "<project id> <decision id>" to when the decision was filed (its first
// item_added event), in one query.
func (s *Service) decisionsFiled() map[string]time.Time {
	out := map[string]time.Time{}
	rows, err := s.DB.Query(`SELECT project_id, text, ts FROM events WHERE kind = 'item_added' AND text LIKE 'D-%'`)
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pid, text string
		var ts int64
		if rows.Scan(&pid, &text, &ts) != nil {
			continue
		}
		id, _, _ := strings.Cut(text, " ")
		k := pid + " " + id
		if at, seen := out[k]; !seen || time.Unix(ts, 0).Before(at) {
			out[k] = time.Unix(ts, 0)
		}
	}
	return out
}

func noteText(it backlog.Item, key string) string {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

// oldDecisions lists the open decisions older than oldDecision with their recommendation. A decision
// without an item_added event predates the event log and counts as old.
func (s *Service) oldDecisions(f *digestFacts, refs []actions.ItemRef, now time.Time) {
	type old struct {
		at   time.Time
		line string
	}
	var olds []old
	filed := s.decisionsFiled()
	pol := s.Cfg.Policy()
	for _, r := range refs {
		if r.Item.Status != backlog.NeedsDecision || pol.Hidden(r.Project.Profile, r.Project.Name) {
			continue
		}
		at, ok := filed[r.Project.ID+" "+r.Item.ID]
		if ok && now.Sub(at) < oldDecision {
			continue
		}
		rec := noteText(r.Item, backlog.KeyRecommendation)
		if pol.Mentions(r.Item.Title) || pol.Mentions(rec) {
			f.oldN++ // counted, never named: its text names a restricted term
			continue
		}
		line := r.Project.Name + " " + r.Item.ID + " " + r.Item.Title
		if rec != "" {
			line += ": " + rec
		}
		olds = append(olds, old{at: at, line: oneLine(line, oldDecisionRunes)})
	}
	sort.SliceStable(olds, func(i, j int) bool { return olds[i].at.Before(olds[j].at) })
	for _, o := range olds {
		f.OldDecisions = append(f.OldDecisions, o.line)
	}
	f.oldN += len(olds)
	if host := s.Cfg.Server.PublicHost; host != "" {
		f.Link = "https://" + host + "/#/"
	}
}

// collectDigest reads the facts: no model, no tools.
func (s *Service) collectDigest(now time.Time) (digestFacts, error) {
	loc := s.loc()
	f := digestFacts{Day: now.In(loc).Format("2006-01-02")}
	tracked := projects.TrackTracked
	ps, err := projects.List(s.DB, projects.Filter{Track: &tracked})
	if err != nil {
		return f, err
	}
	names := map[string]projects.Project{}
	for _, p := range ps {
		names[p.ID] = p
	}
	refs, _ := actions.List(ps, backlog.InReview, backlog.Blocked, backlog.NeedsDecision) // an unreadable backlog only hides that project
	add := func(p projects.Project, status, id string) {
		if s.Cfg.Policy().Hidden(p.Profile, p.Name) {
			f.HiddenItems++
			return
		}
		line := nameID(p.Name, id)
		switch status {
		case backlog.InReview.Title():
			f.Review, f.reviewN = append(f.Review, line), f.reviewN+1
		case backlog.Blocked.Title():
			f.Blocked, f.blockedN = append(f.Blocked, line), f.blockedN+1
		default:
			f.Decisions, f.decisionsN = append(f.Decisions, line), f.decisionsN+1
		}
	}
	for _, r := range refs {
		add(r.Project, r.Item.Status.Title(), r.Item.ID)
	}
	s.oldDecisions(&f, refs, now)
	if macs, err := satellite.MacProjects(s.DB, s.Cfg); err == nil {
		for _, m := range macs {
			if m.TotalsOnly {
				continue
			}
			for _, it := range m.Items {
				switch it.Status {
				case backlog.InReview.Title(), backlog.Blocked.Title(), backlog.NeedsDecision.Title():
					add(projects.Project{Name: m.Name, Profile: m.Profile}, it.Status, it.ID)
				}
			}
		}
	}

	rows, err := s.DB.Query(`SELECT project_id, item_id FROM runs WHERE state = ? AND started >= ? ORDER BY started DESC`,
		dispatch.StateFailed, now.Add(-24*time.Hour).Unix())
	if err != nil {
		return f, err
	}
	for rows.Next() {
		var pid, item string
		if rows.Scan(&pid, &item) != nil {
			continue
		}
		p, ok := names[pid]
		if !ok {
			continue // a project that is gone or no longer tracked is nobody's failure to chase
		}
		if s.Cfg.Policy().Hidden(p.Profile, p.Name) {
			f.HiddenFailed++
			continue
		}
		f.FailedRuns, f.failedN = append(f.FailedRuns, nameID(p.Name, item)), f.failedN+1
	}
	_ = rows.Close()

	planned, err := plannedTasks(s.DB, now.Add(-24*time.Hour))
	if err != nil {
		return f, err
	}
	for pid, n := range planned {
		if p, ok := names[pid]; ok && !s.Cfg.Policy().Hidden(p.Profile, p.Name) {
			f.Planned += n
		}
	}
	ready, _ := actions.List(ps, backlog.Ready)
	for _, r := range ready {
		if slices.ContainsFunc(r.Item.Tags, backlog.IsNeedsTag) && !s.Cfg.Policy().Hidden(r.Project.Profile, r.Project.Name) {
			f.OwnerTasks++
		}
	}

	f.SpentUSD, _ = dispatch.SpentToday(s.DB, now)
	if s.Spent != nil {
		f.SpentUSD = s.Spent(now)
	}
	f.BudgetUSD = dispatch.Limits(s.DB, s.Cfg).DailyUSD

	if as, err := alerts.Active(s.DB); err == nil {
		for _, a := range as {
			f.Alerts = append(f.Alerts, a.Name)
		}
	}
	if devs, err := s.DB.Query(`SELECT COALESCE(last_seen, 0) FROM devices WHERE COALESCE(revoked, 0) = 0`); err == nil {
		for devs.Next() {
			var seen int64
			if devs.Scan(&seen) != nil {
				continue
			}
			f.MacsKnown++
			if seen > 0 && satellite.DeviceOnline(time.Unix(seen, 0), now, satellite.OnlineWindow) {
				f.MacsOnline++
			}
		}
		_ = devs.Close()
	}
	return f, nil
}

// nameRunes bounds one "<project> <id>" name in a digest list.
const nameRunes = 40

// alertsRunes bounds the alerts line.
const alertsRunes = 90

// nameID is "<project> <id>" within nameRunes: a long project name is cut, never the id.
func nameID(project, id string) string {
	return oneLine(project, max(1, nameRunes-len([]rune(id))-1)) + " " + id
}

// shown is "a, b, c, +k" for the names of a list of n items.
func shown(names []string, n int) string {
	var out []string
	for _, nm := range names {
		if len(out) == digestList {
			break
		}
		out = append(out, oneLine(nm, nameRunes))
	}
	text := strings.Join(out, ", ")
	if n > len(out) {
		text += fmt.Sprintf(", +%d", n-len(out))
	}
	return text
}

func (f digestFacts) mac() string {
	switch {
	case f.MacsKnown == 0:
		return "no Mac paired"
	case f.MacsOnline > 0:
		return "online"
	}
	return "offline"
}

// Text is the digest. What matters most comes first and is short whatever the names are: the counts,
// the spend, the alerts and the Mac. The name lists follow, so a message that has to be clipped
// (Telegram) loses names, never a fact.
func (f digestFacts) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Daily digest %s\n", f.Day)
	fmt.Fprintf(&b, "Review %d, blocked %d, failed runs (24 h) %d, open decisions %d\n", f.reviewN, f.blockedN, f.failedN, f.decisionsN)
	if f.HiddenItems+f.HiddenFailed > 0 {
		fmt.Fprintf(&b, "Other projects: %d item(s) to look at, %d failed run(s), no details\n", f.HiddenItems, f.HiddenFailed)
	}
	if f.Planned > 0 {
		fmt.Fprintf(&b, "New tasks from plan routines (24 h): %d\n", f.Planned)
	}
	if f.OwnerTasks > 0 {
		fmt.Fprintf(&b, "Tasks that need you: %d\n", f.OwnerTasks)
	}
	fmt.Fprintf(&b, "Spent today: $%.2f of $%.2f\n", f.SpentUSD, f.BudgetUSD)
	if len(f.Alerts) == 0 {
		b.WriteString("Alerts: none\n")
	} else {
		fmt.Fprintf(&b, "Alerts: %d (%s)\n", len(f.Alerts), oneLine(strings.Join(f.Alerts, ", "), alertsRunes))
	}
	fmt.Fprintf(&b, "Mac: %s", f.mac())
	if f.oldN > 0 {
		fmt.Fprintf(&b, "\nWaiting over 24 h for your answer: %d", f.oldN)
		if f.Link != "" {
			b.WriteString(" (Needs you: " + f.Link + ")")
		}
		shown := min(len(f.OldDecisions), oldDecisionsShown)
		for _, d := range f.OldDecisions[:shown] {
			b.WriteString("\n- " + d)
		}
		if f.oldN > shown {
			fmt.Fprintf(&b, "\n- +%d more", f.oldN-shown)
		}
	}
	for _, l := range []struct {
		label string
		names []string
		n     int
	}{{"Review", f.Review, f.reviewN}, {"Blocked", f.Blocked, f.blockedN}, {"Failed", f.FailedRuns, f.failedN}, {"Decisions", f.Decisions, f.decisionsN}} {
		if l.n > 0 {
			fmt.Fprintf(&b, "\n%s: %s", l.label, shown(l.names, l.n))
		}
	}
	return b.String()
}

// runDigest is the digest firing: facts to text, no model, no run row.
func (s *Service) runDigest(Routine) Run {
	f, err := s.collectDigest(s.now())
	if err != nil {
		return Run{State: RunFailed, Reason: oneLine("digest: "+err.Error(), maxReason)}
	}
	return Run{State: RunDone, Result: f.Text()}
}
