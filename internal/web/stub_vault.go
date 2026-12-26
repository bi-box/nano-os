//go:build panel_tasks || panel_media || panel_ops || panel_studio

package web

import "net/http"

func (s *Server) registerVaultSuiteRoutes(*http.ServeMux) {}
