// Package tgbot implements a zero-dependency Telegram Bot control interface for
// NanoEngine using HTTP long polling (no public callback URL or IPv6 required).
// Security model: ONLY messages from the configured chat_id are ever acted upon;
// all other senders are silently ignored (and their updates consumed so the queue
// never blocks). On startup the bot skips any pending backlog (offset=-1) so a
// daemon restart can never replay a stale /run or /save command.
package tgbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Enabled bool   `json:"enabled"`
	Token   string `json:"token"`
	ChatID  string `json:"chat_id"` // single owner chat_id whitelist (required)
}

func ConfigPath(dataDir string) string { return filepath.Join(dataDir, "tgbot.json") }

func LoadConfig(dataDir string) (*Config, error) {
	b, err := os.ReadFile(ConfigPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	c.Token = strings.TrimSpace(c.Token)
	c.ChatID = strings.TrimSpace(c.ChatID)
	return &c, nil
}

func SaveConfig(dataDir string, c *Config) error {
	c.Token = strings.TrimSpace(c.Token)
	c.ChatID = strings.TrimSpace(c.ChatID)
	if c.Enabled {
		if c.Token == "" || c.ChatID == "" {
			return errors.New("启用 Telegram Bot 前必须填写 Bot Token 和 Chat ID")
		}
		if strings.ContainsAny(c.Token, " \t\r\n/") || strings.ContainsAny(c.ChatID, " \t\r\n") {
			return errors.New("Token 或 Chat ID 格式无效")
		}
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp := ConfigPath(dataDir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, ConfigPath(dataDir))
}

// Masked returns a copy with the bot token masked for API responses.
func (c *Config) Masked() Config {
	m := *c
	if m.Token != "" {
		if len(m.Token) <= 8 {
			m.Token = "****"
		} else {
			m.Token = m.Token[:4] + "****" + m.Token[len(m.Token)-4:]
		}
	}
	return m
}

// Backend is the action interface the bot invokes on behalf of the owner.
// Implemented by the web server adapter over sched/store/dl services.
type Backend interface {
	StatusText() string
	TasksText() string
	RunsText() string
	TriggerTask(ctx context.Context, idOrName string) (string, error)
	StopRun(ctx context.Context, runID string) error
	SaveVideo(ctx context.Context, rawURL, optID string) (string, error)
	ParseVideo(ctx context.Context, rawURL string) (string, error)
}

// BaseURL is the Telegram API base URL; override in tests with an httptest server.
var BaseURL = "https://api.telegram.org"

type Bot struct {
	dataDir string
	backend Backend
	client  *http.Client
	// apiBase can be overridden by tests via httptest; defaults to BaseURL.
	apiBase string
}

func New(dataDir string, backend Backend) *Bot {
	return &Bot{
		dataDir: dataDir,
		backend: backend,
		// DisableKeepAlives prevents a long-polling connection pool from holding
		// idle buffers for hours on a 64 MiB host.
		client: &http.Client{
			Timeout: 40 * time.Second,
			Transport: &http.Transport{
				DisableKeepAlives:     true,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 35 * time.Second,
			},
		},
	}
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
}

type tgUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		From *struct {
			ID int64 `json:"id"`
		} `json:"from"`
		Chat *struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	} `json:"message"`
}

func (b *Bot) baseURL() string {
	if b.apiBase != "" {
		return b.apiBase
	}
	return BaseURL
}

// SetBaseURLForTest overrides the Telegram API endpoint in unit tests.
func (b *Bot) SetBaseURLForTest(u string) { b.apiBase = strings.TrimRight(u, "/") }

func (b *Bot) call(ctx context.Context, token, method string, form url.Values, out any) error {
	if form == nil {
		form = url.Values{}
	}
	endpoint := fmt.Sprintf("%s/bot%s/%s", b.baseURL(), token, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	var ar apiResponse
	if err := json.Unmarshal(body, &ar); err != nil {
		return fmt.Errorf("telegram %s bad response HTTP %d", method, resp.StatusCode)
	}
	if !ar.OK {
		return fmt.Errorf("telegram %s: %s", method, ar.Description)
	}
	if out != nil && len(ar.Result) > 0 {
		return json.Unmarshal(ar.Result, out)
	}
	return nil
}

func (b *Bot) sendMessage(ctx context.Context, token, chatID, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	runes := []rune(text)
	if len(runes) > 3500 {
		text = string(runes[:3500]) + "\n...(截断)"
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_ = b.call(cctx, token, "sendMessage", url.Values{"chat_id": {chatID}, "text": {text}}, nil)
}

// Run loops until ctx is cancelled, hot-reloading config from dataDir every few
// seconds when disabled or unconfigured, so changes take effect without restart.
func (b *Bot) Run(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		cfg, err := LoadConfig(b.dataDir)
		if err != nil || cfg == nil || !cfg.Enabled || cfg.Token == "" || cfg.ChatID == "" {
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
				continue
			}
		}
		token := cfg.Token
		ownerChatID := cfg.ChatID

		// Skip pending backlog so daemon restarts never replay stale commands.
		var initBatch []tgUpdate
		initCtx, initCancel := context.WithTimeout(ctx, 20*time.Second)
		err = b.call(initCtx, token, "getUpdates", url.Values{
			"offset": {"-1"}, "limit": {"100"}, "timeout": {"0"},
			"allowed_updates": {`["message"]`},
		}, &initBatch)
		initCancel()
		var offset int64 = 0
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		for _, u := range initBatch {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
		}

		// Inner poll loop until context cancelled or config changes.
		backoff := 3 * time.Second
		lastReload := time.Now()
		for {
			if ctx.Err() != nil {
				return
			}
			if time.Since(lastReload) > 15*time.Second {
				cur, _ := LoadConfig(b.dataDir)
				if cur == nil || !cur.Enabled || cur.Token != token || cur.ChatID != ownerChatID {
					break // restart outer loop with fresh config
				}
				lastReload = time.Now()
			}
			var updates []tgUpdate
			pctx, pcancel := context.WithTimeout(ctx, 35*time.Second)
			err := b.call(pctx, token, "getUpdates", url.Values{
				"offset": {strconv.FormatInt(offset, 10)}, "limit": {"20"}, "timeout": {"25"},
				"allowed_updates": {`["message"]`},
			}, &updates)
			pcancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
			backoff = 3 * time.Second
			for _, u := range updates {
				if u.UpdateID >= offset {
					offset = u.UpdateID + 1
				}
				b.handleUpdate(ctx, token, ownerChatID, u)
			}
		}
	}
}

// handleUpdate processes a single update with strict owner chat_id enforcement.
func (b *Bot) handleUpdate(ctx context.Context, token, ownerChatID string, u tgUpdate) {
	if u.Message == nil || u.Message.Chat == nil {
		return
	}
	// Whitelist: exact chat_id match only. The sole exception is the generic /id
	// command, which merely echoes back the sender's own chat_id (no panel info)
	// so a first-time user can discover what to fill into the Chat ID field.
	chatID := strconv.FormatInt(u.Message.Chat.ID, 10)
	text := strings.TrimSpace(u.Message.Text)
	if text == "" {
		return
	}
	firstFields := strings.Fields(text)
	firstCmd := firstFields[0]
	if at := strings.IndexByte(firstCmd, '@'); at > 0 && strings.HasPrefix(firstCmd, "/") {
		firstCmd = firstCmd[:at]
	}
	if firstCmd == "/id" {
		b.sendMessage(ctx, token, chatID, "你的 Chat ID："+chatID)
		return
	}
	if chatID != ownerChatID {
		return
	}
	// Strip @botname suffix from commands like /status@mybot.
	parts := strings.Fields(text)
	cmd := parts[0]
	if at := strings.IndexByte(cmd, '@'); at > 0 && strings.HasPrefix(cmd, "/") {
		cmd = cmd[:at]
	}
	args := strings.TrimSpace(strings.TrimPrefix(text, parts[0]))

	switch cmd {
	case "/start", "/help":
		b.sendMessage(ctx, token, chatID, helpText())
	case "/status":
		b.sendMessage(ctx, token, chatID, b.backend.StatusText())
	case "/tasks":
		b.sendMessage(ctx, token, chatID, b.backend.TasksText())
	case "/runs":
		b.sendMessage(ctx, token, chatID, b.backend.RunsText())
	case "/run":
		if args == "" {
			b.sendMessage(ctx, token, chatID, "用法：/run <任务名称或ID>")
			return
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		runID, err := b.backend.TriggerTask(cctx, args)
		cancel()
		if err != nil {
			b.sendMessage(ctx, token, chatID, "触发失败："+err.Error())
		} else {
			b.sendMessage(ctx, token, chatID, fmt.Sprintf("已触发任务 %s\n运行 ID：%s\n用 /runs 查看进度", args, runID))
		}
	case "/stop":
		if args == "" {
			b.sendMessage(ctx, token, chatID, "用法：/stop <运行ID>")
			return
		}
		cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		err := b.backend.StopRun(cctx, args)
		cancel()
		if err != nil {
			b.sendMessage(ctx, token, chatID, "停止失败："+err.Error())
		} else {
			b.sendMessage(ctx, token, chatID, "已发送停止指令："+args)
		}
	case "/dl":
		if args == "" {
			b.sendMessage(ctx, token, chatID, "用法：/dl <B站/YouTube/直链 URL>\n解析清晰度后可执行 /save <URL> <选项ID> 后台下载")
			return
		}
		b.sendMessage(ctx, token, chatID, "正在解析，请稍候...")
		cctx, cancel := context.WithTimeout(ctx, 35*time.Second)
		out, err := b.backend.ParseVideo(cctx, args)
		cancel()
		if err != nil {
			b.sendMessage(ctx, token, chatID, "解析失败："+err.Error())
		} else {
			b.sendMessage(ctx, token, chatID, out)
		}
	case "/save":
		fields := strings.Fields(args)
		if len(fields) == 0 {
			b.sendMessage(ctx, token, chatID, "用法：/save <URL> [选项ID，默认自动合并最佳清晰度]\n先用 /dl <URL> 查看可选选项 ID")
			return
		}
		optID := ""
		if len(fields) > 1 {
			optID = fields[1]
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		runID, err := b.backend.SaveVideo(cctx, fields[0], optID)
		cancel()
		if err != nil {
			b.sendMessage(ctx, token, chatID, "下载触发失败："+err.Error())
		} else {
			b.sendMessage(ctx, token, chatID, fmt.Sprintf("已开始后台落盘下载：\n%s\n选项：%s\n运行 ID：%s\n用 /runs 查看进度", fields[0], nonEmpty(optID, "默认合并"), runID))
		}
	default:
		b.sendMessage(ctx, token, chatID, "未知指令 "+cmd+"\n\n"+helpText())
	}
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func helpText() string {
	return "NanoEngine 遥控端（仅限你的 Chat ID 可用）\n\n" +
		"/status — 整机内存/磁盘/任务状态\n" +
		"/tasks — 列出定时任务\n" +
		"/runs — 最近运行记录与状态\n" +
		"/run <任务名或ID> — 立即运行一个任务\n" +
		"/stop <运行ID> — 停止正在运行的任务\n" +
		"/dl <视频URL> — 解析 B站/YouTube/直链清晰度\n" +
		"/save <URL> [选项ID] — 后台落盘下载到小鸡"
}
