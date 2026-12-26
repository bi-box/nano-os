//go:build panel_tools

package main

import (
	"context"

	"nano/internal/store"
	"nano/internal/web"
)

func panelName() string { return "tools" }

func initPanel(s *web.Server, st *store.Store, ctx context.Context) {
	go s.StartDropCleaner(ctx)
	go s.StartMonitor(ctx)
	go s.StartDDNS(ctx)
	go s.StartVaultJanitor(ctx)
	go s.StartTGBot(ctx)
}

func stopPanel() {}
