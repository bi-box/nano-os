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
		_, _ = io.WriteString(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>便签不存在</title><body style="font-family:-apple-system,BlinkMacSystemFont,'PingFang SC',sans-serif;background:#09090b;color:#f4f4f6;display:grid;place-items:center;min-height:100dvh;margin:0;padding:24px;text-align:center"><div><h2 style="font-weight:650;letter-spacing:-.02em">该加密便签已销毁或已过期</h2></div></body>`)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	burnNote := ""
	if meta.BurnAfterRead {
		burnNote = `<p style="color:#f43f5e;font-size:13.5px;margin:0 0 14px">此便签已开启「阅后即焚」，查看后服务器将永久删除密文。</p>`
	}
	pwField := ""
	if meta.HasPassword {
		pwField = `<input id="pw" type="password" placeholder="输入访问密码" style="width:100%;min-height:46px;padding:10px 14px;border-radius:12px;border:1px solid var(--bd2);background:var(--bg2);color:var(--tx);font-size:15px;margin-bottom:12px;outline:none;box-sizing:border-box">`
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover"><title>%s · NanoOS 加密便签</title><style>:root{--bg:#09090b;--bg2:#18181d;--card:#111114;--bd:rgba(255,255,255,.08);--bd2:rgba(255,255,255,.16);--tx:#f4f4f6;--inv:#f4f4f6;--invt:#09090b}@media(prefers-color-scheme:light){:root{--bg:#f4f5f7;--bg2:#f1f2f5;--card:#ffffff;--bd:rgba(9,9,11,.08);--bd2:rgba(9,9,11,.18);--tx:#09090b;--inv:#09090b;--invt:#ffffff}}*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--tx);font:14px/1.6 -apple-system,BlinkMacSystemFont,"SF Pro Text","PingFang SC",sans-serif;padding:32px 16px;-webkit-font-smoothing:antialiased}.box{max-width:680px;margin:0 auto;background:var(--card);border:1px solid var(--bd);border-radius:20px;padding:26px 24px}h2{margin:0 0 12px;font-size:20px;letter-spacing:-.02em}button{background:var(--inv);color:var(--invt);border:0;border-radius:12px;min-height:44px;padding:10px 20px;font-size:14.5px;font-weight:600;cursor:pointer;width:100%%}pre{background:var(--bg2);border:1px solid var(--bd);border-radius:14px;padding:16px;white-space:pre-wrap;word-break:break-word;font:13.5px/1.65 ui-monospace,Menlo,Consolas,monospace;display:none;margin:0}</style></head><body><div class="box"><h2>%s</h2>%s<div id="gate">%s<button onclick="openPaste()">解密并查看内容</button><div id="err" style="color:#f43f5e;font-size:13px;margin-top:10px"></div></div><pre id="out"></pre></div><script>async function openPaste(){const pw=document.getElementById('pw');const r=await fetch(location.pathname,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({password:pw?pw.value:''})});const d=await r.json().catch(()=>({}));if(!r.ok){document.getElementById('err').textContent=d.error||'读取失败';return;}document.getElementById('gate').style.display='none';const o=document.getElementById('out');o.style.display='block';o.textContent=d.content+(d.burned?'\n\n--- [该便签已永久销毁] ---':'');}</script></body></html>`,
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
