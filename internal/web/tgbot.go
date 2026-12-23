package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"nano/internal/core"
	"nano/internal/store"
	"nano/internal/tgbot"
)

// botBackend adapts sched/store/dl services to the tgbot.Backend interface.
type botBackend struct {
	s *Server
}

func (b *botBackend) StatusText() string {
	var memB, memMax uint64
	if v, err := os.ReadFile("/sys/fs/cgroup/memory.current"); err == nil {
		fmt.Sscanf(strings.TrimSpace(string(v)), "%d", &memB)
	}
	if v, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil && string(v) != "max\n" {
		fmt.Sscanf(strings.TrimSpace(string(v)), "%d", &memMax)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	freeDisk, _ := core.DiskFree(b.s.store.Dir())
	var tasks, runningRuns int
	var activeNames []string
	b.s.store.View(func(d *store.Data) {
		tasks = len(d.Tasks)
		for _, r := range d.Runs {
			if r.Status == "running" {
				runningRuns++
				if len(activeNames) < 5 {
					activeNames = append(activeNames, r.TaskName)
				}
			}
		}
	})
	text := fmt.Sprintf("NanoEngine 运行状态\n- 面板在线：已运行 %d 分钟\n- cgroup 内存：%s / %s\n- 磁盘剩余：%s\n- 正在运行的进程任务：%d / 已配置任务 %d\n- 队列等待：%d，活跃句柄：%d",
		core.UptimeSec()/60, core.FormatBytes(memB), core.FormatBytes(memMax), core.FormatBytes(freeDisk),
		runningRuns, tasks, b.s.sched.QueueLen(), b.s.sched.ActiveHandlesCount())
	if len(activeNames) > 0 {
		text += "\n正在执行：" + strings.Join(activeNames, ", ")
	}
	return text
}

func (b *botBackend) TasksText() string {
	var lines []string
	b.s.store.View(func(d *store.Data) {
		list := make([]*store.Task, 0, len(d.Tasks))
		for _, t := range d.Tasks {
			list = append(list, t)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt < list[j].CreatedAt })
		limit := len(list)
		if limit > 20 {
			limit = 20
		}
		for i := 0; i < limit; i++ {
			t := list[i]
			c := t.Cron
			if c == "" {
				c = "手动"
			}
			lines = append(lines, fmt.Sprintf("• %s [%s] (%s) 上次:%s", t.Name, t.ID, c, nonEmptyStr(t.LastStatus, "未运行")))
		}
	})
	if len(lines) == 0 {
		return "当前没有任何任务。"
	}
	return fmt.Sprintf("任务列表（最多前 20 个）：\n%s\n\n用 /run <名称或ID> 立即运行", strings.Join(lines, "\n"))
}

func (b *botBackend) RunsText() string {
	var list []store.Run
	b.s.store.View(func(d *store.Data) {
		for _, r := range d.Runs {
			cp := *r
			list = append(list, cp)
		}
	})
	sort.Slice(list, func(i, j int) bool { return list[i].StartedAt > list[j].StartedAt })
	if len(list) > 8 {
		list = list[:8]
	}
	if len(list) == 0 {
		return "暂无运行记录。"
	}
	var lines []string
	for _, r := range list {
		lines = append(lines, fmt.Sprintf("• [%s] %s | %s | 峰值 %s", r.ID, r.TaskName, r.Status, core.FormatBytes(r.PeakRSSKB*1024)))
	}
	return "最近运行：\n" + strings.Join(lines, "\n") + "\n\n用 /stop <运行ID> 停止"
}

func (b *botBackend) TriggerTask(ctx context.Context, idOrName string) (string, error) {
	return b.s.sched.Trigger(idOrName, "bot")
}

func (b *botBackend) StopRun(ctx context.Context, runID string) error {
	return b.s.sched.StopRun(runID)
}

func (b *botBackend) SaveVideo(ctx context.Context, rawURL, optID string) (string, error) {
	return b.s.sched.TriggerDownloadNow(rawURL, optID)
}

func (b *botBackend) ParseVideo(ctx context.Context, rawURL string) (string, error) {
	info, err := b.s.dl.Parse(ctx, rawURL)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "《%s》\n时长 %ds | %s\n", info.Title, info.DurationSec, info.Site)
	limit := len(info.Options)
	if limit > 12 {
		limit = 12
	}
	for i := 0; i < limit; i++ {
		o := info.Options[i]
		sz := ""
		if o.SizeBytes > 0 {
			sz = " " + core.FormatBytes(uint64(o.SizeBytes))
		}
		fmt.Fprintf(&sb, "• %s → %s%s\n", o.ID, o.Label, sz)
	}
	if info.Warning != "" {
		fmt.Fprintf(&sb, "注意：%s\n", info.Warning)
	}
	sb.WriteString("后台下载：/save " + rawURL + " <选项ID>")
	return sb.String(), nil
}

func nonEmptyStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// StartTGBot launches the Telegram long-polling bot bound to guardCtx.
func (s *Server) StartTGBot(ctx context.Context) {
	b := tgbot.New(s.store.Dir(), &botBackend{s: s})
	b.Run(ctx)
}

func (s *Server) handleGetTGBot(w http.ResponseWriter, r *http.Request) {
	cfg, err := tgbot.LoadConfig(s.store.Dir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取 Bot 配置失败: "+err.Error())
		return
	}
	if cfg == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false, "config": tgbot.Config{}})
		return
	}
	m := cfg.Masked()
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "config": m})
}

func (s *Server) handlePutTGBot(w http.ResponseWriter, r *http.Request) {
	var in tgbot.Config
	if err := decodeBody(w, r, &in, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无效: "+err.Error())
		return
	}
	if old, err := tgbot.LoadConfig(s.store.Dir()); err == nil && old != nil {
		if in.Token == "" || strings.Contains(in.Token, "****") {
			in.Token = old.Token
		}
	}
	if err := tgbot.SaveConfig(s.store.Dir(), &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	m := in.Masked()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": m})
}

// handleTestTGBot calls getMe to verify the bot token is valid and returns the bot username.
func (s *Server) handleTestTGBot(w http.ResponseWriter, r *http.Request) {
	cfg, err := tgbot.LoadConfig(s.store.Dir())
	if err != nil || cfg == nil || cfg.Token == "" {
		writeErr(w, http.StatusBadRequest, "请先保存 Bot Token")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	endpoint := "https://api.telegram.org/bot" + cfg.Token + "/getMe"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "Token 格式无效")
		return
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "无法连接 Telegram（检查网络/代理）: "+err.Error())
		return
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var body struct {
		OK     bool   `json:"ok"`
		Result struct {
			Username string `json:"username"`
		} `json:"result"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(b, &body); err != nil || !body.OK {
		writeErr(w, http.StatusBadGateway, "Telegram 返回错误："+body.Description)
		return
	}
	// Also try sending a ping message to the configured chat so the user confirms chat_id is right.
	sentMsg := ""
	if cfg.ChatID != "" {
		form := url.Values{"chat_id": {cfg.ChatID}, "text": {"✅ NanoEngine Bot 已连接成功！发送 /help 查看指令。"}}
		r2, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+cfg.Token+"/sendMessage", strings.NewReader(form.Encode()))
		r2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if r, err := (&http.Client{Timeout: 10 * time.Second}).Do(r2); err == nil {
			_ = r.Body.Close()
			if r.StatusCode == 200 {
				sentMsg = "，并已向 Chat ID 发送测试消息（请去 Telegram 查收）"
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": body.Result.Username, "message": "Token 有效，Bot 是 @" + body.Result.Username + sentMsg})
}
