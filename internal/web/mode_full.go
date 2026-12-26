//go:build !panel_tasks && !panel_media && !panel_tools && !panel_vault && !panel_ops && !panel_studio

package web

func buildPanelMode() string { return "full" }
