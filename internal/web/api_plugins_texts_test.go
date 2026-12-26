package web

import (
	"encoding/json"
	"strings"
	"testing"

	"baton/internal/plugins"
)

// Every template a manifest may hold is one the routine form accepts once a project is picked.
func TestRoutineTemplatesFitTheForm(t *testing.T) {
	pkg, err := plugins.ReadFolder("../../examples/plugins/housekeeping")
	if err != nil {
		t.Fatal(err)
	}
	head := "name = \"a-b\"\nversion = \"1\"\n[[routine]]\nname = \"" + strings.Repeat("n", 80) + "\"\ntime = \"23:59\"\ninstructions = \"" + strings.Repeat("i", 4000) + "\"\n"
	all := pkg.Manifest.Routines
	for _, rest := range []string{
		"kind = \"report\"\nrepeat = \"weekly\"\nweekday = 6\nsize = \"l\"\n",
		"kind = \"plan\"\nrepeat = \"daily\"\nsize = \"s\"\nready_target = 10\nmax_new = 5\n",
	} {
		m, err := plugins.ParseManifest([]byte(head + rest))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, m.Routines...)
	}
	for _, r := range all {
		in := templateInput(r)
		if in.ProjectID != "" || in.Autostart || in.Model != "" || in.CapRunUSD != 0 {
			t.Errorf("a template decides what is the owner's: %+v", in)
		}
		in.ProjectID = "p"
		if err := in.Validate(); err != nil {
			t.Errorf("%s: %v", r.Kind, err)
		}
	}
}

// A plugin of texts installs without slots, shows its guide and offers its template.
func TestPluginOfTexts(t *testing.T) {
	e := newPluginEnv(t)
	pkg, err := plugins.ReadFolder("../../examples/plugins/housekeeping")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Plugins.Install(pkg, "owner"); err != nil {
		t.Fatal(err)
	}
	v := e.view(t)
	if len(v.Plugins) != 1 || v.Plugins[0].State != "approve" || len(v.Plugins[0].Tools) != 1 || v.Plugins[0].Tools[0].Skill != "careful-upgrades" || len(v.Plugins[0].Routines) != 1 {
		t.Fatalf("%+v", v.Plugins)
	}
	if got := string(e.call(t, "GET", "/api/plugins/1/skills", "", 200)); !strings.Contains(got, "One dependency at a time") || !strings.Contains(got, "major-versions.md") {
		t.Errorf("skills: %s", got)
	}
	var rs struct {
		Templates []routineTemplateJSON `json:"templates"`
	}
	if err := json.Unmarshal(e.call(t, "GET", "/api/routines", "", 200), &rs); err != nil || len(rs.Templates) != 1 || rs.Templates[0].Plugin != "housekeeping" {
		t.Errorf("templates %+v %v", rs, err)
	}
	if len(publicList()) < 3 {
		t.Error("the public list is empty")
	}
}
