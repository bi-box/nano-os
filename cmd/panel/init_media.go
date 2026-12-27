//go:build panel_media

package main

import (
	"context"

	"nano/internal/dl"
	"nano/internal/store"
	"nano/internal/web"
)

func panelName() string { return "media" }

func initPanel(s *web.Server, st *store.Store, ctx context.Context) {
	s.SetDL(dl.NewService(func() dl.Config {
		var cfg store.Settings
		st.View(func(d *store.Data) { cfg = d.Settings })
		return dl.Config{
			BilibiliCookie:  cfg.BilibiliCookie,
			YouTubeCookie:   cfg.YouTubeCookie,
			YouTubePoToken:  cfg.YouTubePoToken,
			InstagramCookie: cfg.InstagramCookie,
			TwitterCookie:   cfg.TwitterCookie,
			DouyinCookie:    cfg.DouyinCookie,
			ProxyURL:        cfg.DownloadProxy,
		}
	}))
}

func stopPanel() {}
