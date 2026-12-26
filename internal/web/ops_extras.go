//go:build !panel_tasks && !panel_media && !panel_vault && !panel_studio

package web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"nano/internal/rtun"
	"nano/internal/wake"
)

func (s *Server) registerOpsExtrasRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/rtun/status", s.handleRtunStatus)
	mux.HandleFunc("POST /api/rtun/keygen", s.handleRtunKeygen)
	mux.HandleFunc("GET /api/wake/status", s.handleWakeStatus)
	mux.HandleFunc("POST /api/wake/refresh", s.handleWakeRefresh)
}

func (s *Server) handleRtunStatus(w http.ResponseWriter, r *http.Request) {
	keyPath := filepath.Join(s.store.Dir(), "rtun.key")
	tok, err := rtun.LoadTokenFile(keyPath)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false, "key_path": keyPath})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":  true,
		"key_path":    keyPath,
		"fingerprint": rtun.RedactToken(tok),
		"server_cmd":  fmt.Sprintf("nano rtun server --control :7443 --public :8080 --token-file %s", keyPath),
		"client_cmd":  fmt.Sprintf("nano rtun client --server YOUR_VPS_IP:7443 --target 127.0.0.1:80 --token-file %s", keyPath),
	})
}

func (s *Server) handleRtunKeygen(w http.ResponseWriter, r *http.Request) {
	tokStr, err := rtun.GenerateToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	keyPath := filepath.Join(s.store.Dir(), "rtun.key")
	if err := rtun.WriteTokenFile(keyPath, tokStr); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	parsed, _ := rtun.ParseToken(tokStr)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"key_path":    keyPath,
		"token":       tokStr,
		"fingerprint": rtun.RedactToken(parsed),
	})
}

func (s *Server) handleWakeStatus(w http.ResponseWriter, r *http.Request) {
	nxt := wake.ComputeNextWake(s.store.Dir(), time.Now())
	_, stErr := os.Stat(filepath.Join(s.store.Dir(), "status.html"))
	writeJSON(w, http.StatusOK, map[string]any{
		"next_wake_unix": nxt,
		"status_ready":   stErr == nil,
	})
}

func (s *Server) handleWakeRefresh(w http.ResponseWriter, r *http.Request) {
	nxt := wake.Refresh(s.store.Dir())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"next_wake_unix": nxt,
		"status_ready":   true,
	})
}
