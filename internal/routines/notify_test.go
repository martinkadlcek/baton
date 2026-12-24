package routines

import (
	"context"
	"errors"
	"strings"
	"testing"

	"baton/internal/dispatch"
	"baton/internal/notify"
)

func TestReportNotification(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	f.run.fn = func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		return done(job, 0.9, "BTC looks range bound.\n\n"+strings.Repeat("More detail. ", 100)), nil
	}
	fire(t, f, r)
	msgs := f.sent.all()
	if len(msgs) != 1 {
		t.Fatalf("messages = %v", msgs)
	}
	m := msgs[0]
	if !strings.Contains(m, "Routine: Weekly research (alpha)") || !strings.Contains(m, "report ready: BTC looks range bound.") || !strings.HasSuffix(m, "https://baton.example.invalid/routines") {
		t.Errorf("message = %q", m)
	}
	// What the Telegram sender delivers: at most 500 characters, and only the public host stays a link.
	tg := notify.Telegram{Host: "baton.example.invalid"}
	text := tg.Format("Baton", strings.TrimPrefix(m, "Baton\n"))
	if n := len([]rune(text)); n > 500 {
		t.Errorf("%d characters", n)
	}
	if !strings.Contains(text, "https://baton.example.invalid/routines") {
		t.Errorf("the link is gone from %q", text)
	}
}

// A Yonder project's routine says nothing out of Baton, whatever it does.
func TestYonderProjectNeverSendsAnything(t *testing.T) {
	for _, tc := range []struct {
		name, profile, project string
	}{
		{"yonder profile", "yonder", "tools"},
		{"yonder in the name", "private", "yonder-tools"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo(tc.project, tc.profile)
			rep := f.create(f.report(p))
			pl := f.create(f.plan(p))
			f.run.fn = func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
				if job.RoutineID == pl.ID {
					return done(job, 0.1, "```json\n{\"tasks\":[{\"title\":\"A task\"}]}\n```"), nil
				}
				return done(job, 0.1, "a report"), nil
			}
			fire(t, f, rep)
			fire(t, f, pl)
			f.run.fn = func(dispatch.RoutineJob) (dispatch.RoutineResult, error) {
				return dispatch.RoutineResult{}, errors.New("boom")
			}
			fire(t, f, rep)
			if msgs := f.sent.all(); len(msgs) != 0 {
				t.Errorf("messages = %v", msgs)
			}
			if got := f.runsOf(rep.ID); len(got) != 2 || got[0].State != RunFailed || got[1].Result != "a report" {
				t.Errorf("the results are still kept in Baton: %+v", got)
			}
		})
	}
}

func TestResultThatMentionsYonderIsNotQuoted(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	f.run.fn = func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		return done(job, 0.1, "Compare with the Yonder rollout plan."), nil
	}
	fire(t, f, r)
	msgs := f.sent.all()
	if len(msgs) != 1 || strings.Contains(strings.ToLower(msgs[0]), "yonder") || !strings.Contains(msgs[0], "details in the browser") {
		t.Errorf("messages = %v", msgs)
	}
}

func TestFailureIsAnnouncedOnceUntilItRecovers(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	fail := func(dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		return dispatch.RoutineResult{}, errors.New("boom")
	}
	f.run.fn = fail
	fire(t, f, r)
	fire(t, f, r)
	fire(t, f, r)
	if msgs := f.sent.all(); len(msgs) != 1 || !strings.Contains(msgs[0], "failed: boom") {
		t.Fatalf("after three failures: %v", msgs)
	}
	f.run.fn = nil
	fire(t, f, r)
	f.run.fn = fail
	fire(t, f, r)
	if msgs := f.sent.all(); len(msgs) != 3 {
		t.Errorf("a failure after a success must be announced again: %v", msgs)
	}
}

func TestSendFailureIsNotFatal(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	f.sent.err = errors.New("telegram down")
	if run := fire(t, f, r); run.State != RunDone {
		t.Errorf("run = %+v", run)
	}
	f.svc.Send = nil
	if run := fire(t, f, r); run.State != RunDone {
		t.Errorf("run = %+v", run)
	}
}

func TestNoLinkWhenNoPublicHost(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	f.svc.Link = ""
	fire(t, f, r)
	if msgs := f.sent.all(); len(msgs) != 1 || strings.Contains(msgs[0], "http") {
		t.Errorf("messages = %v", msgs)
	}
	_ = context.Background
}

// A plan that filed tasks sends no message of its own (every project's plan runs in the morning): the
// digest counts the tasks. A report and a plan that failed are still told.
func TestPlansAreCountedInTheDigestNotAnnounced(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	pl := f.create(f.plan(p))
	rep := f.create(f.report(p))
	answer := "```json\n{\"tasks\":[{\"title\":\"A task\"},{\"title\":\"Another one\"}]}\n```"
	f.run.fn = func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		if job.RoutineID == pl.ID {
			return done(job, 0.1, answer), nil
		}
		return done(job, 0.1, "a report"), nil
	}
	fire(t, f, pl)
	if msgs := f.sent.all(); len(msgs) != 0 {
		t.Fatalf("a plan sent %v", msgs)
	}
	if d := f.svc.runDigest(Routine{}); !strings.Contains(d.Result, "New tasks from plan routines (24 h): 2\n") {
		t.Errorf("digest:\n%s", d.Result)
	}
	fire(t, f, rep)
	if msgs := f.sent.all(); len(msgs) != 1 || !strings.Contains(msgs[0], "report ready: a report") {
		t.Fatalf("report = %v", msgs)
	}
	answer = "no list"
	fire(t, f, pl)
	if msgs := f.sent.all(); len(msgs) != 2 || !strings.Contains(msgs[1], "failed") {
		t.Fatalf("a failed plan = %v", msgs)
	}
}
