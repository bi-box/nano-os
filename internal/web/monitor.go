//go:build !panel_tasks && !panel_media && !panel_vault && !panel_studio

package web

import (
	"context"
	"errors"
	"net/http"
	"time"

	"nano/internal/monitor"
)

func (s *Server) getMonitor() (*monitor.Manager, error) {
	ts := s.ts()
	ts.monMu.Lock()
	defer ts.monMu.Unlock()
	if ts.mon != nil {
		return ts.mon, nil
	}
	m, err := monitor.Open(s.store.Dir(), s.fallbackNotifyTarget)
	if err != nil {
		return nil, err
	}
	ts.mon = m
	return ts.mon, nil
}

// StartMonitor runs the lightweight uptime scheduler bound to guardCtx.
func (s *Server) StartMonitor(ctx context.Context) {
	m, err := s.getMonitor()
	if err != nil {
		return
	}
	m.Run(ctx)
}

func (s *Server) registerMonitorRoutes(mux *http.ServeMux) {
	// Management under /api/ -> middleware enforces login + CSRF Origin check.
	mux.HandleFunc("GET /api/monitor", s.handleMonitorList)
	mux.HandleFunc("POST /api/monitor", s.handleMonitorCreate)
	mux.HandleFunc("PUT /api/monitor/{id}", s.handleMonitorUpdate)
	mux.HandleFunc("DELETE /api/monitor/{id}", s.handleMonitorDelete)
	mux.HandleFunc("POST /api/monitor/{id}/check", s.handleMonitorCheck)
	// Public status page outside /api/ so visitors need no login. Payload is sanitized.
	mux.HandleFunc("GET /status", s.handlePublicStatus)
	mux.HandleFunc("GET /status.json", s.handlePublicStatusJSON)
}

func (s *Server) handleMonitorList(w http.ResponseWriter, r *http.Request) {
	m, err := s.getMonitor()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": m.List()})
}

func (s *Server) handleMonitorCreate(w http.ResponseWriter, r *http.Request) {
	m, err := s.getMonitor()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var in monitor.Target
	if err := decodeBody(w, r, &in, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效: "+err.Error())
		return
	}
	tg, err := m.Create(&in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "target": tg})
}

func (s *Server) handleMonitorUpdate(w http.ResponseWriter, r *http.Request) {
	m, err := s.getMonitor()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var in monitor.Target
	if err := decodeBody(w, r, &in, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效: "+err.Error())
		return
	}
	tg, err := m.Update(r.PathValue("id"), &in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "target": tg})
}

func (s *Server) handleMonitorDelete(w http.ResponseWriter, r *http.Request) {
	m, err := s.getMonitor()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !m.Delete(r.PathValue("id")) {
		writeErr(w, http.StatusNotFound, "监控目标不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMonitorCheck(w http.ResponseWriter, r *http.Request) {
	m, err := s.getMonitor()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	entry, err := m.CheckNow(ctx, r.PathValue("id"))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			writeErr(w, http.StatusGatewayTimeout, err.Error())
		} else {
			writeErr(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entry": entry})
}

func (s *Server) handlePublicStatus(w http.ResponseWriter, r *http.Request) {
	m, err := s.getMonitor()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "monitor unavailable")
		return
	}
	monitor.RenderStatusHTMLWithLang(w, m.PublicSnapshot(), s.reqLang(r))
}

func (s *Server) handlePublicStatusJSON(w http.ResponseWriter, r *http.Request) {
	m, err := s.getMonitor()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "monitor unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"updated_at": time.Now().Unix(),
		"items":      m.PublicSnapshot(),
	})
}
