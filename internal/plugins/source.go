package plugins

import (
	"archive/tar"
	"baton/internal/safego"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"baton/internal/egress"
	"baton/internal/gitenv"
)

// Kinds of source.
const (
	KindGit  = "git"  // an https git address at a fixed commit; the folder holds baton-plugin.toml
	KindNPM  = "npm"  // an npm package at an exact version
	KindPyPI = "pypi" // a PyPI package at an exact version
	KindURL  = "url"  // an MCP server at an https address
)

// Limits of a plugin's files.
const (
	MaxPackage = 50 << 20
	MaxFiles   = 5000
)

// Source is where a plugin comes from. Version is the commit of a git source and the version of a package.
type Source struct {
	Kind    string `json:"kind"`
	Ref     string `json:"ref"`
	Version string `json:"version,omitempty"`
	// Path is the plugin's folder in a git repository ("" = the top).
	Path string `json:"path,omitempty"`
}

var (
	commitRe     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	npmRe        = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
	pypiRe       = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	npmVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	pyVersionRe  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*((a|b|rc)[0-9]+)?(\.post[0-9]+)?(\.dev[0-9]+)?$`)
)

// Validate checks a source before anything is fetched: only a fixed commit or an exact version.
func (s Source) Validate() error {
	if s.Path != "" {
		if s.Kind != KindGit {
			return errors.New("only a git repository has a folder")
		}
		if err := checkPath(s.Path); err != nil || strings.HasPrefix(s.Path, "-") || !oneLine(s.Path) || len(s.Path) > maxArg {
			return errors.New("folder: want a path inside the repository, such as plugins/github")
		}
	}
	switch s.Kind {
	case KindGit:
		if _, err := checkURL(s.Ref); err != nil {
			return fmt.Errorf("git address: %w", err)
		}
		if u, _ := url.Parse(s.Ref); u.RawQuery != "" {
			return errors.New("git address: no query")
		}
		if !commitRe.MatchString(s.Version) {
			return errors.New("commit: want the full 40-character id (a branch or a tag can change)")
		}
	case KindNPM:
		if len(s.Ref) > 214 || !npmRe.MatchString(s.Ref) {
			return fmt.Errorf("%q is not an npm package name", s.Ref)
		}
		if !npmVersionRe.MatchString(s.Version) {
			return errors.New("version: want an exact version such as 1.4.2")
		}
	case KindPyPI:
		if len(s.Ref) > 100 || !pypiRe.MatchString(s.Ref) {
			return fmt.Errorf("%q is not a PyPI package name", s.Ref)
		}
		if !pyVersionRe.MatchString(s.Version) {
			return errors.New("version: want an exact version such as 1.4.2")
		}
	case KindURL:
		if _, err := checkURL(s.Ref); err != nil {
			return err
		}
		if s.Version != "" {
			return errors.New("an address has no version")
		}
	default:
		return fmt.Errorf("unknown kind of plugin %q", s.Kind)
	}
	return nil
}

// Package is a fetched plugin: its manifest and, for a git source, its files as a tar archive.
type Package struct {
	Source   Source
	Manifest Manifest
	Files    []byte
}

// Wrap is the package of an existing MCP server, which has no manifest: Baton writes one from what the owner
// typed. For an address the host is the address's; for npm and PyPI the hosts are the owner's list.
func Wrap(src Source, m Manifest) (Package, error) {
	if err := src.Validate(); err != nil {
		return Package{}, err
	}
	m.Channels, m.Triggers, m.Settings = nil, nil, nil // those need a manifest of their own
	switch src.Kind {
	case KindURL:
		host, err := checkURL(src.Ref)
		if err != nil {
			return Package{}, err
		}
		m.Version, m.Network.Hosts = "1", []string{host}
		headers := map[string]string{}
		if len(m.MCP) == 1 {
			headers = m.MCP[0].Headers
		}
		m.MCP = []MCPServer{{URL: src.Ref, Headers: headers}}
	case KindNPM, KindPyPI:
		m.Version = src.Version
		args := []string{}
		if len(m.MCP) == 1 {
			args = m.MCP[0].Command
		}
		// the first word names the package; the slot replaces it with the program it installed
		m.MCP = []MCPServer{{Command: append([]string{src.Ref}, args...)}}
	default:
		return Package{}, errors.New("a git plugin brings its own manifest")
	}
	if err := m.Validate(); err != nil {
		return Package{}, err
	}
	return Package{Source: src, Manifest: m}, nil
}

// fetchTimeout bounds one git fetch.
const fetchTimeout = 2 * time.Minute

// gitProtocols are the protocols FetchGit lets git use (tests add "file").
var gitProtocols = "https"

// FetchGit fetches the one commit of a git source into a temporary bare repository below dir and reads the
// files from its objects: nothing is checked out, so no hook, filter, attribute or symlink of the plugin acts here.
func FetchGit(ctx context.Context, dir string, src Source) (Package, error) {
	if src.Kind != KindGit {
		return Package{}, errors.New("not a git source")
	}
	if err := src.Validate(); err != nil {
		return Package{}, err
	}
	host, err := checkURL(src.Ref)
	if err != nil {
		return Package{}, err
	}
	u, err := url.Parse(src.Ref)
	if err != nil {
		return Package{}, err
	}
	if err := egress.CheckPublic(ctx, u.Hostname()); err != nil { // a plain answer; the proxy checks again
		return Package{}, err
	}
	proxyURL, stop, err := oneHostProxy(host)
	if err != nil {
		return Package{}, err
	}
	defer stop()
	return fetchGit(ctx, dir, src, proxyURL)
}

// oneHostProxy is an egress proxy for one fetch: git resolves nothing itself, so a name cannot turn into a private
// address between the check and the connection. The random password keeps agents, who share the loopback, out.
func oneHostProxy(host string) (proxyURL string, stop func(), err error) {
	rules, err := egress.Rules([]string{host})
	if err != nil {
		return "", nil, err
	}
	pass := rand.Text()
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("baton:"+pass))
	p := &egress.Proxy{Rules: rules}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("plugin fetch: %w", err)
	}
	srv := &http.Server{ReadHeaderTimeout: egress.HeaderTimeout, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Proxy-Authorization")), []byte(want)) != 1 {
			w.Header().Set("Proxy-Authenticate", `Basic realm="baton"`)
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		r.Header.Del("Proxy-Authorization")
		p.ServeHTTP(w, r)
	})}
	safego.Go("plugin fetch proxy", func() { _ = srv.Serve(ln) })
	return "http://baton:" + pass + "@" + ln.Addr().String(), func() { _ = srv.Close() }, nil
}

// maxFetch bounds what a fetch may write to the disk before its files are counted (tests lower it).
var maxFetch int64 = 2 * MaxPackage

func fetchGit(ctx context.Context, dir string, src Source, proxyURL string) (Package, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	tmp, err := os.MkdirTemp(dir, "fetch-")
	if err != nil {
		return Package{}, fmt.Errorf("plugin fetch: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	repo := filepath.Join(tmp, "repo.git")
	var tooBig atomic.Bool
	limit := maxFetch
	safego.Go("plugin fetch size", func() {
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if dirSize(tmp, limit) > limit {
				tooBig.Store(true)
				cancel()
				return
			}
		}
	})
	git := func(limit int64, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = tmp
		cmd.Env = append(gitenv.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
			"GIT_ASKPASS=true", "GIT_ALLOW_PROTOCOL="+gitProtocols, "GIT_NO_REPLACE_OBJECTS=1", "HOME="+tmp)
		if proxyURL != "" {
			cmd.Env = append(cmd.Env, egress.ProxyEnv(proxyURL)...)
			cmd.Env = append(cmd.Env, "NO_PROXY=", "no_proxy=")
		}
		// git's own children do the fetching: they end with it
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		out := &capped{limit: limit}
		errb := &capped{limit: 4 << 10}
		cmd.Stdout, cmd.Stderr, cmd.WaitDelay = out, errb, 5*time.Second
		if err := cmd.Run(); err != nil {
			if out.over || tooBig.Load() {
				return nil, fmt.Errorf("the plugin is larger than %d MB", MaxPackage>>20)
			}
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
		}
		return out.Bytes(), nil
	}
	if _, err := git(1<<20, "init", "-q", "--bare", repo); err != nil {
		return Package{}, err
	}
	if _, err := git(1<<20, "--git-dir="+repo, "-c", "http.followRedirects=false", "-c", "fetch.fsckObjects=true", "-c", "protocol.version=2",
		"fetch", "-q", "--depth=1", "--no-tags", "--no-recurse-submodules", src.Ref, src.Version); err != nil {
		if tooBig.Load() {
			return Package{}, err
		}
		return Package{}, fmt.Errorf("could not fetch commit %s: %w", src.Version[:10], err)
	}
	tree := src.Version
	if src.Path != "" {
		tree += ":" + src.Path
	}
	// Tree entries first: archive would follow export-ignore and export-subst attributes, so blobs are read one by one.
	list, err := git(8<<20, "--git-dir="+repo, "ls-tree", "-r", "-l", "-z", "--full-tree", tree)
	if err != nil {
		if src.Path != "" && !tooBig.Load() {
			return Package{}, fmt.Errorf("there is no folder %q in that commit", src.Path)
		}
		return Package{}, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	var manifest []byte
	total, n := int64(0), 0
	for _, e := range strings.Split(strings.TrimSuffix(string(list), "\x00"), "\x00") {
		meta, name, ok := strings.Cut(e, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 {
			return Package{}, errors.New("git listed a file Baton cannot read")
		}
		if f[1] != "blob" || (f[0] != "100644" && f[0] != "100755") {
			return Package{}, fmt.Errorf("%q is a link or a submodule; a plugin may hold only plain files", name)
		}
		if err := checkPath(name); err != nil {
			return Package{}, err
		}
		if n++; n > MaxFiles {
			return Package{}, fmt.Errorf("the plugin has more than %d files", MaxFiles)
		}
		var size int64
		if _, err := fmt.Sscan(f[3], &size); err != nil || size < 0 {
			return Package{}, errors.New("git listed a file without a size")
		}
		if total += size; total > MaxPackage {
			return Package{}, fmt.Errorf("the plugin is larger than %d MB", MaxPackage>>20)
		}
		blob, err := git(MaxPackage, "--git-dir="+repo, "cat-file", "blob", f[2])
		if err != nil {
			return Package{}, err
		}
		if name == ManifestFile {
			manifest = blob
		}
		mode := int64(0o644)
		if f[0] == "100755" {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(blob)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return Package{}, err
		}
		if _, err := tw.Write(blob); err != nil {
			return Package{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return Package{}, err
	}
	if manifest == nil {
		if src.Path != "" {
			return Package{}, fmt.Errorf("there is no %s in the folder %s of that commit", ManifestFile, src.Path)
		}
		return Package{}, fmt.Errorf("there is no %s at the top of that commit", ManifestFile)
	}
	m, err := ParseManifest(manifest)
	if err != nil {
		return Package{}, err
	}
	return Package{Source: src, Manifest: m, Files: buf.Bytes()}, nil
}

// checkPath accepts a relative path below the plugin's folder.
func checkPath(p string) error {
	if p == "" || len(p) > 500 || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || !oneLine(p) || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") {
		return fmt.Errorf("bad file name %q", p)
	}
	return nil
}

// untar writes a package's files below dir (which must be empty) and refuses anything but plain files.
func untar(r io.Reader, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tr := tar.NewReader(io.LimitReader(r, MaxPackage+MaxFiles*2048))
	for n := 0; ; n++ {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("plugin files: %w", err)
		}
		if h.Typeflag != tar.TypeReg || n >= MaxFiles {
			return errors.New("plugin files: only plain files, and not too many")
		}
		if err := checkPath(h.Name); err != nil {
			return err
		}
		if d := path.Dir(h.Name); d != "." {
			if err := root.MkdirAll(d, 0o755); err != nil {
				return err
			}
		}
		f, err := root.OpenFile(h.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(h.Mode&0o755))
		if err != nil {
			return err
		}
		if _, err = io.Copy(f, tr); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
}

// capped keeps the first limit bytes and fails the write after them.
type capped struct {
	bytes.Buffer
	limit int64
	over  bool
}

func (c *capped) Write(p []byte) (int, error) {
	if int64(c.Len()+len(p)) > c.limit {
		c.over = true
		return 0, errors.New("too much output")
	}
	return c.Buffer.Write(p)
}
