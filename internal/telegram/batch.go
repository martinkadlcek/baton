package telegram

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"baton/internal/projects"
	"baton/internal/settings"
)

// What can wait goes out as one summary: finished runs that are ready for review and lessons that Baton
// proposes. A morning when every project's plan routine starts its tasks gives a few dozen of them within half
// an hour. A run that failed and a decision that holds up work are still told at once.
const (
	// batchSettle is how long nothing new must have come before the summary goes out, and batchMax how
	// long its first entry waits at most.
	batchSettle = 30 * time.Minute
	batchMax    = 2 * time.Hour
	// batchNames is how many projects the summary names.
	batchNames = 5
	// otherProjects stands for the projects whose names stay in Baton.
	otherProjects = "other projects"
)

// batch is what waits for the summary (stored, so a restart keeps it).
type batch struct {
	Review  map[string]int `json:"review,omitempty"` // by project name
	Lessons int            `json:"lessons,omitempty"`
	First   int64          `json:"first,omitempty"`
	Last    int64          `json:"last,omitempty"`
}

// lessonDecisionRE matches the decisions internal/retro files for proposed lessons and skills.
var lessonDecisionRE = regexp.MustCompile(`^D-\d+ Add (lessons|the skill \S+) from .*\?$`)

func (i *Informer) loadBatch() batch {
	var b batch
	if v := settings.Get(i.DB, keyBatch, ""); v != "" {
		_ = json.Unmarshal([]byte(v), &b) // unreadable: count from zero
	}
	return b
}

func (b batch) empty() bool { return len(b.Review) == 0 && b.Lessons == 0 }

// storeBatch writes the waiting summary down. i.batch is what counts while Baton runs, so a failed write
// loses nothing unless Baton stops before the next one.
func (i *Informer) storeBatch() {
	v := ""
	if !i.batch.empty() {
		b, _ := json.Marshal(i.batch)
		v = string(b)
	}
	if err := settings.Set(i.DB, keyBatch, v); err != nil {
		i.log().Warn("telegram: summary", "err", err)
	}
}

// addBatch puts finished runs (project ids) and proposed lessons into the waiting summary.
func (i *Informer) addBatch(now time.Time, reviews []string, lessons int) {
	if len(reviews) == 0 && lessons == 0 {
		return
	}
	b := &i.batch
	if b.Review == nil {
		b.Review = map[string]int{}
	}
	for _, id := range reviews {
		name := otherProjects
		if p, err := projects.Get(i.DB, id); err == nil && !i.Pol.Hidden(p.Profile, p.Name) {
			name = p.Name
		}
		b.Review[name]++
	}
	b.Lessons += lessons
	if b.First == 0 {
		b.First = now.Unix()
	}
	b.Last = now.Unix()
	i.storeBatch()
}

// batchDue sends the summary once things have settled. It stays stored until it is delivered, so neither a
// failed send nor a restart loses it, and it is no part of the queue that drops lines in a flood. While the
// owner muted the chat it waits.
func (i *Informer) batchDue(now time.Time, muted bool) {
	b := i.batch
	if b.empty() || muted ||
		(now.Sub(time.Unix(b.Last, 0)) < batchSettle && now.Sub(time.Unix(b.First, 0)) < batchMax) {
		return
	}
	if !i.on(KindReview) { // turned off since
		b.Review = nil
	}
	if !i.on(KindDecision) {
		b.Lessons = 0
	}
	if text := b.text(i.Link); text != "" && !i.deliver(now, text, summaryButtons(i.lang())) {
		return
	}
	i.batch = batch{}
	i.storeBatch()
}

func (b batch) text(link string) string {
	var parts []string
	if len(b.Review) > 0 {
		names, total := make([]string, 0, len(b.Review)), 0
		for name, n := range b.Review {
			names, total = append(names, name), total+n
		}
		slices.SortFunc(names, func(x, y string) int {
			if d := b.Review[y] - b.Review[x]; d != 0 {
				return d
			}
			return strings.Compare(x, y)
		})
		shown := names[:min(len(names), batchNames)]
		list := make([]string, len(shown))
		for k, name := range shown {
			list[k] = fmt.Sprintf("%s %d", clip(oneLine(name), 40), b.Review[name])
		}
		line := fmt.Sprintf("%d ready for review: %s", total, strings.Join(list, ", "))
		if rest := len(names) - len(shown); rest > 0 {
			line += fmt.Sprintf(", +%d project(s)", rest)
		}
		parts = append(parts, line)
	}
	if b.Lessons > 0 {
		parts = append(parts, fmt.Sprintf("%d proposal(s) with lessons to approve", b.Lessons))
	}
	if len(parts) == 0 {
		return ""
	}
	out := strings.Join(parts, "\n")
	if link != "" {
		out += "\n" + link
	}
	return out
}
