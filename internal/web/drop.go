//go:build !panel_tasks && !panel_media && !panel_vault && !panel_ops

package web

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"nano/internal/drop"
	"nano/internal/i18n"
)

type dropHolder struct {
	mu sync.Mutex
	st *drop.Store
}

var globalDropStates sync.Map // map[*Server]*dropHolder

func (s *Server) getDropStore() (*drop.Store, error) {
	v, ok := globalDropStates.Load(s)
	if !ok {
		v, _ = globalDropStates.LoadOrStore(s, &dropHolder{})
	}
	h := v.(*dropHolder)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.st != nil {
		return h.st, nil
	}
	d, err := drop.Open(s.store.Dir(), 128, 256)
	if err != nil {
		return nil, err
	}
	h.st = d
	return d, nil
}

// StartDropCleaner runs background expiry sweeping bound to guardCtx.
func (s *Server) StartDropCleaner(ctx context.Context) {
	d, err := s.getDropStore()
	if err != nil {
		return
	}
	d.RunCleaner(ctx)
}

func (s *Server) registerDropRoutes(mux *http.ServeMux) {
	// Management endpoints live under /api/ -> middleware enforces login + CSRF.
	mux.HandleFunc("GET /api/drop", s.handleDropList)
	mux.HandleFunc("POST /api/drop", s.handleDropUpload)
	mux.HandleFunc("POST /api/drop/from-url", s.handleDropFromURL)
	mux.HandleFunc("DELETE /api/drop/{id}", s.handleDropDelete)
	// Public share link lives outside /api/ so recipients need no login.
	mux.HandleFunc("GET /f/{id}", s.handleDropDownload)
}

func (s *Server) handleDropList(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDropStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": d.List()})
}

func parseDropParams(r *http.Request) (name string, ttlSec int64, once bool) {
	q := r.URL.Query()
	name = q.Get("name")
	ttlSec, _ = strconv.ParseInt(q.Get("ttl"), 10, 64)
	if ttlSec <= 0 {
		ttlSec = 3600
	}
	if ttlSec > 7*24*3600 {
		ttlSec = 7 * 24 * 3600 // max 7 days
	}
	once = q.Get("once") == "1" || q.Get("once") == "true"
	return name, ttlSec, once
}

func (s *Server) handleDropUpload(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDropStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	name, ttlSec, once := parseDropParams(r)
	ct := r.Header.Get("Content-Type")
	it, err := d.Create(name, ct, r.Body, ttlSec, once)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": it, "url": "/f/" + it.ID})
}

func (s *Server) handleDropFromURL(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL    string `json:"url"`
		TTLSec int64  `json:"ttl_sec"`
		Once   bool   `json:"once"`
	}
	if err := decodeBody(w, r, &in, 64<<10); err != nil || strings.TrimSpace(in.URL) == "" {
		writeErr(w, http.StatusBadRequest, "请提供有效的 URL")
		return
	}
	rawURL := strings.TrimSpace(in.URL)
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		writeErr(w, http.StatusBadRequest, "仅支持 http/https 链接")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Header.Set("User-Agent", "NanoEngine-Drop/1.0")
	client := &http.Client{Timeout: 3 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "拉取远程文件失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		writeErr(w, http.StatusBadGateway, "远程返回 HTTP "+strconv.Itoa(resp.StatusCode))
		return
	}
	d, err := s.getDropStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	name := strings.TrimPrefix(u.Path[strings.LastIndex(u.Path, "/"):], "/")
	if name == "" {
		name = "remote-file"
	}
	it, err := d.Create(name, resp.Header.Get("Content-Type"), resp.Body, in.TTLSec, in.Once)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": it, "url": "/f/" + it.ID})
}

func (s *Server) handleDropDelete(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDropStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := d.Delete(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDropDownload(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDropStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "service unavailable")
		return
	}
	it, err := d.ClaimDownload(r.PathValue("id"))
	if err != nil {
		if strings.Contains(err.Error(), "一次性") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(i18n.Pick(s.reqLang(r), "该一次性链接已被下载使用。\n", "This one-time download link has already been used.\n")))
			return
		}
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(d.FilePath(it.ID))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Disposition", drop.ContentDisposition(it.Name))
	w.Header().Set("Cache-Control", "no-store")
	// Prevent inline execution of uploaded HTML/SVG on the panel origin (XSS).
	ct := it.ContentType
	if ct == "" || strings.Contains(ct, "html") || strings.Contains(ct, "svg") || strings.Contains(ct, "javascript") {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)

	if it.Once {
		// One-time links are single-stream and consumed on download.
		w.Header().Set("Accept-Ranges", "none")
		w.Header().Set("Content-Length", strconv.FormatInt(it.Size, 10))
		bufPtr := streamBufPool.Get().(*[]byte)
		_, copyErr := io.CopyBuffer(w, f, *bufPtr)
		streamBufPool.Put(bufPtr)
		d.FinishOneTime(it.ID)
		if copyErr != nil {
			return
		}
		return
	}
	// Time-limited links support HTTP Range resumable downloads via ServeContent.
	http.ServeContent(w, r, it.Name, time.Unix(it.CreatedAt, 0), f)
}

var streamBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}
