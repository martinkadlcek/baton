package plugins

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"

	"baton/internal/egress"
	"baton/internal/safego"
)

// Gates are the plugins' only ways to a network: one unix socket per slot, <dir>/<slot>/proxy.sock, each in
// front of an egress proxy with that slot's hosts and no others. The unit shows a slot only its own folder.
type Gates struct {
	gates map[int]*gate
}

type gate struct {
	proxy atomic.Pointer[egress.Proxy]
	srv   *http.Server
}

// OpenGates makes the sockets of n slots below dir. Every gate starts closed.
func OpenGates(dir string, n int) (*Gates, error) {
	g := &Gates{gates: map[int]*gate{}}
	for i := 1; i <= n; i++ {
		d := filepath.Join(dir, strconv.Itoa(i))
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // the parent folder keeps others out; the slot's own user must pass
			g.Close()
			return nil, fmt.Errorf("plugin gates: %w", err)
		}
		// baton.service has UMask=0027, and MkdirAll follows it
		if err := os.Chmod(d, 0o755); err != nil { //nolint:gosec // as above
			g.Close()
			return nil, fmt.Errorf("plugin gates: %w", err)
		}
		p := filepath.Join(d, "proxy.sock")
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			g.Close()
			return nil, fmt.Errorf("plugin gates: %w", err)
		}
		ln, err := net.Listen("unix", p)
		if err != nil {
			g.Close()
			return nil, fmt.Errorf("plugin gates: %w", err)
		}
		if err := os.Chmod(p, 0o666); err != nil { //nolint:gosec // as above: the slot's temporary user connects
			_ = ln.Close()
			g.Close()
			return nil, fmt.Errorf("plugin gates: %w", err)
		}
		x := &gate{}
		x.proxy.Store(&egress.Proxy{})
		x.srv = &http.Server{ReadHeaderTimeout: egress.HeaderTimeout, IdleTimeout: gateIdle, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { x.proxy.Load().ServeHTTP(w, r) })}
		g.gates[i] = x
		safego.Go("plugin gate", func() {
			if err := x.srv.Serve(newLimitListener(ln, maxGateConns)); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("plugin gate stopped", "slot", i, "err", err)
			}
		})
	}
	return g, nil
}

// Set lets a slot reach exactly these hosts from now on (none = nothing). denied hears of a refused host.
func (g *Gates) Set(slot int, hosts []string, denied func(host string)) error {
	x := g.gates[slot]
	if x == nil {
		return fmt.Errorf("no plugin slot %d", slot)
	}
	rules, err := egress.Rules(hosts)
	if err != nil {
		x.proxy.Store(&egress.Proxy{})
		return err
	}
	x.proxy.Store(&egress.Proxy{Rules: rules, OnDenied: denied})
	return nil
}

// Close closes every socket.
func (g *Gates) Close() {
	for _, x := range g.gates {
		if x.srv != nil {
			_ = x.srv.Close()
		}
	}
}
