package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Send delivers a text notification to a webhook URL or tgbot:// token scheme.
// Supported forms:
//   - tgbot://<bot_token>/<chat_id>
//   - https://... (DingTalk / WeCom robot text format, plus generic JSON fields title/text)
func Send(ctx context.Context, target, title, body string) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil
	}
	msg := strings.TrimSpace(title + "\n" + body)
	if len(msg) > 3800 {
		msg = msg[:3800] + "\n...(truncated)"
	}

	client := &http.Client{Timeout: 12 * time.Second}
	if strings.HasPrefix(target, "tgbot://") {
		rest := strings.TrimPrefix(target, "tgbot://")
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return fmt.Errorf("invalid tgbot:// URL (expected tgbot://<token>/<chat_id>)")
		}
		form := url.Values{}
		form.Set("chat_id", parts[1])
		form.Set("text", msg)
		endpoint := "https://api.telegram.org/bot" + parts[0] + "/sendMessage"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if resp.StatusCode >= 300 {
			return fmt.Errorf("telegram HTTP %d: %s", resp.StatusCode, string(b))
		}
		return nil
	}

	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		return fmt.Errorf("unsupported notify target scheme")
	}
	payload, _ := json.Marshal(map[string]any{
		"msgtype": "text",
		"text":    map[string]string{"content": msg},
		"title":   title,
		"content": msg,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.CopyN(io.Discard, resp.Body, 4096)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook HTTP %d", resp.StatusCode)
	}
	return nil
}
