package tgbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeBackend struct {
	mu        sync.Mutex
	triggers  []string
	stops     []string
	saves     [][2]string
	parseIn   []string
	statusOut string
}

func (f *fakeBackend) StatusText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statusOut
}
func (f *fakeBackend) TasksText() string { return "tasks-ok" }
func (f *fakeBackend) RunsText() string  { return "runs-ok" }
func (f *fakeBackend) TriggerTask(ctx context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggers = append(f.triggers, id)
	return "run-" + id, nil
}
func (f *fakeBackend) StopRun(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, id)
	return nil
}
func (f *fakeBackend) SaveVideo(ctx context.Context, u, o string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves = append(f.saves, [2]string{u, o})
	return "run-dl", nil
}
func (f *fakeBackend) ParseVideo(ctx context.Context, u string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.parseIn = append(f.parseIn, u)
	return "title-1\nmux:137", nil
}

type tgMock struct {
	mu        sync.Mutex
	sent      []string // chatID + "|" + text
	sentChat  []string
	reqOffset []string
	batches   [][]map[string]any // queued getUpdates responses (each is a list of update objects)
	lastBatch []map[string]any
}

func newTGMock(t *testing.T, batches [][]map[string]any, last []map[string]any) (*httptest.Server, *tgMock) {
	t.Helper()
	m := &tgMock{batches: batches, lastBatch: last}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		method := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		m.mu.Lock()
		defer m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "getUpdates":
			off := r.Form.Get("offset")
			m.reqOffset = append(m.reqOffset, off)
			var res []map[string]any
			if len(m.batches) > 0 {
				res = m.batches[0]
				m.batches = m.batches[1:]
			} else {
				res = m.lastBatch
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": res})
		case "sendMessage":
			m.sent = append(m.sent, r.Form.Get("text"))
			m.sentChat = append(m.sentChat, r.Form.Get("chat_id"))
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 1}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, m
}

func msgUpdate(id, chatID int64, text string) map[string]any {
	return map[string]any{
		"update_id": id,
		"message": map[string]any{
			"text": text,
			"chat": map[string]any{"id": chatID},
		},
	}
}

func TestWhitelistAndOwnerCommands(t *testing.T) {
	srv, m := newTGMock(t, nil, nil)
	fb := &fakeBackend{statusOut: "MEM-OK-12MB"}
	b := New(t.TempDir(), fb)
	b.SetBaseURLForTest(srv.URL)
	ctx := context.Background()

	// Stranger's commands: silently ignored, NO reply (must not reveal bot is alive).
	for _, cmd := range []string{"/status", "/run demo", "/save https://evil", "/stop r1"} {
		b.handleUpdate(ctx, "tok", "42", uFromMap(t, msgUpdate(1, 999, cmd)))
	}
	m.mu.Lock()
	if len(m.sent) != 0 {
		t.Fatalf("stranger received replies: %v", m.sent)
	}
	m.mu.Unlock()
	if len(fb.triggers) != 0 || len(fb.saves) != 0 || len(fb.stops) != 0 {
		t.Fatalf("stranger triggered actions: %+v", fb)
	}

	// Stranger /id is allowed solely to discover their own chat_id for onboarding.
	b.handleUpdate(ctx, "tok", "42", uFromMap(t, msgUpdate(3, 999, "/id")))
	m.mu.Lock()
	if len(m.sent) != 1 || !strings.Contains(m.sent[0], "999") {
		t.Fatalf("/id should echo sender chat_id, got: %v", m.sent)
	}
	if m.sentChat[0] != "999" {
		t.Fatalf("/id reply sent to wrong chat: %v", m.sentChat)
	}
	m.mu.Unlock()

	// Owner commands work.
	cases := []string{"/status@mybot", "/run demo", "/stop r1", "/save https://b23.tv/x mux:137"}
	for _, c := range cases {
		b.handleUpdate(ctx, "tok", "42", uFromMap(t, msgUpdate(2, 42, c)))
	}
	m.mu.Lock()
	if len(m.sent) == 0 {
		t.Fatal("owner received no replies")
	}
	last := m.sent[len(m.sent)-1]
	m.mu.Unlock()
	if len(fb.triggers) != 1 || fb.triggers[0] != "demo" {
		t.Fatalf("trigger not executed: %v", fb.triggers)
	}
	if len(fb.saves) != 1 || fb.saves[0][1] != "mux:137" {
		t.Fatalf("save optID mismatch: %+v", fb.saves)
	}
	_ = last
}

func uFromMap(t *testing.T, m map[string]any) tgUpdate {
	t.Helper()
	b, _ := json.Marshal(m)
	var u tgUpdate
	if err := json.Unmarshal(b, &u); err != nil {
		t.Fatal(err)
	}
	return u
}

// Restart must skip pending backlog (offset=-1), never replay old commands, and
// advance offset on subsequent getUpdates so commands run exactly once.
func TestRunSkipsBacklogAndAdvancesOffset(t *testing.T) {
	batches := [][]map[string]any{
		{msgUpdate(100, 42, "/run stale-should-not-run")}, // backlog returned for offset=-1
		{msgUpdate(101, 42, "/status")},                  // live command
	}
	srv, m := newTGMock(t, batches, nil)
	fb := &fakeBackend{statusOut: "MEM-LIVE"}
	b := New(t.TempDir(), fb)
	b.SetBaseURLForTest(srv.URL)
	if err := SaveConfig(b.dataDir, &Config{Enabled: true, Token: "123:abc-def", ChatID: "42"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go b.Run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		gotStatus := len(m.sent) > 0
		m.mu.Unlock()
		if gotStatus {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(fb.triggers) != 0 {
		t.Fatalf("stale backlog command was executed on startup: %v", fb.triggers)
	}
	if len(m.sent) == 0 || m.sent[0] != "MEM-LIVE" {
		t.Fatalf("owner /status not answered: %v", m.sent)
	}
	if len(m.reqOffset) < 2 || m.reqOffset[0] != "-1" {
		t.Fatalf("first getUpdates should use offset=-1, got %v", m.reqOffset)
	}
	found := false
	for _, o := range m.reqOffset[1:] {
		if o == "102" {
			found = true
		}
	}
	if !found {
		t.Fatalf("offset never advanced to 102: %v", m.reqOffset)
	}
}

func TestConfigMaskedAndValidation(t *testing.T) {
	dir := t.TempDir()
	if err := SaveConfig(dir, &Config{Enabled: true, Token: "123456:secret-token-xyz"}); err == nil {
		t.Fatal("enabled config without chat_id must be rejected")
	}
	c := &Config{Enabled: true, Token: "123456:secret-token-xyz", ChatID: "42"}
	if err := SaveConfig(dir, c); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig(dir)
	if err != nil || got.ChatID != "42" {
		t.Fatalf("LoadConfig: %+v err=%v", got, err)
	}
	m := got.Masked()
	if strings.Contains(m.Token, "secret-token") || strings.Contains(m.Token, "123456:secret") {
		t.Fatalf("token not masked: %q", m.Token)
	}
}
