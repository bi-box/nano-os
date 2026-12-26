//go:build panel_tasks || panel_tools || panel_vault || panel_ops || panel_studio

package web

import (
	"context"
	"errors"
	"net/http"
)

func (s *Server) registerMediaRoutes(*http.ServeMux) {}

func (s *Server) parseVideoText(context.Context, string) (string, error) {
	return "", errors.New("当前面板模式未内置视频解析引擎，请切换到全功能或媒体面板")
}
