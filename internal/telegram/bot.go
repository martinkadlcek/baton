package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"baton/internal/autopilot"
	"baton/internal/events"
	"baton/internal/orchestrator"
	"baton/internal/safego"
	"baton/internal/settings"
	"baton/internal/state"
)

// Link is what the poller needs from the connector: the token, the chat and the user to obey there.
type Link struct {
	Token      string
	Chat, User int64
}

// Access is the filter for this link.
func (l Link) Access() Access { return Access{Chat: l.Chat, User: l.User} }

// Bot is the inbound side: the long-poll loop and the handling of what the owner sends.
type Bot struct {
	DB    *state.DB
	Svc   *orchestrator.Service
	Facts FactsSource
	// Link reads the token and chat now (so setting them needs no restart); an error says what is
	// missing and never contains the token.
	Link func() (Link, error)
	// WordActive reports that chat discovery waits for a word; polling stands back meanwhile.
	WordActive func() bool
	// Base and HTTP override the Bot API (tests); Host is server.public_host.
	Base string
	HTTP *http.Client
	Host string
	Log  *slog.Logger
	Now  func() time.Time
	// RevertMerge reverts the autopilot's merge with that review id for who (the Revert button on
	// its report); nil = the button is refused.
	RevertMerge func(ctx context.Context, reviewID int64, who string) error
	// ResetBreaker resets the failure circuit breaker for who (/resume); it reports whether anything
	// was tripped or skipped. nil = no breaker here.
	ResetBreaker func(who string) bool
	// StopRuns cancels every running run (/stop); nil = nothing to cancel here.
	StopRuns func(ctx context.Context) (int, error)
	// Reviews are the review cards (T-113); nil = not available here.
	Reviews *Reviews
	// PollSeconds is the long-poll timeout (0 = 50).
	PollSeconds int
	// Wait pauses between polls after an error; nil = a context-aware sleep (tests replace it).
	Wait func(ctx context.Context, d time.Duration)

	// Persist stores the offset; nil = the settings table (tests replace it).
	Persist func(next int64) error

	// off is the next offset as far as this process knows: an update handled once is never asked
	// for again even when it could not be stored.
	off     int64
	wg      sync.WaitGroup
	semOnce sync.Once
	sem     chan struct{}
	// heavy bounds the buttons that take a while (Revert, Create): they run off the poll loop, so /stop
	// and the other commands are never held up behind a git push or a repository creation.
	heavyOnce sync.Once
	heavy     chan struct{}
	lastErr   string
	// lastLang is the language the owner wrote in last ("" = not yet seen since the start).
	langMu   sync.Mutex
	lastLang orchestrator.Lang
}

// maxConversations is how many free-text messages are answered at the same time; the model's own
// slots (orchestrator) bound the calls further.
const maxConversations = 2

// maxHeavyButtons is how many slow buttons (Revert, Create) run at the same time.
const maxHeavyButtons = 2

// slowButton reports whether callback data is a press that does slow work (a revert's git push, a
// project's creation, an investigation's start, which waits for the dispatcher).
func slowButton(data string) bool {
	action, _, _, ok := parseCB(data)
	return ok && (action == actRevert || action == actCreate || action == actInvestigate || (reviewAction(action) && action != actMute))
}

// slowCommand reports a command that reads git for a while (/review): it must not hold up /stop.
func slowCommand(text string) bool {
	f := strings.Fields(strings.ToLower(text))
	if len(f) == 0 {
		return false
	}
	name, _, _ := strings.Cut(f[0], "@")
	return name == "/review"
}

func (b *Bot) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bot) log() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.Default()
}

func (b *Bot) wait(ctx context.Context, d time.Duration) {
	if b.Wait != nil {
		b.Wait(ctx, d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (b *Bot) pollSeconds() int {
	if b.PollSeconds > 0 {
		return b.PollSeconds
	}
	return 50
}

func (b *Bot) client(l Link) *Client {
	hc := b.HTTP
	if hc == nil {
		hc = &http.Client{}
	} else if hc.Timeout > 0 {
		// A long poll outlives a short client timeout; the request's own context bounds it.
		c := *hc
		c.Timeout = 0
		hc = &c
	}
	return &Client{Token: l.Token, Base: b.Base, HTTP: hc, Host: b.Host}
}

// Offset is the next update id Baton asks for: the stored one, or the one this process holds when it
// is ahead (a failed write must not make Telegram send an update again).
func (b *Bot) Offset() int64 { return max(b.off, getInt(b.DB, keyOffset)) }

func (b *Bot) saveOffset(next int64) {
	b.off = max(b.off, next)
	var err error
	if b.Persist != nil {
		err = b.Persist(next)
	} else {
		err = settings.Set(b.DB, keyOffset, strconv.FormatInt(next, 10))
	}
	if err != nil {
		b.log().Warn("telegram: offset not saved", "err", err)
	}
}

// prime starts a first run (no stored offset) after the newest update Telegram still holds: what
// was written to the bot before Baton listened (and the chat-discovery word) is not answered.
func (b *Bot) prime(ctx context.Context, cl *Client) error {
	if settings.Get(b.DB, keyOffset, "") != "" {
		return nil
	}
	ups, err := cl.GetUpdates(ctx, -1, 0)
	if err != nil {
		return err
	}
	next := int64(0)
	for _, u := range ups {
		next = max(next, u.UpdateID+1)
	}
	b.saveOffset(next)
	if next == 0 { // nothing waiting: still mark the offset as set
		if err := settings.Set(b.DB, keyOffset, "0"); err != nil {
			return err
		}
	}
	return nil
}

// Run polls until ctx ends. Errors back off (2 s doubling to 60 s, with jitter); a missing token or
// chat waits 30 s; chat discovery pauses it. It never logs a token.
func (b *Bot) Run(ctx context.Context) {
	defer b.wg.Wait()
	delay := time.Duration(0)
	for ctx.Err() == nil {
		l, err := b.Link()
		if err != nil {
			b.fail(err.Error(), "waiting")
			b.wait(ctx, 30*time.Second)
			continue
		}
		if b.WordActive != nil && b.WordActive() {
			setState(b.DB, b.now(), "paused while a chat is being picked")
			b.wait(ctx, 3*time.Second)
			continue
		}
		cl := b.client(l)
		if err := b.prime(ctx, cl); err != nil {
			if ctx.Err() != nil {
				return
			}
			delay = b.backoff(err, delay)
			b.fail(scrubErr(err, l.Token), "error")
			b.wait(ctx, delay)
			continue
		}
		ups, err := cl.GetUpdates(ctx, b.Offset(), b.pollSeconds())
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			delay = b.backoff(err, delay)
			b.fail(scrubErr(err, l.Token), "error")
			b.wait(ctx, delay)
			continue
		}
		delay = 0
		b.recovered()
		setState(b.DB, b.now(), "listening")
		if len(ups) > 0 && b.WordActive != nil && b.WordActive() {
			// Chat discovery began during this poll: leave the updates unconfirmed so it sees them.
			continue
		}
		for _, u := range ups {
			b.saveOffset(u.UpdateID + 1) // before handling: a crash loses a message rather than repeating a filing
			b.dispatch(ctx, cl, l.Access(), u)
		}
	}
}

func scrubErr(err error, token string) string {
	s := err.Error()
	if token != "" {
		s = strings.ReplaceAll(s, token, "***")
	}
	return clip(oneLine(s), 200)
}

// backoff is the next wait after a failed poll.
func (b *Bot) backoff(err error, prev time.Duration) time.Duration {
	var ae *APIError
	if errors.As(err, &ae) {
		switch {
		case ae.RetryAfter > 0:
			return time.Duration(min(ae.RetryAfter, 300)) * time.Second
		case ae.Code == http.StatusConflict:
			return 5 * time.Second // another getUpdates (chat discovery) took over
		}
	}
	d := prev * 2
	if d < 2*time.Second {
		d = 2 * time.Second
	}
	d = min(d, 60*time.Second)
	return d + time.Duration(rand.Int64N(int64(d/4)+1))
}

// fail records why Baton is not listening, logging only a change.
func (b *Bot) fail(msg, prefix string) {
	st := prefix + ": " + msg
	setState(b.DB, b.now(), st)
	if st != b.lastErr {
		b.lastErr = st
		b.log().Warn("telegram", "state", st)
	}
}

func (b *Bot) recovered() {
	if b.lastErr != "" {
		b.lastErr = ""
		b.log().Info("telegram: listening again")
	}
}

// dispatch handles one update. A free-text message (a model call that may take a minute) is answered
// in its own goroutine so buttons and commands stay quick.
func (b *Bot) dispatch(ctx context.Context, cl *Client, acc Access, u Update) {
	if acc.Judge(u) == Accept && u.CallbackQuery != nil && slowButton(u.CallbackQuery.Data) {
		b.heavyOnce.Do(func() { b.heavy = make(chan struct{}, maxHeavyButtons) })
		select {
		case b.heavy <- struct{}{}:
		default:
			_ = cl.AnswerCallback(ctx, u.CallbackQuery.ID, b.threadLang().Tr("Busy with another button, try again in a moment.", "Vyřizuji jiné tlačítko, zkus to za chvíli."))
			return
		}
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			defer func() { <-b.heavy }()
			safego.Do("telegram button", func() { b.Handle(ctx, cl, acc, u) })
		}()
		return
	}
	if acc.Judge(u) == Accept && u.Message != nil && (!strings.HasPrefix(strings.TrimSpace(u.Message.Text), "/") || slowCommand(u.Message.Text)) {
		b.semOnce.Do(func() { b.sem = make(chan struct{}, maxConversations) })
		select {
		case b.sem <- struct{}{}:
		default:
			// All conversations are busy with the model: say so at once instead of holding up the
			// poll loop (buttons and /status keep working).
			b.audit("message from " + who(u.Message.From.ID) + ": " + snippet(u.Message.Text) + " (busy)")
			b.say(ctx, cl, u.Message.Chat.ID, b.msgLang(u.Message.Text).Tr("I am busy with other requests, try again in a moment.", "Vyřizuji jiné požadavky, zkus to za chvíli."), nil)
			return
		}
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			defer func() { <-b.sem }()
			safego.Do("telegram message", func() { b.Handle(ctx, cl, acc, u) })
		}()
		return
	}
	b.Handle(ctx, cl, acc, u)
}

// Handle filters and handles one update, synchronously.
func (b *Bot) Handle(ctx context.Context, cl *Client, acc Access, u Update) {
	switch acc.Judge(u) {
	case Stranger:
		// Never answered; counted for the card. Ids only, no text.
		_ = bump(b.DB, keyIgnored)
		_ = settings.Set(b.DB, keyIgnoredLast, strconv.FormatInt(b.now().Unix(), 10))
		b.log().Debug("telegram: update ignored", "update", u.UpdateID)
	case Accept:
		if u.CallbackQuery != nil {
			b.callback(ctx, cl, u.CallbackQuery)
		} else {
			b.message(ctx, cl, u.Message)
		}
	}
}

func (b *Bot) audit(text string) {
	if err := events.Record(b.DB, "telegram", "", clip(oneLine(text), 200)); err != nil {
		b.log().Warn("telegram: audit event", "err", err)
	}
}

// snippet is the most of a message that goes into the audit log.
func snippet(s string) string { return clip(oneLine(s), 80) }

func who(id int64) string { return "telegram:" + strconv.FormatInt(id, 10) }

func (b *Bot) link(route string) string {
	if b.Host == "" {
		return ""
	}
	return "https://" + b.Host + "/#/" + route
}

func (b *Bot) say(ctx context.Context, cl *Client, chat int64, text string, m *Markup) int64 {
	id, err := cl.Send(ctx, chat, text, m)
	if err != nil {
		b.log().Warn("telegram: send failed", "err", clip(oneLine(err.Error()), 200))
	}
	return id
}

// message handles an accepted text message: a command, or a conversation with the model.
func (b *Bot) message(ctx context.Context, cl *Client, m *Message) {
	text := strings.TrimSpace(m.Text)
	if discoveryWord.MatchString(text) {
		return // the one-time word of chat discovery is not a message to Baton
	}
	b.audit("message from " + who(m.From.ID) + ": " + snippet(text))
	if !strings.HasPrefix(text, "/") && b.answer(ctx, cl, m, text) {
		return // the owner's words for a run he sends back, not a conversation
	}
	if strings.HasPrefix(text, "/") {
		b.command(ctx, cl, m, text)
		return
	}
	facts, err := b.Facts.Build()
	if err != nil {
		b.log().Warn("telegram: facts", "err", err)
	}
	l := b.msgLang(text)
	ch := b.Svc.TelegramChannel(facts.Prompt())
	ch.Lang = l // the orchestrator's replies and ours are in one language
	x, err := b.Svc.ProposeIn(ctx, ch, text, "")
	if err != nil {
		if errors.Is(err, orchestrator.ErrInvalid) {
			b.say(ctx, cl, m.Chat.ID, l.Tr("Messages are 1 to 4000 characters.", "Zpráva má mít 1 až 4000 znaků."), nil)
			return
		}
		b.log().Warn("telegram: conversation", "err", clip(oneLine(err.Error()), 200))
		b.say(ctx, cl, m.Chat.ID, l.Tr("Something went wrong on my side; try again in a moment.", "Na mé straně se něco pokazilo, zkus to za chvíli."), nil)
		return
	}
	b.noteLang(x.Lang)
	reply, markup := b.render(x.Assistant, x.Lang)
	b.say(ctx, cl, m.Chat.ID, reply, markup)
}

// discoveryWord is the shape of the one-time word chat discovery waits for ("baton-" and 8 letters).
var discoveryWord = regexp.MustCompile(`(?i)^baton-[a-z2-7]{8}$`)

func helpText(l orchestrator.Lang) string {
	return l.Tr("Write what you want and I propose where it goes; press File to add it (it waits for Run in the browser unless autostart is on).\n"+
		"/add <project>: <title> files a task at once\n/run <project> <T-N> starts a Ready task when autopilot covers the project\n"+
		"/pause stops new starts everywhere, /resume undoes a pause from here and resets the circuit breaker\n/stop is the kill switch: autopilot off, paused, running runs cancelled\n/status shows the work\n/review shows the results that wait for you, one by one\n/new starts a new conversation\n"+
		"/quiet [hours] mutes all but decisions and alerts (default 8 h), /quiet off ends it; /notify shows and switches the notifications\n"+
		"New projects and decisions are done in the browser; merges too, unless reviews from Telegram are on. I remember only the recent messages of this chat.",
		"Napiš, co chceš, a navrhnu, kam to patří; tlačítkem Zapsat to přidáš (úkol čeká na Run v prohlížeči, pokud není zapnuté automatické spuštění).\n"+
			"/add <projekt>: <název> zapíše úkol hned\n/run <projekt> <T-N> spustí úkol ve stavu Ready, pokud projekt pokrývá autopilot\n"+
			"/pause zastaví nová spuštění všude, /resume zruší pauzu z Telegramu a resetuje jistič\n/stop je nouzový vypínač: autopilot vypnut, pauza, běžící běhy zrušeny\n/status ukáže stav práce\n/review ukáže po jednom výsledky, které na tebe čekají\n/new začne novou konverzaci\n"+
			"/quiet [hodiny] ztiší vše kromě rozhodnutí a výstrah (výchozí 8 h), /quiet off ho ukončí; /notify ukáže a přepne upozornění\n"+
			"Nové projekty a rozhodnutí se dělají v prohlížeči; sloučení také, pokud nejsou zapnuté revize z Telegramu. Pamatuji si jen poslední zprávy tohoto chatu.")
}

// noteLang remembers the language of the message just received.
func (b *Bot) noteLang(l orchestrator.Lang) {
	b.langMu.Lock()
	b.lastLang = l
	b.langMu.Unlock()
}

// msgLang is the language of a message: its own when it has a signal (Czech letters or words,
// common English words), else the chat's (a name alone, "ok").
func (b *Bot) msgLang(text string) orchestrator.Lang { return b.threadLang(text) }

// threadLang is the language for what has no text of its own to judge by (/status, a button) or no
// signal in it (a command's argument that is only a name): the argument's when it has one, else the
// language the owner wrote in last; after a restart, what the chat's thread says.
func (b *Bot) threadLang(arg ...string) orchestrator.Lang {
	if l, ok := orchestrator.Detect(arg...); ok {
		b.noteLang(l)
		return l
	}
	b.langMu.Lock()
	last := b.lastLang
	b.langMu.Unlock()
	if last != "" {
		return last
	}
	ms, err := b.Svc.Messages(b.Svc.TelegramThread(), 6)
	if err != nil {
		return orchestrator.LangEN
	}
	for i := len(ms) - 1; i >= 0; i-- {
		if ms[i].Role != "user" {
			continue
		}
		if l, ok := orchestrator.Detect(ms[i].Text); ok {
			return l
		}
	}
	return orchestrator.LangEN
}

// cardLang is the language of the message a card answers: that of the latest user message before it
// that has a signal, else what the card itself says, else the chat's.
func (b *Bot) cardLang(card orchestrator.Message) orchestrator.Lang {
	if ms, err := b.Svc.Messages(card.Thread, 12); err == nil {
		for i := len(ms) - 1; i >= 0; i-- {
			if ms[i].ID < card.ID && ms[i].Role == "user" {
				if l, ok := orchestrator.Detect(ms[i].Text); ok {
					return l
				}
			}
		}
	}
	texts := []string{card.Text}
	if card.Proposal != nil {
		texts = append(texts, card.Proposal.Reply)
		for _, t := range card.Proposal.Tasks {
			texts = append(texts, t.Title)
		}
	}
	if l, ok := orchestrator.Detect(texts...); ok {
		return l
	}
	return b.threadLang()
}

// command handles /add, /run, /pause, /resume, /stop, /status, /new, /quiet, /notify and /help.
func (b *Bot) command(ctx context.Context, cl *Client, m *Message, text string) {
	name, arg := text, ""
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		name, arg = text[:i], text[i+1:]
	}
	name, _, _ = strings.Cut(name, "@") // /add@my_bot in a group
	arg = strings.TrimSpace(arg)
	l := b.threadLang(arg)
	say := func(s string) { b.say(ctx, cl, m.Chat.ID, s, nil) }
	switch strings.ToLower(name) {
	case "/start", "/help":
		say(helpText(l))
	case "/status":
		f, err := b.Facts.Build()
		if err != nil {
			b.log().Warn("telegram: facts", "err", err)
			say(l.Tr("I could not read the status just now.", "Stav se teď nepodařilo načíst."))
			return
		}
		say(f.Short(l))
	case "/review":
		b.reviewCommand(ctx, cl, m.Chat.ID, l)
	case "/new":
		b.Svc.ClearTelegram()
		say(l.Tr("New conversation started.", "Nová konverzace začala."))
	case "/add":
		project, title, ok := parseAdd(arg)
		if !ok {
			say(l.Tr("Use: /add <project>: <title>", "Použij: /add <projekt>: <název>"))
			return
		}
		res, err := b.Svc.AddHeld(ctx, project, title, who(m.From.ID), l)
		if err != nil {
			say(b.userError(err, l))
			return
		}
		b.audit(fmt.Sprintf("task filed from /add by %s: %s", who(m.From.ID), snippet(res.Message)))
		say(b.filedText(res, l))
	case "/run":
		project, item, ok := parseRun(arg)
		if !ok {
			say(l.Tr("Use: /run <project> <T-N>", "Použij: /run <projekt> <T-N>"))
			return
		}
		res, err := b.Svc.RunFromTelegram(ctx, project, item, who(m.From.ID), l)
		if err != nil {
			say(b.userError(err, l))
			return
		}
		b.audit(fmt.Sprintf("/run by %s: %s", who(m.From.ID), snippet(res.Message)))
		say(res.Message)
	case "/pause":
		changed, err := Pause(b.DB, who(m.From.ID))
		switch {
		case err != nil:
			b.log().Warn("telegram: pause", "err", clip(oneLine(err.Error()), 200))
			say(l.Tr("That did not work; see the Baton logs.", "Nepovedlo se; podívej se do logů Batonu."))
		case changed:
			say(l.Tr("Paused: nothing new starts, routines and the autopilot wait. Send /resume to continue. Runs already going finish.",
				"Pozastaveno: nic nového se nespustí, rutiny a autopilot čekají. Pokračuj příkazem /resume. Rozběhnuté běhy dokončí."))
		default:
			say(l.Tr("Baton is paused already (not from Telegram, so /resume will not undo it; resume in the browser).",
				"Baton je už pozastavený (ne z Telegramu, takže /resume to nezruší; pokračuj v prohlížeči)."))
		}
	case "/stop":
		// The kill switch: authority is taken away at once, so no passkey. Getting it back is the
		// browser's job (Resume autopilot, passkey).
		// A setting that could not be written never keeps the running agents from being cancelled.
		stopErr := autopilot.Stop(b.DB, who(m.From.ID), true)
		n := 0
		if b.StopRuns != nil {
			var err error
			if n, err = b.StopRuns(ctx); err != nil {
				b.log().Warn("telegram: cancel runs", "err", clip(oneLine(err.Error()), 200))
			}
		}
		b.audit(fmt.Sprintf("/stop by %s: %d run(s) cancelled", who(m.From.ID), n))
		if stopErr != nil {
			b.log().Warn("telegram: stop", "err", clip(oneLine(stopErr.Error()), 200))
			say(fmt.Sprintf(l.Tr("Stopped only in part: %d running run(s) cancelled, but a switch could not be turned off. Press Stop all in the browser and see the Baton logs.",
				"Zastaveno jen částečně: zrušeno běžících běhů: %d, ale některý přepínač se nepodařilo vypnout. Stiskni Stop all v prohlížeči a podívej se do logů Batonu."), n))
			break
		}
		say(fmt.Sprintf(l.Tr("Stopped: autopilot and reviews from Telegram are off, nothing starts or merges, %d running run(s) cancelled (their work stays on its branch for review). /resume continues the dispatcher; the autopilot is resumed in the browser with your passkey.",
			"Zastaveno: autopilot i revize z Telegramu jsou vypnuté, nic se nespouští ani neslučuje, zrušeno běžících běhů: %d (jejich práce zůstává na větvi k revizi). /resume obnoví dispečera; autopilot se obnoví v prohlížeči přes passkey."), n))
	case "/resume":
		// /resume also resets the failure circuit breaker (T-56): it is the owner saying the problem is fixed.
		resetNote := ""
		if b.ResetBreaker != nil && b.ResetBreaker(who(m.From.ID)) {
			b.audit("circuit breaker reset by " + who(m.From.ID) + " with /resume")
			resetNote = l.Tr("The circuit breaker is reset: agents start again. ", "Jistič je resetován: agenti se znovu spouštějí. ")
		}
		switch err := Resume(b.DB, who(m.From.ID)); {
		case err == nil && autopilot.Off(b.DB):
			say(resetNote + l.Tr("The dispatcher is resumed. The autopilot stays stopped (Telegram /run, auto-merge and routines wait) until you resume it in the browser with your passkey.",
				"Dispečer pokračuje. Autopilot zůstává zastavený (Telegram /run, automatické slučování i rutiny čekají), dokud ho v prohlížeči neobnovíš přes passkey."))
		case err == nil:
			say(resetNote + l.Tr("Resumed: new starts, routines and the autopilot continue.", "Pokračuje se: nová spuštění, rutiny i autopilot jedou dál."))
		case errors.Is(err, ErrNotTelegramPause) && resetNote != "":
			say(strings.TrimSpace(resetNote))
		case errors.Is(err, ErrNotTelegramPause):
			say(l.Tr("There is no pause from Telegram to undo. A pause set in the browser or the CLI is resumed there.",
				"Z Telegramu žádná pauza není. Pauzu z prohlížeče nebo CLI zrušíš tam."))
		default:
			b.log().Warn("telegram: resume", "err", clip(oneLine(err.Error()), 200))
			say(l.Tr("That did not work; see the Baton logs.", "Nepovedlo se; podívej se do logů Batonu."))
		}
	case "/quiet", "/notify":
		b.quietCommands(ctx, strings.ToLower(name), m, arg, l, say)
	default:
		say(l.Tr("Unknown command. ", "Neznámý příkaz. ") + helpText(l))
	}
}

// parseRun reads "<project> <T-N>": the item id is the last word, the rest is the project (it may
// have spaces).
func parseRun(arg string) (project, item string, ok bool) {
	arg = strings.TrimSpace(arg)
	i := strings.LastIndexFunc(arg, unicode.IsSpace)
	if i < 0 {
		return "", "", false
	}
	project, item = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(arg[:i]), ":")), strings.TrimSpace(arg[i+1:])
	if project == "" || item == "" || len([]rune(project)) > 60 || strings.Contains(project, "\n") {
		return "", "", false
	}
	return project, item, true
}

// Language is the language the owner writes in (the chat's), for Baton's own messages.
func (b *Bot) Language() orchestrator.Lang { return b.threadLang() }

// parseAdd reads "<project>: <title>" (the title is the first line).
func parseAdd(arg string) (project, title string, ok bool) {
	project, rest, found := strings.Cut(arg, ":")
	project = strings.TrimSpace(project)
	title, _, _ = strings.Cut(strings.TrimSpace(rest), "\n")
	title = strings.TrimSpace(title)
	if !found || project == "" || title == "" || len([]rune(project)) > 60 || strings.Contains(project, "\n") {
		return "", "", false
	}
	return project, title, true
}

// userError is what an error says to the owner: a refusal of ours as written, anything else vaguely.
func (b *Bot) userError(err error, l orchestrator.Lang) string {
	switch {
	case errors.Is(err, orchestrator.ErrNotProposed):
		return l.Tr("That proposal was already dealt with.", "Tento návrh už byl vyřízen.")
	case errors.Is(err, orchestrator.ErrInvalid), errors.Is(err, orchestrator.ErrNotFromHere):
		s := err.Error()
		for _, p := range []string{"orchestrator: invalid request: ", "not from this channel: ", "orchestrator: "} {
			s = strings.TrimPrefix(s, p)
		}
		return clip(oneLine(s), 300)
	}
	b.log().Warn("telegram: action failed", "err", clip(oneLine(err.Error()), 200))
	return l.Tr("That did not work; see the Baton logs.", "Nepovedlo se; podívej se do logů Batonu.")
}

// filedText says what was filed and that it waits for Run.
func (b *Bot) filedText(res orchestrator.Result, l orchestrator.Lang) string {
	var ids []string
	project := ""
	for _, it := range res.Items {
		ids = append(ids, it.ID)
		project = it.Project
	}
	t := filedLine(res, ids, project, l)
	if l := b.link("board"); l != "" {
		t += " " + l
	}
	return t
}

// createdText says which project was made, what happens to its first tasks, and links to it.
func (b *Bot) createdText(res orchestrator.Result, l orchestrator.Lang) string {
	name := ""
	if res.Created != nil {
		name = res.Created.Name
	}
	n := len(res.Items)
	t := fmt.Sprintf(l.Tr("Created project %s with %d task(s). They wait for Run in the browser; agents are held there.",
		"Vytvořen projekt %s, %d úkol(ů). Čekají na Run v prohlížeči; agenti jsou tam pozastaveni."), name, n)
	switch res.Start {
	case orchestrator.StartAuto:
		t = fmt.Sprintf(l.Tr("Created project %s with %d task(s). Agents are allowed there (autostart is on): the tasks may start on their own, except #security and #prod ones.",
			"Vytvořen projekt %s, %d úkol(ů). Agenti jsou povoleni (automatické spuštění je zapnuté): úkoly se mohou spustit samy, kromě #security a #prod."), name, n)
	case orchestrator.StartAgentsHeld:
		t = fmt.Sprintf(l.Tr("Created project %s with %d task(s), held: agents stay held there. Allow them on the Projects page.",
			"Vytvořen projekt %s, %d úkol(ů), čekají: agenti zůstávají pozastaveni. Povol je na stránce Projects."), name, n)
	}
	if l := b.link("projects"); l != "" {
		t += " " + l
	}
	return t
}

// filedLine says what was filed and what happens to it next: it waits for Run in the browser, or
// (autostart on) may start on its own, or is held for a reason; a Mac task is queued and appears
// when the Mac is online.
func filedLine(res orchestrator.Result, ids []string, project string, l orchestrator.Lang) string {
	if res.Where != "" {
		// A task for a Mac project is always queued held: autostart covers server projects only.
		return fmt.Sprintf(l.Tr("Queued %d task(s) for %s on %s: they appear when the Mac is online. Held: press Run in Tasks once they appear (autostart covers server projects only).",
			"Ve frontě %d úkolů pro %s na %s: objeví se, až bude Mac online. Čekají: po objevení stiskni Run v Tasks (automatické spuštění platí jen pro projekty na serveru)."), len(res.Items), project, res.Where)
	}
	list := strings.Join(ids, ", ")
	switch res.Start {
	case orchestrator.StartAuto:
		return fmt.Sprintf(l.Tr("Filed %s in %s. It may start on its own within the dispatcher's limits.",
			"Zapsáno %s v projektu %s. Může se spustit samo v mezích dispečera."), list, project)
	case orchestrator.StartMixed:
		return fmt.Sprintf(l.Tr("Filed %s in %s. Some may start on their own; the rest are held: press Run in the browser.",
			"Zapsáno %s v projektu %s. Část se může spustit sama, zbytek čeká: stiskni Run v prohlížeči."), list, project)
	case orchestrator.StartAgentsHeld:
		return fmt.Sprintf(l.Tr("Filed %s in %s, held: agents are held on this project. Allow them on its Projects page, or press Run in the browser.",
			"Zapsáno %s v projektu %s, úkol čeká: agenti jsou u tohoto projektu pozastaveni. Povol je na stránce Projects, nebo stiskni Run v prohlížeči."), list, project)
	case orchestrator.StartRisk:
		return fmt.Sprintf(l.Tr("Filed %s in %s, held: #security and #prod work never starts on its own. Press Run in the browser.",
			"Zapsáno %s v projektu %s, úkol čeká: práce s #security a #prod se nikdy nespustí sama. Stiskni Run v prohlížeči."), list, project)
	}
	return fmt.Sprintf(l.Tr("Filed %s in %s, held. Press Run in the browser to start it.", "Zapsáno %s v projektu %s, úkol čeká. Spustíš ho tlačítkem Run v prohlížeči."), list, project)
}

// ErrNotDelivered: Telegram refused the message, or there is no chat to send it to; nothing arrived.
var ErrNotDelivered = errors.New("telegram: not delivered")

// Announce sends text to the owner's chat with an optional inline keyboard (the autopilot's reports);
// it is a message of Baton's own, not an answer to an update.
func (b *Bot) Announce(ctx context.Context, text string, m *Markup) error {
	l, err := b.Link()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotDelivered, err)
	}
	if _, err := b.client(l).Send(ctx, l.Chat, text, m); err != nil {
		var ae *APIError
		if errors.As(err, &ae) || errors.Is(err, ErrNotDelivered) {
			return fmt.Errorf("%w: %s", ErrNotDelivered, scrubErr(err, l.Token))
		}
		return fmt.Errorf("%s", scrubErr(err, l.Token)) // it may have arrived all the same
	}
	return nil
}

// RevertButton is the keyboard of an auto-merge report: one Revert button carrying the review id.
func RevertButton(reviewID int64, l orchestrator.Lang) *Markup {
	return &Markup{Rows: [][]Button{{{Text: l.Tr("Revert", "Vrátit"), Data: cbData(actRevert, reviewID, "")}}}}
}

// revertButton handles a press of Revert on an auto-merge report. Only the configured chat and
// user reach here (the filter), only the autopilot's own merge with its recorded commit can be
// reverted (the service checks), and a pressed button is gone afterwards.
func (b *Bot) revertButton(ctx context.Context, cl *Client, cb *Callback, reviewID int64) {
	chat := cb.Message.Chat.ID
	l := b.threadLang()
	toast := func(s string) { _ = cl.AnswerCallback(ctx, cb.ID, s) }
	if b.RevertMerge == nil {
		toast(l.Tr("Reverting is not available.", "Vrácení není dostupné."))
		return
	}
	err := b.RevertMerge(ctx, reviewID, who(cb.From.ID))
	switch {
	case err == nil:
		toast(l.Tr("Reverted.", "Vráceno."))
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, withoutButton(cb.Message.ReplyMarkup, cb.Data))
		b.audit(fmt.Sprintf("auto-merge %d reverted from a button by %s", reviewID, who(cb.From.ID)))
		b.say(ctx, cl, chat, l.Tr("The merge was reverted with a revert commit on its branch (pushed to Forgejo); the task is back in Ready, held until you start it. Baton does not deploy or undeploy; a push can start the project's own pipeline.",
			"Sloučení bylo vráceno revertním commitem na jeho větvi (odesláno na Forgejo); úkol je zpět ve stavu Ready a čeká na tvé spuštění. Baton nic nenasazuje ani nevrací z nasazení; push může spustit vlastní pipeline projektu."), nil)
	case errors.Is(err, autopilot.ErrAlreadyReverted):
		toast(l.Tr("Already reverted.", "Už vráceno."))
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, withoutButton(cb.Message.ReplyMarkup, cb.Data))
	case errors.Is(err, autopilot.ErrNoSuchMerge):
		toast(l.Tr("That merge cannot be reverted from here.", "Toto sloučení odtud vrátit nelze."))
		_ = cl.SetMarkup(ctx, chat, cb.Message.MessageID, withoutButton(cb.Message.ReplyMarkup, cb.Data))
	default:
		b.log().Warn("telegram: revert", "err", clip(oneLine(err.Error()), 200))
		toast(l.Tr("The revert did not go through (conflict or a moved branch); revert in the browser or by hand.",
			"Vrácení se nepovedlo (konflikt nebo posunutá větev); vrať to v prohlížeči nebo ručně."))
	}
}

// withoutButton is the keyboard of a message with the pressed button's row removed (a merge summary
// keeps the other merges' Revert buttons); nil when nothing is left, or when the keyboard is not
// known (an older client), which clears it as before.
func withoutButton(kb *Markup, data string) *Markup {
	if kb == nil {
		return nil
	}
	var rows [][]Button
	for _, row := range kb.Rows {
		keep := true
		for _, btn := range row {
			if btn.Data == data {
				keep = false
			}
		}
		if keep {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return &Markup{Rows: rows}
}
