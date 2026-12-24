package web

import (
	"context"
	"errors"
	"net/http"
	"time"

	"nano/internal/monitor"
	"nano/internal/store"
	"nano/internal/tgbot"
)

// fallbackNotifyTarget resolves alert destination without duplicating config:
// 1. settings.NotifyURL (existing webhook / tgbot:// config);
// 2. enabled Telegram Bot owner chat (works out of the box once TG bot is set up).
func (s *Server) fallbackNotifyTarget() string {
	var notifyURL string
	s.store.View(func(d *store.Data) { notifyURL = d.Settings.NotifyURL })
	if notifyURL != "" {
		return notifyURL
	}
	if cfg, err := tgbot.LoadConfig(s.store.Dir()); err == nil && cfg != nil && cfg.Enabled && cfg.Token != "" && cfg.ChatID != "" {
		return "tgbot://" + cfg.Token + "/" + cfg.ChatID
	}
	return ""
}

func (s *Server) getMonitor() (*monitor.Manager, error) {
	s.monMu.Lock()
	defer s.monMu.Unlock()
	if s.mon != nil {
		return s.mon, nil
	}
	m, err := monitor.Open(s.store.Dir(), s.fallbackNotifyTarget)
	if err != nil {
		return nil, err
	}
	s.mon = m
	return s.mon, nil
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
	monitor.RenderStatusHTML(w, m.PublicSnapshot())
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
