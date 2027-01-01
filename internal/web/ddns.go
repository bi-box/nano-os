//go:build !panel_tasks && !panel_media && !panel_vault && !panel_studio

package web

import (
	"context"
	"net/http"
	"time"

	"nano/internal/ddns"
	"nano/internal/i18n"
)

func (s *Server) getDDNS() (*ddns.Manager, error) {
	ts := s.ts()
	ts.ddnsMu.Lock()
	defer ts.ddnsMu.Unlock()
	if ts.ddns != nil {
		return ts.ddns, nil
	}
	m, err := ddns.Open(s.store.Dir())
	if err != nil {
		return nil, err
	}
	ts.ddns = m
	return ts.ddns, nil
}

// StartDDNS runs the lightweight DDNS scheduler bound to guardCtx.
func (s *Server) StartDDNS(ctx context.Context) {
	m, err := s.getDDNS()
	if err != nil {
		return
	}
	m.Run(ctx)
}

func (s *Server) registerDDNSRoutes(mux *http.ServeMux) {
	// Under /api/ -> middleware enforces login + CSRF Origin check.
	mux.HandleFunc("GET /api/ddns", s.handleGetDDNS)
	mux.HandleFunc("PUT /api/ddns", s.handlePutDDNS)
	mux.HandleFunc("POST /api/ddns/run", s.handleRunDDNS)
}

func localizeDDNSView(lang string, v ddns.View) ddns.View {
	if !i18n.IsEN(lang) || len(v.Records) == 0 {
		return v
	}
	recs := make([]ddns.Record, len(v.Records))
	for i, rec := range v.Records {
		rec.LastMsg = i18n.Translate(lang, rec.LastMsg)
		rec.LastError = i18n.Translate(lang, rec.LastError)
		recs[i] = rec
	}
	v.Records = recs
	return v
}

func (s *Server) handleGetDDNS(w http.ResponseWriter, r *http.Request) {
	m, err := s.getDDNS()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, localizeDDNSView(s.reqLang(r), m.View()))
}

func (s *Server) handlePutDDNS(w http.ResponseWriter, r *http.Request) {
	m, err := s.getDDNS()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var in ddns.Config
	if err := decodeBody(w, r, &in, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效: "+err.Error())
		return
	}
	v, err := m.Update(in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": localizeDDNSView(s.reqLang(r), v)})
}

func (s *Server) handleRunDDNS(w http.ResponseWriter, r *http.Request) {
	lang := s.reqLang(r)
	m, err := s.getDDNS()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	results, runErr := m.RunOnce(ctx, true)
	if i18n.IsEN(lang) {
		for i := range results {
			results[i].Message = i18n.Translate(lang, results[i].Message)
			results[i].Error = i18n.Translate(lang, results[i].Error)
		}
	}
	resp := map[string]any{"ok": runErr == nil, "results": results}
	if runErr != nil {
		resp["error"] = i18n.Translate(lang, runErr.Error())
	}
	if len(results) == 0 && runErr != nil {
		writeJSON(w, http.StatusBadRequest, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
