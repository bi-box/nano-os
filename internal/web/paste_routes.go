//go:build !panel_tasks && !panel_media && !panel_ops && !panel_studio

package web

import (
	"fmt"
	"html"
	"io"
	"net/http"
	"sync"

	"nano/internal/paste"
)

type pasteHolder struct {
	mu sync.Mutex
	st *paste.Store
}

var globalPasteStates sync.Map // map[*Server]*pasteHolder

func (s *Server) getPasteStore() (*paste.Store, error) {
	v, ok := globalPasteStates.Load(s)
	if !ok {
		v, _ = globalPasteStates.LoadOrStore(s, &pasteHolder{})
	}
	h := v.(*pasteHolder)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.st != nil {
		return h.st, nil
	}
	st, err := paste.Open(s.store.Dir())
	if err != nil {
		return nil, err
	}
	h.st = st
	return st, nil
}

func (s *Server) registerVaultSuiteRoutes(mux *http.ServeMux) {
	s.registerVaultRoutes(mux)
	mux.HandleFunc("GET /p/{id}", s.handlePublicPastePage)
	mux.HandleFunc("POST /p/{id}", s.handlePublicPasteOpen)
	mux.HandleFunc("GET /api/pastes", s.handleListPastes)
	mux.HandleFunc("POST /api/pastes", s.handleCreatePaste)
	mux.HandleFunc("DELETE /api/pastes/{id}", s.handleDeletePaste)
}

func (s *Server) handleListPastes(w http.ResponseWriter, r *http.Request) {
	st, err := s.getPasteStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pastes": st.List()})
}

func (s *Server) handleCreatePaste(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title         string `json:"title"`
		Content       string `json:"content"`
		Lang          string `json:"lang"`
		Password      string `json:"password"`
		BurnAfterRead bool   `json:"burn_after_read"`
		TTLSec        int64  `json:"ttl_sec"`
	}
	if err := decodeBody(w, r, &in, 300<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误或内容过大")
		return
	}
	st, err := s.getPasteStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	m, err := st.Create(in.Title, in.Content, in.Lang, in.Password, in.BurnAfterRead, in.TTLSec)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paste": m})
}

func (s *Server) handleDeletePaste(w http.ResponseWriter, r *http.Request) {
	st, err := s.getPasteStore()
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

func (s *Server) handlePublicPastePage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st, err := s.getPasteStore()
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	meta, err := st.Peek(id)
	if err != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>便签不存在</title><body style="font-family:sans-serif;background:#0b0f17;color:#e7edf7;display:grid;place-items:center;min-height:100vh;margin:0"><div><h2>该加密便签已销毁或已过期</h2></div></body>`)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	burnNote := ""
	if meta.BurnAfterRead {
		burnNote = `<p style="color:#ff6b7a;font-size:13px">🔥 此便签已开启「阅后即焚」，查看后服务器将永久删除密文！</p>`
	}
	pwField := ""
	if meta.HasPassword {
		pwField = `<input id="pw" type="password" placeholder="输入访问密码" style="width:100%;padding:10px;border-radius:8px;border:1px solid #2a3750;background:#171f30;color:#e7edf7;margin-bottom:10px">`
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s - NanoEngine 加密便签</title><style>body{margin:0;background:#0b0f17;color:#e7edf7;font:14px/1.6 -apple-system,sans-serif;padding:30px 16px}.box{max-width:760px;margin:0 auto;background:#111827;border:1px solid #1f2a3d;border-radius:14px;padding:22px}button{background:linear-gradient(135deg,#5b8cff,#3b6ef6);color:#fff;border:0;border-radius:9px;padding:9px 18px;font-weight:600;cursor:pointer}pre{background:#0b0f17;border:1px solid #1f2a3d;border-radius:10px;padding:14px;white-space:pre-wrap;word-break:break-word;display:none}</style></head><body><div class="box"><h2 style="margin-top:0">🔐 %s</h2>%s<div id="gate">%s<button onclick="openPaste()">解密并查看内容</button><div id="err" style="color:#ff6b7a;margin-top:8px"></div></div><pre id="out"></pre></div><script>async function openPaste(){const pw=document.getElementById('pw');const r=await fetch(location.pathname,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({password:pw?pw.value:''})});const d=await r.json().catch(()=>({}));if(!r.ok){document.getElementById('err').textContent=d.error||'读取失败';return;}document.getElementById('gate').style.display='none';const o=document.getElementById('out');o.style.display='block';o.textContent=d.content+(d.burned?'\n\n--- [该便签已永久销毁] ---':'');}</script></body></html>`,
		html.EscapeString(meta.Title), html.EscapeString(meta.Title), burnNote, pwField)
}

func (s *Server) handlePublicPasteOpen(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Password string `json:"password"`
	}
	_ = decodeBody(w, r, &in, 4096)
	st, err := s.getPasteStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	meta, content, burned, err := st.Read(id, in.Password)
	if err == paste.ErrWrongPassword {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusNotFound, "便签不存在或已销毁")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"meta": meta, "content": content, "burned": burned})
}
