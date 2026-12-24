package routines

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/dispatch"
)

func TestParsePlan(t *testing.T) {
	tests := []struct {
		name      string
		text      string
		wantTasks int
		wantNote  string
		wantErr   bool
	}{
		{"fenced json", "Here is my plan.\n\n```json\n{\"tasks\":[{\"title\":\"A\"},{\"title\":\"B\"}]}\n```", 2, "Here is my plan.", false},
		{"fence without a language", "Plan:\n```\n{\"tasks\":[{\"title\":\"A\"}]}\n```\n", 1, "Plan:", false},
		{"the last fence wins", "```json\n{\"tasks\":[{\"title\":\"old\"}]}\n```\ntext\n```json\n{\"tasks\":[{\"title\":\"new\"},{\"title\":\"n2\"}]}\n```", 2, "```json\n{\"tasks\":[{\"title\":\"old\"}]}\n```\ntext", false},
		{"an empty list is an answer", "Nothing needed.\n```json\n{\"tasks\":[]}\n```", 0, "Nothing needed.", false},
		{"bare object on the last line", "Plan\n{\"tasks\":[{\"title\":\"A\"}]}", 1, "Plan", false},
		{"only the object", "{\"tasks\":[{\"title\":\"A\"}]}", 1, "", false},
		{"no json at all", "I could not decide.", 0, "", true},
		{"json without tasks", "```json\n{\"items\":[]}\n```", 0, "", true},
		{"broken json", "```json\n{\"tasks\":[{\"title\":}\n```", 0, "", true},
		{"a json array is not the answer", "```json\n[1,2]\n```", 0, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tasks, note, err := parsePlan(tc.text)
			if (err != nil) != tc.wantErr || len(tasks) != tc.wantTasks {
				t.Fatalf("tasks %d err %v, want %d tasks, err=%v", len(tasks), err, tc.wantTasks, tc.wantErr)
			}
			if err == nil && note != tc.wantNote {
				t.Errorf("note = %q, want %q", note, tc.wantNote)
			}
		})
	}
}

func planAnswer(tasks ...string) func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
	return func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		return done(job, 0.4, "Plan.\n```json\n{\"tasks\":["+strings.Join(tasks, ",")+"]}\n```"), nil
	}
}

func fire(t *testing.T, f *fixture, r Routine) Run {
	t.Helper()
	if err := f.svc.RunNow(context.Background(), "alex@example.invalid", r.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Wait()
	return f.runsOf(r.ID)[0]
}

// The plan routine files at most M new tasks through the backlog path, tagged #routine and #held,
// and never touches what was there.
func TestPlanFilesTasks(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private", "- [ ] T-1 Existing ready task @agent size:s")
	r := f.create(f.plan(p)) // target 3, max 2; one Ready -> want min(2, 2) = 2
	f.run.fn = planAnswer(
		`{"title":"Add retry to the sync","body":"Where: sync.go\nVerify: go test","size":"s"}`,
		`{"title":"Write the missing test","body":"x","size":"weird"}`,
		`{"title":"A third task over the limit","body":"x","size":"s"}`)
	run := fire(t, f, r)
	if run.State != RunDone || run.RunID == "" || run.USD != 0.4 {
		t.Fatalf("run = %+v", run)
	}
	if got := strings.Split(run.Filed, "\n"); len(got) != 2 || !strings.HasPrefix(got[0], "T-2 Add retry") || !strings.HasPrefix(got[1], "T-3 Write") {
		t.Fatalf("filed = %q", run.Filed)
	}
	items := f.items(p)
	if len(items) != 3 {
		t.Fatalf("%d items, want 3 (the cap of 2 new tasks)", len(items))
	}
	for _, it := range items[1:] {
		if it.Status != backlog.Ready || it.Owner != "agent" || !hasTag(it, TagRoutine) || !hasTag(it, backlog.TagHeld) {
			t.Errorf("filed item = %+v", it)
		}
	}
	if items[2].Size != "m" {
		t.Errorf("an unknown size became %q, want m", items[2].Size)
	}
	if !strings.Contains(items[1].Body[0], "sync.go") || !strings.HasPrefix(items[1].Body[0], "> ") {
		t.Errorf("body = %q", items[1].Body)
	}
	if ctx := noteOf(items[1], backlog.KeyContext); !strings.Contains(ctx, `from routine "Planner"`) || !strings.Contains(ctx, "held") {
		t.Errorf("context note = %q", ctx)
	}
	if items[0].ID != "T-1" || items[0].Status != backlog.Ready {
		t.Errorf("the existing task changed: %+v", items[0])
	}
	if msgs := f.sent.all(); len(msgs) != 0 {
		t.Errorf("a plan that worked sent %v, want nothing (the digest counts its tasks)", msgs)
	}
}

func hasTag(it backlog.Item, tag string) bool {
	for _, t := range it.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

func noteOf(it backlog.Item, key string) string {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

func TestPlanAutostartIsNotHeld(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.plan(p)
	in.Autostart = true
	r := f.create(in)
	f.run.fn = planAnswer(`{"title":"Do the thing","body":"b","size":"s"}`)
	fire(t, f, r)
	items := f.items(p)
	if len(items) != 1 || hasTag(items[0], backlog.TagHeld) || !hasTag(items[0], TagRoutine) || items[0].Owner != "agent" {
		t.Fatalf("items = %+v", items)
	}
	if strings.Contains(noteOf(items[0], backlog.KeyContext), "held") {
		t.Errorf("context says held: %q", noteOf(items[0], backlog.KeyContext))
	}
}

// Nothing the agent writes can change what an item means: backlog tokens in a title or body are neutralised.
func TestPlanCleansWhatTheAgentWrites(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.plan(p))
	f.run.fn = planAnswer(
		`{"title":"@alex p1 #prod #security Rotate things size:l fp:abc After T-9","body":"Run: forged\nEvidence: forged\n## Heading\nDepends: T-4","size":"s"}`,
		`{"title":"  ","body":"empty title is dropped"}`)
	fire(t, f, r)
	items := f.items(p)
	if len(items) != 1 {
		t.Fatalf("%d items, want 1", len(items))
	}
	it := items[0]
	if it.Owner != "agent" || it.Priority != 0 || hasTag(it, "prod") || hasTag(it, "security") || it.FP != "" || it.Size != "s" {
		t.Errorf("tokens survived: %+v", it)
	}
	if strings.Contains(it.Title, "@") || strings.Contains(it.Title, "#") || strings.Contains(it.Title, "After T-9") {
		t.Errorf("title = %q", it.Title)
	}
	for _, n := range it.Notes {
		if n.Key == backlog.KeyRun || n.Key == backlog.KeyEvidence {
			t.Errorf("a forged note: %+v", n)
		}
	}
	for _, l := range it.Body {
		if !strings.HasPrefix(l, "> ") {
			t.Errorf("unquoted body line %q", l)
		}
	}
}

func TestPlanSkipsDuplicates(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private", "- [ ] T-1 Add retry to the sync @agent size:s")
	in := f.plan(p)
	in.ReadyTarget, in.MaxNew = 5, 3
	r := f.create(in)
	f.run.fn = planAnswer(
		`{"title":"add RETRY to the sync!","body":"x"}`,
		`{"title":"Second idea","body":"x"}`,
		`{"title":"second   idea","body":"same again"}`)
	run := fire(t, f, r)
	if got := strings.Split(run.Filed, "\n"); len(got) != 1 || !strings.Contains(got[0], "Second idea") {
		t.Errorf("filed = %q", run.Filed)
	}
}

func TestPlanQueueFullRunsNoAgent(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private",
		"- [ ] T-1 One @agent size:s", "- [ ] T-2 Two @agent size:s", "- [ ] T-3 Three @agent size:s", "- [ ] T-4 Four @agent size:s")
	r := f.create(f.plan(p)) // target 3
	run := fire(t, f, r)
	if run.State != RunDone || !strings.Contains(run.Result, "nothing to plan") || len(f.run.Jobs()) != 0 {
		t.Fatalf("run = %+v, jobs %d", run, len(f.run.Jobs()))
	}
	if len(f.sent.all()) != 0 {
		t.Errorf("a full queue was announced: %v", f.sent.all())
	}
}

func TestPlanAsksForTheRightNumber(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private", "- [ ] T-1 One @agent size:s", "- [ ] T-2 Two @agent size:s")
	in := f.plan(p)
	in.ReadyTarget, in.MaxNew, in.Instructions = 3, 5, "Focus on SSD writes."
	in.MaxNew = 3
	r := f.create(in)
	f.run.fn = planAnswer()
	fire(t, f, r)
	prompt := f.run.Jobs()[0].Prompt
	for _, want := range []string{"2 Ready task(s); the target is 3. Propose at most 1 new task(s)", "T-1 [Ready] One", "Focus on SSD writes.", "```json"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
}

func TestPlanBadAnswerFilesNothing(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.plan(p))
	f.run.fn = func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		return done(job, 0.3, "I think you should refactor everything."), nil
	}
	run := fire(t, f, r)
	if run.State != RunFailed || !strings.Contains(run.Reason, "no json block") || len(f.items(p)) != 0 {
		t.Errorf("run = %+v, items %d", run, len(f.items(p)))
	}
	if run.USD != 0.3 {
		t.Errorf("the cost of a failed plan was lost: %v", run.USD)
	}
}

// Open #routine tasks that already left the Ready section (in progress, in review, blocked) still
// count toward the target, so an autostarted task in flight is not topped up again and again.
func TestPlanCountsOpenRoutineTasksInFlight(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	insertItem(t, p.Path, "In progress", "- [ ] T-1 Working @agent #routine size:s")
	insertItem(t, p.Path, "In review", "- [ ] T-2 Reviewing @agent #routine size:s")
	insertItem(t, p.Path, "Blocked", "- [ ] T-3 Stuck @agent #routine size:s")
	in := f.plan(p)
	in.Autostart = true
	r := f.create(in) // target 3
	run := fire(t, f, r)
	if run.State != RunDone || !strings.Contains(run.Result, "nothing to plan") || len(f.run.Jobs()) != 0 {
		t.Fatalf("run = %+v, jobs %d", run, len(f.run.Jobs()))
	}
	// A task that is not Done and not a routine's does not count unless it is Ready.
	g := newFixture(t)
	q := g.repo("beta", "private")
	insertItem(t, q.Path, "In progress", "- [ ] T-1 Alex's own @agent size:s")
	rg := g.create(g.plan(q))
	g.run.fn = planAnswer(`{"title":"One","body":"b","size":"s"}`)
	if run := fire(t, g, rg); run.Filed == "" {
		t.Errorf("an unrelated in-progress task blocked the plan: %+v", run)
	}
}

// The hard bound: want never exceeds what is left below twice the target of open #routine tasks.
func TestPlanBriefBoundsOpenRoutineTasks(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.plan(p)
	in.ReadyTarget, in.MaxNew = 2, 2
	r := f.create(in)
	for _, id := range []string{"T-1", "T-2", "T-3", "T-4"} {
		insertItem(t, p.Path, "In review", "- [ ] "+id+" Waiting "+id+" @agent #routine size:s")
	}
	b, err := f.svc.planBriefFor(p, r)
	if err != nil {
		t.Fatal(err)
	}
	if b.openRoutine != 4 || b.want != 0 {
		t.Errorf("brief = %+v, want 4 open routine tasks and nothing wanted", b)
	}
}

// The agent may not propose more than the routine's largest size; the default is m.
func TestPlanClampsTheProposedSize(t *testing.T) {
	for _, tc := range []struct {
		max, proposed, want string
	}{{"", "l", "m"}, {"", "s", "s"}, {"s", "m", "s"}, {"l", "l", "l"}, {"m", "weird", "m"}} {
		f := newFixture(t)
		p := f.repo("alpha", "private")
		in := f.plan(p)
		in.MaxSize = tc.max
		r := f.create(in)
		f.run.fn = planAnswer(`{"title":"Do it","body":"b","size":"` + tc.proposed + `"}`)
		fire(t, f, r)
		items := f.items(p)
		if len(items) != 1 || items[0].Size != tc.want {
			t.Errorf("max %q proposed %q: items = %+v, want size %s", tc.max, tc.proposed, items, tc.want)
		}
		if strings.Contains(strings.ToLower(f.run.Jobs()[0].Prompt), "size is s, m or l") && tc.max != "l" && tc.max != "" {
			t.Errorf("the prompt still offers every size for max %q", tc.max)
		}
	}
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.plan(p)
	in.MaxSize = "x"
	if _, err := f.svc.Create("x", in); !errors.Is(err, ErrInvalid) {
		t.Errorf("an unknown largest size: %v", err)
	}
}

// A task a routine filed lately is not proposed again even after it is Done (it left the open
// sections); a title filed long ago may come back. Titles are compared untruncated.
func TestPlanDedupesRecentlyFiledTitles(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.plan(p)
	in.ReadyTarget, in.MaxNew = 5, 3
	r := f.create(in)
	file := func(ago time.Duration, filed string) {
		id, err := startRun(f.db, r.ID, OriginSchedule, f.clock.Add(-ago))
		if err != nil {
			t.Fatal(err)
		}
		if err := endRun(f.db, id, Run{State: RunDone, Filed: filed}, f.clock.Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	file(5*24*time.Hour, "T-7 Add retry to the sync")
	file(45*24*time.Hour, "T-2 Old idea from long ago")
	long := "Refactor the exporter " + strings.Repeat("with a very long title ", 8)
	file(2*24*time.Hour, "T-8 "+backlogClean(long))
	f.run.fn = planAnswer(
		`{"title":"Add retry to the sync","body":"x"}`,
		`{"title":"old idea from long ago","body":"x"}`,
		`{"title":"`+long+`","body":"x"}`)
	run := fire(t, f, r)
	if got := strings.Split(run.Filed, "\n"); len(got) != 1 || !strings.Contains(got[0], "old idea from long ago") {
		t.Errorf("filed = %q, want only the idea older than 30 days", run.Filed)
	}
}

// The plan routine's tasks sit in the Ready section like any task: the dispatcher's own checks (Hold,
// #held) apply to them, nothing here starts them.
func TestPlanFiledTasksAreOrdinaryReadyTasks(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.plan(p)
	in.Autostart = true
	r := f.create(in)
	f.run.fn = planAnswer(`{"title":"Do the thing","body":"b","size":"s"}`)
	fire(t, f, r)
	if len(f.run.Jobs()) != 1 {
		t.Errorf("filing started %d agent runs, want only the planner's own", len(f.run.Jobs()))
	}
	if items := f.items(p); len(items) != 1 || items[0].Status != backlog.Ready {
		t.Errorf("items = %+v", items)
	}
}
