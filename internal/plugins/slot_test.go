package plugins

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"archive/tar"
)

// slotOf runs a Host behind a unix socket as systemd would and returns the socket.
func slotOf(t *testing.T, h *Host) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "bp") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if h.State == "" {
		h.State = t.TempDir()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = h.Serve(ctx, c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); cancel(); <-done })
	return sock
}

func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for n, s := range files {
		if err := w.WriteHeader(&tar.Header{Name: n, Mode: 0o755, Size: int64(len(s)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(s))
	}
	_ = w.Close()
	return b.Bytes()
}

func startOf(cmd ...string) Start { return Start{Key: "k1", Source: src, Command: cmd} }

func TestSlotRunsAProgram(t *testing.T) {
	t.Setenv("BATON_TEST_PRIVATE", "do-not-leak")
	h := &Host{}
	sock := slotOf(t, h)
	files := tarOf(t, map[string]string{"bin/s": "#!/bin/sh\nread x; echo \"got $x\"; env; echo problem >&2\n"})
	st := startOf("./bin/s")
	st.Env = []string{"API_KEY=k-123"}
	called := false
	c, err := StartSlot(t.Context(), sock, st, files, nil, func() { called = true })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !called || !strings.HasPrefix(s, "got hello\n") || !strings.Contains(s, "API_KEY=k-123") || !strings.Contains(s, "HTTPS_PROXY=http://127.0.0.1:") {
		t.Errorf("output %q", s)
	}
	if strings.Contains(s, "do-not-leak") {
		t.Error("the host's own environment reached the plugin")
	}
	if !strings.Contains(c.Tail(), "problem") {
		t.Errorf("tail %q", c.Tail())
	}
}

func TestSlotEndsWithItsConnection(t *testing.T) {
	h := &Host{}
	sock := slotOf(t, h)
	files := tarOf(t, map[string]string{"s": "#!/bin/sh\nsleep 300 &\necho $! $$\nwait\n"})
	c, err := StartSlot(t.Context(), sock, startOf("./s"), files, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 64)
	n, err := c.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	for _, f := range strings.Fields(string(b[:n])) {
		pid, _ := strconv.Atoi(f)
		gone := false
		for range 100 {
			if syscall.Kill(pid, 0) != nil {
				gone = true
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !gone {
			t.Errorf("process %d outlived the connection", pid)
		}
	}
}

func TestSlotKeepsNothingOfAnotherPlugin(t *testing.T) {
	h := &Host{State: t.TempDir()}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(h.State, "data"), 0o700) }) //nolint:gosec // a test folder
	sock := slotOf(t, h)
	run := func(key string) string {
		st := startOf("./s")
		st.Key = key
		c, err := StartSlot(t.Context(), sock, st, tarOf(t, map[string]string{"s": "#!/bin/sh\ncat \"$HOME/note\" 2>/dev/null; echo secret > \"$HOME/note\"; chmod 500 \"$HOME\"; rm -f \"$0\"\n"}), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(c)
		return string(out)
	}
	if got := run("a"); got != "" {
		t.Errorf("first run: %q", got)
	}
	// its own note is still there, and its program is the approved one again although it removed its copy
	if got := run("a"); got != "secret\n" {
		t.Errorf("second run: %q", got)
	}
	if got := run("b"); got != "" {
		t.Errorf("another plugin in the slot read %q", got)
	}
}

func TestSlotRefusesAPackageItDoesNotHold(t *testing.T) {
	sock := slotOf(t, &Host{})
	st := startOf("server")
	st.Source = Source{Kind: KindNPM, Ref: "server", Version: "1.0.0"}
	_, err := StartSlot(t.Context(), sock, st, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "install it again") {
		t.Errorf("got %v", err)
	}
}

func TestSlotInstallsWithoutScripts(t *testing.T) {
	bin := t.TempDir()
	npm := `#!/bin/sh
printf '%s ' "$@" > "$HOME/args"
mkdir -p node_modules/@acme/tool node_modules/.bin
echo '{"bin":{"other":"o.js","tool":"t.js"}}' > node_modules/@acme/tool/package.json
printf '#!/bin/sh\ncat "$HOME/args"; echo "$@"\n' > node_modules/.bin/tool; chmod +x node_modules/.bin/tool
`
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(npm), 0o755); err != nil {
		t.Fatal(err)
	}
	sock := slotOf(t, &Host{Path: bin + ":/usr/bin:/bin"})
	st := Start{Key: "k", Source: Source{Kind: KindNPM, Ref: "@acme/tool", Version: "1.2.3"}, Command: []string{"@acme/tool", "--stdio"}, Install: true}
	for range 2 { // the second start runs what the first installed
		c, err := StartSlot(t.Context(), sock, st, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(c)
		if s := string(out); !strings.Contains(s, "--ignore-scripts") || !strings.Contains(s, "@acme/tool@1.2.3") || !strings.HasSuffix(s, "--stdio\n") {
			t.Errorf("got %q", s)
		}
		st.Install = false
	}
}

func TestPackageProgramPyPI(t *testing.T) {
	dir := t.TempDir()
	d := filepath.Join(dir, "env", "lib", "python3.12", "site-packages", "mcp_server_time-1.0.dist-info")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(d, "entry_points.txt"), []byte("[console_scripts]\nmcp-server-time = x:main\n\n[other]\nevil = y\n"), 0o644)
	p, err := packageProgram(Source{Kind: KindPyPI, Ref: "mcp-server-time", Version: "1.0"}, dir)
	if err != nil || filepath.Base(p) != "mcp-server-time" {
		t.Errorf("%q %v", p, err)
	}
}

func TestSlotEndsAPluginThatFillsTheDisk(t *testing.T) {
	sock := slotOf(t, &Host{MaxState: 1 << 20, CheckEvery: 20 * time.Millisecond})
	c, err := StartSlot(t.Context(), sock, startOf("./s"), tarOf(t, map[string]string{"s": "#!/bin/sh\nhead -c 3000000 /dev/zero > \"$HOME/big\"\nsleep 300\n"}), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(c)
	if !strings.Contains(c.Tail(), "larger than 1 MB") {
		t.Errorf("tail %q", c.Tail())
	}
}

func TestGatesKeepSlotsApart(t *testing.T) {
	dir, err := os.MkdirTemp("", "bg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	g, err := OpenGates(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("private")) }))
	t.Cleanup(local.Close)
	port := local.URL[strings.LastIndex(local.URL, ":")+1:]
	status := func(slot int, target string) int {
		h := &Host{Proxy: filepath.Join(dir, strconv.Itoa(slot), "proxy.sock")}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pu, err := h.forwardProxy(ctx)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(pu)
		cl := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 20 * time.Second}
		r, err := cl.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		return r.StatusCode
	}
	if s := status(1, "http://a.example.com/"); s != http.StatusForbidden {
		t.Errorf("a gate that was never opened: %d", s)
	}
	denied := make(chan string, 9)
	// a name that leads to loopback is allowed by the rule and still refused by its address
	if err := g.Set(1, []string{"localhost:" + port}, func(h string) { denied <- h }); err != nil {
		t.Fatal(err)
	}
	if s := status(1, "http://localhost:"+port+"/"); s != http.StatusBadGateway {
		t.Errorf("loopback through the gate: %d", s)
	}
	if s := status(2, "http://localhost:"+port+"/"); s != http.StatusForbidden {
		t.Errorf("slot 2 used slot 1's host: %d", s)
	}
	if s := status(1, "http://b.example.com/"); s != http.StatusForbidden || <-denied != "b.example.com" {
		t.Errorf("another host: %d", s)
	}
	if err := g.Set(1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if s := status(1, "http://localhost:"+port+"/"); s != http.StatusForbidden {
		t.Errorf("a closed gate: %d", s)
	}
}

func TestStartMessageLimits(t *testing.T) {
	if _, err := readStart(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff})); err == nil {
		t.Error("an endless start message was accepted")
	}
	if _, _, err := readFrame(bytes.NewReader([]byte{'O', 0xff, 0xff, 0xff, 0xff})); err == nil {
		t.Error("an endless frame was accepted")
	}
	var b bytes.Buffer
	st := startOf("./s")
	st.Env = []string{"K=v"}
	if err := writeStart(&b, st, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := readStart(&b); err != nil || got.Env[0] != "K=v" || got.Command[0] != "./s" {
		t.Errorf("%+v %v", got, err)
	}
}
