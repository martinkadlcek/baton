package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"baton/internal/orchestrator"
)

// Callback data is "<action>:<message id>[:<project id>]", at most 64 bytes: an opaque id and an
// action, never text.
const (
	actFile    = "f"
	actChange  = "c"
	actDismiss = "d"
	actPick    = "p"
	actBack    = "b"
	actCreate  = "n"
	// actInvestigate starts the card's read-only investigation run (T-67): the owner's tap.
	actInvestigate = "i"
	// actRevert is the Revert button on an auto-merge report; its id is the autopilot review's id,
	// not a proposal card's.
	actRevert = "v"
)

func cbData(action string, id int64, extra string) string {
	d := action + ":" + strconv.FormatInt(id, 10)
	if extra != "" {
		d += ":" + extra
	}
	return d
}

func parseCB(data string) (action string, id int64, extra string, ok bool) {
	parts := strings.Split(data, ":")
	if len(parts) < 2 || len(parts) > 3 || len(data) > 64 {
		return "", 0, "", false
	}
	n, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || n <= 0 {
		return "", 0, "", false
	}
	if len(parts) == 3 {
		extra = parts[2]
	}
	return parts[0], n, extra, true
}

// shortKey is the 8-character key of a project id on a button.
func shortKey(projectID string) string {
	h := sha256.Sum256([]byte(projectID))
	return hex.EncodeToString(h[:4])
}

// offeredProject resolves a button's key to the id of a project Telegram offers now.
func (b *Bot) offeredProject(key string) (string, bool) {
	cat, err := b.Svc.Catalogue()
	if err != nil {
		return "", false
	}
	for _, o := range cat.TelegramProjects(b.Svc.Cfg.Policy()) {
		if shortKey(o.ID) == key {
			return o.ID, true
		}
	}
	return "", false
}

// maxProjectButtons is how many projects "Change project" offers.
const maxProjectButtons = 6

// textBudget is how long a reply is allowed to be before it is shortened by Baton rather than cut by
// the sender at 500 characters: room is kept for links turned into "[.]" and for the ellipsis.
const textBudget = 430

// render turns the answer into the text and buttons Telegram gets, with Baton's own words in the
// language l (the model's reply is already in the language of the message).
func (b *Bot) render(m orchestrator.Message, l orchestrator.Lang) (string, *Markup) {
	p := m.Proposal
	if p == nil {
		return b.fit(oneLine(m.Text), nil), nil
	}
	reply := oneLine(p.Reply)
	if reply == "" {
		reply = oneLine(m.Text)
	}
	dismiss := Button{Text: l.Tr("Dismiss", "Zahodit"), Data: cbData(actDismiss, m.ID, "")}
	switch {
	case m.State != orchestrator.StateProposed:
		return b.fit(reply, nil), nil
	case p.NewProject != nil:
		// With "Telegram may create projects" on, the card carries Create; otherwise the project is
		// made in the browser.
		if b.Svc.TelegramCreate() {
			lines := []string{l.Tr("New project: ", "Nový projekt: ") + oneLine(p.NewProject.Name)}
			for i, t := range p.Tasks {
				lines = append(lines, fmt.Sprintf("%d. %s (%s)", i+1, clip(oneLine(t.Title), 70), t.Size))
			}
			return b.fit(reply, lines), &Markup{Rows: [][]Button{{{Text: l.Tr("Create", "Vytvořit"), Data: cbData(actCreate, m.ID, "")}, dismiss}}}
		}
		extra := l.Tr("A new project is made in the browser", "Nový projekt se vytváří v prohlížeči")
		if l := b.link("ask"); l != "" {
			extra += ": " + l
		}
		return b.fit(reply, []string{extra}), &Markup{Rows: [][]Button{{dismiss}}}
	}
	if inv := p.Investigate; inv != nil {
		// Offered only where Telegram may start it (decided when the answer was stored, checked
		// again on the tap); nothing runs before the tap.
		lines := []string{
			l.Tr("Investigation in ", "Průzkum v ") + oneLine(inv.Project),
			// Stored cut to TelegramQuestion: shown whole, never shortened here (fit cuts the reply).
			l.Tr("Question: ", "Otázka: ") + inv.Question,
			fmt.Sprintf(l.Tr("Read-only agent run, up to $%.2f; changes nothing.", "Agent jen čte, nejvýš $%.2f; nic nemění."), b.Svc.Cfg.Orchestrator.InvestigateUSD),
		}
		return b.fit(reply, lines), &Markup{Rows: [][]Button{{{Text: l.Tr("Investigate", "Prozkoumat"), Data: cbData(actInvestigate, m.ID, "")}, dismiss}}}
	}
	var lines []string
	proj := l.Tr("no project yet", "zatím žádný projekt")
	if p.Project != "" {
		proj = p.Project
	}
	lines = append(lines, l.Tr("Project: ", "Projekt: ")+oneLine(proj))
	for i, t := range p.Tasks {
		lines = append(lines, fmt.Sprintf("%d. %s (%s)", i+1, clip(oneLine(t.Title), 70), t.Size))
	}
	if AutostartOn(b.DB) {
		lines = append(lines, l.Tr("Autostart is on: filed tasks may start on their own where agents are allowed.",
			"Automatické spuštění je zapnuté: zapsané úkoly se mohou spustit samy tam, kde jsou agenti povoleni."))
	} else {
		lines = append(lines, l.Tr("Filed tasks wait for Run in the browser.", "Zapsané úkoly čekají na Run v prohlížeči."))
	}
	row := []Button{}
	if p.ProjectID != "" {
		row = append(row, Button{Text: l.Tr("File", "Zapsat"), Data: cbData(actFile, m.ID, "")})
	}
	row = append(row, Button{Text: l.Tr("Change project", "Změnit projekt"), Data: cbData(actChange, m.ID, "")}, dismiss)
	return b.fit(reply, lines), &Markup{Rows: [][]Button{row}}
}

// fit joins the reply and the lines within textBudget: the reply is shortened first, then the lines;
// as a last resort the text is cut with "…" and a link to the card.
func (b *Bot) fit(reply string, lines []string) string {
	join := func(r string) string {
		return strings.Join(append([]string{r}, lines...), "\n")
	}
	for _, n := range []int{300, 200, 120, 60} {
		if t := join(clip(reply, n)); len([]rune(t)) <= textBudget {
			return t
		}
	}
	t := clip(join(clip(reply, 60)), textBudget-45)
	if l := b.link("ask"); l != "" {
		t += " " + l
	}
	return t
}

// callback handles a press of one of the buttons: File, Change project (and the project picks),
// Dismiss. The same chat and user were checked by the filter; the card must be in the current
// Telegram thread.
func (b *Bot) callback(ctx context.Context, cl *Client, cb *Callback) {
	chat := cb.Message.Chat.ID
	toast := func(s string) { _ = cl.AnswerCallback(ctx, cb.ID, s) }
	action, id, extra, ok := parseCB(cb.Data)
	if !ok {
		toast(b.threadLang().Tr("Unknown button.", "Neznámé tlačítko."))
		return
	}
	b.audit(fmt.Sprintf("button %s on message %d by %s", action, id, who(cb.From.ID)))
	if action == actRevert {
		b.revertButton(ctx, cl, cb, id)
		return
	}
	if reviewAction(action) {
		b.reviewButton(ctx, cl, cb, action, extra)
		return
	}
	m, err := b.Svc.Get(id)
	if err != nil || m.Thread != b.Svc.TelegramThread() {
		toast(b.threadLang().Tr("That proposal is old.", "Tento návrh je starý."))
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, nil)
		return
	}
	l := b.cardLang(m)
	switch action {
	case actFile, actPick:
		c := orchestrator.Choice{Action: orchestrator.ActionFile, Held: true}
		if action == actPick {
			// the button carries a short key of the project (callback data is at most 64 bytes and a
			// project id can be longer); it is resolved against what Telegram offers now
			pid, ok := b.offeredProject(extra)
			if !ok {
				toast(l.Tr("That project is not available.", "Tento projekt není dostupný."))
				return
			}
			c.ProjectID = pid
		}
		res, err := b.apply(ctx, id, c, cb.From.ID)
		if err != nil {
			toast(b.userError(err, l))
			if errors.Is(err, orchestrator.ErrNotProposed) {
				_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, nil)
			}
			return
		}
		toast(l.Tr("Filed.", "Zapsáno."))
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, nil)
		b.audit(fmt.Sprintf("task filed from a button by %s: %s", who(cb.From.ID), snippet(res.Message)))
		b.say(ctx, cl, chat, b.filedText(res, l), nil)
	case actCreate:
		// The same code as the browser's Create project, from the owner's chat and user only (the filter
		// has checked both), with the switch on and within the daily cap (both checked again in
		// Apply, which is what a stale or forged button meets).
		res, err := b.apply(ctx, id, orchestrator.Choice{Action: orchestrator.ActionCreate, Held: true}, cb.From.ID)
		if err != nil {
			toast(b.userError(err, l))
			if errors.Is(err, orchestrator.ErrNotProposed) {
				_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, nil)
			}
			return
		}
		toast(l.Tr("Created.", "Vytvořeno."))
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, nil)
		b.audit(fmt.Sprintf("project created from a button by %s: %s", who(cb.From.ID), snippet(res.Message)))
		b.say(ctx, cl, chat, b.createdText(res, l), nil)
	case actInvestigate:
		// The authority (switch on, agents allowed, no #security/#prod since /new, a server
		// project Telegram offers) is checked again in Apply, which is what a stale button meets.
		res, err := b.apply(ctx, id, orchestrator.Choice{Action: orchestrator.ActionInvestigate, Held: true}, cb.From.ID)
		if err != nil {
			toast(b.userError(err, l))
			if errors.Is(err, orchestrator.ErrNotProposed) {
				_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, nil)
			}
			return
		}
		toast(l.Tr("Started.", "Spuštěno."))
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, nil)
		b.audit(fmt.Sprintf("investigation started from a button by %s: %s", who(cb.From.ID), snippet(res.Message)))
		b.say(ctx, cl, chat, oneLine(res.Message), nil)
	case actDismiss:
		if _, err := b.apply(ctx, id, orchestrator.Choice{Action: orchestrator.ActionDismiss}, cb.From.ID); err != nil {
			toast(b.userError(err, l))
			return
		}
		toast(l.Tr("Dismissed.", "Zahozeno."))
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, nil)
	case actChange:
		cat, err := b.Svc.Catalogue()
		if err != nil {
			toast(l.Tr("I could not read the projects.", "Projekty se nepodařilo načíst."))
			return
		}
		opts := cat.TelegramProjects(b.Svc.Cfg.Policy())
		if len(opts) > maxProjectButtons {
			opts = opts[:maxProjectButtons]
		}
		var rows [][]Button
		for _, o := range opts {
			rows = append(rows, []Button{{Text: clip(oneLine(o.Name), 30), Data: cbData(actPick, id, shortKey(o.ID))}})
		}
		rows = append(rows, []Button{{Text: l.Tr("Back", "Zpět"), Data: cbData(actBack, id, "")}})
		toast("")
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, &Markup{Rows: rows})
	case actBack:
		toast("")
		_, mk := b.render(m, l)
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, mk)
	default:
		toast(l.Tr("Unknown button.", "Neznámé tlačítko."))
	}
}

func (b *Bot) apply(ctx context.Context, id int64, c orchestrator.Choice, user int64) (orchestrator.Result, error) {
	m, err := b.Svc.Apply(ctx, id, c, who(user))
	if err != nil {
		return orchestrator.Result{}, err
	}
	if m.Result == nil {
		return orchestrator.Result{}, nil
	}
	return *m.Result, nil
}
