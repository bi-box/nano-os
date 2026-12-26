//go:build panel_vault

package main

import (
	"context"

	"nano/internal/store"
	"nano/internal/web"
)

func panelName() string { return "vault" }

func initPanel(s *web.Server, st *store.Store, ctx context.Context) {
	go s.StartVaultJanitor(ctx)
}

func stopPanel() {}
