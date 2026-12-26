//go:build panel_tasks || panel_media || panel_vault || panel_studio

package web

import "net/http"

func (s *Server) registerOpsSuiteRoutes(*http.ServeMux) {}
