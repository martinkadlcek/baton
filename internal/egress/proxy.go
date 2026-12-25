package egress

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Proxy is an HTTP(S) forward proxy that serves only allowlisted hosts. CONNECT tunnels (https,
// and anything else that speaks through a proxy on an allowed port) and plain absolute-URI
// requests are both filtered; a request for anything else is a 403 and is counted.
type Proxy struct {
	// Rules are the static allowlist every client gets.
	Rules []Rule
	// Resolve looks a host up (nil = the system resolver). Tests replace it.
	Resolve func(ctx context.Context, host string) ([]net.IP, error)
	// Dial connects to an address that was checked (nil = net.Dialer with DialTimeout).
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// DialTimeout bounds one connect (0 = 15 s).
	DialTimeout time.Duration
	// IdleTimeout closes a tunnel that carried no bytes for this long (0 = 15 min).
	IdleTimeout time.Duration
	// OnDenied is called with the host (never a path or query) of a denied request, at most once
	// per host per DeniedEventEvery; nil = only the log and the counter.
	OnDenied func(host string)
	Log      *slog.Logger
	Now      func() time.Time

	mu     sync.Mutex
	grants map[string]grant
	denied map[string]int
	notes  map[string]time.Time
	swept  time.Time // when notes were last searched for old entries
	allow  int64
}

type grant struct {
	web bool
}

// DeniedEventEvery is how often one denied host is reported through OnDenied.
const DeniedEventEvery = time.Hour

// maxDeniedHosts bounds the denied-host counters (an agent can ask for endless names).
const maxDeniedHosts = 500

// User is the proxy user name of a run's credentials.
const User = "run"

// Grant registers a run: with web it may reach any public host on ports 80 and 443 (the project
// opted into WebFetch and WebSearch), never a private address. It returns the proxy URL for
// HTTPS_PROXY (with credentials only when web is set) and a release that ends the grant.
func (p *Proxy) Grant(addr string, web bool) (proxyURL string, release func()) {
	if !web {
		return "http://" + addr, func() {}
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "http://" + addr, func() {} // no entropy: the run gets the plain allowlist
	}
	tok := hex.EncodeToString(b)
	p.mu.Lock()
	if p.grants == nil {
		p.grants = map[string]grant{}
	}
	p.grants[tok] = grant{web: true}
	p.mu.Unlock()
	return "http://" + User + ":" + tok + "@" + addr, func() {
		p.mu.Lock()
		delete(p.grants, tok)
		p.mu.Unlock()
	}
}

func (p *Proxy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Proxy) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// Denied returns how many requests were denied per host since the start (hosts only).
func (p *Proxy) Denied() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int, len(p.denied))
	for h, n := range p.denied {
		out[h] = n
	}
	return out
}

// DeniedTotal is the number of denied requests since the start.
func (p *Proxy) DeniedTotal() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.denied {
		n += c
	}
	return n
}

// Top lists the most denied hosts, most first (for a status line).
func (p *Proxy) Top(n int) []string {
	d := p.Denied()
	hosts := make([]string, 0, len(d))
	for h := range d {
		hosts = append(hosts, h)
	}
	sort.Slice(hosts, func(i, j int) bool {
		if d[hosts[i]] != d[hosts[j]] {
			return d[hosts[i]] > d[hosts[j]]
		}
		return hosts[i] < hosts[j]
	})
	if len(hosts) > n {
		hosts = hosts[:n]
	}
	out := make([]string, len(hosts))
	for i, h := range hosts {
		out[i] = h + " x" + strconv.Itoa(d[h])
	}
	return out
}

// Allowed is the number of requests the proxy let through.
func (p *Proxy) Allowed() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.allow
}

func (p *Proxy) deny(w http.ResponseWriter, host, why string) {
	host = strings.ToLower(host)
	if len(host) > 253 {
		host = host[:253]
	}
	p.mu.Lock()
	if p.denied == nil {
		p.denied = map[string]int{}
		p.notes = map[string]time.Time{}
	}
	if _, ok := p.denied[host]; ok || len(p.denied) < maxDeniedHosts {
		p.denied[host]++
	} else {
		p.denied[otherHosts]++
	}
	noted := p.note(host)
	p.mu.Unlock()
	p.log().Warn("egress: request denied", "host", printable(host), "why", why)
	if noted != "" && p.OnDenied != nil {
		p.OnDenied(printable(noted))
	}
	http.Error(w, "baton egress: "+why+" (host "+printable(host)+" is not on the allowlist; [egress] allow in config.toml)", http.StatusForbidden)
}

// otherHosts stands for the refused hosts beyond maxDeniedHosts.
const otherHosts = "(other hosts)"

// note returns the name to report a refusal of host under, "" when it was reported within
// DeniedEventEvery. At most maxDeniedHosts names are remembered: the ones past their hour make room, and
// while all are recent any further host is reported as otherHosts. p.mu is held.
func (p *Proxy) note(host string) string {
	now := p.now()
	if _, known := p.notes[host]; !known && len(p.notes) >= maxDeniedHosts {
		if now.Sub(p.swept) >= time.Minute { // a full map is not searched for every request
			p.swept = now
			maps.DeleteFunc(p.notes, func(_ string, at time.Time) bool { return now.Sub(at) >= DeniedEventEvery })
		}
		if len(p.notes) >= maxDeniedHosts {
			host = otherHosts
		}
	}
	if at, ok := p.notes[host]; ok && now.Sub(at) < DeniedEventEvery {
		return ""
	}
	p.notes[host] = now
	return host
}

// printable keeps a host name loggable: only name characters survive.
func printable(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' || r == ':' || r == '[' || r == ']' || r == '(' || r == ')' || r == ' ' {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

// client is who a request is: the static allowlist, or a run with web access.
func (p *Proxy) client(r *http.Request) (web bool, ok bool) {
	h := r.Header.Get("Proxy-Authorization")
	if h == "" {
		return false, true
	}
	scheme, cred, found := strings.Cut(h, " ")
	if !found || !strings.EqualFold(scheme, "basic") {
		return false, false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cred))
	if err != nil {
		return false, false
	}
	user, tok, _ := strings.Cut(string(raw), ":")
	p.mu.Lock()
	defer p.mu.Unlock()
	for t, g := range p.grants {
		if subtle.ConstantTimeCompare([]byte(t), []byte(tok)) == 1 && user == User {
			return g.web, true
		}
	}
	return false, false
}

// decide checks host:port for a client. It returns the rule that allows it (private reports
// whether a private address is acceptable), or a reason.
func (p *Proxy) decide(host string, port int, web bool) (private bool, why string) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || net.ParseIP(host) != nil {
		return false, "addresses are not allowed, only host names"
	}
	for _, r := range p.Rules {
		if r.Allows(host, port) {
			return r.Private, ""
		}
	}
	if web && (port == 443 || port == 80) {
		return false, ""
	}
	return false, "host not allowed"
}

// dialChecked resolves host, refuses what dialable does not allow, and dials the
// address it checked (never the name again, so a second DNS answer cannot redirect it).
func (p *Proxy) dialChecked(ctx context.Context, host string, port int, private bool) (net.Conn, error) {
	var ips []net.IP
	var err error
	if p.Resolve != nil {
		ips, err = p.Resolve(ctx, host)
	} else {
		var addrs []net.IPAddr
		if addrs, err = net.DefaultResolver.LookupIPAddr(ctx, host); err == nil {
			for _, a := range addrs {
				ips = append(ips, a.IP)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("resolve: %w", err)
	}
	var usable []net.IP
	for _, ip := range ips {
		if dialable(ip, private) {
			usable = append(usable, ip)
		}
	}
	if len(usable) == 0 {
		return nil, errors.New("the host resolves to no address the proxy may reach")
	}
	dial := p.Dial
	if dial == nil {
		to := p.DialTimeout
		if to <= 0 {
			to = 15 * time.Second
		}
		dial = (&net.Dialer{Timeout: to}).DialContext
	}
	var last error
	for _, ip := range usable {
		c, err := dial(ctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	web, ok := p.client(r)
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="baton egress"`)
		http.Error(w, "baton egress: bad proxy credentials", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r, web)
		return
	}
	if r.URL == nil || !r.URL.IsAbs() {
		http.Error(w, "baton egress: this is a proxy; send absolute URLs or CONNECT", http.StatusBadRequest)
		return
	}
	p.forward(w, r, web)
}

func splitHostPort(hostport, defPort string) (string, int, error) {
	h, ps, err := net.SplitHostPort(hostport)
	if err != nil {
		h, ps = strings.Trim(hostport, "[]"), defPort
	}
	n, err := strconv.Atoi(ps)
	if err != nil || n < 1 || n > 65535 {
		return "", 0, errors.New("bad port")
	}
	return h, n, nil
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request, web bool) {
	host, port, err := splitHostPort(r.Host, "443")
	if err != nil {
		http.Error(w, "baton egress: bad CONNECT target", http.StatusBadRequest)
		return
	}
	private, why := p.decide(host, port, web)
	if why != "" {
		p.deny(w, host, why)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "baton egress: cannot tunnel", http.StatusInternalServerError)
		return
	}
	up, err := p.dialChecked(r.Context(), strings.ToLower(host), port, private)
	if err != nil {
		p.log().Warn("egress: connect failed", "host", printable(strings.ToLower(host)), "err", printable(err.Error()))
		http.Error(w, "baton egress: could not connect: "+err.Error(), http.StatusBadGateway)
		return
	}
	cli, _, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	p.mu.Lock()
	p.allow++
	p.mu.Unlock()
	_, _ = io.WriteString(cli, "HTTP/1.1 200 Connection established\r\n\r\n")
	p.pipe(cli, up)
}

// pipe copies both ways until one side closes or the tunnel is idle.
func (p *Proxy) pipe(a, b net.Conn) {
	idle := p.IdleTimeout
	if idle <= 0 {
		idle = 15 * time.Minute
	}
	var wg sync.WaitGroup
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			_ = src.SetReadDeadline(time.Now().Add(idle))
			n, err := src.Read(buf)
			if n > 0 {
				_ = dst.SetWriteDeadline(time.Now().Add(idle))
				if _, werr := dst.Write(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	wg.Add(2)
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, web bool) {
	if r.URL.Scheme != "http" {
		http.Error(w, "baton egress: use CONNECT for https", http.StatusBadRequest)
		return
	}
	host, port, err := splitHostPort(r.URL.Host, "80")
	if err != nil {
		http.Error(w, "baton egress: bad URL", http.StatusBadRequest)
		return
	}
	private, why := p.decide(host, port, web)
	if why != "" {
		p.deny(w, host, why)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return p.dialChecked(ctx, strings.ToLower(host), port, private)
		},
		ResponseHeaderTimeout: 2 * time.Minute,
		DisableKeepAlives:     true,
	}
	defer tr.CloseIdleConnections()
	resp, err := tr.RoundTrip(out)
	if err != nil {
		http.Error(w, "baton egress: upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	p.mu.Lock()
	p.allow++
	p.mu.Unlock()
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// Server returns the http.Server for addr (loopback only: the caller validated it).
func (p *Proxy) Server(addr string) *http.Server {
	return &http.Server{Addr: addr, Handler: p, ReadHeaderTimeout: HeaderTimeout}
}

// HeaderTimeout is how long a client of the proxy may take to send its request.
const HeaderTimeout = 30 * time.Second

// Transport is an HTTP transport for Baton's own requests to an address of a plugin: it reaches only what the
// rules allow, checked and dialled like a request through the proxy.
func (p *Proxy) Transport() *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, port, err := splitHostPort(addr, "443")
			if err != nil {
				return nil, err
			}
			private, why := p.decide(host, port, false)
			if why != "" {
				return nil, fmt.Errorf("baton egress: %s (%s)", why, printable(host))
			}
			return p.dialChecked(ctx, strings.ToLower(host), port, private)
		},
		TLSHandshakeTimeout: 15 * time.Second,
		IdleConnTimeout:     time.Minute,
		ForceAttemptHTTP2:   true,
	}
}

// CheckPublic reports an error when host has no public address (or cannot be looked up).
func CheckPublic(ctx context.Context, host string) error {
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("look up %s: %w", host, err)
	}
	for _, a := range addrs {
		if !publicIP(a.IP) {
			return fmt.Errorf("%s has a private address", host)
		}
	}
	return nil
}

// ProxyEnv returns the variables that make an agent's tools use the proxy at proxyURL. NO_PROXY
// keeps loopback (servers a project's tests start, the DNS stub) direct.
func ProxyEnv(proxyURL string) []string {
	return []string{"HTTPS_PROXY=" + proxyURL, "HTTP_PROXY=" + proxyURL, "https_proxy=" + proxyURL, "http_proxy=" + proxyURL,
		"ALL_PROXY=" + proxyURL, "NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1"}
}

// ValidProxyURL reports whether raw is a loopback http proxy URL the runner may put in an agent's
// environment (a request from Baton, but the runner checks what it is told).
func ValidProxyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("egress proxy: want http://[user:pass@]127.0.0.1:port")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() || u.Port() == "" {
		return errors.New("egress proxy: loopback address and port only")
	}
	return nil
}
