package telegram

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/orchestrator"
	"baton/internal/restrict"
)

// policyCase is one configuration of what stays out of Telegram: the work profile name and restricted
// terms, the profile that must be hidden, text that must be hidden and text that must not be.
type policyCase struct {
	name        string
	workName    string
	terms       []string
	workProfile string   // a project of this profile is a work project
	hidden      []string // text that mentions a restricted term ("" = none in this configuration)
	visible     []string // text that is ordinary here
}

func (c policyCase) config() config.Config {
	return config.Config{WorkProfileName: c.workName, RestrictedTerms: c.terms}
}

var policyCases = []policyCase{
	{"owner (yonder)", "yonder", []string{"yonder"}, "yonder",
		[]string{"Sync Yonder prices", "yonder api"}, []string{"Sync Globex prices", "work plan"}},
	{"other employer (acme, globex)", "acme", []string{"globex"}, "acme",
		[]string{"Sync Globex prices", "the ACME feed"}, []string{"Sync Yonder prices", "work plan"}},
	{"default config", "", nil, "work",
		nil, []string{"Sync Yonder prices", "work plan", "the acme feed"}},
}

// TestSafeTitlePolicies: a title that mentions a restricted term is hidden, any other is not, whatever
// the configured names are.
func TestSafeTitlePolicies(t *testing.T) {
	for _, c := range policyCases {
		t.Run(c.name, func(t *testing.T) {
			pol := c.config().Policy()
			for _, s := range c.hidden {
				if got := safeTitle(pol, s, 60); got != "(hidden)" {
					t.Errorf("safeTitle(%q) = %q, want it hidden", s, got)
				}
			}
			for _, s := range c.visible {
				if got := safeTitle(pol, s, 60); got != s {
					t.Errorf("safeTitle(%q) = %q, want it shown", s, got)
				}
			}
		})
	}
	t.Run("zero policy", func(t *testing.T) {
		// A zero Policy knows no term (nothing to match) but fails closed on projects: see
		// TestZeroPolicyFailsClosed.
		if got := safeTitle(restrict.Policy{}, "Sync Yonder prices", 60); got != "Sync Yonder prices" {
			t.Errorf("safeTitle with a zero policy = %q", got)
		}
	})
}

// TestFactsPolicies: a work project is only counted, text that mentions a restricted term never reaches
// the prompt or /status, and nothing else is hidden; the same for any configured names.
func TestFactsPolicies(t *testing.T) {
	for _, c := range policyCases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.svc.Cfg.WorkProfileName, e.svc.Cfg.RestrictedTerms = c.workName, c.terms
			titles := []string{"plain item"}
			if len(c.hidden) > 0 {
				titles = append(titles, c.hidden[0])
			}
			titles = append(titles, c.visible[0])
			e.project("alpha", titles...)
			secret := e.project("secret-tool", "work thing")
			if _, err := e.db.Exec(`UPDATE projects SET profile = ? WHERE id = ?`, c.workProfile, secret.ID); err != nil {
				t.Fatal(err)
			}
			f, err := FactsSource{DB: e.db, Svc: e.svc, Cfg: e.svc.Cfg, Now: func() time.Time { return e.now }}.Build()
			if err != nil {
				t.Fatal(err)
			}
			prompt, short := f.Prompt(), f.Short(orchestrator.LangEN)
			leaks := []string{"secret-tool", "work thing"}
			leaks = append(leaks, c.hidden...)
			for _, s := range leaks {
				if strings.Contains(prompt, s) || strings.Contains(short, s) {
					t.Errorf("%q leaked:\n%s\n%s", s, prompt, short)
				}
			}
			for _, want := range []string{fmt.Sprintf("alpha: %d", len(titles)), "plain item", c.visible[0], "Work projects (1): 1 open items, no details"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("prompt lacks %q:\n%s", want, prompt)
				}
			}
			if len(c.hidden) > 0 && !strings.Contains(prompt, "(hidden)") {
				t.Errorf("a hidden title is not marked:\n%s", prompt)
			}
			if strings.Contains(prompt+short, c.workProfile+" project") {
				t.Errorf("the configured name reaches the model:\n%s\n%s", prompt, short)
			}
			if !strings.Contains(short, "Work 1") {
				t.Errorf("short = %q", short)
			}
		})
	}
}

// TestInformerPolicies: an event of a work project is announced by item id only, a Mac command for
// one by its outcome only, and the words go out without the configured names.
func TestInformerPolicies(t *testing.T) {
	for _, c := range policyCases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			pol := c.config().Policy()
			work := e.project("alpha")
			priv := e.project("beta")
			if _, err := e.db.Exec(`UPDATE projects SET profile = ?, name = 'Real Employer Name' WHERE id = ?`, c.workProfile, work.ID); err != nil {
				t.Fatal(err)
			}
			e.satMac("dev1", "shop", "Real Employer Project", c.workProfile, true, "T-1", "x")
			e.satMac("dev1", "priv", "Priv", "private", true, "T-1", "x")
			inf := &Informer{DB: e.db, Pol: pol, Log: e.log}

			got := inf.describe(events.Event{ProjectID: work.ID, Text: "T-1 secret title ready for review ($0.10, run r-1)"})
			if got != "a work project T-1" {
				t.Errorf("work project event = %q", got)
			}
			got = inf.describe(events.Event{ProjectID: priv.ID, Text: "T-2 fine title ready for review ($0.10, run r-2)"})
			if !strings.HasPrefix(got, "beta T-2 fine title") {
				t.Errorf("private project event = %q", got)
			}
			for _, s := range c.hidden {
				if got := inf.describe(events.Event{ProjectID: priv.ID, Text: "T-3 " + s + " blocked"}); strings.Contains(got, s) || !strings.Contains(got, "(hidden)") {
					t.Errorf("event mentioning %q = %q", s, got)
				}
			}
			for _, s := range c.visible {
				if got := inf.describe(events.Event{ProjectID: priv.ID, Text: "T-4 " + s + " blocked"}); !strings.Contains(got, s) {
					t.Errorf("event mentioning %q = %q", s, got)
				}
			}

			if got := inf.commandLine("dev1", "dev1/shop", "add", "T-5 added: Secret migration"); got != "Mac command add for a work project: done" {
				t.Errorf("work command = %q", got)
			}
			if got := inf.commandLine("dev1", "dev1/priv", "merge", "merged baton/T-3-fine"); got != "Mac command merge: merged baton/T-3-fine" {
				t.Errorf("private command = %q", got)
			}
			if got := inf.commandLine("dev1", "dev1/priv", "merge", "merged baton/T-3-"+c.visible[0]); strings.Contains(got, "work project") {
				t.Errorf("private command called a work project: %q", got)
			}
			for _, s := range c.hidden {
				if got := inf.commandLine("dev1", "dev1/priv", "merge", "merged "+s); strings.Contains(got, s) {
					t.Errorf("command result leaks %q: %q", s, got)
				}
			}
		})
	}
}

// TestAutopilotReportPolicies: an autopilot report hides text that mentions a restricted term in the
// message and the merge line, and sends nothing for a restricted project.
func TestAutopilotReportPolicies(t *testing.T) {
	const link = "https://baton.example.test/#/board"
	for _, c := range policyCases {
		t.Run(c.name, func(t *testing.T) {
			pol := c.config().Policy()
			if _, _, ok := AutopilotMessage(AutopilotReport{Policy: pol, Outcome: "merged", Project: "shop", Restricted: true}, orchestrator.LangEN, link); ok {
				t.Error("a restricted report was composed")
			}
			if _, ok := MergeLine(AutopilotReport{Policy: pol, Outcome: "merged", Project: "shop", Restricted: true}); ok {
				t.Error("a restricted merge line was composed")
			}
			for _, s := range c.hidden {
				r := AutopilotReport{Policy: pol, Outcome: "not_approved", Project: "alpha", ItemID: "T-1", Title: s, Detail: s, Findings: []string{s}}
				_, body, ok := AutopilotMessage(r, orchestrator.LangEN, link)
				if !ok || strings.Contains(strings.ToLower(body), strings.ToLower(s)) || !strings.Contains(body, "(hidden)") {
					t.Errorf("message for %q = %q (ok %v)", s, body, ok)
				}
				r.Outcome = "merged"
				r.Summary = s
				line, ok := MergeLine(r)
				if !ok || strings.Contains(strings.ToLower(line), strings.ToLower(s)) {
					t.Errorf("merge line for %q = %q (ok %v)", s, line, ok)
				}
			}
			for _, s := range c.visible {
				r := AutopilotReport{Policy: pol, Outcome: "not_approved", Project: "alpha", ItemID: "T-1", Title: s}
				if _, body, ok := AutopilotMessage(r, orchestrator.LangEN, link); !ok || !strings.Contains(body, s) {
					t.Errorf("message for %q = %q (ok %v)", s, body, ok)
				}
			}
		})
	}
}

// TestMergeNamesPolicies: a Revert button and the plain fallback leave out a project name or item id
// that mentions a restricted term, and keep the others.
func TestMergeNamesPolicies(t *testing.T) {
	for _, c := range policyCases {
		t.Run(c.name, func(t *testing.T) {
			pol := c.config().Policy()
			q := mergeQueue{Entries: []MergeEntry{{ReviewID: 1, Project: "alpha", Item: "T-1 " + c.visible[0], Line: "alpha T-1: ok."}}}
			for i, s := range c.hidden {
				q.Entries = append(q.Entries, MergeEntry{ReviewID: int64(i + 2), Project: s + "-x", Item: "T-9 " + s, Line: "(hidden) T-9: (hidden)."})
			}
			text, kb := composeMerges(pol, q, orchestrator.LangEN, "")
			plain := plainMerges(pol, q, orchestrator.LangEN, "")
			for _, s := range []string{text, plain, kbText(kb)} {
				for _, h := range c.hidden {
					if strings.Contains(strings.ToLower(s), strings.ToLower(h)) {
						t.Errorf("%q named in %q", h, s)
					}
				}
			}
			if !strings.Contains(plain, "alpha") {
				t.Errorf("a plain project name is missing: %q", plain)
			}
		})
	}
}

func kbText(m *Markup) string {
	var b strings.Builder
	for _, row := range m.Rows {
		for _, btn := range row {
			b.WriteString(btn.Text + " " + btn.Data + "\n")
		}
	}
	return b.String()
}

// TestZeroPolicyFailsClosed: without a policy every project that has a profile is a work project, so
// the informer and the facts name none of them.
func TestZeroPolicyFailsClosed(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.satMac("dev1", "priv", "Priv", "private", true, "T-1", "x")
	inf := &Informer{DB: e.db, Log: e.log} // no Pol
	if got := inf.describe(events.Event{ProjectID: p.ID, Text: "T-1 secret title ready"}); got != "a work project T-1" {
		t.Errorf("event = %q", got)
	}
	if got := inf.commandLine("dev1", "dev1/priv", "merge", "merged x"); got != "Mac command merge for a work project: done" {
		t.Errorf("command = %q", got)
	}
	if !(restrict.Policy{}).IsWork("private") || (restrict.Policy{}).IsWork("") {
		t.Error("a zero policy is not fail-closed on profiles")
	}
	// A report with the zero policy still carries no restricted project's text when flagged.
	if _, _, ok := AutopilotMessage(AutopilotReport{Outcome: "merged", Project: "shop", Restricted: true}, orchestrator.LangEN, ""); ok {
		t.Error("a restricted report was composed")
	}
}
