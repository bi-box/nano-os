//go:build !panel_tasks && !panel_media && !panel_ops && !panel_studio

package web

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"nano/internal/vault"
)

const vaultIdleTTL = 10 * time.Minute

type vaultSessionState struct {
	mu      sync.Mutex
	st      *vault.Store
	lastUse time.Time
	fails   int
	nextTry time.Time
}

var globalVaultStates sync.Map // map[*Server]*vaultSessionState

func (s *Server) vs() *vaultSessionState {
	if v, ok := globalVaultStates.Load(s); ok {
		return v.(*vaultSessionState)
	}
	st := &vaultSessionState{}
	actual, _ := globalVaultStates.LoadOrStore(s, st)
	return actual.(*vaultSessionState)
}

// StartVaultJanitor zeroes in-memory master keys after vaultIdleTTL of inactivity.
// Single goroutine waking once a minute (~8KB stack, zero CPU between ticks).
func (s *Server) StartVaultJanitor(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			vs := s.vs()
			vs.mu.Lock()
			if vs.st != nil {
				vs.st.Lock()
				vs.st = nil
			}
			vs.mu.Unlock()
			return
		case <-t.C:
			vs := s.vs()
			vs.mu.Lock()
			if vs.st != nil && time.Since(vs.lastUse) > vaultIdleTTL {
				vs.st.Lock()
				vs.st = nil
			}
			vs.mu.Unlock()
		}
	}
}

func (s *Server) registerVaultRoutes(mux *http.ServeMux) {
	// Under /api/ -> middleware enforces login + CSRF Origin check.
	mux.HandleFunc("GET /api/vault/status", s.handleVaultStatus)
	mux.HandleFunc("POST /api/vault/init", s.handleVaultInit)
	mux.HandleFunc("POST /api/vault/unlock", s.handleVaultUnlock)
	mux.HandleFunc("POST /api/vault/lock", s.handleVaultLock)
	mux.HandleFunc("GET /api/vault/entries", s.handleVaultEntries)
	mux.HandleFunc("POST /api/vault/entries", s.handleVaultPutEntry)
	mux.HandleFunc("DELETE /api/vault/entries/{id}", s.handleVaultDeleteEntry)
	mux.HandleFunc("POST /api/vault/password", s.handleVaultChangePassword)
}

func (s *Server) touchUnlockedLocked() (*vault.Store, bool) {
	vs := s.vs()
	if vs.st == nil || !vs.st.IsUnlocked() {
		return nil, false
	}
	if time.Since(vs.lastUse) > vaultIdleTTL {
		vs.st.Lock()
		vs.st = nil
		return nil, false
	}
	vs.lastUse = time.Now()
	return vs.st, true
}

func (s *Server) handleVaultStatus(w http.ResponseWriter, r *http.Request) {
	vs := s.vs()
	vs.mu.Lock()
	defer vs.mu.Unlock()
	st, ok := s.touchUnlockedLocked()
	count := 0
	if ok {
		count = st.Count()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"exists":   vault.Exists(s.store.Dir()),
		"unlocked": ok,
		"count":    count,
	})
}

func (s *Server) handleVaultInit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	if err := decodeBody(w, r, &in, 4<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效")
		return
	}
	vs := s.vs()
	vs.mu.Lock()
	defer vs.mu.Unlock()
	st, err := vault.Init(s.store.Dir(), in.Password)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if vs.st != nil {
		vs.st.Lock()
	}
	vs.st = st
	vs.lastUse = time.Now()
	vs.fails = 0
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unlocked": true})
}

func (s *Server) handleVaultUnlock(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	if err := decodeBody(w, r, &in, 4<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效")
		return
	}
	vs := s.vs()
	vs.mu.Lock()
	defer vs.mu.Unlock()
	now := time.Now()
	if now.Before(vs.nextTry) {
		retry := int(vs.nextTry.Sub(now).Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeErr(w, http.StatusTooManyRequests, "密码错误尝试过多，请稍后再试")
		return
	}
	st, err := vault.Unlock(s.store.Dir(), in.Password)
	if err != nil {
		vs.fails++
		if vs.fails >= 3 {
			delay := time.Duration(vs.fails-2) * 2 * time.Second
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			vs.nextTry = time.Now().Add(delay)
		}
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	if vs.st != nil {
		vs.st.Lock()
	}
	vs.st = st
	vs.lastUse = time.Now()
	vs.fails = 0
	vs.nextTry = time.Time{}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unlocked": true})
}

func (s *Server) handleVaultLock(w http.ResponseWriter, r *http.Request) {
	vs := s.vs()
	vs.mu.Lock()
	defer vs.mu.Unlock()
	if vs.st != nil {
		vs.st.Lock()
		vs.st = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unlocked": false})
}

type vaultEntryView struct {
	vault.Entry
	TOTPCode string `json:"totp_code,omitempty"`
	TOTPLeft int    `json:"totp_left,omitempty"`
}

func (s *Server) handleVaultEntries(w http.ResponseWriter, r *http.Request) {
	vs := s.vs()
	vs.mu.Lock()
	defer vs.mu.Unlock()
	st, ok := s.touchUnlockedLocked()
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"locked": true, "entries": []vault.Entry{}})
		return
	}
	list, err := st.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now()
	views := make([]vaultEntryView, 0, len(list))
	for _, e := range list {
		v := vaultEntryView{Entry: e}
		if e.TOTPSecret != "" {
			if r, err := vault.GenerateTOTP(e.TOTPSecret, e.TOTPDigits, e.TOTPPeriod, e.TOTPAlg, now); err == nil {
				v.TOTPCode = r.Code
				v.TOTPLeft = r.Remaining
			}
		}
		views = append(views, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"locked": false, "entries": views})
}

func (s *Server) requireVault(w http.ResponseWriter) (*vault.Store, bool) {
	vs := s.vs()
	vs.mu.Lock()
	defer vs.mu.Unlock()
	st, ok := s.touchUnlockedLocked()
	if !ok {
		writeErr(w, http.StatusForbidden, "保险库未解锁或已闲置锁定，请先输入主密码解锁")
		return nil, false
	}
	return st, true
}

func (s *Server) handleVaultPutEntry(w http.ResponseWriter, r *http.Request) {
	var in vault.Entry
	if err := decodeBody(w, r, &in, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效")
		return
	}
	st, ok := s.requireVault(w)
	if !ok {
		return
	}
	saved, err := st.Put(in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entry": saved})
}

func (s *Server) handleVaultDeleteEntry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "缺少条目 ID")
		return
	}
	st, ok := s.requireVault(w)
	if !ok {
		return
	}
	deleted, err := st.Delete(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !deleted {
		writeErr(w, http.StatusNotFound, "条目不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleVaultChangePassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		NewPassword string `json:"new_password"`
	}
	if err := decodeBody(w, r, &in, 4<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效")
		return
	}
	st, ok := s.requireVault(w)
	if !ok {
		return
	}
	if err := st.ChangePassword(in.NewPassword); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
