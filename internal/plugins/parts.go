package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"baton/internal/notify"
	"baton/internal/safego"
)

// Triggers and channels (T-114, stage 2) are one-shot programs: the input goes in at the start, the exit code
// tells how it went. They run in the plugin's slot like an MCP server, one program at a time.

const (
	// triggerTime and channelTime bound a run, its start and the wait for the slot included. A trigger's is shorter
	// than an agent's call waits for the slot; a channel's than an alert waits for its sender.
	triggerTime = 30 * time.Second
	channelTime = 12 * time.Second
	// maxTasks and maxTaskOutput bound what one run may print.
	maxTasks      = 200
	maxTaskOutput = 512 << 10
	maxTaskKey    = 200
	maxTaskTitle  = 300
	maxTaskText   = 8000
	// MaxFiledADay is how many tasks a plugin may file in 24 hours; the rest waits for a later run.
	MaxFiledADay = 10
	// alertAfter failed runs in a row the owner hears of it, once.
	alertAfter = 3
	alertEvery = 24 * time.Hour
	// busyLimit is how long a trigger may wait for its slot before that counts as a failed run.
	busyLimit  = time.Hour
	maxProblem = 300
)

// errBusy: the slot is taken; nothing is wrong with the plugin.
var errBusy = errors.New("the plugin is busy with something else; try again later")

// errEnded: the owner changed a key or setting while the program ran.
var errEnded = errors.New("it was ended because a key or setting changed")

type runKey struct {
	plugin  int64
	project string
}

// oneShot is a running one-shot program and what allows it.
type oneShot struct {
	digest string
	still  func(Plugin) bool
	stop   func()
}

func (o *oneShot) allowed(p Plugin) bool { return p.Digest == o.digest && o.still(p) }

// Task is one line a trigger prints.
type Task struct {
	// Key names the thing the task is about (an issue's address, say). Baton files a key once per project.
	Key   string `json:"key"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// parseTasks reads a trigger's output: one JSON object a line. One bad line spoils the run, so that its author
// notices.
func parseTasks(out []byte) ([]Task, error) {
	ts := []Task{}
	for i, line := range bytes.Split(out, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) == 0 {
			continue
		}
		if len(ts) == maxTasks {
			return nil, fmt.Errorf("it printed more than %d tasks", maxTasks)
		}
		bad := func(why string) error { return fmt.Errorf("line %d of its output: %s", i+1, why) }
		var t Task
		d := json.NewDecoder(bytes.NewReader(line))
		d.DisallowUnknownFields()
		if err := d.Decode(&t); err != nil || d.More() {
			return nil, bad(`want one JSON object with "key", "title" and "text"`)
		}
		switch {
		case t.Key == "" || !oneLine(t.Key) || len(t.Key) > maxTaskKey:
			return nil, bad(fmt.Sprintf("key: want one line of at most %d bytes", maxTaskKey))
		case strings.TrimSpace(t.Title) == "" || utf8.RuneCountInString(t.Title) > maxTaskTitle:
			return nil, bad(fmt.Sprintf("title: want 1 to %d characters", maxTaskTitle))
		}
		t.Text = clipRunes(t.Text, maxTaskText)
		ts = append(ts, t)
	}
	return ts, nil
}

// free waits, under the starting lock, until no agent's call uses the plugin's session, and ends that session. A
// session that waits for that lock itself is not in the slot yet: it gets it next.
func (m *Manager) free(ctx context.Context, id int64) error {
	for {
		m.mu.Lock()
		s := m.live[id]
		if s == nil || !s.placed {
			m.mu.Unlock()
			return nil
		}
		if s.calls == 0 {
			delete(m.live, id)
			m.mu.Unlock()
			m.drop(s)
			return nil
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return errBusy
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// once runs a one-shot program of the plugin and returns what it printed, keys and all. Its errors hold no key. still is the
// owner's permission, read again when the slot is free, which may take a while.
func (m *Manager) once(ctx context.Context, p Plugin, command []string, projectID string, input []byte, limit int64, still func(Plugin) bool) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	unlock, err := m.starting(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := m.free(ctx, p.ID); err != nil {
		return nil, err
	}
	ended := false // by End: taken back while it ran
	m.mu.Lock()
	if m.ones == nil {
		m.ones = map[int64]*oneShot{}
	}
	one := &oneShot{digest: p.Digest, still: still, stop: func() {
		m.mu.Lock()
		ended = true
		m.mu.Unlock()
		cancel()
	}}
	m.ones[p.ID] = one
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.ones, p.ID)
		m.mu.Unlock()
	}()
	// after the registration: whatever is taken back from here on ends the program
	now, err := m.Store.Get(p.ID)
	if err != nil || !one.allowed(now) {
		return nil, ErrNotAllowed
	}
	p = now
	keys, err := m.keys(p)
	if err != nil {
		return nil, err
	}
	st := Start{Command: command, Once: true, Input: input}
	if projectID != "" {
		if miss := p.MissingSettings(projectID); len(miss) > 0 {
			return nil, fmt.Errorf("its setting %s has no value for this project", miss[0])
		}
		for _, x := range p.Manifest.Settings {
			if x.PerProject {
				st.Env = append(st.Env, x.Name+"="+p.Settings[projectID][x.Name])
			}
		}
	}
	conn, err := m.open(ctx, p, st, keys, false)
	if err != nil {
		return nil, errors.New(mask(err.Error(), keys))
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	out, err := io.ReadAll(io.LimitReader(conn, limit+1))
	m.mu.Lock()
	taken := ended
	m.mu.Unlock()
	switch {
	case taken:
		if now, err := m.Store.Get(p.ID); err == nil && one.allowed(now) {
			return nil, errEnded
		}
		return nil, ErrNotAllowed
	case ctx.Err() != nil:
		return nil, errors.New("it did not finish in time")
	case err != nil:
		return nil, err
	case int64(len(out)) > limit:
		return nil, errors.New("it printed more than Baton takes")
	case conn.Code() != 0:
		why := fmt.Sprintf("it ended with code %d", conn.Code())
		if conn.Code() == noExitCode {
			why = "it was ended"
		}
		if t := strings.TrimSpace(maskTail(conn.Tail(), keys)); t != "" {
			why += ": " + strings.ToValidUTF8(t, "?")
		}
		return nil, errors.New(why)
	}
	return out, nil
}

// ask runs the trigger for a project and returns every task it printed.
func (m *Manager) ask(ctx context.Context, p Plugin, projectID string) ([]Task, error) {
	ctx, cancel := context.WithTimeout(ctx, orDur(m.OnceTime, triggerTime))
	defer cancel()
	out, err := m.once(ctx, p, p.Manifest.Triggers[0].Command, projectID, nil, maxTaskOutput, func(p Plugin) bool { return p.Proposes(projectID) && m.may(projectID) })
	if err != nil {
		return nil, err
	}
	ts, err := parseTasks(out)
	if err != nil {
		return nil, err
	}
	keys, err := m.keys(p)
	if err != nil {
		return nil, err
	}
	for i, t := range ts { // decoded: in JSON a key may be written with escapes
		ts[i] = Task{Key: mask(t.Key, keys), Title: mask(t.Title, keys), Text: mask(t.Text, keys)}
	}
	return ts, nil
}

// TryTrigger runs the trigger for an allowed project and returns what it would file now. It files nothing.
func (m *Manager) TryTrigger(ctx context.Context, id int64, projectID string) ([]Task, error) {
	p, err := m.Store.Get(id)
	if err != nil {
		return nil, err
	}
	if !p.Proposes(projectID) || !m.may(projectID) {
		return nil, ErrNotAllowed
	}
	ts, err := m.ask(ctx, p, projectID)
	if err != nil {
		return nil, err
	}
	return m.Store.unfiled(p.Manifest.Name, projectID, ts)
}

func (m *Manager) may(projectID string) bool { return m.May != nil && m.May(projectID) }

// runTriggers starts what is due: every plugin on its own, so one that hangs delays no other, and its projects one
// after the other. The returned group is done when they are (tests).
func (m *Manager) runTriggers(ctx context.Context) *sync.WaitGroup {
	var wg sync.WaitGroup
	ps, err := m.Store.List()
	if err != nil {
		m.log().Warn("plugin triggers", "err", err)
		return &wg
	}
	for _, x := range ps {
		if !slices.ContainsFunc(x.Projects, func(project string) bool { return m.due(x, project) }) {
			continue
		}
		m.mu.Lock()
		going := m.round[x.ID]
		if m.round == nil {
			m.round = map[int64]bool{}
		}
		m.round[x.ID] = true
		m.mu.Unlock()
		if going {
			continue
		}
		wg.Add(1)
		safego.Go("plugin triggers", func() {
			defer wg.Done()
			defer func() {
				m.mu.Lock()
				delete(m.round, x.ID)
				m.mu.Unlock()
			}()
			for _, project := range x.Projects {
				if ctx.Err() != nil {
					return
				}
				// read again: the runs before it took a while
				if p, err := m.Store.Get(x.ID); err == nil && m.due(p, project) {
					m.trigger(ctx, p, project)
				}
			}
		})
	}
	return &wg
}

func (m *Manager) due(p Plugin, projectID string) bool {
	return p.Proposes(projectID) && len(p.MissingSettings(projectID)) == 0 &&
		m.Store.now().Sub(p.Runs[projectID].At) >= p.Manifest.Triggers[0].Interval() && m.may(projectID)
}

// trigger runs one trigger for one project and files what is new.
func (m *Manager) trigger(ctx context.Context, p Plugin, projectID string) {
	ts, err := m.ask(ctx, p, projectID)
	if ctx.Err() != nil {
		return // Baton is stopping
	}
	if err == nil {
		err = m.fileTasks(p, projectID, ts)
	}
	if waits := m.waits(p.ID, projectID, errors.Is(err, errBusy)); errors.Is(err, errBusy) && !waits ||
		errors.Is(err, ErrNotAllowed) || errors.Is(err, errEnded) {
		return // taken back meanwhile, or due again at the next look
	}
	problem := ""
	if err != nil {
		problem = clipRunes(err.Error(), maxProblem)
		m.log().Warn("plugin trigger failed", "plugin", p.Manifest.Name, "project", projectID, "err", problem)
	}
	fails, err := m.Store.triggerResult(p.ID, projectID, problem)
	if err != nil {
		m.log().Warn("plugin trigger result not stored", "plugin", p.Manifest.Name, "err", err)
	}
	if fails >= alertAfter && m.tellFailure(p.ID) {
		m.Alert("Baton: a plugin fails", fmt.Sprintf("Baton: the trigger of the plugin %s failed %d times in a row. Baton keeps trying. Settings, Plugins shows why.", p.Manifest.Name, alertAfter))
	}
}

// waits notes whether a trigger found its slot busy and reports that it has for longer than busyLimit.
func (m *Manager) waits(id int64, projectID string, busy bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, now := runKey{id, projectID}, m.Store.now()
	since, ok := m.busy[k]
	if busy && !ok {
		if m.busy == nil {
			m.busy = map[runKey]time.Time{}
		}
		m.busy[k] = now
		return false
	}
	if long := busy && now.Sub(since) >= busyLimit; busy && !long {
		return false
	}
	delete(m.busy, k)
	return busy
}

// tellFailure reports whether the owner is to hear that a plugin's trigger fails: once a day for each plugin,
// however many projects it fails in.
func (m *Manager) tellFailure(id int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Store.now()
	if last, ok := m.told[id]; m.Alert == nil || ok && now.Sub(last) < alertEvery {
		return false
	}
	if m.told == nil {
		m.told = map[int64]time.Time{}
	}
	m.told[id] = now
	return true
}

// fileTasks files the new ones up to the daily limit, if the owner still allows it.
func (m *Manager) fileTasks(p Plugin, projectID string, ts []Task) error {
	fresh, err := m.Store.unfiled(p.Manifest.Name, projectID, ts)
	if err != nil || len(fresh) == 0 {
		return err
	}
	if m.File == nil {
		return errors.New("filing tasks is not set up here")
	}
	n, err := m.Store.filedToday(p.Manifest.Name)
	if err != nil {
		return err
	}
	for _, t := range fresh[:min(len(fresh), max(MaxFiledADay-n, 0))] {
		now, err := m.Store.Get(p.ID)
		if err != nil || !now.Proposes(projectID) || now.Digest != p.Digest || !m.may(projectID) {
			return ErrNotAllowed
		}
		item, err := m.File(p.Manifest.Name, projectID, t)
		if err != nil {
			return err
		}
		// a crash right here files the task once more, held; the other order could lose it without a word
		if err := m.Store.filed(p.Manifest.Name, projectID, t.Key, item); err != nil {
			return err
		}
	}
	return nil
}

// Channels are the plugins Baton's messages go through now (connectors.Registry.SetPlugins).
func (m *Manager) Channels() []notify.Named {
	ps, err := m.Store.List()
	if err != nil {
		m.log().Warn("plugin channels left out", "err", err)
		return nil
	}
	var out []notify.Named
	for _, p := range ps {
		if p.Carries() {
			out = append(out, notify.Named{Name: "plugin " + p.Manifest.Name, Sender: channel{m, p.ID}})
		}
	}
	return out
}

// channel sends through one plugin.
type channel struct {
	m  *Manager
	id int64
}

// Slow tells the fan-out not to wait for it: every message starts a program.
func (c channel) Slow() bool { return true }

// Send implements notify.Sender.
func (c channel) Send(title, body string) error { return c.SendID("", title, body) }

// SendID delivers a message; a repeat carries the same id. The error says nothing of the plugin's own words: they
// are on the page.
func (c channel) SendID(id, title, body string) error {
	p, err := c.m.Store.Get(c.id)
	if err != nil || !p.Carries() {
		return fmt.Errorf("plugin: %w", notify.ErrNotSet)
	}
	err = c.m.carry(context.Background(), p, id, title, body)
	if errors.Is(err, ErrNotAllowed) {
		return fmt.Errorf("plugin: %w", notify.ErrNotSet) // taken back meanwhile: no retry
	}
	if err != nil {
		return fmt.Errorf("plugin %s did not take the message", p.Manifest.Name)
	}
	return nil
}

// TryChannel sends a test message through the plugin.
func (m *Manager) TryChannel(ctx context.Context, id int64) error {
	p, err := m.Store.Get(id)
	if err != nil {
		return err
	}
	if !p.Carries() {
		return ErrNotAllowed
	}
	return m.carry(ctx, p, "test", "Baton test", "Plugin test message")
}

func (m *Manager) carry(ctx context.Context, p Plugin, id, title, body string) error {
	text := notify.Telegram{Host: m.Host}.Format(title, body)
	if text == "" {
		return errors.New("empty message")
	}
	in, err := json.Marshal(map[string]string{"id": id, "text": text})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, orDur(m.OnceTime, channelTime))
	defer cancel()
	_, err = m.once(ctx, p, p.Manifest.Channels[0].Command, "", append(in, '\n'), maxFrame, Plugin.Carries)
	if errors.Is(err, ErrNotAllowed) {
		return err
	}
	problem := ""
	if err != nil {
		problem = clipRunes(err.Error(), maxProblem)
	}
	if serr := m.Store.channelResult(p.ID, problem); serr != nil {
		m.log().Warn("plugin channel result not stored", "plugin", p.Manifest.Name, "err", serr)
	}
	return err
}
