//go:build !panel_tasks && !panel_tools && !panel_vault && !panel_ops && !panel_studio

package web

import (
	"context"
	"errors"
	"fmt"
	"nano/internal/core"
	"nano/internal/dl"
	"nano/internal/i18n"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (s *Server) downloader() *dl.Service {
	d, _ := s.dl.(*dl.Service)
	return d
}

func localizeDLInfo(lang string, info *dl.MediaInfo) *dl.MediaInfo {
	if info == nil || !i18n.IsEN(lang) {
		return info
	}
	cp := *info
	cp.Title = i18n.Translate(lang, cp.Title)
	cp.Warning = i18n.Translate(lang, cp.Warning)
	if len(info.Options) > 0 {
		cp.Options = make([]dl.Option, len(info.Options))
		for i, o := range info.Options {
			o.Label = i18n.Translate(lang, o.Label)
			o.Note = i18n.Translate(lang, o.Note)
			cp.Options[i] = o
		}
	}
	return &cp
}

func (s *Server) parseVideoText(ctx context.Context, rawURL string) (string, error) {
	lang := s.serverLang()
	en := i18n.IsEN(lang)
	d := s.downloader()
	if d == nil {
		return "", errors.New(i18n.Pick(lang, "媒体解析服务未初始化", "Media parser service not initialized"))
	}
	info, err := d.Parse(ctx, rawURL)
	if err != nil {
		return "", errors.New(i18n.Translate(lang, err.Error()))
	}
	info = localizeDLInfo(lang, info)
	var sb strings.Builder
	if en {
		fmt.Fprintf(&sb, "\"%s\"\nDuration %ds | %s\n", info.Title, info.DurationSec, info.Site)
	} else {
		fmt.Fprintf(&sb, "《%s》\n时长 %ds | %s\n", info.Title, info.DurationSec, info.Site)
	}
	limit := len(info.Options)
	if limit > 12 {
		limit = 12
	}
	for i := 0; i < limit; i++ {
		o := info.Options[i]
		sz := ""
		if o.SizeBytes > 0 {
			sz = " " + core.FormatBytes(uint64(o.SizeBytes))
		}
		fmt.Fprintf(&sb, "• %s → %s%s\n", o.ID, o.Label, sz)
	}
	if info.Warning != "" {
		if en {
			fmt.Fprintf(&sb, "Note: %s\n", info.Warning)
		} else {
			fmt.Fprintf(&sb, "注意：%s\n", info.Warning)
		}
	}
	if en {
		sb.WriteString("Background download: /save " + rawURL + " <option_id>")
	} else {
		sb.WriteString("后台下载：/save " + rawURL + " <选项ID>")
	}
	return sb.String(), nil
}

func (s *Server) handleDLParse(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL string `json:"url"`
	}
	if err := decodeBody(w, r, &in, 64<<10); err != nil || strings.TrimSpace(in.URL) == "" {
		writeErr(w, http.StatusBadRequest, "请提供要解析的视频或文件 URL")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	info, err := s.downloader().Parse(ctx, in.URL)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, localizeDLInfo(s.reqLang(r), info))
}

func (s *Server) handleDLParseGet(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("url")
	if raw == "" {
		writeErr(w, http.StatusBadRequest, "缺少 url 参数")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	info, err := s.downloader().Parse(ctx, raw)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, localizeDLInfo(s.reqLang(r), info))
}

func (s *Server) handleDLStream(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("url")
	optID := r.URL.Query().Get("id")
	if raw == "" {
		writeErr(w, http.StatusBadRequest, "缺少 url 参数")
		return
	}
	// Open upstream with client Range passthrough for single streams and optional ?t= seek for mux.
	ctx := r.Context()
	var startSec float64
	if tRaw := strings.TrimSpace(r.URL.Query().Get("t")); tRaw != "" {
		if v, err := strconv.ParseFloat(tRaw, 64); err == nil && v >= 0 && v < 86400 {
			startSec = v
		}
	}
	sp, err := s.downloader().OpenStreamAt(ctx, raw, optID, r.Header.Get("Range"), startSec)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	defer sp.Close()

	if sp.ContentType != "" {
		w.Header().Set("Content-Type", sp.ContentType)
	}
	if sp.AcceptRanges != "" {
		w.Header().Set("Accept-Ranges", sp.AcceptRanges)
	}
	if sp.ContentRange != "" {
		w.Header().Set("Content-Range", sp.ContentRange)
	}
	if sp.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(sp.ContentLength, 10))
	}
	// For attachment downloads, set friendly filename; inline preview omits attachment so <video> works.
	if r.URL.Query().Get("inline") != "1" {
		w.Header().Set("Content-Disposition", dl.ContentDisposition(sp.Filename))
	}
	// Disable reverse-proxy buffering (Nginx/OpenResty) so live streams reach the browser immediately.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(sp.StatusCode)
	if r.Method == http.MethodHead || sp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return
	}

	fw := dl.NewFlushingWriter(w)
	if _, err := sp.Stream(ctx, fw); err != nil {
		if !errors.Is(err, context.Canceled) && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "[nano] dl stream ended: %v\n", err)
			// Abort the HTTP response instead of letting net/http emit the clean chunked
			// terminator (0\r\n\r\n), so browsers report an interrupted download rather than
			// silently saving a truncated/corrupted MP4 file.
			panic(http.ErrAbortHandler)
		}
		return
	}
	fw.Flush()
}

func (s *Server) handleDLSave(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL   string `json:"url"`
		OptID string `json:"opt_id"`
	}
	if err := decodeBody(w, r, &in, 64<<10); err != nil || strings.TrimSpace(in.URL) == "" {
		writeErr(w, http.StatusBadRequest, "缺少下载 URL")
		return
	}
	sc := s.scheduler()
	if sc == nil {
		writeErr(w, http.StatusServiceUnavailable, "当前为独立媒体面板，后台落盘任务需要切到「全功能面板」（直接流式下载可正常使用）")
		return
	}
	runID, err := sc.TriggerDownloadNow(in.URL, in.OptID)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": runID})
}

func (s *Server) downloadFilePath(name string) (string, error) {
	if name == "" || name != filepath.Base(name) || strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) || name == ".nano_tmp" {
		return "", errors.New("非法文件名")
	}
	return filepath.Join(s.store.DownloadDir(), name), nil
}

func (s *Server) handleListDownloads(w http.ResponseWriter, r *http.Request) {
	entries, err := os.ReadDir(s.store.DownloadDir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	type item struct {
		Name    string `json:"name"`
		Size    int64  `json:"size"`
		ModTime int64  `json:"mod_time"`
		Partial bool   `json:"partial"`
	}
	out := []item{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, item{Name: e.Name(), Size: fi.Size(), ModTime: fi.ModTime().Unix(), Partial: strings.HasSuffix(e.Name(), ".part")})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModTime > out[j].ModTime })
	free, _ := core.DiskFree(s.store.DownloadDir())
	writeJSON(w, http.StatusOK, map[string]any{"files": out, "disk_free_bytes": free})
}

func (s *Server) handleServeDownload(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	full, err := s.downloadFilePath(name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	if r.URL.Query().Get("inline") != "1" {
		w.Header().Set("Content-Disposition", dl.ContentDisposition(fi.Name()))
	}
	// http.ServeContent natively handles Range/206 seeking for previewed files.
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

func (s *Server) handleDeleteDownload(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	full, err := s.downloadFilePath(name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := os.Remove(full); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Tools ---

func (s *Server) registerMediaRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/dl/parse", s.handleDLParse)
	mux.HandleFunc("GET /api/dl/parse", s.handleDLParseGet)
	mux.HandleFunc("GET /api/dl/stream", s.handleDLStream)
	mux.HandleFunc("POST /api/dl/save", s.handleDLSave)
	mux.HandleFunc("GET /api/downloads", s.handleListDownloads)
	mux.HandleFunc("GET /api/downloads/file", s.handleServeDownload)
	mux.HandleFunc("DELETE /api/downloads/file", s.handleDeleteDownload)
	s.registerMediaPushRoutes(mux)
}
