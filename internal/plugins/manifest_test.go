package plugins

import (
	"strings"
	"testing"
)

const good = `
name = "weather"
version = "1.2.0"
description = "Forecasts"
baton = ">=0.4"
[[secret]]
name = "API_KEY"
help = "From your account page"
[network]
hosts = ["api.example.com", "*.cdn.example.com", "db.example.com:8443"]
[[mcp]]
command = ["./server", "--stdio"]
`

func TestParseManifest(t *testing.T) {
	m, err := ParseManifest([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "weather" || len(m.Secrets) != 1 || m.MCP[0].Command[1] != "--stdio" || m.Remote() {
		t.Fatalf("got %+v", m)
	}
	r := strings.NewReplacer
	bad := map[string]string{
		"unknown key":               good + "\nprivileged = true\n",
		"unknown top key":           "root = true\n" + good,
		"a part of a later version": good + "\n[[engine]]\ncommand = [\"./x\"]\n",
		"a trigger without every":   good + "\n[[trigger]]\ncommand = [\"./x\"]\n",
		"name with capitals":        r(`"weather"`, `"Weather"`).Replace(good),
		"name that is a path":       r(`"weather"`, `"../x"`).Replace(good),
		"no version":                r(`version = "1.2.0"`, "").Replace(good),
		"two lines":                 r(`"Forecasts"`, `"a\nb"`).Replace(good),
		"right-to-left override":    r(`"Forecasts"`, `"a\u202eb"`).Replace(good),
		"baton range":               r(`">=0.4"`, `"^0.4"`).Replace(good),
		"loader variable":           r(`"API_KEY"`, `"LD_PRELOAD"`).Replace(good),
		"node options":              r(`"API_KEY"`, `"NODE_OPTIONS"`).Replace(good),
		"proxy variable":            r(`"API_KEY"`, `"HTTPS_PROXY"`).Replace(good),
		"lower-case secret":         r(`"API_KEY"`, `"api_key"`).Replace(good),
		"all of .com":               r(`"*.cdn.example.com"`, `"*.com"`).Replace(good),
		"all of .co.uk":             r(`"*.cdn.example.com"`, `"*.co.uk"`).Replace(good),
		"star":                      r(`"*.cdn.example.com"`, `"*"`).Replace(good),
		"address":                   r(`"api.example.com"`, `"10.0.0.1"`).Replace(good),
		"localhost":                 r(`"api.example.com"`, `"localhost"`).Replace(good),
		"localhost with a port":     r(`"api.example.com"`, `"localhost:7420"`).Replace(good),
		"command and url":           good + "url = \"https://x.example.com/mcp\"\n",
		"no part":                   strings.Split(good, "[[mcp]]")[0],
		"two parts":                 good + "[[mcp]]\ncommand = [\"./b\"]\n",
		"empty argument":            r(`"--stdio"`, `""`).Replace(good),
	}
	for name, s := range bad {
		if _, err := ParseManifest([]byte(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestWrap(t *testing.T) {
	m := Manifest{Name: "docs", Secrets: []Secret{{Name: "TOKEN"}}, MCP: []MCPServer{{Headers: map[string]string{"Authorization": "Bearer ${TOKEN}"}}}}
	p, err := Wrap(Source{Kind: KindURL, Ref: "https://mcp.example.com/mcp"}, m)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Manifest.Remote() || p.Manifest.Network.Hosts[0] != "mcp.example.com" {
		t.Fatalf("got %+v", p.Manifest)
	}
	for _, bad := range []string{"http://mcp.example.com/mcp", "https://10.1.1.1/mcp", "https://[::1]/mcp", "https://localhost/mcp", "https://u:p@mcp.example.com/", "https://", "file:///etc/passwd"} {
		if _, err := Wrap(Source{Kind: KindURL, Ref: bad}, m); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
	m.MCP[0].Headers = map[string]string{"Authorization": "Bearer ${OTHER}"}
	if _, err := Wrap(Source{Kind: KindURL, Ref: "https://mcp.example.com/mcp"}, m); err == nil {
		t.Error("a header with an undeclared secret was accepted")
	}
	p, err = Wrap(Source{Kind: KindNPM, Ref: "@acme/server", Version: "1.0.2"}, Manifest{Name: "acme", MCP: []MCPServer{{Command: []string{"--stdio"}}}})
	if err != nil || strings.Join(p.Manifest.MCP[0].Command, " ") != "@acme/server --stdio" || p.Manifest.Version != "1.0.2" {
		t.Fatalf("npm: %+v %v", p, err)
	}
}

func TestSourceVersionsAreExact(t *testing.T) {
	for _, s := range []Source{
		{Kind: KindNPM, Ref: "server", Version: "latest"}, {Kind: KindNPM, Ref: "server", Version: "^1.0.0"}, {Kind: KindNPM, Ref: "server", Version: ""}, {Kind: KindNPM, Ref: "server", Version: "1.x"},
		{Kind: KindNPM, Ref: "../server", Version: "1.0.0"}, {Kind: KindNPM, Ref: "git+https://x", Version: "1.0.0"}, {Kind: KindNPM, Ref: "--prefix", Version: "1.0.0"},
		{Kind: KindPyPI, Ref: "server", Version: ">=1"}, {Kind: KindPyPI, Ref: "server", Version: "1.*"}, {Kind: KindPyPI, Ref: "server[extra]", Version: "1.0"}, {Kind: KindPyPI, Ref: "-r", Version: "1.0"},
		{Kind: KindGit, Ref: "https://git.example.com/a/b", Version: "main"}, {Kind: KindGit, Ref: "https://git.example.com/a/b", Version: "abc1234"},
		{Kind: KindGit, Ref: "ssh://git@git.example.com/a", Version: strings.Repeat("a", 40)}, {Kind: KindGit, Ref: "https://git.example.com/a?x=1", Version: strings.Repeat("a", 40)},
		{Kind: KindGit, Ref: "ext::sh -c id", Version: strings.Repeat("a", 40)}, {Kind: "folder", Ref: "/srv", Version: ""},
	} {
		if err := s.Validate(); err == nil {
			t.Errorf("%+v accepted", s)
		}
	}
	for _, s := range []Source{{Kind: KindNPM, Ref: "@a/b", Version: "1.2.3-rc.1"}, {Kind: KindPyPI, Ref: "mcp-server-time", Version: "2025.9.1"}, {Kind: KindGit, Ref: "https://git.example.com/a/b.git", Version: strings.Repeat("a", 40)}} {
		if err := s.Validate(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
}

func TestSupportedBy(t *testing.T) {
	m := Manifest{Baton: ">=0.4"}
	for v, want := range map[string]bool{"v0.4.0": true, "0.3.9": false, "1.0.0": true, "dev": true, "": true} {
		if m.SupportedBy(v) != want {
			t.Errorf("%q: want %v", v, want)
		}
	}
}
