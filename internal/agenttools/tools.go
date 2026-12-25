package agenttools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/mcpserver"
	"baton/internal/projects"
)

const instructions = `Baton's tools for this run, bound to this run's project only.
brain_search and brain_read read the owner's knowledge vault (read-only).
backlog_add files a follow-up task into this project; it is held until the owner starts it (at most 5 per run).
decision_propose asks the owner a question with options and your recommendation (at most 2 per run); only the owner answers it.
Never use them to report the work of this run itself: Baton moves this run's item on its own.`

func ptr[T any](v T) *T { return &v }

// mcpServer is a fresh MCP server with exactly the tools of the grant.
func (s *Server) mcpServer(g *grant) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "batonrun", Title: "Baton (this run)", Version: "1"},
		&mcp.ServerOptions{Instructions: instructions, Logger: s.log()})
	names := Names(g.ReportOnly, g.NoBrain)
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)}
	write := &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)}
	if slices.Contains(names, ToolBrainSearch) {
		mcp.AddTool(srv, &mcp.Tool{Name: ToolBrainSearch, Annotations: read,
			Description: "Search the owner's knowledge vault (notes on projects, people, decisions, know-how) by words; returns note paths, titles and a matching line. At most 20 words. Read a note with brain_read."},
			func(ctx context.Context, _ *mcp.CallToolRequest, in searchArgs) (*mcp.CallToolResult, any, error) {
				return text(s.brainSearch(ctx, g, in))
			})
	}
	if slices.Contains(names, ToolBrainRead) {
		mcp.AddTool(srv, &mcp.Tool{Name: ToolBrainRead, Annotations: read,
			Description: "Read a note of the owner's knowledge vault by its vault-relative path (e.g. 02_Projects/X/X.md), up to 20000 characters per call; pass next_offset to continue."},
			func(_ context.Context, _ *mcp.CallToolRequest, in readArgs) (*mcp.CallToolResult, any, error) {
				return text(s.brainRead(g, in))
			})
	}
	if slices.Contains(names, ToolBacklogAdd) {
		mcp.AddTool(srv, &mcp.Tool{Name: ToolBacklogAdd, Annotations: write,
			Description: "File one follow-up task you found but must not do in this run into this run's project. It is held: it starts only when the owner says so. At most 5 per run."},
			func(_ context.Context, _ *mcp.CallToolRequest, in addArgs) (*mcp.CallToolResult, any, error) {
				return text(s.backlogAdd(g, in))
			})
	}
	if slices.Contains(names, ToolDecisionPropose) {
		mcp.AddTool(srv, &mcp.Tool{Name: ToolDecisionPropose, Annotations: write,
			Description: "Ask the owner a decision for this run's project: the question, the facts, at least two options and your recommendation. Only the owner answers it; carry on with other work. At most 2 per run."},
			func(_ context.Context, _ *mcp.CallToolRequest, in proposeArgs) (*mcp.CallToolResult, any, error) {
				return text(s.decisionPropose(g, in))
			})
	}
	s.addPlugins(srv, g)
	return srv
}

// text turns a tool body's answer into a result: an error becomes a tool error the agent can read.
func text(out string, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil, nil
}

type addArgs struct {
	Title    string   `json:"title" jsonschema:"short imperative title, one line"`
	Body     string   `json:"body,omitempty" jsonschema:"why and what, a few lines"`
	Size     string   `json:"size,omitempty" jsonschema:"s, m or l"`
	Priority int      `json:"priority,omitempty" jsonschema:"1 (highest) to 3; omit for none"`
	Tags     []string `json:"tags,omitempty" jsonschema:"only security, prod or data; omit for none"`
}

type proposeArgs struct {
	Title          string   `json:"title" jsonschema:"the question for the owner, one line"`
	Context        string   `json:"context" jsonschema:"facts the owner needs to decide, one or two sentences"`
	Options        []string `json:"options" jsonschema:"at least two options without letters"`
	Recommendation string   `json:"recommendation" jsonschema:"your recommended option by letter and the reason"`
	Priority       int      `json:"priority,omitempty" jsonschema:"1 (highest) to 3; omit for none"`
}

// errNotAllowed: a tool the grant does not include (defence in depth: the server does not register it).
var errNotAllowed = errors.New("not allowed in this run")

func (s *Server) project(g *grant) (projects.Project, error) {
	p, err := projects.Get(s.DB, g.ProjectID)
	if err != nil {
		return projects.Project{}, fmt.Errorf("project of this run: %w", err)
	}
	return p, nil
}

// Caps on what an agent files (the plan routine's caps for tasks).
const (
	maxTitle      = 100
	maxBodyLines  = 8
	maxBodyRunes  = 1200
	maxNote       = 600
	maxOption     = 200
	maxOptions    = 6
	maxRecommends = 400
)

// riskTagWords are the only tags an agent may add: each keeps a task from starting on its own and asks
// for the stronger review. They are also added when the title or body names them as a tag, as for a
// task filed from Telegram.
var riskTagWords = []string{"security", "prod", "data"}

// riskTags returns the risk tags the texts name as a tag ("#security", "#prod", "#data", any case,
// not as the start of a longer word such as "#production" or as part of a word such as "a#prod").
func riskTags(texts ...string) []string {
	var found []string
	for _, t := range texts {
		l := strings.ToLower(t)
		for i := 0; i < len(l); i++ {
			if l[i] != '#' || (i > 0 && !strings.ContainsRune(" \t\n([,;:", rune(l[i-1]))) {
				continue
			}
			for _, w := range riskTagWords {
				rest, ok := strings.CutPrefix(l[i+1:], w)
				if !ok || slices.Contains(found, w) {
					continue
				}
				if next, _ := utf8.DecodeRuneInString(rest); rest == "" || (!unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '_' && next != '-') {
					found = append(found, w)
				}
			}
		}
	}
	return found
}

// refusal is a refused write: msg goes back to the agent, code (a fixed phrase, never built from what
// the agent sent) goes into the audit event.
type refusal struct{ code, msg string }

func (r *refusal) Error() string { return r.msg }

func refuse(code, msg string) error { return &refusal{code: code, msg: msg} }

// codeOf is the audit code of a write's error.
func codeOf(err error) string {
	var r *refusal
	if errors.As(err, &r) {
		return r.code
	}
	return "failed"
}

// riskTagsOf merges the tags the agent asked for (only risk tags) with those its text names.
func riskTagsOf(in addArgs) ([]string, error) {
	tags := riskTags(in.Title, in.Body)
	for _, raw := range in.Tags {
		t := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
		if !slices.Contains(riskTagWords, t) {
			return nil, refuse("tag not allowed", "tag not allowed: only security, prod or data")
		}
		if !slices.Contains(tags, t) {
			tags = append(tags, t)
		}
	}
	return tags, nil
}

// taskItem is the item an agent's backlog_add files: a clean one-line title, the body as quoted
// lines (no line can read as a note, a dependency or another item), size and priority from their own
// fields only.
func taskItem(g *grant, in addArgs) (backlog.Item, error) {
	tags, err := riskTagsOf(in)
	if err != nil {
		return backlog.Item{}, err
	}
	title := backlog.CleanTitle(in.Title, maxTitle)
	if title == "" {
		return backlog.Item{}, refuse("empty title", "title is empty: pass a short one-line title")
	}
	it, err := mcpserver.NewTaskItem(title, "", in.Size, in.Priority)
	if err != nil {
		return backlog.Item{}, refuse("bad size or priority", "size must be s, m or l and priority 1, 2 or 3 (or omit them)")
	}
	it.Tags = append([]string{backlog.TagHeld, TagAgentProposed}, tags...)
	it.Owner = "agent"
	it.Body = append(backlog.QuoteBody(strings.Split(in.Body, "\n"), maxBodyLines, maxBodyRunes), "Filed by agent run "+g.RunID+".")
	return it, nil
}

// optionLetterRe is an option letter "(b)" inside an option's text: where the options are read back
// (Board, Telegram) it would start another option, so it becomes "[b]".
var optionLetterRe = regexp.MustCompile(`\(([A-Za-z])\)`)

// decisionItem is the item an agent's decision_propose files: every field one clean line, clipped;
// no option carries another option's letter.
func decisionItem(in proposeArgs) (backlog.Item, error) {
	if len(in.Options) > maxOptions {
		return backlog.Item{}, refuse("too many options", fmt.Sprintf("at most %d options", maxOptions))
	}
	opts := make([]string, 0, len(in.Options))
	for _, o := range in.Options {
		o = mcpserver.StripOptionLetter(backlog.CleanTitle(o, maxOption))
		opts = append(opts, strings.ReplaceAll(optionLetterRe.ReplaceAllString(o, "[$1]"), ";", ","))
	}
	it, err := mcpserver.NewDecisionItem(backlog.CleanTitle(in.Title, maxTitle), backlog.CleanTitle(in.Context, maxNote), opts,
		backlog.CleanTitle(in.Recommendation, maxRecommends), in.Priority)
	if err != nil {
		return backlog.Item{}, refuse("bad decision", "a decision needs a title, the context, at least two options, a recommendation and priority 1-3 or none")
	}
	return it, nil
}

func (s *Server) backlogAdd(g *grant, in addArgs) (string, error) {
	out, err := s.backlogAddChecked(g, in)
	if err != nil {
		s.refused(g, ToolBacklogAdd, codeOf(err), "")
	}
	return out, err
}

func (s *Server) backlogAddChecked(g *grant, in addArgs) (string, error) {
	if g.ReportOnly {
		return "", refuse("report-only run", errNotAllowed.Error())
	}
	it, err := taskItem(g, in)
	if err != nil {
		return "", err
	}
	if !g.take(ToolBacklogAdd) {
		return "", refuse("rate limit", fmt.Sprintf("this run may file at most %d tasks", MaxAdds))
	}
	p, err := s.project(g)
	if err != nil {
		g.giveBack(ToolBacklogAdd)
		return "", refuse("project unknown", "this run's project is not known to Baton")
	}
	added, err := actions.Add(actions.Deps{DB: s.DB, Now: s.Now}, p, it)
	if err != nil {
		g.giveBack(ToolBacklogAdd)
		s.log().Warn("agent tools: backlog_add", "run", g.RunID, "project", p.ID, "err", err)
		return "", refuse("backlog write failed", "Baton could not write the backlog; carry on and mention the follow-up in your summary")
	}
	s.audit(g, ToolBacklogAdd, added.ID)
	return fmt.Sprintf("Filed %s in %s, held until the owner starts it.", added.ID, p.Name), nil
}

func (s *Server) decisionPropose(g *grant, in proposeArgs) (string, error) {
	out, err := s.decisionProposeChecked(g, in)
	if err != nil {
		s.refused(g, ToolDecisionPropose, codeOf(err), "")
	}
	return out, err
}

func (s *Server) decisionProposeChecked(g *grant, in proposeArgs) (string, error) {
	if g.ReportOnly {
		return "", refuse("report-only run", errNotAllowed.Error())
	}
	it, err := decisionItem(in)
	if err != nil {
		return "", err
	}
	if !g.take(ToolDecisionPropose) {
		return "", refuse("rate limit", fmt.Sprintf("this run may propose at most %d decisions", MaxDecisions))
	}
	p, err := s.project(g)
	if err != nil {
		g.giveBack(ToolDecisionPropose)
		return "", refuse("project unknown", "this run's project is not known to Baton")
	}
	added, err := actions.Add(actions.Deps{DB: s.DB, Now: s.Now}, p, it)
	if err != nil {
		g.giveBack(ToolDecisionPropose)
		s.log().Warn("agent tools: decision_propose", "run", g.RunID, "project", p.ID, "err", err)
		return "", refuse("backlog write failed", "Baton could not write the backlog; carry on and state the question in your summary")
	}
	s.audit(g, ToolDecisionPropose, added.ID)
	return fmt.Sprintf("Proposed %s in %s; the owner answers it. Carry on with other work.", added.ID, p.Name), nil
}
