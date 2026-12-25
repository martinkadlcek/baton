package plugins

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The examples are what people copy: their manifests must be valid and their programs do what the docs say.
func TestExamplePlugins(t *testing.T) {
	ms, err := filepath.Glob("../../examples/plugins/*/" + ManifestFile)
	if err != nil || len(ms) < 2 {
		t.Fatalf("examples %v %v", ms, err)
	}
	for _, f := range ms {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseManifest(b); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed here")
	}
	var form string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/web/issues" && r.Header.Get("Authorization") == "Bearer tok":
			_, _ = fmt.Fprint(w, `[{"number":2,"title":"Bug","html_url":"https://github.com/acme/web/issues/2","body":null},
				{"number":3,"title":"A change","html_url":"https://github.com/acme/web/pull/3","pull_request":{}},
				{"number":1,"title":"Old","html_url":"https://github.com/acme/web/issues/1","body":"a\nb"}]`)
		case r.URL.Path == "/1/messages.json":
			b, _ := io.ReadAll(r.Body)
			form = string(b)
		default:
			http.Error(w, "no", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	run := func(dir, prog, in string, env ...string) (string, error) {
		c := exec.Command(python, prog)
		c.Dir, c.Stdin = filepath.Join("../../examples/plugins", dir), strings.NewReader(in)
		c.Env = append(env, "PATH="+os.Getenv("PATH"), "GITHUB_API="+srv.URL, "PUSHOVER_API="+srv.URL, "NO_PROXY=127.0.0.1")
		out, err := c.Output()
		return string(out), err
	}
	out, err := run("github-issues", "new-issues", "", "REPO=acme/web", "GITHUB_TOKEN=tok")
	if err != nil {
		t.Fatal(err)
	}
	ts, err := parseTasks([]byte(out))
	if err != nil || len(ts) != 2 || ts[0].Title != "GitHub #1: Old" || ts[0].Text != "a\nb" || ts[1].Key != "https://github.com/acme/web/issues/2" {
		t.Errorf("%+v %v", ts, err)
	}
	for _, repo := range []string{"acme/gone", "../x", "acme/..", "acme/web?x="} {
		if out, err := run("github-issues", "new-issues", "", "REPO="+repo, "GITHUB_TOKEN=tok"); err == nil || out != "" {
			t.Errorf("%s: %q %v", repo, out, err)
		}
	}
	if _, err := run("pushover", "send", `{"id":"1","text":"Run is ready"}`, "PUSHOVER_TOKEN=a", "PUSHOVER_USER=b"); err != nil || !strings.Contains(form, "message=Run+is+ready") {
		t.Errorf("%q %v", form, err)
	}
}
