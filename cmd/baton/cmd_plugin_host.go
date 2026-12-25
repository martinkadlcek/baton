package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"baton/internal/plugins"
	"baton/internal/runner"
)

func init() {
	register("plugin-host", "runs one plugin in its systemd slot (baton-plugin@N.service; not for use by hand)", cmdPluginHost)
}

// Paths baton-plugin@.service gives a slot.
const (
	pluginProxySocket = "/run/proxy/proxy.sock"
)

// cmdPluginHost takes the slot's socket from systemd, serves one connection and exits. It reads no
// configuration and opens nothing of Baton's: it runs as the slot's temporary user.
func cmdPluginHost(_ []string, out io.Writer) int {
	state := os.Getenv("STATE_DIRECTORY")
	ln, ok, err := runner.Activated()
	if err != nil || !ok || state == "" {
		_, _ = fmt.Fprintln(out, "baton plugin-host is started by systemd (baton-plugin@N.socket)")
		return 2
	}
	if os.Geteuid() == 0 {
		_, _ = fmt.Fprintln(out, "baton plugin-host: refusing to run a plugin as root")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	conn, err := ln.Accept()
	if err != nil {
		_, _ = fmt.Fprintln(out, "baton plugin-host:", err)
		return 1
	}
	h := plugins.Host{State: state, Proxy: pluginProxySocket}
	if err := h.Serve(ctx, conn); err != nil {
		// a plugin that ends with an error is Baton's to report; its output never goes to the journal
		_, _ = fmt.Fprintln(out, "baton plugin-host: the plugin ended")
	}
	return 0
}
