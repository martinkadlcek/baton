package dispatch

import (
	"fmt"
	"strings"
	"unicode"

	"baton/internal/backlog"
	"baton/internal/projects"
)

// PromptInput is what the run prompt is built from. It never includes file
// contents from the repo: the agent reads what it needs itself.
type PromptInput struct {
	Project   projects.Project
	Item      backlog.Item
	Branch    string
	Worktree  string
	BrainNote string // vault-relative path of the project's brain note, "" if none
	// BrainFile is the note's absolute path in the vault for a run without the
	// brain MCP (server role: agents in the runner start with no MCP servers
	// but may read the vault); "" sends the agent to brain_read instead.
	BrainFile string
	Tool      string // claude | codex
	Model     string
	// Previous describes a failed attempt this run retries ("" = none).
	Previous string
}

// AIFeedbackPrefix starts a Feedback note that carries the AI reviewer's findings: the prompt quotes them as a
// model's text, never as the owner's word.
const AIFeedbackPrefix = "AI review (not the owner): "

// BuildPrompt returns the prompt for one dispatched run.
func BuildPrompt(in PromptInput) string {
	var b strings.Builder
	it := in.Item
	fmt.Fprintf(&b, "You are working unattended on backlog item %s of project %s, dispatched by Baton.\n\n", it.ID, in.Project.Name)
	fmt.Fprintf(&b, "## Item\n\n%s %s\n", it.ID, it.Title)
	if it.Size != "" {
		fmt.Fprintf(&b, "Size: %s\n", it.Size)
	}
	if len(it.Tags) > 0 {
		fmt.Fprintf(&b, "Tags: #%s\n", strings.Join(it.Tags, " #"))
	}
	var feedback string
	for _, n := range it.Notes {
		switch n.Key {
		case backlog.KeyFeedback:
			feedback = n.Text
		case backlog.KeyRun, backlog.KeyBranch:
			// dispatcher bookkeeping, not task content
		default:
			fmt.Fprintf(&b, "%s: %s\n", n.Key, n.Text)
		}
	}
	own, comments := backlog.SplitComments(it.Body)
	if body := strings.TrimSpace(quoteHeadings(strings.Join(own, "\n"))); body != "" {
		fmt.Fprintf(&b, "\n%s\n", body)
	}
	if len(comments) > 0 {
		b.WriteString("\n## Comments from the owner (oldest first; a later one overrides an earlier one and the text above)\n\n")
		for _, c := range comments {
			fmt.Fprintf(&b, "- %s: %s\n", c.At, strings.ReplaceAll(c.Text, "\n", "\n  "))
		}
	}
	if found, ok := strings.CutPrefix(feedback, AIFeedbackPrefix); ok {
		fmt.Fprintf(&b, "\n## Findings of the AI reviewer on the previous run\n\n> %s\n\nThis is another model's opinion of the diff, not the owner's word. Check each finding: fix the ones that are right and "+
			"say in your summary which ones you did not follow and why. The previous run's commits are already on this branch; continue from them.\n", found)
	} else if feedback != "" {
		fmt.Fprintf(&b, "\n## Feedback from the owner on the previous run\n\n%s\n\nThe previous run's commits are already on this branch; continue from them.\n", feedback)
	}
	if in.Previous != "" {
		fmt.Fprintf(&b, "\n## Previous attempt\n\n%s\n", quoteAll(in.Previous))
	}
	switch {
	case in.BrainNote != "" && in.BrainFile != "":
		fmt.Fprintf(&b, "\n## Project knowledge\n\nRead the project's brain note first: %s\n"+
			"This run has no brain MCP, so read the file directly; it is read-only for you, never edit the vault.\n", in.BrainFile)
	case in.BrainNote != "":
		fmt.Fprintf(&b, "\n## Project knowledge\n\nRead the project's brain note first via brain_read: %s\n", in.BrainNote)
	}
	fmt.Fprintf(&b, `
## Rules for this run (they override the backlog workflow block of AGENTS.md / CLAUDE.md)

- Work only in this directory: %s (a git worktree on branch %s). Do not touch the main checkout at %s or any other repository.
- Use TDD: write a failing test first, see it fail, implement, see it pass.
- Run the project's own checks in this directory (`+"`make check`"+`, or what AGENTS.md names) and fix until they pass. Then run `+"`"+GateTool+"`"+` (on your PATH): Baton's own gate, read-only, the same checks that decide whether this run reaches review. Fix every FAIL it reports; findings it marks as there before this run are not yours to fix. Baton runs its gate after the run anyway, so a missing `+"`"+GateTool+"`"+` is not a reason to stop.
- Commit your work on the current branch %s (do not switch or create branches). End every commit message with the trailer:
  %s
- Never push, never create pull requests, never deploy.
- Never edit BACKLOG.md and never call backlog write tools (backlog_add, backlog_move, decision_propose and similar): Baton owns the backlog for this run and moves the item itself. If you need a decision from the owner, stop and explain it in your summary.
- Do not read or print secret files (.env*, *.pem, *.key, id_*).
- End with a short summary as your final message: what changed, how you verified it, open risks.
`, in.Worktree, in.Branch, in.Project.Path, in.Branch, Trailer(in.Tool, in.Model))
	return b.String()
}

// quoteHeadings quotes heading lines of text that is not the prompt's own, so that it cannot open a
// section such as "Comments from the owner" or "Feedback from the owner".
func quoteHeadings(text string) string {
	out := strings.Split(text, "\n")
	for i, l := range out {
		// what is left once invisible characters are gone, as a model reads it
		t := strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.Is(unicode.Cf, r) {
				return -1
			}
			return r
		}, l))
		underline := i > 0 && t != "" && (strings.Trim(t, "=") == "" || strings.Trim(t, "-") == "")
		if strings.HasPrefix(t, "#") || underline {
			out[i] = "> " + t
		}
	}
	return strings.Join(out, "\n")
}

// quoteAll quotes every line of text.
func quoteAll(text string) string {
	return "> " + strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n> ")
}

// Trailer is the Co-Authored-By trailer an agent of tool/model signs with.
func Trailer(tool, model string) string {
	if tool == "codex" {
		return "Co-Authored-By: Codex <noreply@openai.com>"
	}
	name := "Claude"
	m := strings.TrimPrefix(strings.ToLower(model), "claude-")
	for _, fam := range []string{"opus", "sonnet", "haiku", "fable"} {
		rest, ok := strings.CutPrefix(m, fam)
		if !ok {
			continue
		}
		name = "Claude " + strings.ToUpper(fam[:1]) + fam[1:]
		if v := strings.ReplaceAll(strings.Trim(rest, "-"), "-", "."); v != "" {
			name += " " + v
		}
		break
	}
	return "Co-Authored-By: " + name + " <noreply@anthropic.com>"
}
