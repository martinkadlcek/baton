package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"baton/internal/credentials"
	"baton/internal/plugins"
	"baton/internal/projects"
)

type pluginEnv struct {
	*autopilotEnv
	m      *plugins.Manager
	alerts chan string
}

func newPluginEnv(t *testing.T) *pluginEnv {
	t.Helper()
	e := &pluginEnv{autopilotEnv: newAutopilotEnv(t), alerts: make(chan string, 20)}
	e.m = &plugins.Manager{Store: &plugins.Store{DB: e.s.DB}, Creds: credentials.NewMemory(), Files: t.TempDir()}
	e.s.Plugins = e.m
	e.s.Alert = func(_, body string) error { e.alerts <- body; return nil }
	e.h = e.s.Handler()
	return e
}

type pluginsBody struct {
	Plugins  []pluginJSON `json:"plugins"`
	Projects []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"projects"`
	Programs bool `json:"programs"`
}

func (e *pluginEnv) view(t *testing.T) pluginsBody {
	t.Helper()
	var v pluginsBody
	if err := json.Unmarshal(e.call(t, "GET", "/api/plugins", "", 200), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

const farPlugin = `{"kind":"url","ref":"https://far.example.com/mcp","name":"far","keys":["TOKEN"],"headers":{"Authorization":"Bearer ${TOKEN}"}}`

func TestPluginFromInstallToProject(t *testing.T) {
	e := newPluginEnv(t)
	e.call(t, "POST", "/api/plugins", farPlugin, 200)
	v := e.view(t)
	if len(v.Plugins) != 1 || v.Plugins[0].State != "keys" || v.Programs {
		t.Fatalf("after install: %+v", v)
	}
	p := v.Plugins[0]
	body := string(e.call(t, "PUT", "/api/plugins/1/keys/TOKEN", `{"value":"tok-secret-1"}`, 200))
	body += string(e.call(t, "GET", "/api/plugins", "", 200))
	e.call(t, "PUT", "/api/plugins/1/keys/OTHER", `{"value":"x"}`, 400)
	if strings.Contains(body, "tok-secret-1") {
		t.Error("the key came back")
	}
	if v = e.view(t); v.Plugins[0].State != "check" || !v.Plugins[0].Keys[0].Set {
		t.Errorf("after the key: %+v", v.Plugins[0])
	}
	if _, err := e.m.Store.SetTools(p.ID, []plugins.Tool{{Name: "now", Schema: `{"type":"object"}`}, {Name: "drop", Schema: `{"type":"object"}`}}); err != nil {
		t.Fatal(err)
	}
	v = e.view(t)
	if v.Plugins[0].State != "approve" || len(v.Plugins[0].Tools) != 2 {
		t.Fatalf("after the check: %+v", v.Plugins[0])
	}
	for _, x := range v.Plugins[0].Tools {
		if x.Allowed || !x.New {
			t.Errorf("a tool is allowed before the owner said so: %+v", x)
		}
	}
	e.call(t, "POST", "/api/plugins/1/approve", `{"digest":"old","tools":["now"]}`, 409)
	e.call(t, "POST", "/api/plugins/1/approve", `{"digest":"`+v.Plugins[0].Digest+`","tools":["now"]}`, 200)
	id := v.Projects[0].ID
	e.call(t, "POST", "/api/plugins/1/projects", `{"project":"`+id+`","allowed":true}`, 200)
	if v = e.view(t); v.Plugins[0].State != "on" || len(v.Plugins[0].Projects) != 1 {
		t.Errorf("approved: %+v", v.Plugins[0])
	}
	if ts, err := e.m.For(id); err != nil || len(ts) != 1 || ts[0].Name != "now" {
		t.Errorf("offered %+v %v", ts, err)
	}
	if _, err := e.m.Store.SetTools(p.ID, []plugins.Tool{{Name: "now", Description: "other", Schema: `{"type":"object"}`}}); err != nil {
		t.Fatal(err)
	}
	if v = e.view(t); v.Plugins[0].State != "changed" || !v.Plugins[0].Tools[0].New {
		t.Errorf("changed: %+v", v.Plugins[0])
	}
	e.call(t, "DELETE", "/api/plugins/1", "", 200)
	e.call(t, "DELETE", "/api/plugins/1", "", 404)
	if e.m.Creds.Has(plugins.SecretName("far", "TOKEN")) {
		t.Error("the key outlived the plugin")
	}
}

func TestPluginGivingNeedsAFreshPasskey(t *testing.T) {
	e := newPluginEnv(t)
	e.call(t, "POST", "/api/plugins", farPlugin, 200)
	e.fresh = false
	id := e.view(t).Projects[0].ID
	for _, c := range [][3]string{
		{"POST", "/api/plugins", farPlugin},
		{"PUT", "/api/plugins/1/keys/TOKEN", `{"value":"x"}`},
		{"PUT", "/api/plugins/1/settings/REPO", `{"value":"x"}`},
		{"POST", "/api/plugins/1/try", `{"part":"channel"}`},
		{"POST", "/api/plugins/1/check", ``},
		{"POST", "/api/plugins/1/approve", `{"digest":"x","tools":[]}`},
		{"POST", "/api/plugins/1/on", `{"on":true}`},
		{"POST", "/api/plugins/1/on", `nonsense`},
		{"POST", "/api/plugins/1/projects", `{"project":"` + id + `","allowed":true}`},
	} {
		if b := e.call(t, c[0], c[1], c[2], http.StatusForbidden); !strings.Contains(string(b), `"step_up":true`) {
			t.Errorf("%s %s: %s", c[0], c[1], b)
		}
	}
	// taking away works without it
	e.call(t, "POST", "/api/plugins/1/on", `{"on":false}`, 200)
	e.call(t, "POST", "/api/plugins/1/projects", `{"project":"`+id+`","allowed":false}`, 200)
	e.call(t, "DELETE", "/api/plugins/1", "", 200)
}

func TestPluginPartsAndSettings(t *testing.T) {
	e := newPluginEnv(t)
	m, err := plugins.ParseManifest([]byte("name = \"gh\"\nversion = \"1\"\n[[setting]]\nname = \"REPO\"\nper_project = true\n[[setting]]\nname = \"LABEL\"\n[[trigger]]\ncommand = [\"./t\"]\nevery = \"15m\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Install(plugins.Package{Source: plugins.Source{Kind: plugins.KindGit, Ref: "https://git.example.com/a", Version: strings.Repeat("a", 40)}, Manifest: m}, "owner"); err != nil {
		t.Fatal(err)
	}
	v := e.view(t)
	p := v.Plugins[0]
	if p.State != "settings" || p.Trigger == nil || p.Trigger.Allowed || p.Channel != nil || len(p.Command) != 0 {
		t.Fatalf("%+v", p)
	}
	id := v.Projects[0].ID
	e.call(t, "PUT", "/api/plugins/1/settings/LABEL", `{"value":"bug"}`, 200)
	e.call(t, "PUT", "/api/plugins/1/settings/LABEL", `{"project":"`+id+`","value":"bug"}`, 400) // not one of a project
	e.call(t, "PUT", "/api/plugins/1/settings/REPO", `{"value":"a/b"}`, 400)                     // one of a project
	e.call(t, "PUT", "/api/plugins/1/settings/REPO", `{"project":"nope","value":"a/b"}`, 400)
	e.call(t, "PUT", "/api/plugins/1/settings/REPO", `{"project":"`+id+`","value":"a\nb"}`, 400)
	e.call(t, "PUT", "/api/plugins/1/settings/REPO", `{"project":"`+id+`","value":"a/b"}`, 200)
	p = e.view(t).Plugins[0]
	if p.State != "approve" || p.Settings[0].Values[id] != "a/b" || p.Settings[1].Values[""] != "bug" {
		t.Fatalf("%+v", p)
	}
	e.call(t, "POST", "/api/plugins/1/approve", `{"digest":"`+p.Digest+`","tools":[],"channel":true}`, 409) // it has none
	e.call(t, "POST", "/api/plugins/1/approve", `{"digest":"`+p.Digest+`","tools":[],"trigger":true}`, 200)
	if p = e.view(t).Plugins[0]; p.State != "on" || !p.Trigger.Allowed {
		t.Errorf("%+v", p)
	}
	e.call(t, "POST", "/api/plugins/1/try", `{"part":"trigger","project":"`+id+`"}`, 400) // not allowed there
	if _, err := e.s.DB.Exec(`UPDATE projects SET profile = ? WHERE id = ?`, e.s.Cfg.WorkProfileName, id); err != nil {
		t.Fatal(err)
	}
	hidden := e.call(t, "POST", "/api/plugins/1/try", `{"part":"trigger","project":"`+id+`"}`, 400)
	if unknown := e.call(t, "POST", "/api/plugins/1/try", `{"part":"trigger","project":"nope"}`, 400); string(unknown) != string(hidden) {
		t.Errorf("an unknown project answers %s, a work project %s", unknown, hidden)
	}
	e.call(t, "POST", "/api/plugins/1/try", `{"part":"tool"}`, 400)
}

func TestPluginRefusals(t *testing.T) {
	e := newPluginEnv(t)
	for name, body := range map[string]string{
		"private address": `{"kind":"url","ref":"https://127.0.0.1/mcp","name":"a"}`,
		"plain http":      `{"kind":"url","ref":"http://far.example.com/mcp","name":"a"}`,
		"undeclared key":  `{"kind":"url","ref":"https://far.example.com/mcp","name":"a","headers":{"X":"${NOPE}"}}`,
		"unknown kind":    `{"kind":"folder","ref":"/etc","name":"a"}`,
	} {
		if rec := rdo(t, e.s, "POST", "/api/plugins", body); rec.Code < 400 {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	// without the slots a program cannot be installed
	e.call(t, "POST", "/api/plugins", `{"kind":"npm","ref":"x","version":"1.0.0","name":"ab"}`, 409)
	e.call(t, "POST", "/api/plugins", farPlugin, 200)
	// a work project is neither listed nor accepted
	if _, err := e.s.DB.Exec(`UPDATE projects SET profile = ? WHERE id = ?`, e.s.Cfg.WorkProfileName, e.yonder); err != nil {
		t.Fatal(err)
	}
	for _, p := range e.view(t).Projects {
		if p.ID == e.yonder {
			t.Error("a work project is offered")
		}
	}
	a := e.call(t, "POST", "/api/plugins/1/projects", `{"project":"`+e.yonder+`","allowed":true}`, 400)
	b := e.call(t, "POST", "/api/plugins/1/projects", `{"project":"no-such-project","allowed":true}`, 400)
	if string(a) != string(b) {
		t.Errorf("a work project answers differently: %s / %s", a, b)
	}
	if _, err := projects.Get(e.s.DB, e.yonder); err != nil {
		t.Fatal(err)
	}
}
