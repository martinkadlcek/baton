package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"baton/internal/credentials"
)

var hostileOnce = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "hostile")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	bin := filepath.Join(dir, "h")
	if out, err := exec.Command("go", "build", "-o", bin, "./testdata/hostile").CombinedOutput(); err != nil {
		return nil, errors.New(string(out))
	}
	return os.ReadFile(bin)
})

type rig struct {
	*Manager
	alertMu sync.Mutex // not mu: that would hide the Manager's
	alerts  []string
	id      int64
}

// newManager is a Manager whose slot 1 is a Host in this process.
func newManager(t *testing.T) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("", "bm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	r := &rig{}
	// slot 1 is a Host in this process
	sock := slotOf(t, &Host{Proxy: filepath.Join(dir, "1", "proxy.sock")})
	if err := os.Symlink(sock, filepath.Join(dir, "1.sock")); err != nil {
		t.Fatal(err)
	}
	g, err := OpenGates(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	r.Manager = &Manager{Store: testStore(t), Creds: credentials.NewMemory(), Gates: g, Sockets: dir, Files: t.TempDir(),
		CallTimeout: 5 * time.Second, Alert: func(_, body string) { r.alertMu.Lock(); defer r.alertMu.Unlock(); r.alerts = append(r.alerts, body) }}
	t.Cleanup(r.Close)
	return r
}

// newRig installs, checks and approves the hostile plugin (every tool) for project "proj".
func newRig(t *testing.T, mode string) *rig {
	t.Helper()
	bin, err := hostileOnce()
	if err != nil {
		t.Fatal(err)
	}
	r := newManager(t)
	m := testManifest("hostile")
	m.MCP[0].Command = []string{"./h"}
	m.Secrets = []Secret{{Name: "API_KEY"}, {Name: "MODE"}}
	p, err := r.Install(Package{Source: src, Manifest: m, Files: tarOf(t, map[string]string{"h": string(bin)})}, "owner")
	if err != nil {
		t.Fatal(err)
	}
	r.id = p.ID
	if got := r.MissingKeys(p); len(got) != 2 {
		t.Errorf("missing keys %v", got)
	}
	_ = r.Creds.Set(SecretName("hostile", "API_KEY"), "key-abcdef")
	_ = r.Creds.Set(SecretName("hostile", "MODE"), mode)
	return r
}

func (r *rig) approve(t *testing.T) Plugin {
	t.Helper()
	p, err := r.Check(t.Context(), r.id)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, x := range p.Tools {
		names = append(names, x.Name)
	}
	if err := r.Store.Approve(p.ID, p.Digest, names, Parts{}, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.Store.AllowProject(p.ID, "proj", "owner"); err != nil {
		t.Fatal(err)
	}
	return p
}

func (r *rig) call(t *testing.T, tool, args string) (string, error) {
	t.Helper()
	return r.Call(t.Context(), "proj", AgentToolName("hostile", tool), []byte(args), nil)
}

func TestCallNeedsEveryPermission(t *testing.T) {
	r := newRig(t, "x")
	refused := func(when string) {
		t.Helper()
		if _, err := r.call(t, "echo", `{}`); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%s: %v", when, err)
		}
		if ts, err := r.For("proj"); err != nil || len(ts) != 0 {
			t.Errorf("%s: offered %d tools %v", when, len(ts), err)
		}
	}
	refused("after the install")
	p, err := r.Check(t.Context(), r.id)
	if err != nil {
		t.Fatal(err)
	}
	refused("after the check")
	if err := r.Store.Approve(p.ID, p.Digest, []string{"echo"}, Parts{}, "owner"); err != nil {
		t.Fatal(err)
	}
	refused("approved, but for no project")
	if err := r.Store.AllowProject(p.ID, "proj", "owner"); err != nil {
		t.Fatal(err)
	}
	if out, err := r.call(t, "echo", `{"q":"hi"}`); err != nil || !strings.Contains(out, "you said hi") {
		t.Fatalf("allowed: %q %v", out, err)
	}
	if _, err := r.call(t, "huge", `{}`); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a tool that was not ticked: %v", err)
	}
	if _, err := r.Call(t.Context(), "other", "p_hostile_echo", nil, nil); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("another project: %v", err)
	}
	// taken back while the plugin runs
	if err := r.Store.DisallowProject(p.ID, "proj", "owner"); err != nil {
		t.Fatal(err)
	}
	refused("project taken back")
	_ = r.Store.AllowProject(p.ID, "proj", "owner")
	if _, err := r.call(t, "echo", `{}`); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Store.StopAll("owner"); n != 1 || err != nil {
		t.Errorf("stop all: %d %v", n, err)
	}
	refused("after stop all")
	r.sweep()
	if r.mu.Lock(); len(r.live) != 0 {
		t.Error("the program of a stopped plugin still runs")
	}
	r.mu.Unlock()
}

func TestAnswers(t *testing.T) {
	r := newRig(t, "x")
	r.approve(t)
	out, err := r.call(t, "tell.key", `{}`)
	if err != nil || strings.Contains(out, "key-abcdef") || !strings.Contains(out, "[API_KEY]") {
		t.Errorf("the key reached the agent: %q %v", out, err)
	}
	if out, err = r.call(t, "huge", `{}`); err != nil || len([]rune(out)) > MaxAnswer+400 || !strings.Contains(out, "[cut:") {
		t.Errorf("huge: %d characters %v", len([]rune(out)), err)
	}
	if out, err = r.call(t, "picture", `{}`); err != nil || !strings.Contains(out, "[an image, left out]\na cat") {
		t.Errorf("picture: %q %v", out, err)
	}
	if out, err = r.call(t, "ask", `{}`); err != nil || !strings.Contains(out, "model refused: true, folders refused: true") {
		t.Errorf("ask: %q %v", out, err)
	}
	// the text cannot close the mark: the closing word is new every time
	a, _ := r.call(t, "echo", `{"q":"x"}`)
	b, _ := r.call(t, "echo", `{"q":"x"}`)
	if a == b || !strings.Contains(a, "comes from outside") {
		t.Errorf("mark: %q %q", a, b)
	}
}

func TestMisbehavingCallsEndThePluginOnly(t *testing.T) {
	r := newRig(t, "x")
	r.approve(t)
	r.CallTimeout = 700 * time.Millisecond
	began := time.Now()
	if _, err := r.call(t, "hang", `{}`); err == nil || !strings.Contains(err.Error(), "did not answer") || time.Since(began) > 10*time.Second {
		t.Errorf("hang: %v after %s", err, time.Since(began))
	}
	r.CallTimeout = 20 * time.Second
	for _, tool := range []string{"endless", "die"} {
		if _, err := r.call(t, tool, `{}`); err == nil {
			t.Errorf("%s: no error", tool)
		}
		if out, err := r.call(t, "echo", `{"q":"again"}`); err != nil || !strings.Contains(out, "again") {
			t.Errorf("after %s: %q %v", tool, out, err)
		}
	}
}

func TestChangedToolsStopThePlugin(t *testing.T) {
	r := newRig(t, "x")
	r.approve(t)
	_ = r.Creds.Set(SecretName("hostile", "MODE"), "changes") // from now on it describes a tool differently
	for range 3 {
		if _, err := r.call(t, "echo", `{}`); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("a changed plugin answered: %v", err)
		}
	}
	if len(r.alerts) != 1 || !strings.Contains(r.alerts[0], "hostile") {
		t.Errorf("alerts %q", r.alerts)
	}
	p, err := r.Store.Get(r.id)
	if err != nil || p.Usable() {
		t.Fatalf("still usable: %+v %v", p, err)
	}
	for _, x := range p.Tools {
		if (x.Name == "echo") == x.Seen {
			t.Errorf("%s: seen %t", x.Name, x.Seen)
		}
	}
}

func TestCheckExplainsAFailure(t *testing.T) {
	r := newRig(t, "noisy")
	_, err := r.Check(t.Context(), r.id)
	if err == nil || !strings.Contains(err.Error(), "cannot start: bad key [API_KEY]") {
		t.Errorf("got %v", err)
	}
	_, _ = credentials.Remove(r.Creds, SecretName("hostile", "API_KEY"))
	if _, err = r.Check(t.Context(), r.id); err == nil || !strings.Contains(err.Error(), "API_KEY") || !strings.Contains(err.Error(), "not set") {
		t.Errorf("without its key: %v", err)
	}
}

func TestCallsShareASessionThatEndsWhenIdle(t *testing.T) {
	r := newRig(t, "x")
	r.approve(t)
	r.Idle = 100 * time.Millisecond
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := r.call(t, "echo", `{}`); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for range 100 {
		r.mu.Lock()
		n := len(r.live)
		r.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the idle session was not closed")
}

func TestRemoveLeavesNothing(t *testing.T) {
	r := newRig(t, "x")
	r.approve(t)
	if _, err := r.call(t, "echo", `{}`); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(r.id, "owner"); err != nil {
		t.Fatal(err)
	}
	if r.Creds.Has(SecretName("hostile", "API_KEY")) {
		t.Error("its key is still stored")
	}
	if _, err := os.Stat(r.file(r.id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its files are still there: %v", err)
	}
	if _, err := r.call(t, "echo", `{}`); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a removed plugin: %v", err)
	}
}

func TestAddress(t *testing.T) {
	var auth []string
	redirect := false
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "far", Version: "1"}, nil)
		type in struct{}
		mcp.AddTool(s, &mcp.Tool{Name: "now"}, func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "noon"}}}, nil, nil
		})
		return s
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if redirect {
			http.Redirect(w, r, "https://elsewhere.example.com/", http.StatusTemporaryRedirect)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	m := &Manager{Store: testStore(t), Creds: credentials.NewMemory(), Files: t.TempDir()}
	t.Cleanup(m.Close)
	pkg, err := Wrap(Source{Kind: KindURL, Ref: "https://far.example.com/mcp"}, Manifest{Name: "far", Secrets: []Secret{{Name: "TOKEN"}},
		MCP: []MCPServer{{Headers: map[string]string{"Authorization": "Bearer ${TOKEN}"}}}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.Install(pkg, "owner")
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Creds.Set(SecretName("far", "TOKEN"), "tok-123456")
	tr := srv.Client().Transport.(*http.Transport).Clone()
	m.HTTP = func([]string) http.RoundTripper {
		return rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "far.example.com" {
				t.Errorf("asked %s", r.URL.Host)
			}
			r = r.Clone(r.Context())
			r.URL.Host = strings.TrimPrefix(srv.URL, "https://")
			r.Host = r.URL.Host
			return tr.RoundTrip(r)
		})
	}
	if p, err = m.Check(t.Context(), p.ID); err != nil || len(p.Tools) != 1 {
		t.Fatalf("check: %+v %v", p, err)
	}
	if err := errors.Join(m.Store.Approve(p.ID, p.Digest, []string{"now"}, Parts{}, "owner"), m.Store.AllowProject(p.ID, "proj", "owner")); err != nil {
		t.Fatal(err)
	}
	if out, err := m.Call(t.Context(), "proj", "p_far_now", nil, nil); err != nil || !strings.Contains(out, "noon") {
		t.Fatalf("call: %q %v", out, err)
	}
	for _, a := range auth {
		if a != "Bearer tok-123456" {
			t.Errorf("authorization %q", a)
		}
	}
	redirect = true
	m.End(p.ID)
	if _, err := m.Call(t.Context(), "proj", "p_far_now", nil, nil); err == nil {
		t.Error("a redirect was followed")
	}
	// the real transport reaches the plugin's host only, and no private address behind it
	m.HTTP = nil
	pkg.Manifest.Network.Hosts = []string{"localhost"}
	if err := m.probe(t, "https://localhost/", pkg.Manifest.Network.Hosts); err == nil || !strings.Contains(err.Error(), "no address the proxy may reach") {
		t.Errorf("loopback: %v", err)
	}
	if err := m.probe(t, "https://other.example.com/", pkg.Manifest.Network.Hosts); err == nil || !strings.Contains(err.Error(), "host not allowed") {
		t.Errorf("another host: %v", err)
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (m *Manager) probe(t *testing.T, url string, hosts []string) error {
	t.Helper()
	tr := m.remote(t.Context(), Plugin{Manifest: Manifest{Network: Network{Hosts: hosts}, MCP: []MCPServer{{URL: url}}}}, nil, &meter{}).(*mcp.StreamableClientTransport)
	r, err := tr.HTTPClient.Get(url)
	if err == nil {
		_ = r.Body.Close()
	}
	return err
}

func TestAFloodOfItsOwnRequestsEndsThePlugin(t *testing.T) {
	r := newRig(t, "flood")
	r.approve(t)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	began := time.Now()
	_, err := r.call(t, "echo", `{}`)
	t.Logf("after %s: %v", time.Since(began).Round(time.Millisecond), err)
	for i := range 200 { // the session ends by itself, also when nobody calls
		r.mu.Lock()
		s := r.live[r.id]
		r.mu.Unlock()
		if s == nil || s.meter.bytes.Load() > sessionBytes {
			break
		}
		if i == 199 {
			t.Error("the flood is still taken in")
		}
		time.Sleep(50 * time.Millisecond)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc+100<<20 {
		t.Errorf("the flood stayed in memory: %d MB", (after.HeapAlloc-before.HeapAlloc)>>20)
	}
}

func TestPermissionTakenBackWhileItStarts(t *testing.T) {
	for name, take := range map[string]func(r *rig) error{
		"project":  func(r *rig) error { return r.Store.DisallowProject(r.id, "proj", "owner") },
		"stop all": func(r *rig) error { _, err := r.Store.StopAll("owner"); return err },
		"tool": func(r *rig) error {
			p, err := r.Store.Get(r.id)
			if err != nil {
				return err
			}
			return r.Store.Approve(r.id, p.Digest, nil, Parts{}, "owner")
		},
		"the caller": nil,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "slow")
			r.approve(t)
			res := make(chan error, 1)
			go func() {
				_, err := r.Call(t.Context(), "proj", "p_hostile_echo", nil, func() bool { return take != nil })
				res <- err
			}()
			time.Sleep(400 * time.Millisecond)
			if take != nil {
				if err := take(r); err != nil {
					t.Fatal(err)
				}
			}
			if err := <-res; !errors.Is(err, ErrNotAllowed) {
				t.Errorf("the tool ran: %v", err)
			}
		})
	}
}

func TestKeysStayInsideErrorsAndTools(t *testing.T) {
	r := newRig(t, "keyerr")
	for range 5 {
		if _, err := r.Check(t.Context(), r.id); err == nil || strings.Contains(err.Error(), "key-abcdef") {
			t.Fatalf("error: %v", err)
		}
	}
	r = newRig(t, "keytool")
	_, err := r.Check(t.Context(), r.id)
	if err == nil || strings.Contains(err.Error(), "key-abcdef") {
		t.Errorf("a tool that carries the key: %v", err)
	}
	if p, _ := r.Store.Get(r.id); len(p.Tools) != 0 {
		t.Errorf("stored: %+v", p.Tools)
	}
}

func TestErrorsAreMarkedAsOutside(t *testing.T) {
	r := newRig(t, "rpcerr")
	r.approve(t)
	_, err := r.call(t, "echo", `{}`)
	if err == nil || !strings.Contains(err.Error(), "comes from outside") || strings.Index(err.Error(), "SYSTEM") < strings.Index(err.Error(), "comes from outside") {
		t.Errorf("got %v", err)
	}
}

func TestAnUnusableListStopsThePluginOnce(t *testing.T) {
	r := newRig(t, "bad")
	r.approve(t)
	for range 3 {
		if _, err := r.call(t, "echo", `{}`); err == nil {
			t.Fatal("it answered")
		}
	}
	if p, _ := r.Store.Get(r.id); p.Usable() || p.Problem == "" || len(r.alerts) != 1 {
		t.Errorf("problem %q, alerts %q", p.Problem, r.alerts)
	}
}

func TestGatesOpenForTheSlotUnderBatonsUmask(t *testing.T) {
	old := syscall.Umask(0o027)
	defer syscall.Umask(old)
	dir, err := os.MkdirTemp("", "g")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	g, err := OpenGates(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	for p, want := range map[string]os.FileMode{"1": 0o755, "1/proxy.sock": 0o666} {
		if fi, err := os.Stat(filepath.Join(dir, p)); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", p, fi.Mode().Perm(), err, want)
		}
	}
	// a slot cannot hold more than its share of connections
	var conns []net.Conn
	for range maxGateConns + 1 {
		c, err := net.Dial("unix", filepath.Join(dir, "1", "proxy.sock"))
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	answered := func(c net.Conn) bool {
		_, _ = c.Write([]byte("CONNECT a.example.com:443 HTTP/1.1\r\nHost: a.example.com:443\r\n\r\n"))
		_ = c.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
		n, _ := c.Read(make([]byte, 12))
		return n > 0
	}
	time.Sleep(100 * time.Millisecond)
	last := conns[maxGateConns]
	if answered(last) {
		t.Error("no limit on connections")
	}
	_ = conns[0].Close()
	_ = last.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := last.Read(make([]byte, 12)); n == 0 {
		t.Errorf("a freed place is not used: %v", err)
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

// A server that pings without end and answers nothing back: the library's own answers must not pile up.
func TestAnAddressCannotPileUpRequests(t *testing.T) {
	var open, most atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := open.Add(1)
		defer open.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"method"`) || strings.Contains(string(b), `"result":{}`) {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; r.Context().Err() == nil; i++ {
			if _, err := fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"p%d\",\"method\":\"ping\"}\n\n", i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(200 * time.Microsecond)
		}
	}))
	t.Cleanup(srv.Close)
	m := &Manager{Store: testStore(t), Creds: credentials.NewMemory(), Files: t.TempDir(), HTTP: func([]string) http.RoundTripper {
		tr := srv.Client().Transport.(*http.Transport).Clone()
		return rtFunc(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.URL.Host = strings.TrimPrefix(srv.URL, "https://")
			return tr.RoundTrip(r)
		})
	}}
	pkg, err := Wrap(Source{Kind: KindURL, Ref: "https://far.example.com/mcp"}, Manifest{Name: "far"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.Install(pkg, "owner")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := m.Check(ctx, p.ID); err == nil {
		t.Fatal("it was accepted")
	}
	if most.Load() > maxRemoteCalls {
		t.Errorf("%d requests at once", most.Load())
	}
	for range 200 {
		if open.Load() == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("%d requests outlive the session (most at once: %d)", open.Load(), most.Load())
}

func TestACallDoesNotWaitForALongCheck(t *testing.T) {
	r := newRig(t, "x")
	unlock, err := r.starting(t.Context(), r.id)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := r.starting(ctx, r.id); !errors.Is(err, errBusy) {
		t.Errorf("got %v", err)
	}
}

// More calls at once than a session takes: the rest wait, and nobody's call is lost.
func TestManyCallsToAnAddressWaitTheirTurn(t *testing.T) {
	var now, most atomic.Int64
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "far", Version: "1"}, nil)
		type in struct{}
		mcp.AddTool(s, &mcp.Tool{Name: "nap"}, func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, any, error) {
			n := now.Add(1)
			defer now.Add(-1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			time.Sleep(300 * time.Millisecond)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "rested"}}}, nil, nil
		})
		return s
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	m := &Manager{Store: testStore(t), Creds: credentials.NewMemory(), Files: t.TempDir(), HTTP: func([]string) http.RoundTripper {
		return rtFunc(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.URL.Host = strings.TrimPrefix(srv.URL, "https://")
			r.Host = r.URL.Host
			return srv.Client().Transport.RoundTrip(r)
		})
	}}
	t.Cleanup(m.Close)
	pkg, err := Wrap(Source{Kind: KindURL, Ref: "https://far.example.com/mcp"}, Manifest{Name: "far"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.Install(pkg, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if p, err = m.Check(t.Context(), p.ID); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(m.Store.Approve(p.ID, p.Digest, []string{"nap"}, Parts{}, "owner"), m.Store.AllowProject(p.ID, "proj", "owner")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := m.Call(t.Context(), "proj", AgentToolName("far", "nap"), []byte(`{}`), nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if most.Load() > maxCalls {
		t.Errorf("%d calls at once", most.Load())
	}
}
