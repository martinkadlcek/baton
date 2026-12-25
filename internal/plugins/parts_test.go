package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"baton/internal/notify"
)

const partsHead = `
name = "parts"
version = "1"
description = "Both"
[[secret]]
name = "API_KEY"
`

func TestManifestParts(t *testing.T) {
	trigger := "[[trigger]]\ncommand = [\"./t\"]\nevery = \"15m\"\n"
	channel := "[[channel]]\ncommand = [\"./c\"]\n"
	per := "[[setting]]\nname = \"REPO\"\nper_project = true\n"
	for name, tc := range map[string]struct {
		text string
		ok   bool
	}{
		"trigger":                       {partsHead + trigger, true},
		"channel":                       {partsHead + channel, true},
		"both":                          {partsHead + trigger + channel, true},
		"trigger by project":            {partsHead + per + trigger, true},
		"by project with a channel":     {partsHead + per + trigger + channel, false},
		"by project without a trigger":  {partsHead + per + channel, false},
		"nothing":                       {partsHead, false},
		"two triggers":                  {partsHead + trigger + trigger, false},
		"too often":                     {partsHead + strings.Replace(trigger, "15m", "10s", 1), false},
		"too rarely":                    {partsHead + strings.Replace(trigger, "15m", "48h", 1), false},
		"no command":                    {partsHead + "[[channel]]\n", false},
		"a setting that is a key":       {partsHead + "[[setting]]\nname = \"GITHUB_TOKEN\"\n" + channel, false},
		"a setting named as the secret": {partsHead + "[[setting]]\nname = \"API_KEY\"\n" + channel, false},
		"a setting for the loader":      {partsHead + "[[setting]]\nname = \"LD_PRELOAD\"\n" + channel, false},
		"address with a channel":        {partsHead + "[[mcp]]\nurl = \"https://m.example.com\"\n[network]\nhosts = [\"m.example.com\"]\n" + channel, false},
	} {
		if _, err := ParseManifest([]byte(tc.text)); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParseTasks(t *testing.T) {
	ts, err := parseTasks([]byte("\n{\"key\":\"a\",\"title\":\"T\",\"text\":\"x\\ny\"}\n\n{\"key\":\"b\",\"title\":\"U\"}"))
	if err != nil || len(ts) != 2 || ts[0].Text != "x\ny" {
		t.Fatalf("%+v %v", ts, err)
	}
	for name, s := range map[string]string{
		"not JSON": "hello", "no key": `{"title":"T"}`, "no title": `{"key":"a","title":" "}`, "two on a line": `{"key":"a","title":"T"}{"key":"b","title":"T"}`,
		"another field": `{"key":"a","title":"T","held":false}`, "key of two lines": `{"key":"a\nb","title":"T"}`, "array": `[]`,
		"too many": strings.Repeat(`{"key":"a","title":"T"}`+"\n", maxTasks+1), "long key": `{"key":"` + strings.Repeat("a", 201) + `","title":"T"}`,
	} {
		if _, err := parseTasks([]byte(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

type partsRig struct {
	*rig
	filed []string
	// onFile runs before a task is filed.
	onFile func()
	allow  atomic.Bool
	dir    string // the test's own, for the scripts to talk through
}

// newParts installs and approves a plugin of a trigger and a channel, written as shell scripts, for project "proj".
func newParts(t *testing.T, trigger, channel string) *partsRig {
	t.Helper()
	r := &partsRig{rig: newManager(t), dir: t.TempDir()}
	r.allow.Store(true)
	r.May = func(string) bool { return r.allow.Load() }
	r.File = func(plugin, project string, x Task) (string, error) {
		if r.onFile != nil {
			r.onFile()
		}
		r.filed = append(r.filed, project+" "+x.Key+" "+x.Title)
		return fmt.Sprintf("T-%d", len(r.filed)), nil
	}
	m, err := ParseManifest([]byte(partsHead + "[[setting]]\nname = \"WHERE\"\n[[trigger]]\ncommand = [\"./t\"]\nevery = \"15m\"\n[[channel]]\ncommand = [\"./c\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	sh := "#!/bin/sh\n"
	p, err := r.Install(Package{Source: src, Manifest: m, Files: tarOf(t, map[string]string{"t": sh + trigger, "c": sh + channel})}, "owner")
	if err != nil {
		t.Fatal(err)
	}
	r.id = p.ID
	if err := errors.Join(r.Creds.Set(SecretName("parts", "API_KEY"), "key-abcdef"), r.Store.SetSetting(p.ID, "", "WHERE", r.dir, "owner"),
		r.Store.Approve(p.ID, p.Digest, nil, Parts{Channel: true, Trigger: true}, "owner"), r.Store.AllowProject(p.ID, "proj", "owner")); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *partsRig) get(t *testing.T) Plugin {
	t.Helper()
	p, err := r.Store.Get(r.id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

const oneTask = `echo '{"key":"a","title":"First","text":"key-abcdef"}'` + "\n"

func TestTriggerFilesEachKeyOnce(t *testing.T) {
	r := newParts(t, oneTask+`echo '{"key":"a","title":"Again"}'`+"\n", "")
	now := time.Now()
	r.Store.Now = func() time.Time { return now }
	r.runTriggers(t.Context()).Wait()
	if len(r.filed) != 1 || r.filed[0] != "proj a First" {
		t.Fatalf("filed %q; %+v", r.filed, r.get(t).Runs)
	}
	r.runTriggers(t.Context()).Wait() // not due
	if got := r.get(t).Runs["proj"].At.Unix(); got != now.Unix() {
		t.Errorf("last run %d", got)
	}
	now = now.Add(16 * time.Minute)
	r.runTriggers(t.Context()).Wait()
	if len(r.filed) != 1 || r.get(t).Runs["proj"].At.Unix() != now.Unix() {
		t.Errorf("filed %q after the second run", r.filed)
	}
	// a new version is installed anew; it does not file everything again
	if err := r.Remove(r.id, "owner"); err != nil {
		t.Fatal(err)
	}
	if ts, err := r.Store.unfiled("parts", "proj", []Task{{Key: "a"}, {Key: "b"}}); err != nil || len(ts) != 1 || ts[0].Key != "b" {
		t.Errorf("after a reinstall: %v %v", ts, err)
	}
}

func TestTriggerDailyLimit(t *testing.T) {
	r := newParts(t, `for i in 1 2 3 4 5 6 7 8 9 10 11 12 13; do echo "{\"key\":\"$i\",\"title\":\"T\"}"; done`, "")
	now := time.Now()
	r.Store.Now = func() time.Time { return now }
	r.runTriggers(t.Context()).Wait()
	if len(r.filed) != MaxFiledADay {
		t.Fatalf("filed %d", len(r.filed))
	}
	now = now.Add(time.Hour)
	r.runTriggers(t.Context()).Wait()
	if len(r.filed) != MaxFiledADay {
		t.Errorf("filed %d in one day", len(r.filed))
	}
	now = now.Add(24 * time.Hour)
	r.runTriggers(t.Context()).Wait()
	if len(r.filed) != 13 {
		t.Errorf("filed %d the next day", len(r.filed))
	}
}

func TestTriggerPermissionTakenBack(t *testing.T) {
	two := oneTask + `echo '{"key":"b","title":"Second"}'` + "\n"
	for name, take := range map[string]func(*partsRig) error{
		"project":      func(r *partsRig) error { return r.Store.DisallowProject(r.id, "proj", "owner") },
		"off":          func(r *partsRig) error { return r.Store.SetOn(r.id, false, "owner") },
		"stop all":     func(r *partsRig) error { _, err := r.Store.StopAll("owner"); return err },
		"removed":      func(r *partsRig) error { return r.Remove(r.id, "owner") },
		"work project": func(r *partsRig) error { r.allow.Store(false); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := newParts(t, two, "")
			r.onFile = func() { // while the first task is filed
				if err := take(r); err != nil {
					t.Error(err)
				}
			}
			r.runTriggers(t.Context()).Wait()
			if len(r.filed) != 1 {
				t.Errorf("filed %q", r.filed)
			}
			r = newParts(t, two, "")
			if err := take(r); err != nil {
				t.Fatal(err)
			}
			r.runTriggers(t.Context()).Wait()
			if len(r.filed) != 0 {
				t.Errorf("filed %q without permission", r.filed)
			}
			if _, err := r.TryTrigger(t.Context(), r.id, "proj"); err == nil {
				t.Error("tried without permission")
			}
		})
	}
}

func TestTriggerFailureIsToldOnceWithoutTheKey(t *testing.T) {
	r := newParts(t, `echo "bad key $API_KEY" >&2; `+oneTask+`exit 4`, "")
	now := time.Now()
	r.Store.Now = func() time.Time { return now }
	for range 5 {
		r.runTriggers(t.Context()).Wait()
		now = now.Add(time.Hour)
	}
	run := r.get(t).Runs["proj"]
	if run.Fails != 5 || !strings.Contains(run.Error, "code 4: bad key [API_KEY]") {
		t.Errorf("%+v", run)
	}
	if len(r.filed) != 0 || len(r.alerts) != 1 || strings.Contains(r.alerts[0], "bad key") {
		t.Errorf("filed %q, alerts %q", r.filed, r.alerts)
	}
}

func TestTryTriggerFilesNothing(t *testing.T) {
	r := newParts(t, oneTask, "")
	ts, err := r.TryTrigger(t.Context(), r.id, "proj")
	if err != nil || len(ts) != 1 || ts[0].Text != "[API_KEY]" {
		t.Fatalf("%+v %v", ts, err)
	}
	if len(r.filed) != 0 || len(r.get(t).Runs) != 0 {
		t.Errorf("filed %q", r.filed)
	}
}

func TestChannel(t *testing.T) {
	r := newParts(t, "", `cat > "$WHERE/got"; [ ! -e "$WHERE/fail" ] || { echo "no $API_KEY" >&2; exit 1; }`)
	cs := r.Channels()
	if len(cs) != 1 {
		t.Fatalf("channels %v", cs)
	}
	send := cs[0].Sender.(channel)
	if !send.Slow() {
		t.Error("the fan-out would wait for it")
	}
	if err := send.SendID("id-1", "Title", "Body"); err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	b, _ := os.ReadFile(filepath.Join(r.dir, "got"))
	if err := json.Unmarshal(b, &got); err != nil || got["id"] != "id-1" || !strings.Contains(got["text"], "Body") || len(got) != 2 {
		t.Errorf("got %s %v", b, err)
	}
	if p := r.get(t); p.ChannelAt.IsZero() || p.ChannelError != "" {
		t.Errorf("%+v", p.ChannelError)
	}
	_ = os.WriteFile(filepath.Join(r.dir, "fail"), nil, 0o600)
	err := send.Send("Title", "Body")
	if err == nil || strings.Contains(err.Error(), "no ") {
		t.Errorf("the plugin's own words in %v", err)
	}
	if e := r.get(t).ChannelError; !strings.Contains(e, "code 1: no [API_KEY]") {
		t.Errorf("stored %q", e)
	}
	if err := r.Store.SetOn(r.id, false, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := send.Send("Title", "Body"); !errors.Is(err, notify.ErrNotSet) || len(r.Channels()) != 0 {
		t.Errorf("turned off: %v", err)
	}
}

// Only what the owner ticked works.
func TestPartsAreTickedOneByOne(t *testing.T) {
	r := newParts(t, oneTask, "cat >/dev/null")
	p := r.get(t)
	if err := r.Store.Approve(r.id, p.Digest, nil, Parts{Channel: true}, "owner"); err != nil {
		t.Fatal(err)
	}
	r.runTriggers(t.Context()).Wait()
	if len(r.filed) != 0 || len(r.Channels()) != 1 {
		t.Errorf("filed %q, %d channels", r.filed, len(r.Channels()))
	}
	if err := r.Store.Approve(r.id, p.Digest, []string{"x"}, Parts{}, "owner"); !errors.Is(err, ErrChanged) {
		t.Errorf("a tool it does not have: %v", err)
	}
}

func TestHangingProgramEnds(t *testing.T) {
	r := newParts(t, `touch "$WHERE/up"; sleep 60`, "")
	up := func() {
		for range 200 {
			if _, err := os.Stat(filepath.Join(r.dir, "up")); err == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Error("it did not start")
	}
	began := time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	go func() { up(); cancel() }()
	if _, err := r.TryTrigger(ctx, r.id, "proj"); err == nil {
		t.Error("a hanging trigger succeeded")
	}
	// Stop all ends it too, by the sweep
	_ = os.Remove(filepath.Join(r.dir, "up"))
	go func() {
		up()
		if _, err := r.Store.StopAll("owner"); err != nil {
			t.Error(err)
		}
		r.sweep()
	}()
	if _, err := r.TryTrigger(t.Context(), r.id, "proj"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("stopped: %v", err)
	}
	if d := time.Since(began); d > 20*time.Second {
		t.Errorf("took %s", d)
	}
}

// started waits until the plugin's script has made the file.
func (r *partsRig) started(t *testing.T, name string) {
	t.Helper()
	for range 300 {
		if _, err := os.Stat(filepath.Join(r.dir, name)); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the program did not start")
}

// What the owner takes back ends the program that is using it, not only what comes after it.
func TestPermissionTakenBackWhileItRuns(t *testing.T) {
	for name, take := range map[string]func(*partsRig, Plugin) error{
		"project": func(r *partsRig, _ Plugin) error { return r.Store.DisallowProject(r.id, "proj", "owner") },
		"tick": func(r *partsRig, p Plugin) error {
			return r.Store.Approve(r.id, p.Digest, nil, Parts{Channel: true}, "owner")
		},
		"work project": func(r *partsRig, _ Plugin) error { r.allow.Store(false); return nil },
		"off":          func(r *partsRig, _ Plugin) error { return r.Store.SetOn(r.id, false, "owner") },
	} {
		t.Run(name, func(t *testing.T) {
			r := newParts(t, `touch "$WHERE/up"; sleep 6; touch "$WHERE/end"`, "")
			wg := r.runTriggers(t.Context())
			r.started(t, "up")
			if err := take(r, r.get(t)); err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			r.sweep()
			wg.Wait()
			if d := time.Since(began); d > 4*time.Second {
				t.Errorf("it ran on for %s", d)
			}
			if _, err := os.Stat(filepath.Join(r.dir, "end")); err == nil {
				t.Error("it ran to its end")
			}
			if len(r.get(t).Runs) != 0 {
				t.Error("counted as a run")
			}
		})
	}
}

func TestSlowProgramHitsItsLimit(t *testing.T) {
	r := newParts(t, "sleep 60", "sleep 60")
	r.OnceTime = 1500 * time.Millisecond
	began := time.Now()
	r.runTriggers(t.Context()).Wait()
	if e := r.get(t).Runs["proj"].Error; !strings.Contains(e, "in time") {
		t.Errorf("trigger: %q", e)
	}
	if err := r.TryChannel(t.Context(), r.id); err == nil || !strings.Contains(err.Error(), "in time") {
		t.Errorf("channel: %v", err)
	}
	if d := time.Since(began); d > 12*time.Second {
		t.Errorf("took %s", d)
	}
}

// A plugin in the middle of its round is not started again, and it does not keep the others from theirs.
func TestAHangingTriggerDelaysNoOther(t *testing.T) {
	r := newParts(t, `touch "$WHERE/up"; sleep 60`, "")
	sock := slotOf(t, &Host{Proxy: filepath.Join(r.Sockets, "2", "proxy.sock")})
	if err := os.Symlink(sock, filepath.Join(r.Sockets, "2.sock")); err != nil {
		t.Fatal(err)
	}
	r.Gates.Close()
	g, err := OpenGates(r.Sockets, 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	r.Gates = g
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := r.runTriggers(ctx)
	r.started(t, "up")
	m, err := ParseManifest([]byte("name = \"other\"\nversion = \"1\"\n[[trigger]]\ncommand = [\"./t\"]\nevery = \"15m\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Install(Package{Source: src, Manifest: m, Files: tarOf(t, map[string]string{"t": "#!/bin/sh\n" + oneTask})}, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(r.Store.Approve(p.ID, p.Digest, nil, Parts{Trigger: true}, "owner"), r.Store.AllowProject(p.ID, "proj", "owner")); err != nil {
		t.Fatal(err)
	}
	r.runTriggers(ctx).Wait() // the second plugin only: the first is still at it
	if len(r.filed) != 1 {
		t.Errorf("filed %q", r.filed)
	}
	cancel()
	first.Wait()
}

func TestFailuresInManyProjectsAreOneAlert(t *testing.T) {
	r := newParts(t, "exit 1", "")
	for i := range 4 {
		if err := r.Store.AllowProject(r.id, fmt.Sprintf("p%d", i), "owner"); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	r.Store.Now = func() time.Time { return now }
	for range 4 {
		r.runTriggers(t.Context()).Wait()
		now = now.Add(time.Hour)
	}
	if len(r.alerts) != 1 {
		t.Errorf("alerts %q", r.alerts)
	}
}

// A key is masked also when the kept end of stderr begins in its middle and when JSON writes it with escapes.
func TestKeysCutOrEscaped(t *testing.T) {
	const key = `key"abcdef`
	r := newParts(t, `if [ -e "$WHERE/bad" ]; then i=0; printf 'xx%s' "$API_KEY" >&2; head -c 4090 /dev/zero | tr '\0' z >&2; exit 1; fi
echo '{"key":"key\"abcdef","title":"T key\"abcdef","text":"\u006bey\"abcdef"}'`, "")
	if err := r.Creds.Set(SecretName("parts", "API_KEY"), key); err != nil {
		t.Fatal(err)
	}
	ts, err := r.TryTrigger(t.Context(), r.id, "proj")
	if err != nil || len(ts) != 1 || strings.Contains(ts[0].Key+ts[0].Title+ts[0].Text, "abcdef") {
		t.Errorf("%+v %v", ts, err)
	}
	_ = os.WriteFile(filepath.Join(r.dir, "bad"), nil, 0o600)
	if _, err := r.TryTrigger(t.Context(), r.id, "proj"); err == nil || !strings.Contains(err.Error(), "zzz") || strings.Contains(err.Error(), "abc") || strings.Contains(err.Error(), "def") {
		t.Errorf("%.80v", err)
	}
}

// A message that a changed key interrupts is tried again: the channel is still allowed.
func TestChangedKeyDoesNotLoseAMessage(t *testing.T) {
	r := newParts(t, "", `touch "$WHERE/up"; sleep 20`)
	errs := make(chan error, 1)
	go func() { errs <- r.Channels()[0].Send("T", "B") }()
	r.started(t, "up")
	if err := r.SetKey(r.get(t), "API_KEY", "another-key", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := <-errs; err == nil || errors.Is(err, notify.ErrNotSet) {
		t.Errorf("%v", err)
	}
	// and a trigger it interrupts is no failed run: it is due at once
	r = newParts(t, `touch "$WHERE/up"; sleep 20`, "")
	wg := r.runTriggers(t.Context())
	r.started(t, "up")
	r.End(r.id)
	wg.Wait()
	if len(r.get(t).Runs) != 0 {
		t.Errorf("counted as a run: %+v", r.get(t).Runs)
	}
}

// Waiting for the slot is no failure, but waiting for an hour is one the owner sees.
func TestTriggerThatNeverGetsItsSlot(t *testing.T) {
	r := newParts(t, oneTask, "")
	r.OnceTime = 50 * time.Millisecond
	now := time.Now()
	r.Store.Now = func() time.Time { return now }
	unlock, err := r.starting(t.Context(), r.id)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for i := range 3 {
		r.runTriggers(t.Context()).Wait()
		if n := len(r.get(t).Runs); n != 0 != (i == 2) {
			t.Errorf("after %d half hours: %d runs", i, n)
		}
		now = now.Add(31 * time.Minute)
	}
	if e := r.get(t).Runs["proj"].Error; !strings.Contains(e, "busy") {
		t.Errorf("%q", e)
	}
}

func TestTooMuchOutput(t *testing.T) {
	r := newParts(t, "yes", "")
	if _, err := r.TryTrigger(t.Context(), r.id, "proj"); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("%v", err)
	}
}

// A one-shot and tool calls share one slot: each waits for the other and neither waits forever.
func TestOneShotsAndCallsShareTheSlot(t *testing.T) {
	bin, err := hostileOnce()
	if err != nil {
		t.Fatal(err)
	}
	r := &partsRig{rig: newManager(t)}
	m, err := ParseManifest([]byte("name = \"hostile\"\nversion = \"1\"\n[[mcp]]\ncommand = [\"./h\"]\n[[channel]]\ncommand = [\"./c\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Install(Package{Source: src, Manifest: m, Files: tarOf(t, map[string]string{"h": string(bin), "c": "#!/bin/sh\ncat >/dev/null\n"})}, "owner")
	if err != nil {
		t.Fatal(err)
	}
	r.id = p.ID
	if p, err = r.Check(t.Context(), p.ID); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(r.Store.Approve(p.ID, p.Digest, []string{"echo"}, Parts{Channel: true}, "owner"), r.Store.AllowProject(p.ID, "proj", "owner")); err != nil {
		t.Fatal(err)
	}
	// a session in the slot, then a message and a call that wait together: the message is first
	if _, err := r.call(t, "echo", `{"q":"x"}`); err != nil {
		t.Fatal(err)
	}
	r.End(r.id)
	unlock, err := r.starting(t.Context(), r.id)
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	go func() { errs <- r.TryChannel(t.Context(), r.id) }()
	time.Sleep(200 * time.Millisecond)
	go func() { _, err := r.call(t, "echo", `{"q":"x"}`); errs <- err }()
	time.Sleep(200 * time.Millisecond)
	began := time.Now()
	unlock()
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	// and a message while the call's session is idle in the slot
	if err := r.TryChannel(t.Context(), r.id); err != nil {
		t.Error(err)
	}
	if d := time.Since(began); d > 10*time.Second {
		t.Errorf("took %s", d)
	}
}
