//go:build !panel_tasks && !panel_media && !panel_vault && !panel_ops

package web

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"nano/internal/auth"
	"nano/internal/core"
	"nano/internal/hook"
	"nano/internal/i18n"
	"nano/internal/img"
	"nano/internal/notify"
	"nano/internal/plugin"
	"nano/internal/rss"
	"nano/internal/shortlink"
	"nano/internal/site"
)

type studioState struct {
	slMu   sync.Mutex
	sl     *shortlink.Store
	hookMu sync.Mutex
	hooks  *hook.Store
	rssMu  sync.Mutex
	imgMu  sync.Mutex
}

var globalStudioStates sync.Map // map[*Server]*studioState

func (s *Server) studio() *studioState {
	if v, ok := globalStudioStates.Load(s); ok {
		return v.(*studioState)
	}
	st := &studioState{}
	actual, _ := globalStudioStates.LoadOrStore(s, st)
	return actual.(*studioState)
}

func (s *Server) registerStudioSuiteRoutes(mux *http.ServeMux) {
	// Drop & Telegram Bot.
	s.registerDropRoutes(mux)
	mux.HandleFunc("GET /api/tgbot", s.handleGetTGBot)
	mux.HandleFunc("PUT /api/tgbot", s.handlePutTGBot)
	mux.HandleFunc("POST /api/tgbot/test", s.handleTestTGBot)

	// Public 24x7 routes (mirror C hub routes when Go studio/full panel is active).
	mux.HandleFunc("GET /s/{code}", s.handlePublicShortlink)
	mux.HandleFunc("GET /site", s.handlePublicSite)
	mux.HandleFunc("GET /site/", s.handlePublicSite)
	mux.HandleFunc("POST /hook/{id}", s.handlePublicHook)

	// Shortlinks management API.
	mux.HandleFunc("GET /api/shortlinks", s.handleListShortlinks)
	mux.HandleFunc("POST /api/shortlinks", s.handleCreateShortlink)
	mux.HandleFunc("DELETE /api/shortlinks/{code}", s.handleDeleteShortlink)

	// Static Markdown Site management API.
	mux.HandleFunc("GET /api/site", s.handleGetSiteOverview)
	mux.HandleFunc("PUT /api/site/config", s.handleSaveSiteConfig)
	mux.HandleFunc("GET /api/site/post", s.handleGetSitePost)
	mux.HandleFunc("POST /api/site/post", s.handleSaveSitePost)
	mux.HandleFunc("DELETE /api/site/post/{slug}", s.handleDeleteSitePost)
	mux.HandleFunc("POST /api/site/build", s.handleBuildSite)

	// Webhook Hub API.
	mux.HandleFunc("GET /api/hooks", s.handleListHooks)
	mux.HandleFunc("POST /api/hooks", s.handleUpsertHook)
	mux.HandleFunc("DELETE /api/hooks/{id}", s.handleDeleteHook)

	// External CLI+JSON Plugin Ecosystem API.
	mux.HandleFunc("GET /api/plugins", s.handleListPlugins)
	mux.HandleFunc("POST /api/plugins", s.handleSavePlugin)
	mux.HandleFunc("POST /api/plugins/examples", s.handleInstallExamplePlugins)
	mux.HandleFunc("DELETE /api/plugins/{id}", s.handleDeletePlugin)
	mux.HandleFunc("POST /api/plugins/{id}/run", s.handleRunPlugin)

	// RSS Aggregator Web API.
	mux.HandleFunc("GET /api/rss", s.handleRSSOverview)
	mux.HandleFunc("POST /api/rss/feeds", s.handleRSSAddFeed)
	mux.HandleFunc("DELETE /api/rss/feeds/{id}", s.handleRSSDelFeed)
	mux.HandleFunc("POST /api/rss/fetch", s.handleRSSFetch)
	mux.HandleFunc("POST /api/rss/read", s.handleRSSMarkRead)
	mux.HandleFunc("GET /api/rss/digest", s.handleRSSDigest)

	// Image Optimizer Web API (YCbCr memory-bounded).
	mux.HandleFunc("POST /api/img/process", s.handleImgProcess)
}

/* --- Shortlinks --- */

func (s *Server) getShortlinkStore() (*shortlink.Store, error) {
	e := s.studio()
	e.slMu.Lock()
	defer e.slMu.Unlock()
	if e.sl != nil {
		return e.sl, nil
	}
	st, err := shortlink.Open(s.store.Dir())
	if err != nil {
		return nil, err
	}
	e.sl = st
	return st, nil
}

func (s *Server) handlePublicShortlink(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	st, err := s.getShortlinkStore()
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	target, ok, expired := st.Resolve(code)
	if expired {
		http.Error(w, "link expired", http.StatusGone)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleListShortlinks(w http.ResponseWriter, r *http.Request) {
	st, err := s.getShortlinkStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"links": st.List()})
}

func (s *Server) handleCreateShortlink(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code   string `json:"code"`
		URL    string `json:"url"`
		Note   string `json:"note"`
		TTLSec int64  `json:"ttl_sec"`
	}
	if err := decodeBody(w, r, &in, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	st, err := s.getShortlinkStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	l, err := st.Create(in.Code, in.URL, in.Note, in.TTLSec)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "link": l})
}

func (s *Server) handleDeleteShortlink(w http.ResponseWriter, r *http.Request) {
	st, err := s.getShortlinkStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := st.Delete(r.PathValue("code")); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

/* --- Markdown Static Site --- */

func (s *Server) handlePublicSite(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/site" {
		http.Redirect(w, r, "/site/", http.StatusMovedPermanently)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/site/")
	if strings.Contains(rel, "..") || strings.Contains(rel, "\\") {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	root := filepath.Join(s.store.Dir(), "site")
	target := filepath.Join(root, filepath.FromSlash(rel))
	if rel == "" || strings.HasSuffix(rel, "/") {
		target = filepath.Join(target, "index.html")
	}
	absRoot, _ := filepath.Abs(root)
	absTarget, _ := filepath.Abs(target)
	if !strings.HasPrefix(absTarget, absRoot) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	fi, err := os.Stat(absTarget)
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, absTarget)
}

func (s *Server) handleGetSiteOverview(w http.ResponseWriter, r *http.Request) {
	_, err := os.Stat(filepath.Join(s.store.Dir(), "site", "index.html"))
	cfg := site.LoadConfig(s.store.Dir())
	if i18n.IsEN(s.reqLang(r)) {
		cfg.Subtitle = i18n.Translate(i18n.EN, cfg.Subtitle)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"config": cfg,
		"posts":  site.ListPosts(s.store.Dir()),
		"built":  err == nil,
	})
}

func (s *Server) handleSaveSiteConfig(w http.ResponseWriter, r *http.Request) {
	var cfg site.Config
	if err := decodeBody(w, r, &cfg, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if err := site.SaveConfig(s.store.Dir(), cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleGetSitePost(w http.ResponseWriter, r *http.Request) {
	p, err := site.ReadPost(s.store.Dir(), r.URL.Query().Get("slug"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"post": p})
}

func (s *Server) handleSaveSitePost(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Slug  string `json:"slug"`
		Body  string `json:"body"`
		Build bool   `json:"build"`
	}
	if err := decodeBody(w, r, &in, 600<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误或文章超过上限")
		return
	}
	if err := site.SavePost(s.store.Dir(), in.Slug, in.Body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var stats *site.BuildStats
	if in.Build {
		stats, _ = site.Build(s.store.Dir())
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stats": stats})
}

func (s *Server) handleDeleteSitePost(w http.ResponseWriter, r *http.Request) {
	if err := site.DeletePost(s.store.Dir(), r.PathValue("slug")); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleBuildSite(w http.ResponseWriter, r *http.Request) {
	stats, err := site.Build(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stats": stats})
}

/* --- Webhook Hub --- */

func (s *Server) getHookStore() (*hook.Store, error) {
	e := s.studio()
	e.hookMu.Lock()
	defer e.hookMu.Unlock()
	if e.hooks != nil {
		return e.hooks, nil
	}
	st, err := hook.Open(s.store.Dir())
	if err != nil {
		return nil, err
	}
	e.hooks = st
	return st, nil
}

func (s *Server) handleListHooks(w http.ResponseWriter, r *http.Request) {
	st, err := s.getHookStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hooks": st.List()})
}

func (s *Server) handleUpsertHook(w http.ResponseWriter, r *http.Request) {
	var in hook.Rule
	if err := decodeBody(w, r, &in, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	st, err := s.getHookStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	rule, err := st.Upsert(in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hook": rule})
}

func (s *Server) handleDeleteHook(w http.ResponseWriter, r *http.Request) {
	st, err := s.getHookStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := st.Delete(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePublicHook(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st, err := s.getHookStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "hook store error")
		return
	}
	rule, ok := st.Get(id)
	if !ok || !rule.Enabled {
		writeErr(w, http.StatusNotFound, "webhook not found or disabled")
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	provided := r.Header.Get("X-Nano-Secret")
	if provided == "" {
		provided = r.URL.Query().Get("secret")
	}
	if !hook.Verify(rule.Secret, provided, r.Header.Get("X-Hub-Signature-256"), body) {
		writeErr(w, http.StatusForbidden, "invalid webhook secret or signature")
		return
	}
	st.RecordHit(id, auth.ClientIP(r.RemoteAddr))

	res := map[string]any{"ok": true, "hook_id": id}
	if rule.Action == "notify" || rule.Action == "both" {
		target := rule.NotifyURL
		if target == "" {
			target = s.fallbackNotifyTarget()
		}
		if target != "" {
			summary := hook.SummarizePayload(rule.Name, r.Header.Get("X-GitHub-Event"), body)
			go func(t, msg string) {
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				_ = notify.Send(ctx, t, "Webhook: "+rule.Name, msg)
			}(target, summary)
			res["notified"] = true
		}
	}
	if (rule.Action == "task" || rule.Action == "both") && rule.TaskID != "" {
		if sc := s.scheduler(); sc != nil {
			if rid, err := sc.Trigger(rule.TaskID, "webhook:"+rule.Name); err == nil {
				res["run_id"] = rid
			} else {
				res["task_error"] = err.Error()
			}
		} else {
			res["task_error"] = "scheduler unavailable in standalone studio panel"
		}
	}
	writeJSON(w, http.StatusOK, res)
}

/* --- External CLI+JSON Plugins --- */

func localizePlugins(lang string, list []plugin.Manifest) []plugin.Manifest {
	if !i18n.IsEN(lang) || len(list) == 0 {
		return list
	}
	out := make([]plugin.Manifest, len(list))
	for i, p := range list {
		p.Name = i18n.Translate(lang, p.Name)
		p.Desc = i18n.Translate(lang, p.Desc)
		if len(p.Fields) > 0 {
			fs := make([]plugin.Field, len(p.Fields))
			for j, f := range p.Fields {
				f.Label = i18n.Translate(lang, f.Label)
				f.Placeholder = i18n.Translate(lang, f.Placeholder)
				fs[j] = f
			}
			p.Fields = fs
		}
		out[i] = p
	}
	return out
}

func (s *Server) handleListPlugins(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"plugins": localizePlugins(s.reqLang(r), plugin.List(s.store.Dir()))})
}

func (s *Server) handleSavePlugin(w http.ResponseWriter, r *http.Request) {
	var m plugin.Manifest
	if err := decodeBody(w, r, &m, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "插件 JSON 格式错误")
		return
	}
	saved, err := plugin.Save(s.store.Dir(), m)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "plugin": saved})
}

func (s *Server) handleInstallExamplePlugins(w http.ResponseWriter, r *http.Request) {
	added := plugin.InstallExamples(s.store.Dir())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "added": added, "plugins": localizePlugins(s.reqLang(r), plugin.List(s.store.Dir()))})
}

func (s *Server) handleDeletePlugin(w http.ResponseWriter, r *http.Request) {
	if err := plugin.Delete(s.store.Dir(), r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRunPlugin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Args map[string]string `json:"args"`
	}
	_ = decodeBody(w, r, &in, 32<<10)
	out, err := plugin.Run(r.Context(), s.store.Dir(), r.PathValue("id"), in.Args)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": out})
}

/* --- RSS Aggregator Panel API --- */

func (s *Server) handleRSSOverview(w http.ResponseWriter, r *http.Request) {
	e := s.studio()
	e.rssMu.Lock()
	defer e.rssMu.Unlock()
	st, err := rss.Load(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	feedID := r.URL.Query().Get("feed_id")
	unreadOnly := r.URL.Query().Get("unread") == "1"
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	items := st.ListItems(rss.ListFilter{FeedID: feedID, UnreadOnly: unreadOnly, Limit: limit})
	writeJSON(w, http.StatusOK, map[string]any{
		"feeds":  st.Feeds,
		"items":  items,
		"unread": st.UnreadCount(""),
	})
}

func (s *Server) handleRSSAddFeed(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL  string `json:"url"`
		Name string `json:"name"`
	}
	if err := decodeBody(w, r, &in, 16<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	e := s.studio()
	e.rssMu.Lock()
	defer e.rssMu.Unlock()
	st, err := rss.Load(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	f, added, err := rss.AddFeed(st, in.URL, in.Name, time.Now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := st.Save(s.store.Dir()); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "feed": f, "added": added})
}

func (s *Server) handleRSSDelFeed(w http.ResponseWriter, r *http.Request) {
	e := s.studio()
	e.rssMu.Lock()
	defer e.rssMu.Unlock()
	st, err := rss.Load(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, _, err := st.RemoveFeed(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	_ = st.Save(s.store.Dir())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRSSFetch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FeedID string `json:"feed_id"`
	}
	_ = decodeBody(w, r, &in, 4096)
	e := s.studio()
	e.rssMu.Lock()
	defer e.rssMu.Unlock()
	st, err := rss.Load(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	rep := rss.Refresh(ctx, st, rss.NewClient(), rss.RefreshOptions{OnlyID: in.FeedID, PerFeedTimeout: 15 * time.Second})
	_ = st.Save(s.store.Dir())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "report": rep})
}

func (s *Server) handleRSSMarkRead(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID     string `json:"id"`
		FeedID string `json:"feed_id"`
	}
	if err := decodeBody(w, r, &in, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	e := s.studio()
	e.rssMu.Lock()
	defer e.rssMu.Unlock()
	st, err := rss.Load(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	n, err := st.MarkRead(in.ID, in.FeedID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = st.Save(s.store.Dir())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "marked": n})
}

func (s *Server) handleRSSDigest(w http.ResponseWriter, r *http.Request) {
	st, err := rss.Load(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	var since time.Time
	if hours > 0 {
		since = time.Now().Add(-time.Duration(hours) * time.Hour)
	}
	writeJSON(w, http.StatusOK, map[string]any{"digest": i18n.Translate(s.reqLang(r), st.Digest(since, 30))})
}

/* --- Image Optimizer Panel API (concurrency = 1, YCbCr low-RAM) --- */

func (s *Server) handleImgProcess(w http.ResponseWriter, r *http.Request) {
	e := s.studio()
	if !e.imgMu.TryLock() {
		writeErr(w, http.StatusConflict, "已有图片正在处理，请稍候（64 MiB 内存串行保护）")
		return
	}
	defer e.imgMu.Unlock()

	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "请上传图片文件（单张上限 10 MiB）")
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "缺少 file 字段")
		return
	}
	defer f.Close()

	tmpDir := filepath.Join(s.store.Dir(), "tmp")
	_ = os.MkdirAll(tmpDir, 0o700)
	id := core.NewID("img")
	srcExt := strings.ToLower(filepath.Ext(hdr.Filename))
	if srcExt == "" {
		srcExt = ".jpg"
	}
	srcPath := filepath.Join(tmpDir, id+"_in"+srcExt)
	defer os.Remove(srcPath)

	sf, err := os.OpenFile(srcPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := io.Copy(sf, f); err != nil {
		sf.Close()
		writeErr(w, http.StatusBadRequest, "读取图片失败")
		return
	}
	sf.Close()

	maxEdge, _ := strconv.Atoi(r.FormValue("max"))
	quality, _ := strconv.Atoi(r.FormValue("quality"))
	if quality <= 0 {
		quality = 82
	}
	format := strings.ToLower(strings.TrimSpace(r.FormValue("format")))
	if format != "png" {
		format = "jpeg"
	}
	outExt := ".jpg"
	mimeType := "image/jpeg"
	if format == "png" {
		outExt = ".png"
		mimeType = "image/png"
	}
	dstPath := filepath.Join(tmpDir, id+"_out"+outExt)
	defer os.Remove(dstPath)

	res, err := img.Process(srcPath, dstPath, img.Options{
		MaxEdge:   maxEdge,
		Quality:   quality,
		Format:    format,
		StripExif: r.FormValue("strip_exif") == "1" || r.FormValue("strip_exif") == "true",
		PNGFast:   true,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	outBytes, err := os.ReadFile(dstPath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	outName := strings.TrimSuffix(core.SanitizeFilename(hdr.Filename, 80), filepath.Ext(hdr.Filename)) + "_nano" + outExt
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"filename": outName,
		"mime":     mimeType,
		"result":   res,
		"data_url": "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(outBytes),
	})
}
