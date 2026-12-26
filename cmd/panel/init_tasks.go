//go:build panel_tasks

package main

import (
	"context"

	"nano/internal/sched"
	"nano/internal/store"
	"nano/internal/web"
)

func panelName() string { return "tasks" }

func initPanel(s *web.Server, st *store.Store, ctx context.Context) {
	sc := sched.New(st, nil)
	s.SetSched(sc)
	sc.Start()
	go func() {
		<-ctx.Done()
		sc.Shutdown()
	}()
}

func stopPanel() {}
