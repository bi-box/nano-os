//go:build !panel_tasks && !panel_media && !panel_vault && !panel_studio

package web

import (
	"net/http"
	"strings"

	"nano/internal/i18n"
	"nano/internal/netdiag"
)

func (s *Server) registerDiagRoutes(mux *http.ServeMux) {
	// Under /api/ -> middleware enforces login + CSRF Origin check.
	mux.HandleFunc("POST /api/diag", s.handleDiag)
}

func (s *Server) handleDiag(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kind         string   `json:"kind"`
		Host         string   `json:"host"`
		Domain       string   `json:"domain"`
		Server       string   `json:"server"`
		Port         int      `json:"port"`
		MaxHops      int      `json:"max_hops"`
		Probes       int      `json:"probes"`
		HopTimeoutMS int      `json:"hop_timeout_ms"`
		TimeoutMS    int      `json:"timeout_ms"`
		Hosts        []string `json:"hosts"`
		Ports        []int    `json:"ports"`
	}
	if err := decodeBody(w, r, &in, 8<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效: "+err.Error())
		return
	}
	lang := s.reqLang(r)
	switch strings.ToLower(strings.TrimSpace(in.Kind)) {
	case "trace":
		if in.Port == 0 {
			in.Port = 443
		}
		res, err := netdiag.Trace(r.Context(), in.Host, in.Port, in.MaxHops, in.Probes, in.HopTimeoutMS)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if i18n.IsEN(lang) {
			res.Note = i18n.Translate(lang, res.Note)
			for i := range res.Hops {
				res.Hops[i].Note = i18n.Translate(lang, res.Hops[i].Note)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"kind": "trace", "result": res})
	case "ports":
		res, err := netdiag.Ports(r.Context(), in.Hosts, in.Ports, in.TimeoutMS)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"kind": "ports", "result": res})
	case "whois":
		domain := in.Domain
		if domain == "" {
			domain = in.Host
		}
		res, err := netdiag.Whois(r.Context(), domain, in.Server)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if i18n.IsEN(lang) {
			res.Note = i18n.Translate(lang, res.Note)
		}
		writeJSON(w, http.StatusOK, map[string]any{"kind": "whois", "result": res})
	default:
		writeErr(w, http.StatusBadRequest, "kind 须为 trace / ports / whois")
	}
}
