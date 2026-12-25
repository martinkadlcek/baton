package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"baton/internal/actions"
	"baton/internal/agenttools"
	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/notify"
	"baton/internal/plugins"
	"baton/internal/projects"
	"baton/internal/state"
)

// Where the units put the plugin slots (deploy/systemd/baton-plugin@.socket, baton.service).
const (
	pluginGatesDir   = "/run/baton-plugin-gates"
	pluginSocketsDir = "/run/baton-plugin"
)

// wirePlugins offers the owner's plugins to agents through Baton's MCP server (T-114). Without the slots
// (the installer has not been run since) only plugins that are addresses work.
func (s *serve) wirePlugins(e *env, log *slog.Logger, creds credentials.Store, reg *connectors.Registry, sender notify.Sender, srv *agenttools.Server) error {
	files := filepath.Join(filepath.Dir(e.cfg.StatePath()), "plugins")
	if err := os.MkdirAll(files, 0o700); err != nil {
		return fmt.Errorf("plugins: %w", err)
	}
	m := &plugins.Manager{Store: &plugins.Store{DB: e.db}, Creds: creds, Sockets: pluginSocketsDir, Files: files, Log: log, Host: e.cfg.Server.PublicHost, May: s.web.PluginMay,
		File: filePluginTask(e.db, s.web.PluginMay),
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
	if reg != nil && reg.Plugins != nil {
		reg.Plugins.Set(m.Channels)
	}
	s.loops = append(s.loops, m.Run)
	return nil
}

// filePluginTask puts a trigger's task, held, into the backlog of a project that may have plugins.
func filePluginTask(db *state.DB, may func(projectID string) bool) func(string, string, plugins.Task) (string, error) {
	return func(plugin, projectID string, t plugins.Task) (string, error) {
		p, err := projects.Get(db, projectID)
		if err != nil || p.ID != projectID || !may(projectID) {
			return "", plugins.ErrNotAllowed
		}
		it, err := actions.Add(actions.Deps{DB: db}, p, agenttools.PluginTask(plugin, t))
		return it.ID, err
	}
}

func slotsReady(gates, sockets string) bool {
	_, err := os.Stat(gates)
	_, err2 := os.Stat(filepath.Join(sockets, "1.sock"))
	return errors.Join(err, err2) == nil
}
