package telegram

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"baton/internal/autopilot"
	"baton/internal/breaker"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/restrict"
	"baton/internal/routines"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/spending"
	"baton/internal/state"
)

// FactsSource collects what Baton already knows for a status answer: no model, no tools.
type FactsSource struct {
	DB  *state.DB
	Svc *orchestrator.Service
	Cfg config.Config
	Now func() time.Time
}

func (f FactsSource) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

// ProjectFacts is one project's open work.
type ProjectFacts struct {
	Name string
	Mac  bool
	// Open is the number of items that are not Done; Top the first few titles.
	Open int
	Top  []string
}

// Facts is the status of the work.
type Facts struct {
	Date     string
	Projects []ProjectFacts
	// WorkProjects and WorkOpen are the count and open items of work projects: their names and titles
	// never leave Baton.
	WorkProjects, WorkOpen     int
	Review, Blocked, Decisions []string
	AskUSD, AskCap, RunsUSD    float64
	// MacsOnline and MacsKnown count the paired Macs.
	MacsOnline, MacsKnown int
	Live
}

// Live is what is going on now (T-65): what runs, what happened in the last 24 hours, the switches
// that decide whether anything starts, the budget and the routines. A work project's runs and
// routines are only counted.
type Live struct {
	// Running are "project item title (N min, $x)"; RunningWork counts the work ones and
	// RunningOther those of a project that is neither offered nor a work project (untracked, unknown).
	Running                   []string
	RunningWork, RunningOther int
	// Merged, AutoMerged and Failed count runs that ended in the last 24 hours; InReview the runs
	// waiting for review now.
	Merged, AutoMerged, Failed, InReview int
	// Autopilot: Stopped is the kill switch. Paused, Drain, Breaker and DispatchOff say why nothing
	// new starts.
	Stopped, Paused, Drain, Breaker, DispatchOff bool
	// MonthUSD is what agent runs spent this month; DayCapUSD and MonthCapUSD the budget (0 = none).
	MonthUSD, DayCapUSD, MonthCapUSD float64
	// Routines are "name (project, kind): next HH:MM" or "...: paused"; RoutinesWork counts the
	// work projects' routines.
	Routines                    []string
	RoutinesWork, RoutinesOther int
}

const (
	topTitles   = 3
	listedItems = 8
)

// Build reads the facts. Work projects (the work profile; pseudonymised ones are not even in the
// catalogue) appear only as a count; any title that mentions a restricted term is hidden.
func (f FactsSource) Build() (Facts, error) {
	cat, err := f.Svc.Catalogue()
	if err != nil {
		return Facts{}, err
	}
	now := f.now()
	pol := f.Cfg.Policy()
	out := Facts{Date: now.Format(time.DateOnly), AskCap: f.Cfg.Orchestrator.DailyUSD}
	for _, e := range cat.Entries {
		open := 0
		for _, l := range e.ByStatus {
			open += len(l)
		}
		if pol.IsWork(e.Profile) {
			out.WorkProjects++
			out.WorkOpen += open
			continue
		}
		pf := ProjectFacts{Name: oneLine(e.Name), Mac: e.Mac, Open: open}
		for _, t := range e.Open {
			if len(pf.Top) < topTitles {
				pf.Top = append(pf.Top, safeTitle(pol, t, 70))
			}
		}
		out.Projects = append(out.Projects, pf)
		add := func(dst *[]string, status string) {
			for _, t := range e.ByStatus[status] {
				if len(*dst) < listedItems {
					*dst = append(*dst, pf.Name+" "+safeTitle(pol, t, 70))
				}
			}
		}
		add(&out.Review, "In review")
		add(&out.Blocked, "Blocked")
		add(&out.Decisions, "Needs decision")
	}
	sort.SliceStable(out.Projects, func(i, j int) bool { return out.Projects[i].Open > out.Projects[j].Open })
	spent, err := f.Svc.SpentToday()
	if err != nil {
		return Facts{}, err
	}
	out.AskUSD = spent
	out.RunsUSD, _ = dispatch.SpentToday(f.DB, now)
	out.Live = f.live(cat, now)
	rows, err := f.DB.Query(`SELECT COALESCE(last_seen, 0) FROM devices WHERE COALESCE(revoked, 0) = 0`)
	if err == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var seen int64
			if rows.Scan(&seen) != nil {
				continue
			}
			out.MacsKnown++
			if seen > 0 && satellite.DeviceOnline(time.Unix(seen, 0), now, satellite.OnlineWindow) {
				out.MacsOnline++
			}
		}
	}
	return out, nil
}

// maxRunning and maxRoutines bound the live lists.
const (
	maxRunning  = 8
	maxRoutines = 10
)

// live reads what is going on now. cat is the full catalogue: a run or routine of a project that is
// not in it, or of a work project, is only counted.
func (f FactsSource) live(cat *orchestrator.Catalogue, now time.Time) Live {
	var lv Live
	pol := f.Cfg.Policy()
	// named is the project's entry when it may be named; otherwise whether it is a work one
	// (counted as work) or one Baton cannot place (counted as other, never labelled work).
	named := func(projectID string) (e orchestrator.Entry, ok, work bool) {
		if e, ok := cat.Get(projectID); ok {
			if pol.IsWork(e.Profile) || pol.Mentions(e.Name) {
				return orchestrator.Entry{}, false, true
			}
			return e, true, false
		}
		if p, err := projects.Get(f.DB, projectID); err == nil &&
			(pol.IsWork(p.Profile) || pol.Mentions(p.Name) || pol.Mentions(p.Path)) {
			return orchestrator.Entry{}, false, true
		}
		return orchestrator.Entry{}, false, false
	}
	type runRow struct {
		pid, item string
		started   int64
		usd       float64
	}
	var running []runRow
	// The rows are read first: named may query the database, which holds one connection.
	if rows, err := f.DB.Query(`SELECT project_id, item_id, started, usd FROM runs WHERE state = 'running' ORDER BY started`); err == nil {
		for rows.Next() {
			var r runRow
			if rows.Scan(&r.pid, &r.item, &r.started, &r.usd) == nil {
				running = append(running, r)
			}
		}
		_ = rows.Close()
	}
	for _, r := range running {
		e, ok, work := named(r.pid)
		if !ok {
			if work {
				lv.RunningWork++
			} else {
				lv.RunningOther++
			}
			continue
		}
		if len(lv.Running) >= maxRunning {
			continue
		}
		line := oneLine(e.Name) + " " + safeTitle(pol, r.item, 30)
		if t := itemTitle(pol, e, r.item); t != "" {
			line += " " + t
		}
		mins := int(now.Sub(time.Unix(r.started, 0)).Minutes())
		lv.Running = append(lv.Running, fmt.Sprintf("%s (%d min, $%.2f)", line, max(0, mins), r.usd))
	}
	since := now.Add(-24 * time.Hour).Unix()
	_ = f.DB.QueryRow(`SELECT COALESCE(SUM(state = 'merged'), 0), COALESCE(SUM(state = 'failed'), 0) FROM runs WHERE ended >= ?`, since).Scan(&lv.Merged, &lv.Failed)
	_ = f.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE state = 'review'`).Scan(&lv.InReview)
	_ = f.DB.QueryRow(`SELECT COUNT(*) FROM autopilot_reviews WHERE merged = 1 AND outcome = 'merged' AND at >= ?`, since).Scan(&lv.AutoMerged)

	lv.Stopped = autopilot.Off(f.DB)
	lv.Paused = settings.Bool(f.DB, settings.KeyDispatchPaused, false)
	lv.Drain = settings.Bool(f.DB, settings.KeyDrain, false)
	lv.Breaker = (&breaker.Service{DB: f.DB}).Tripped()
	lv.DispatchOff = !f.Cfg.Dispatch.Enabled
	lim := dispatch.Limits(f.DB, f.Cfg)
	lv.DayCapUSD, lv.MonthCapUSD = lim.DailyUSD, lim.MonthlyUSD
	lv.MonthUSD = dispatch.SpentMonth(f.DB, now, spending.Location(f.DB, f.Cfg))

	if rs, err := routines.List(f.DB); err == nil {
		for _, r := range rs {
			where := ""
			if r.ProjectID != "" {
				e, ok, work := named(r.ProjectID)
				if !ok {
					if work {
						lv.RoutinesWork++
					} else {
						lv.RoutinesOther++
					}
					continue
				}
				where = oneLine(e.Name) + ", "
			}
			if len(lv.Routines) >= maxRoutines || pol.Mentions(r.Name) {
				continue
			}
			when := "paused"
			if !r.Paused && !r.NextRun.IsZero() {
				when = "next " + r.NextRun.In(spending.Location(f.DB, f.Cfg)).Format("15:04")
				if !sameDay(r.NextRun, now) {
					when = "next " + r.NextRun.In(spending.Location(f.DB, f.Cfg)).Format("Jan 2 15:04")
				}
			}
			lv.Routines = append(lv.Routines, fmt.Sprintf("%s (%s%s): %s", safeTitle(pol, r.Name, 40), where, r.Kind, when))
		}
	}
	return lv
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// itemTitle is the title of a backlog item of the entry ("" when unknown or hidden).
func itemTitle(pol restrict.Policy, e orchestrator.Entry, item string) string {
	for _, l := range e.ByStatus {
		for _, t := range l {
			if id, title, ok := strings.Cut(t, " "); ok && id == item {
				return safeTitle(pol, title, 60)
			}
		}
	}
	return ""
}

// prompt is the live block of the facts.
func (lv Live) prompt(b *strings.Builder) {
	run := list(lv.Running)
	if lv.RunningWork > 0 {
		run += fmt.Sprintf("; plus %d work run(s), no details", lv.RunningWork)
	}
	if lv.RunningOther > 0 {
		run += fmt.Sprintf("; plus %d other run(s) of projects not offered here", lv.RunningOther)
	}
	fmt.Fprintf(b, "Running now: %s\n", run)
	fmt.Fprintf(b, "Last 24 h: %d merged (%d by auto-merge), %d failed; in review now: %d\n", lv.Merged, lv.AutoMerged, lv.Failed, lv.InReview)
	if lv.Stopped {
		b.WriteString("Autopilot: stopped (kill switch); nothing starts or merges on its own\n")
	} else {
		b.WriteString("Autopilot: on\n")
	}
	var disp []string
	if lv.DispatchOff {
		disp = append(disp, "off in the config")
	}
	if lv.Paused {
		disp = append(disp, "paused")
	}
	if lv.Drain {
		disp = append(disp, "draining for a deploy")
	}
	if lv.Breaker {
		disp = append(disp, "circuit breaker tripped")
	}
	if len(disp) == 0 {
		disp = append(disp, "running")
	}
	fmt.Fprintf(b, "Dispatcher: %s\n", strings.Join(disp, ", "))
	routinesText := list(lv.Routines)
	if lv.RoutinesWork > 0 {
		routinesText += fmt.Sprintf("; plus %d routine(s) of work projects", lv.RoutinesWork)
	}
	if lv.RoutinesOther > 0 {
		routinesText += fmt.Sprintf("; plus %d other routine(s) of projects not offered here", lv.RoutinesOther)
	}
	fmt.Fprintf(b, "Routines: %s\n", routinesText)
}

func list(items []string, l ...orchestrator.Lang) string {
	if len(items) == 0 {
		if len(l) > 0 {
			return l[0].Tr("none", "žádné")
		}
		return "none"
	}
	return strings.Join(items, "; ")
}

func (f Facts) macIn(l orchestrator.Lang) string {
	switch f.mac() {
	case "no Mac paired":
		return l.Tr("no Mac paired", "žádný Mac není spárován")
	case "online":
		return "online"
	}
	return "offline"
}

func (f Facts) mac() string {
	switch {
	case f.MacsKnown == 0:
		return "no Mac paired"
	case f.MacsOnline > 0:
		return "online"
	}
	return "offline"
}

// Prompt is the facts block of the model's prompt.
func (f Facts) Prompt() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Date: %s. Mac: %s.\n", f.Date, f.mac())
	b.WriteString("Open items per project (count; first titles):\n")
	for _, p := range f.Projects {
		where := ""
		if p.Mac {
			where = " (on the Mac)"
		}
		fmt.Fprintf(&b, "- %s%s: %d", p.Name, where, p.Open)
		if len(p.Top) > 0 {
			fmt.Fprintf(&b, "; %s", strings.Join(p.Top, "; "))
		}
		b.WriteString("\n")
	}
	if f.WorkProjects > 0 {
		fmt.Fprintf(&b, "- Work projects (%d): %d open items, no details\n", f.WorkProjects, f.WorkOpen)
	}
	fmt.Fprintf(&b, "In review: %s\nBlocked: %s\nOpen decisions: %s\n", list(f.Review), list(f.Blocked), list(f.Decisions))
	fmt.Fprintf(&b, "Spent today: chat $%.2f of $%.2f\n", f.AskUSD, f.AskCap)
	fmt.Fprintf(&b, "Agent runs: today $%.2f of $%.2f, this month $%.2f of %s\n", f.RunsUSD, f.DayCapUSD, f.MonthUSD, capText(f.MonthCapUSD))
	f.prompt(&b)
	return clip(b.String(), 4500)
}

func capText(v float64) string {
	if v <= 0 {
		return "no monthly cap"
	}
	return fmt.Sprintf("$%.2f", v)
}

// Short is the /status answer: no model, at most about 450 characters, in the language l.
func (f Facts) Short(l orchestrator.Lang) string {
	var parts []string
	var open []string
	for _, p := range f.Projects {
		if p.Open > 0 && len(open) < 6 {
			open = append(open, fmt.Sprintf("%s %d", p.Name, p.Open))
		}
	}
	if f.WorkOpen > 0 {
		open = append(open, fmt.Sprintf("Work %d", f.WorkOpen))
	}
	parts = append(parts, l.Tr("Open: ", "Otevřené: ")+list(open, l))
	parts = append(parts, fmt.Sprintf(l.Tr("In review: %s", "V revizi: %s"), count(f.Review, l)))
	parts = append(parts, fmt.Sprintf(l.Tr("Blocked: %s", "Blokované: %s"), count(f.Blocked, l)))
	parts = append(parts, fmt.Sprintf(l.Tr("Decisions: %s", "Rozhodnutí: %s"), count(f.Decisions, l)))
	parts = append(parts, fmt.Sprintf(l.Tr("Spent today: $%.2f (chat $%.2f). Mac: %s.", "Dnes utraceno: $%.2f (chat $%.2f). Mac: %s."), f.RunsUSD+f.AskUSD, f.AskUSD, f.macIn(l)))
	ap := l.Tr("on", "běží")
	if f.Stopped {
		ap = l.Tr("stopped", "zastavený")
	}
	parts = append(parts, fmt.Sprintf(l.Tr("Running: %d. Autopilot: %s.", "Běží: %d. Autopilot: %s."), len(f.Running)+f.RunningWork+f.RunningOther, ap))
	return clip(strings.Join(parts, "\n"), 450)
}

// count shows how many items, with the first as a hint.
func count(items []string, l orchestrator.Lang) string {
	switch len(items) {
	case 0:
		return l.Tr("none", "žádné")
	case 1:
		return "1 (" + clip(items[0], 70) + ")"
	}
	n := len(items)
	if n >= listedItems {
		return fmt.Sprintf(l.Tr("%d or more (%s, ...)", "%d nebo více (%s, ...)"), n, clip(items[0], 60))
	}
	return fmt.Sprintf("%d (%s, ...)", n, clip(items[0], 60))
}
