//go:build panel_studio

package main

import (
	"context"

	"nano/internal/store"
	"nano/internal/web"
)

func panelName() string { return "studio" }

func initPanel(s *web.Server, st *store.Store, ctx context.Context) {
	go s.StartDropCleaner(ctx)
	go s.StartTGBot(ctx)
}

func stopPanel() {}
