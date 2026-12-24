package main

import (
	"context"
	"log/slog"
	"time"

	"baton/internal/config"
	"baton/internal/notify"
	"baton/internal/routines"
)

// wireRoutines adds the routines (T-45): the scheduler loop and the API behind /api/routines. The
// server role sends each result to Telegram (the same sender as the informer, honouring the
// notification master switch) with a link to the Routines view; the local role has no phone to tell,
// so its built-in digest starts paused and its messages are macOS notifications. The satellite
// role has no scheduler: its Mac projects are reached from the server.
func (s *serve) wireRoutines(e *env, log *slog.Logger, sender notify.Sender) error {
	cfg := e.cfg
	if cfg.Role == config.RoleSatellite {
		return nil
	}
	svc := &routines.Service{DB: e.db, Cfg: cfg, Runner: s.d, Actions: e.deps(), Vault: s.web.Vault, Log: log,
		Send: func(title, body string) error {
			if !notify.Enabled(e.db, cfg) {
				return nil
			}
			return sender.Send(title, body)
		},
		Spent: func(now time.Time) float64 {
			st, err := s.d.Status(now)
			if err != nil {
				return 0
			}
			return st.SpentUSD
		}}
	if cfg.Role == config.RoleServer && cfg.Server.PublicHost != "" {
		svc.Link = "https://" + cfg.Server.PublicHost + "/#/routines"
	}
	if err := svc.SeedBuiltins(cfg.Role == config.RoleServer); err != nil {
		return err
	}
	if cfg.Role == config.RoleServer {
		if err := svc.SeedUnused(); err != nil {
			return err
		}
	}
	s.routines = svc
	s.web.Routines = svc
	s.loops = append(s.loops, func(ctx context.Context) { svc.Loop(ctx) })
	return nil
}
