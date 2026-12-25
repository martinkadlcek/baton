package plugins

import (
	"bytes"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"baton/internal/gitenv"
)

func gitRepo(t *testing.T, files map[string]string, extra func(dir string)) (addr, sha string) {
	t.Helper()
	dir := t.TempDir()
	for n, s := range files {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if extra != nil {
		extra(dir)
	}
	var out []byte
	for _, a := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "x"}, {"rev-parse", "HEAD"}} {
		c := exec.Command("git", a...)
		c.Dir = dir
		c.Env = append(gitenv.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.invalid",
			"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.invalid")
		var err error
		if out, err = c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", a, err, out)
		}
	}
	return "file://" + dir, strings.TrimSpace(string(out))
}

func TestFetchGit(t *testing.T) {
	gitProtocols = "https:file"
	t.Cleanup(func() { gitProtocols = "https" })
	// attributes that would change an archive or a checkout change nothing: blobs are read as they are
	files := map[string]string{ManifestFile: good, "server": "#!/bin/sh\necho $Format:%H$\n", "lib/a.txt": "a", ".gitattributes": "server export-subst\nlib export-ignore\n"}
	addr, sha := gitRepo(t, files, func(d string) { _ = os.Chmod(filepath.Join(d, "server"), 0o755) })
	p, err := fetchGit(t.Context(), t.TempDir(), Source{Kind: KindGit, Ref: addr, Version: sha}, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := untar(bytes.NewReader(p.Files), dir); err != nil {
		t.Fatal(err)
	}
	for n, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil || string(got) != want {
			t.Errorf("%s: %q %v", n, got, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "server")); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("server is not executable: %v %v", fi, err)
	}
	if p.Manifest.Name != "weather" {
		t.Errorf("manifest %+v", p.Manifest)
	}

	// a folder of a repository: only its files, with their paths below it
	addr, sha = gitRepo(t, map[string]string{"README.md": "x", "p/one/" + ManifestFile: good, "p/one/bin/run": "r"}, nil)
	p, err = fetchGit(t.Context(), t.TempDir(), Source{Kind: KindGit, Ref: addr, Version: sha, Path: "p/one"}, "")
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	if err := untar(bytes.NewReader(p.Files), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bin", "run")); err != nil || p.Manifest.Name != "weather" {
		t.Errorf("folder: %v %+v", err, p.Manifest)
	}
	if _, err := os.Stat(filepath.Join(dir, "README.md")); err == nil {
		t.Error("a file outside the folder came along")
	}
	if _, err := fetchGit(t.Context(), t.TempDir(), Source{Kind: KindGit, Ref: addr, Version: sha, Path: "p/two"}, ""); err == nil || !strings.Contains(err.Error(), "no folder") {
		t.Errorf("missing folder: %v", err)
	}
	for _, bad := range []string{"../x", "/etc", "-x", "a/../b", "a\nb"} {
		if err := (Source{Kind: KindGit, Ref: "https://git.example.com/a", Version: sha, Path: bad}).Validate(); err == nil {
			t.Errorf("folder %q accepted", bad)
		}
	}

	addr, sha = gitRepo(t, map[string]string{ManifestFile: good}, func(d string) { _ = os.Symlink("/etc/passwd", filepath.Join(d, "x")) })
	if _, err := fetchGit(t.Context(), t.TempDir(), Source{Kind: KindGit, Ref: addr, Version: sha}, ""); err == nil || !strings.Contains(err.Error(), "link") {
		t.Errorf("symlink: %v", err)
	}
	addr, sha = gitRepo(t, map[string]string{"a": "b"}, nil)
	if _, err := fetchGit(t.Context(), t.TempDir(), Source{Kind: KindGit, Ref: addr, Version: sha}, ""); err == nil || !strings.Contains(err.Error(), ManifestFile) {
		t.Errorf("no manifest: %v", err)
	}
}

func TestFetchGitOnlyHTTPS(t *testing.T) {
	addr, sha := gitRepo(t, map[string]string{ManifestFile: good}, nil)
	if _, err := FetchGit(t.Context(), t.TempDir(), Source{Kind: KindGit, Ref: addr, Version: sha}); err == nil {
		t.Error("a file address was accepted")
	}
	if _, err := fetchGit(t.Context(), t.TempDir(), Source{Kind: KindGit, Ref: addr, Version: sha}, ""); err == nil {
		t.Error("git used a protocol other than https")
	}
}

func TestCheckPath(t *testing.T) {
	for _, p := range []string{"", "/a", "../a", "a/../../b", "a//b", "./a", "..", "a\nb", `a\b`} {
		if checkPath(p) == nil {
			t.Errorf("%q accepted", p)
		}
	}
	if err := checkPath("a/..b/c.d"); err != nil {
		t.Error(err)
	}
}

func TestFetchStopsWhenTheDiskFills(t *testing.T) {
	old := maxFetch
	maxFetch = 1 << 10
	t.Cleanup(func() { maxFetch = old })
	gitProtocols = "https:file"
	t.Cleanup(func() { gitProtocols = "https" })
	// a remote helper that never ends stands in for a server that sends for ever
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nif [ \"$1\" = init ]; then exit 0; fi\nhead -c 200000 /dev/zero > big\nsleep 30 &\necho $! > $PIDFILE\nwait\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	pidFile := filepath.Join(bin, "pid")
	t.Setenv("PIDFILE", pidFile)
	dir := t.TempDir()
	began := time.Now()
	_, err := fetchGit(t.Context(), dir, Source{Kind: KindGit, Ref: "file:///nowhere", Version: strings.Repeat("a", 40)}, "")
	if err == nil || !strings.Contains(err.Error(), "larger than") || time.Since(began) > 15*time.Second {
		t.Errorf("%v after %s", err, time.Since(began))
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("a child of git lives on after the fetch was stopped")
}

func TestOneHostProxy(t *testing.T) {
	addr, stop, err := oneHostProxy("git.example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	ask := func(proxy, target string) string {
		u, _ := url.Parse(proxy)
		c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 5 * time.Second}
		r, err := c.Get(target)
		if err != nil {
			return err.Error()
		}
		_ = r.Body.Close()
		return r.Status
	}
	if got := ask(addr, "https://other.example.com/"); !strings.Contains(got, "Forbidden") {
		t.Errorf("another host: %s", got)
	}
	u, _ := url.Parse(addr)
	if got := ask("http://"+u.Host, "https://git.example.com/"); !strings.Contains(got, "Proxy Authentication Required") {
		t.Errorf("without the password: %s", got)
	}
}
