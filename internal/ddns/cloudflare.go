package ddns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type cfEnvelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result json.RawMessage `json:"result"`
}

type cfZone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type cfRecord struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
}

func (m *Manager) cfDo(ctx context.Context, token, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(m.cfBase, "/")+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return err
	}
	var env cfEnvelope
	_ = json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !env.Success {
		msg := ""
		for _, e := range env.Errors {
			if msg != "" {
				msg += "; "
			}
			msg += fmt.Sprintf("%d %s", e.Code, e.Message)
		}
		if msg == "" {
			msg = truncate(strings.TrimSpace(string(raw)), 180)
		}
		return fmt.Errorf("cloudflare HTTP %d: %s", resp.StatusCode, msg)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("cloudflare 响应解析失败: %w", err)
		}
	}
	return nil
}

// cfZoneID resolves the Cloudflare zone containing name. Explicit rec.Zone
// wins; otherwise parent suffixes are tried from longest to shortest.
func (m *Manager) cfZoneID(ctx context.Context, token string, rec *Record) (string, error) {
	key := rec.Name
	if rec.Zone != "" {
		key = rec.Zone
	}
	m.mu.Lock()
	zid := m.zoneCache[key]
	m.mu.Unlock()
	if zid != "" {
		return zid, nil
	}
	var candidates []string
	if rec.Zone != "" {
		candidates = []string{rec.Zone}
	} else {
		labels := strings.Split(rec.Name, ".")
		for i := 0; i < len(labels)-1; i++ {
			c := strings.Join(labels[i:], ".")
			if strings.Contains(c, "*") {
				continue
			}
			candidates = append(candidates, c)
		}
	}
	for _, c := range candidates {
		var zones []cfZone
		p := "/zones?name=" + url.QueryEscape(c) + "&per_page=1"
		if err := m.cfDo(ctx, token, http.MethodGet, p, nil, &zones); err != nil {
			return "", err
		}
		if len(zones) > 0 && zones[0].ID != "" {
			m.mu.Lock()
			m.zoneCache[key] = zones[0].ID
			m.zoneCache[rec.Name] = zones[0].ID
			m.mu.Unlock()
			return zones[0].ID, nil
		}
	}
	return "", fmt.Errorf("Cloudflare 账号下找不到 %s 所属的 Zone（请检查域名或填写根域名）", rec.Name)
}

func (m *Manager) syncCloudflare(ctx context.Context, cfg *Config, rec *Record, ip string) (bool, string, error) {
	if cfg.Token == "" {
		return false, "", errors.New("缺少 Cloudflare API Token")
	}
	zid, err := m.cfZoneID(ctx, cfg.Token, rec)
	if err != nil {
		return false, "", err
	}
	var existing []cfRecord
	p := fmt.Sprintf("/zones/%s/dns_records?type=%s&name=%s&per_page=1", url.PathEscape(zid), url.QueryEscape(rec.Type), url.QueryEscape(rec.Name))
	if err := m.cfDo(ctx, cfg.Token, http.MethodGet, p, nil, &existing); err != nil {
		return false, "", err
	}
	if len(existing) > 0 {
		cur := existing[0]
		if strings.EqualFold(cur.Content, ip) {
			return false, "记录已是最新 " + ip, nil
		}
		ttl := rec.TTL
		if ttl == 0 {
			ttl = cur.TTL
		}
		if ttl == 0 {
			ttl = 1 // automatic
		}
		body := map[string]any{
			"type":    rec.Type,
			"name":    rec.Name,
			"content": ip,
			"ttl":     ttl,
			"proxied": cur.Proxied, // preserve operator's existing proxy setting
		}
		path := fmt.Sprintf("/zones/%s/dns_records/%s", url.PathEscape(zid), url.PathEscape(cur.ID))
		if err := m.cfDo(ctx, cfg.Token, http.MethodPut, path, body, nil); err != nil {
			return false, "", err
		}
		return true, fmt.Sprintf("已更新 %s %s: %s → %s", rec.Type, rec.Name, cur.Content, ip), nil
	}
	ttl := rec.TTL
	if ttl == 0 {
		ttl = 1
	}
	body := map[string]any{
		"type":    rec.Type,
		"name":    rec.Name,
		"content": ip,
		"ttl":     ttl,
		"proxied": rec.Proxied,
	}
	path := fmt.Sprintf("/zones/%s/dns_records", url.PathEscape(zid))
	if err := m.cfDo(ctx, cfg.Token, http.MethodPost, path, body, nil); err != nil {
		return false, "", err
	}
	return true, fmt.Sprintf("已新增 %s %s → %s", rec.Type, rec.Name, ip), nil
}
