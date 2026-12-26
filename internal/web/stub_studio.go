//go:build panel_tasks || panel_media || panel_vault || panel_ops

package web

import "net/http"

func (s *Server) registerStudioSuiteRoutes(*http.ServeMux) {}
