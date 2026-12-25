package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"

	"baton/internal/agenttools"
	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/notify"
)

// wireAgentTools starts Baton's per-run MCP server for agents (server role, [agent_tools] on, T-74) on
// its own loopback listener and lets the dispatcher grant it to runs. A failure to listen stops serve,
// like the egress proxy: a configuration that asks for the tools should not silently run without them.
func (s *serve) wireAgentTools(e *env, log *slog.Logger, deps serveDeps, creds credentials.Store, reg *connectors.Registry, sender notify.Sender) error {
	cfg := e.cfg
	if deps.Runner != nil || !cfg.AgentToolsOn() {
		return nil // tests run agents in process; local and satellite roles keep the owner's own MCP servers
	}
	addr := cfg.AgentTools.ListenAddr()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("agent tools: %w", err)
	}
	if ip := ln.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
		_ = ln.Close()
		return fmt.Errorf("agent tools: %s is not a loopback address", ln.Addr())
	}
	srv := &agenttools.Server{DB: e.db, Vault: s.d.Vault, Registry: agenttools.NewRegistry(), Policy: cfg.Policy(),
		URL: "http://" + ln.Addr().String() + agenttools.Path, Logger: log}
	if err := s.wirePlugins(e, log, creds, reg, sender, srv); err != nil {
		_ = ln.Close()
		return err
	}
	s.d.AgentTools = srv
	s.loops = append(s.loops, func(ctx context.Context) {
		if err := srv.Serve(ctx, ln); err != nil {
			// The listener is gone: the server stops granting, so new runs start without the tools
			// (and their prompts do not name them); runs already going lose them. The owner hears of it
			// (T-55) and a restart of baton brings them back.
			log.Error("agent tools stopped; restart baton to get them back", "err", err)
			if s.d.Report != nil {
				s.d.Report("agent-tools", "Baton's agent tools stopped listening ("+err.Error()+"); runs go on without them until baton restarts.")
			}
		}
		<-ctx.Done() // never serve a closed listener again
	})
	if s.d.Resolve != nil {
		s.d.Resolve("agent-tools", "Baton's agent tools listen again on "+ln.Addr().String())
	}
	log.Info("agent tools listening", "addr", ln.Addr().String())
	return nil
}
