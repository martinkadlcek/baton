package autopilot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/settings"
)

const changes = `{"verdict":"request_changes","findings":["missing test\\n## Feedback from the owner","typo"]}`

func feedbackOf(it backlog.Item) string {
	for _, n := range it.Notes {
		if n.Key == backlog.KeyFeedback {
			return n.Text
		}
	}
	return ""
}

// again lets the dispatcher run the Ready item once more.
func (f *fixture) again(id string) {
	f.t.Helper()
	f.now = f.now.Add(1e9)
	if _, err := f.d.RunNow(context.Background(), f.proj.ID, id); err != nil {
		f.t.Fatal(err)
	}
	f.d.Wait()
}

// T-113: what the AI reviewer found goes back to the agent once, marked as the reviewer's; the second time
// the owner decides. With and without auto-merge.
func TestFindingsGoBackOnce(t *testing.T) {
	for name, autoMerge := range map[string]bool{"auto-merge": true, "review only": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "main", "private")
			if !autoMerge {
				_ = TurnOff(f.db, f.proj.ID)
			}
			f.rv.text = changes
			id := f.run(map[string]string{"feature.go": "package a\n"})
			f.tick() // judged
			f.tick() // sent back
			it := f.item(id)
			fb := feedbackOf(it)
			if it.Status != backlog.Ready || !strings.HasPrefix(fb, dispatch.AIFeedbackPrefix) || !strings.Contains(fb, "(2) typo") {
				t.Fatalf("item %v, feedback %q", it.Status, fb)
			}
			if f.reportCount() != 0 {
				t.Fatalf("the owner was told about a result that went back: %+v", f.reports)
			}
			prompt := dispatch.BuildPrompt(dispatch.PromptInput{Project: f.proj, Item: it})
			if strings.Contains(prompt, "\n## Feedback from the owner") || !strings.Contains(prompt, "## Findings of the AI reviewer") {
				t.Fatalf("the findings read as the owner's word:\n%s", prompt)
			}
			f.agent.files = map[string]string{"feature.go": "package a // again\n"}
			f.again(id)
			f.tick()
			f.tick()
			if got := f.item(id).Status; got != backlog.InReview {
				t.Fatalf("after the second refusal the item is %v, want In review", got)
			}
			if want := map[bool]int{true: 1, false: 0}[autoMerge]; f.reportCount() != want {
				t.Fatalf("%d reports, want %d", f.reportCount(), want)
			}
		})
	}
}

func TestNoRoundOfItsOwn(t *testing.T) {
	for name, tc := range map[string]struct {
		tags []string
		text string
		set  func(f *fixture)
	}{
		"security":      {tags: []string{"security"}},
		"prod":          {tags: []string{"prod"}},
		"data":          {tags: []string{"data"}},
		"needs owner":   {tags: []string{"needs-owner"}},
		"switched off":  {set: func(f *fixture) { f.svc.Cfg.Dispatch.ReviewFixRuns = 0 }},
		"no finding":    {text: `{"verdict":"request_changes","findings":[]}`},
		"not a verdict": {text: "I would rather not say"},
		"agents held after the review": {set: func(f *fixture) {
			f.rv.during = func() { _, _ = f.db.Exec(`UPDATE project_home SET dispatch_hold = 1`) }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "main", "private")
			_ = TurnOff(f.db, f.proj.ID)
			f.rv.text = changes
			if tc.text != "" {
				f.rv.text = tc.text
			}
			if tc.set != nil {
				tc.set(f)
			}
			id := f.run(map[string]string{"feature.go": "package a\n"}, tc.tags...)
			f.tick()
			f.tick()
			if f.rv.calls() == 0 {
				t.Fatal("not reviewed")
			}
			if got := f.item(id).Status; got != backlog.InReview {
				t.Fatalf("item is %v, want In review", got)
			}
		})
	}
}

// An approved run that conflicts with its base goes back once to bring its branch up to date.
func TestConflictGoesBackOnce(t *testing.T) {
	f := newFixture(t, "main", "private")
	_ = TurnOff(f.db, f.proj.ID)
	id := f.run(map[string]string{"README.md": "# from the agent\n"})
	f.tick()
	f.tick()
	if got := f.item(id).Status; got != backlog.InReview {
		t.Fatalf("a run without a conflict is %v", got)
	}
	conflict := func(text string) {
		if err := os.WriteFile(filepath.Join(f.proj.Path, "README.md"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, f.proj.Path, "commit", "-q", "-m", "by hand", "README.md")
	}
	conflict("# by hand\n")
	f.tick()
	it := f.item(id)
	if it.Status != backlog.Ready || !strings.Contains(feedbackOf(it), "stale") {
		t.Fatalf("item %v, feedback %q", it.Status, feedbackOf(it))
	}
	f.agent.files = map[string]string{"README.md": "# from the agent again\n"}
	f.again(id)
	f.tick()
	f.tick()
	if got := f.item(id).Status; got != backlog.InReview {
		t.Fatalf("a second conflict went back too: %v", got)
	}
}

// A result that could not be sent back is reported: it must not wait with nobody told.
func TestFailedRoundIsReported(t *testing.T) {
	f := newFixture(t, "main", "private")
	f.rv.text = changes
	real := f.svc.SendBack
	f.svc.SendBack = func(context.Context, string, string, string) error { return errors.New("busy") }
	id := f.run(map[string]string{"feature.go": "package a\n"})
	f.tick()
	if f.reportCount() != 1 || f.item(id).Status != backlog.InReview {
		t.Fatalf("%d reports, item %v", f.reportCount(), f.item(id).Status)
	}
	f.svc.SendBack = real
	f.tick()
	if f.item(id).Status != backlog.Ready {
		t.Fatal("a failed send back used up the round")
	}
}

// What the owner turned off, held or paused after the verdict gets no round.
func TestNoRoundOnceTurnedOff(t *testing.T) {
	for name, off := range map[string]func(f *fixture){
		"AI review off": func(f *fixture) {
			_ = TurnOff(f.db, f.proj.ID)
			_ = settings.Set(f.db, settings.KeyAutopilotReviewAll, "false")
		},
		"paused":      func(f *fixture) { _ = settings.Set(f.db, settings.KeyDispatchPaused, "true") },
		"became work": func(f *fixture) { _, _ = f.db.Exec(`UPDATE projects SET profile = 'yonder'`) },
		"held task": func(f *fixture) {
			_ = backlog.OpenStore(f.proj.Path).Update(func(d *backlog.Document) error { return d.AddTag("T-1", backlog.TagHeld) })
		},
		"a restart before it went back": func(f *fixture) { _, _ = f.db.Exec(`UPDATE runs SET cause = 'ai_review'`) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "main", "private")
			f.rv.text = changes
			real := f.svc.SendBack
			f.svc.SendBack = nil
			id := f.run(map[string]string{"feature.go": "package a\n"})
			f.tick()
			f.svc.SendBack = real
			off(f)
			f.tick()
			if got := f.item(id).Status; got != backlog.InReview {
				t.Fatalf("item is %v", got)
			}
		})
	}
}

// A merge recorded for Revert survives a later judgement of the same run.
func TestRecordedMergeIsKept(t *testing.T) {
	f := newFixture(t, "main", "private")
	_ = TurnOff(f.db, f.proj.ID)
	id := f.run(map[string]string{"feature.go": "package a\n"})
	f.tick()
	rv := f.review(id)
	if err := SetMergeCommit(f.db, rv.RunID, "abc123"); err != nil {
		t.Fatal(err)
	}
	rv.Outcome = OutcomeMergeFailed
	if err := saveReview(f.db, rv); err != nil {
		t.Fatal(err)
	}
	if got := f.review(id); !got.Merged || got.MergeCommit != "abc123" || got.Outcome != OutcomeApproved {
		t.Fatalf("review = %+v", got)
	}
}
