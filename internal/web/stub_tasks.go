//go:build panel_media || panel_tools || panel_vault || panel_ops || panel_studio

package web

import "net/http"

func (s *Server) registerTasksRoutes(*http.ServeMux) {}
