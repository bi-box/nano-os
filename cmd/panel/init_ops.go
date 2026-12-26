//go:build panel_ops

package main

import (
	"context"

	"nano/internal/store"
	"nano/internal/web"
)

func panelName() string { return "ops" }

func initPanel(s *web.Server, st *store.Store, ctx context.Context) {
	go s.StartMonitor(ctx)
	go s.StartDDNS(ctx)
}

func stopPanel() {}
