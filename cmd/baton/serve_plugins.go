package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"baton/internal/agenttools"
	"baton/internal/credentials"
	"baton/internal/notify"
	"baton/internal/plugins"
)

// Where the units put the plugin slots (deploy/systemd/baton-plugin@.socket, baton.service).
const (
	pluginGatesDir   = "/run/baton-plugin-gates"
	pluginSocketsDir = "/run/baton-plugin"
)

// wirePlugins offers the owner's plugins to agents through Baton's MCP server (T-114). Without the slots
// (the installer has not been run since) only plugins that are addresses work.
func (s *serve) wirePlugins(e *env, log *slog.Logger, creds credentials.Store, sender notify.Sender, srv *agenttools.Server) error {
	files := filepath.Join(filepath.Dir(e.cfg.StatePath()), "plugins")
	if err := os.MkdirAll(files, 0o700); err != nil {
		return fmt.Errorf("plugins: %w", err)
	}
	m := &plugins.Manager{Store: &plugins.Store{DB: e.db}, Creds: creds, Sockets: pluginSocketsDir, Files: files, Log: log,
		Alert: func(title, body string) {
			if err := sender.Send(title, body); err != nil {
				log.Warn("plugin alert not sent", "err", err)
			}
		}}
	if slotsReady(pluginGatesDir, pluginSocketsDir) {
		g, err := plugins.OpenGates(pluginGatesDir, plugins.Slots)
		if err != nil {
			return err
		}
		m.Gates = g
		s.closers = append(s.closers, func(context.Context) error { g.Close(); return nil })
	} else {
		log.Info("plugin slots are not installed: only plugins that are addresses can run (deploy/README.md, Plugins)")
	}
	srv.Plugins, s.web.Plugins = m, m
	s.loops = append(s.loops, m.Run)
	return nil
}

func slotsReady(gates, sockets string) bool {
	_, err := os.Stat(gates)
	_, err2 := os.Stat(filepath.Join(sockets, "1.sock"))
	return errors.Join(err, err2) == nil
}
