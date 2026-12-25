package plugins

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"baton/internal/egress"
	"baton/internal/safego"
)

// Host is the slot's side (`baton plugin-host`, baton-plugin@N.service): it takes one connection from Baton,
// prepares the plugin, runs it and ends with it. The unit around it is the sandbox (a user of its own, no
// network, no view of Baton's data); this code decides nothing about permissions.
type Host struct {
	// State is the slot's private folder (StateDirectory). It outlives a run.
	State string
	// Proxy is the unix socket of Baton's egress proxy for this slot, the only way to a network.
	Proxy string
	// Path is the program's PATH ("" = the system folders).
	Path string
	// MaxState ends a plugin whose folder grows beyond it (0 = 1 GB).
	MaxState int64
	// CheckEvery is how often the folder is measured (0 = 15 s).
	CheckEvery time.Duration
	// StartWait bounds the start message and goByte (0 = 30 s).
	StartWait time.Duration
	// InstallWait bounds an installation (0 = 5 min).
	InstallWait time.Duration
}

// stderrTail is how much of the program's standard error Baton gets when it ends.
const stderrTail = 4 << 10

func orDur(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Serve handles one connection and returns when the plugin has ended.
func (h *Host) Serve(ctx context.Context, conn net.Conn) error {
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(orDur(h.StartWait, 30*time.Second)))
	if err := writeFrame(conn, frameHello, nil); err != nil {
		return err
	}
	br := bufio.NewReader(conn)
	st, err := readStart(br)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	proxyURL, err := h.forwardProxy(ctx)
	if err != nil {
		_ = writeFrame(conn, frameError, []byte(err.Error()))
		return err
	}
	// The files are read before anything else so that the stream stays in step.
	argv, dir, err := h.prepare(ctx, st, io.LimitReader(br, st.FilesSize), proxyURL)
	if err != nil {
		_ = writeFrame(conn, frameError, clipBytes([]byte(err.Error()), stderrTail))
		return err
	}
	if err := writeFrame(conn, frameReady, nil); err != nil {
		return err
	}
	_ = conn.SetReadDeadline(time.Now().Add(orDur(h.StartWait, 30*time.Second)))
	if b, err := br.ReadByte(); err != nil || b != goByte {
		return errors.New("plugin host: Baton did not start the plugin")
	}
	_ = conn.SetReadDeadline(time.Time{})
	return h.run(ctx, conn, br, st, argv, dir, append(h.env(proxyURL), st.Env...))
}

func (h *Host) env(proxyURL string) []string {
	p := h.Path
	if p == "" {
		p = "/usr/local/bin:/usr/bin:/bin"
	}
	return append([]string{"PATH=" + p, "HOME=" + filepath.Join(h.State, "data"), "TMPDIR=" + os.TempDir(), "LANG=C.UTF-8", "NODE_USE_ENV_PROXY=1"},
		egress.ProxyEnv(proxyURL)...)
}

// run starts the program and carries its streams until it ends or Baton hangs up.
func (h *Host) run(ctx context.Context, conn net.Conn, in io.Reader, st Start, argv []string, dir string, env []string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	tail := &tailWriter{max: stderrTail}
	cmd.Stderr = tail
	cmd.Stdout = frameWriter{conn}
	stdin := io.Discard // a one-shot has its input already: the connection only tells when Baton hangs up
	if st.Once {
		cmd.Stdin = bytes.NewReader(st.Input)
	} else {
		p, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		stdin = p
	}
	if err := cmd.Start(); err != nil {
		_ = writeFrame(conn, frameExit, append([]byte{noExitCode}, "could not start: "+err.Error()...))
		return err
	}
	safego.Go("plugin stdin", func() {
		_, _ = io.Copy(stdin, in)
		cancel() // Baton hung up: the plugin ends, whatever it is doing
	})
	safego.Go("plugin folder size", func() { h.watchSize(ctx, tail, cancel) })
	err := cmd.Wait()
	// whatever it left in its group goes too; the unit ends the rest (KillMode=control-group)
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	code := byte(noExitCode)
	if c := cmd.ProcessState.ExitCode(); c >= 0 && c < noExitCode {
		code = byte(c)
	}
	_ = writeFrame(conn, frameExit, append([]byte{code}, tail.bytes()...))
	return err
}

func (h *Host) watchSize(ctx context.Context, tail *tailWriter, stop func()) {
	limit := h.MaxState
	if limit <= 0 {
		limit = 1 << 30
	}
	t := time.NewTicker(orDur(h.CheckEvery, 15*time.Second))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if dirSize(h.State, limit) > limit {
			_, _ = fmt.Fprintf(tail, "\nBaton ended the plugin: its folder is larger than %d MB\n", limit>>20)
			stop()
			return
		}
	}
}

// dirSize adds up the files below dir, stopping once it passes limit.
func dirSize(dir string, limit int64) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // what cannot be read is not counted
		}
		if i, err := d.Info(); err == nil && i.Mode().IsRegular() {
			n += i.Size()
		}
		n += 512 // an entry costs something too
		if n > limit {
			return fs.SkipAll
		}
		return nil
	})
	return n
}

// prepare puts the plugin's program in place and returns its command line and folder.
func (h *Host) prepare(ctx context.Context, st Start, files io.Reader, proxyURL string) (argv []string, dir string, err error) {
	marker := filepath.Join(h.State, "installed")
	have, _ := os.ReadFile(marker)
	pkg := st.Source.Kind != KindGit
	if string(have) != st.Key && pkg && !st.Install {
		return nil, "", errors.New("the package is no longer in its slot; remove the plugin and install it again")
	}
	if string(have) != st.Key || st.Install {
		if err := emptyDir(h.State); err != nil {
			return nil, "", fmt.Errorf("clear the slot: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(h.State, "data"), 0o700); err != nil {
		return nil, "", err
	}
	dir = filepath.Join(h.State, "program")
	if !pkg {
		// always the approved files, whatever the plugin did to its copy
		if err := removeAll(dir); err != nil {
			return nil, "", err
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, "", err
		}
		if err := untar(files, dir); err != nil {
			return nil, "", err
		}
		argv = slices.Clone(st.Command)
		if strings.Contains(argv[0], "/") && !filepath.IsAbs(argv[0]) {
			argv[0] = filepath.Join(dir, argv[0])
		} else if argv[0], err = h.look(argv[0]); err != nil {
			return nil, "", err
		}
		return argv, dir, os.WriteFile(marker, []byte(st.Key), 0o600)
	}
	if st.Install {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, "", err
		}
		ictx, cancel := context.WithTimeout(ctx, orDur(h.InstallWait, 5*time.Minute))
		defer cancel()
		if err := h.install(ictx, st.Source, dir, proxyURL); err != nil {
			return nil, "", err
		}
	}
	bin, err := packageProgram(st.Source, dir)
	if err != nil {
		return nil, "", err
	}
	return append([]string{bin}, st.Command[1:]...), filepath.Join(h.State, "data"), os.WriteFile(marker, []byte(st.Key), 0o600)
}

// look finds a program in the slot's PATH (exec would look in the host process's).
func (h *Host) look(name string) (string, error) {
	if filepath.IsAbs(name) {
		return name, nil
	}
	for _, d := range filepath.SplitList(strings.TrimPrefix(h.env("")[0], "PATH=")) {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s is not installed on this server", name)
}

// install fetches a package with its dependencies and runs none of its code: npm without scripts, PyPI wheels only.
func (h *Host) install(ctx context.Context, src Source, dir, proxyURL string) error {
	var steps [][]string
	switch src.Kind {
	case KindNPM:
		steps = [][]string{{"npm", "install", "--ignore-scripts", "--no-audit", "--no-fund", "--no-save", "--loglevel=error", "--prefix", dir, src.Ref + "@" + src.Version}}
	case KindPyPI:
		env := filepath.Join(dir, "env")
		steps = [][]string{{"uv", "venv", "--quiet", env},
			{"uv", "pip", "install", "--quiet", "--only-binary", ":all:", "--python", filepath.Join(env, "bin", "python"), src.Ref + "==" + src.Version}}
	default:
		return fmt.Errorf("cannot install a %s plugin", src.Kind)
	}
	for _, a := range steps {
		prog, err := h.look(a[0])
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, prog, a[1:]...)
		cmd.Dir = dir
		cmd.Env = append(h.env(proxyURL), "npm_config_cache="+filepath.Join(h.State, "cache"), "npm_config_userconfig="+os.DevNull, "npm_config_update_notifier=false",
			"npm_config_registry=https://registry.npmjs.org/", "UV_CACHE_DIR="+filepath.Join(h.State, "cache"), "UV_NO_CONFIG=1", "UV_PYTHON_DOWNLOADS=never", "UV_LINK_MODE=copy")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 3 * time.Second
		tail := &tailWriter{max: 2 << 10}
		cmd.Stdout, cmd.Stderr = tail, tail
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("install %s %s: %w\n%s", src.Ref, src.Version, err, tail.bytes())
		}
	}
	return removeAll(filepath.Join(h.State, "cache"))
}

// packageProgram finds the program an installed package brings: its only one, or the one named like the package.
func packageProgram(src Source, dir string) (string, error) {
	progs := map[string]string{}
	name := src.Ref
	switch src.Kind {
	case KindNPM:
		root := filepath.Join(dir, "node_modules", filepath.FromSlash(src.Ref))
		b, err := os.ReadFile(filepath.Join(root, "package.json"))
		if err != nil {
			return "", fmt.Errorf("read the package: %w", err)
		}
		var p struct {
			Bin json.RawMessage `json:"bin"`
		}
		if err := json.Unmarshal(b, &p); err != nil {
			return "", errors.New("the package's package.json is not valid")
		}
		name = name[strings.LastIndex(name, "/")+1:]
		var one string
		if json.Unmarshal(p.Bin, &one) == nil && one != "" {
			progs[name] = one
		} else {
			_ = json.Unmarshal(p.Bin, &progs)
		}
		for k := range progs {
			progs[k] = filepath.Join(dir, "node_modules", ".bin", filepath.Base(k))
		}
	case KindPyPI:
		m, _ := filepath.Glob(filepath.Join(dir, "env", "lib", "python*", "site-packages", "*.dist-info", "entry_points.txt"))
		for _, f := range m {
			dist, _, _ := strings.Cut(filepath.Base(filepath.Dir(f)), "-")
			if pyName(dist) != pyName(src.Ref) {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				return "", err
			}
			in := false
			for _, l := range strings.Split(string(b), "\n") {
				l = strings.TrimSpace(l)
				if strings.HasPrefix(l, "[") {
					in = l == "[console_scripts]"
				} else if k, _, ok := strings.Cut(l, "="); in && ok {
					k = strings.TrimSpace(k)
					progs[k] = filepath.Join(dir, "env", "bin", filepath.Base(k))
				}
			}
		}
	}
	if p, ok := progs[name]; ok {
		return p, nil
	}
	if len(progs) == 1 {
		for _, p := range progs {
			return p, nil
		}
	}
	if len(progs) == 0 {
		return "", fmt.Errorf("the package %s has no program to run", src.Ref)
	}
	return "", fmt.Errorf("the package %s has several programs and none is named like it", src.Ref)
}

var pySep = regexp.MustCompile(`[-_.]+`)

// pyName is a Python package name in its normal form (PEP 503).
func pyName(s string) string { return strings.ToLower(pySep.ReplaceAllString(s, "-")) }

// forwardProxy listens on the slot's own loopback and passes each connection to Baton's proxy socket. The
// plugin's programs know proxies only as http://host:port.
func (h *Host) forwardProxy(ctx context.Context) (string, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("slot proxy: %w", err)
	}
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	safego.Go("plugin slot proxy", func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			safego.Go("plugin slot proxy connection", func() { h.pass(ctx, c) })
		}
	})
	return "http://" + ln.Addr().String(), nil
}

func (h *Host) pass(ctx context.Context, c net.Conn) {
	defer func() { _ = c.Close() }()
	up, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", h.Proxy)
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close(); _ = up.Close() })
	defer stop()
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = io.Copy(up, c); _ = up.(*net.UnixConn).CloseWrite() })
	wg.Go(func() { _, _ = io.Copy(c, up); _ = c.(*net.TCPConn).CloseWrite() })
	wg.Wait()
}

// emptyDir removes everything below dir but not dir itself.
func emptyDir(dir string) error {
	es, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range es {
		if err := removeAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// removeAll is os.RemoveAll that also gets through folders a plugin made read-only.
func removeAll(p string) error {
	if err := os.RemoveAll(p); err == nil {
		return nil
	}
	_ = filepath.WalkDir(p, func(q string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(q, 0o700) //nolint:gosec // the slot's own folder, about to be removed
		}
		return nil
	})
	return os.RemoveAll(p)
}

type frameWriter struct{ w io.Writer }

func (f frameWriter) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		c := p[:min(len(p), maxFrame)]
		if err := writeFrame(f.w, frameOut, c); err != nil {
			return n, err
		}
		n, p = n+len(c), p[len(c):]
	}
	return n, nil
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailWriter) bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.b...)
}

func clipBytes(b []byte, n int) []byte { return b[:min(len(b), n)] }
