package ddns

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAliyunSignVector(t *testing.T) {
	// Independent vector generated with Python hmac/hashlib following the
	// Aliyun POP RPC signature spec (secret "testsecret").
	params := map[string]string{
		"AccessKeyId":      "testid",
		"Action":           "DescribeDomainRecords",
		"DomainName":       "example.com",
		"Format":           "JSON",
		"SignatureMethod":  "HMAC-SHA1",
		"SignatureNonce":   "abc123",
		"SignatureVersion": "1.0",
		"Timestamp":        "2015-08-06T09:46:51Z",
		"Version":          "2015-01-09",
		"PageSize":         "20",
	}
	got := aliyunSign(params, "testsecret", http.MethodGet)
	want := "gwHkr6AqpSFCMNF7TD29fqn8BZU="
	if got != want {
		t.Fatalf("aliyunSign = %q, want %q", got, want)
	}
}

func TestPercentEncodeRFC3986(t *testing.T) {
	cases := map[string]string{
		"a b":                  "a%20b",
		"a+b":                  "a%2Bb",
		"a*b":                  "a%2Ab",
		"a~b":                  "a~b",
		"a-b_c.d":              "a-b_c.d",
		"2015-08-06T09:46:51Z": "2015-08-06T09%3A46%3A51Z",
	}
	for in, want := range cases {
		if got := percentEncode(in); got != want {
			t.Errorf("percentEncode(%q)=%q want %q", in, got, want)
		}
	}
}

func TestUsablePublicIP(t *testing.T) {
	good4 := []string{"1.2.3.4", "104.28.194.6"}
	for _, s := range good4 {
		if !usablePublicIP(parseIP(t, s), "A") {
			t.Errorf("%s should be usable A", s)
		}
		if usablePublicIP(parseIP(t, s), "AAAA") {
			t.Errorf("%s should not be usable AAAA", s)
		}
	}
	bad := []string{"127.0.0.1", "10.0.0.1", "192.168.1.1", "172.16.0.1", "169.254.1.1", "0.0.0.0", "224.0.0.1", "100.64.0.1"}
	for _, s := range bad {
		if usablePublicIP(parseIP(t, s), "A") {
			t.Errorf("%s should be rejected for A", s)
		}
	}
	good6 := []string{"2602:fdb7:0:aa3::2c", "2400:cb00::1"}
	for _, s := range good6 {
		if !usablePublicIP(parseIP(t, s), "AAAA") {
			t.Errorf("%s should be usable AAAA", s)
		}
		if usablePublicIP(parseIP(t, s), "A") {
			t.Errorf("%s should not be usable A", s)
		}
	}
	bad6 := []string{"::1", "fe80::1", "fd91:cafe:cafe:10::28", "fc00::1", "::", "ff02::1", "::ffff:1.2.3.4"}
	for _, s := range bad6 {
		if usablePublicIP(parseIP(t, s), "AAAA") {
			t.Errorf("%s should be rejected for AAAA", s)
		}
	}
}

func TestFetchEchoIPValidation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v6":
			fmt.Fprint(w, " 2602:fdb7:0:aa3::2c\n")
		case "/v4":
			fmt.Fprint(w, "203.0.113.9")
		case "/ula":
			fmt.Fprint(w, "fd00::1")
		case "/garbage":
			fmt.Fprint(w, "<html>oops</html>")
		case "/500":
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	if ip, err := resolvePublicIP(ctx, "AAAA", srv.URL+"/v6"); err != nil || ip != "2602:fdb7:0:aa3::2c" {
		t.Fatalf("v6 echo = %q, %v", ip, err)
	}
	if ip, err := resolvePublicIP(ctx, "A", srv.URL+"/v4"); err != nil || ip != "203.0.113.9" {
		t.Fatalf("v4 echo = %q, %v", ip, err)
	}
	if _, err := resolvePublicIP(ctx, "AAAA", srv.URL+"/ula"); err == nil {
		t.Fatal("ULA address must be rejected")
	}
	if _, err := resolvePublicIP(ctx, "AAAA", srv.URL+"/garbage"); err == nil {
		t.Fatal("garbage must be rejected")
	}
	if _, err := resolvePublicIP(ctx, "A", srv.URL+"/500"); err == nil {
		t.Fatal("HTTP 500 must be rejected")
	}
}

func parseIP(t *testing.T, s string) net.IP {
	t.Helper()
	ip := net.ParseIP(s)
	if ip == nil {
		t.Fatalf("bad ip %q", s)
	}
	return ip
}

// --- fake Cloudflare --------------------------------------------------------

type fakeCF struct {
	mu       sync.Mutex
	token    string
	zones    map[string]string // name -> id
	records  []cfRecord
	zoneOf   map[string]string // record ID -> zone ID
	reqs     []string          // "METHOD path"
	failNext bool
}

func (f *fakeCF) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		http.Error(w, `{"success":false,"errors":[{"code":10000,"message":"auth"}]}`, 403)
		return
	}
	if f.failNext {
		f.failNext = false
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]any{{"code": 81057, "message": "record already exists"}}})
		return
	}
	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && p == "/zones":
		name := r.URL.Query().Get("name")
		var out []cfZone
		if id, ok := f.zones[name]; ok {
			out = append(out, cfZone{ID: id, Name: name})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": out})
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/zones/") && strings.HasSuffix(p, "/dns_records"):
		zid := strings.Split(p, "/")[2]
		q := r.URL.Query()
		var out []cfRecord
		for _, rec := range f.records {
			if f.zoneOf[rec.ID] == zid && rec.Type == q.Get("type") && rec.Name == q.Get("name") {
				out = append(out, rec)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": out})
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/zones/") && strings.HasSuffix(p, "/dns_records"):
		zid := strings.Split(p, "/")[2]
		var body struct {
			Type    string `json:"type"`
			Name    string `json:"name"`
			Content string `json:"content"`
			TTL     int    `json:"ttl"`
			Proxied bool   `json:"proxied"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rec := cfRecord{ID: fmt.Sprintf("rec%d", len(f.records)+1), Name: body.Name, Type: body.Type, Content: body.Content, TTL: body.TTL, Proxied: body.Proxied}
		if f.zoneOf == nil {
			f.zoneOf = map[string]string{}
		}
		f.zoneOf[rec.ID] = zid
		f.records = append(f.records, rec)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": rec})
	case r.Method == http.MethodPut && strings.Contains(p, "/dns_records/"):
		parts := strings.Split(p, "/")
		rid := parts[len(parts)-1]
		var body struct {
			Type    string `json:"type"`
			Name    string `json:"name"`
			Content string `json:"content"`
			TTL     int    `json:"ttl"`
			Proxied bool   `json:"proxied"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for i := range f.records {
			if f.records[i].ID == rid {
				f.records[i].Content = body.Content
				f.records[i].TTL = body.TTL
				f.records[i].Proxied = body.Proxied
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": map[string]any{"id": rid}})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeCF) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.reqs {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func TestCloudflareLifecycle(t *testing.T) {
	cf := &fakeCF{token: "cf-secret-token", zones: map[string]string{"example.com": "zone1"}}
	srv := httptest.NewServer(cf)
	defer srv.Close()

	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	m.cfBase = srv.URL
	curIP := "2602:fdb7:0:aa3::2c"
	m.resolveIP = func(ctx context.Context, typ, ipURL string) (string, error) {
		if typ != "AAAA" {
			return "", fmt.Errorf("unexpected type %s", typ)
		}
		return curIP, nil
	}

	v, err := m.Update(Config{
		Provider: "cloudflare",
		Token:    "cf-secret-token",
		Records:  []Record{{Name: "nas.example.com", Type: "AAAA", Enabled: true}},
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if v.Token != "****" {
		t.Fatalf("token not masked: %q", v.Token)
	}
	if v.Records[0].ID == "" {
		t.Fatal("record ID not assigned")
	}
	// File must be 0600 and never expose plaintext in View.
	fi, err := os.Stat(StatePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("ddns.json perm = %o, want 0600", perm)
		}
	}
	raw, _ := os.ReadFile(StatePath(dir))
	if !strings.Contains(string(raw), "cf-secret-token") {
		t.Fatal("token should be persisted for daemon use")
	}

	// First run: creates record.
	res, err := m.RunOnce(context.Background(), true)
	if err != nil || len(res) != 1 || !res[0].Changed {
		t.Fatalf("first run: res=%+v err=%v", res, err)
	}
	if cf.count("POST /zones/zone1/dns_records") != 1 {
		t.Fatalf("expected 1 POST, reqs=%v", cf.reqs)
	}
	if len(cf.records) != 1 || cf.records[0].Content != curIP || cf.records[0].TTL != 1 || cf.records[0].Proxied {
		t.Fatalf("created record unexpected: %+v", cf.records)
	}

	// Second run with same IP: no write API, no state file rewrite.
	cf.mu.Lock()
	cf.records[0].Proxied = true // operator flipped proxy on
	cf.mu.Unlock()
	before, _ := os.ReadFile(StatePath(dir))
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(StatePath(dir), old, old)
	fiBefore, _ := os.Stat(StatePath(dir))
	cf.reqs = nil
	res, err = m.RunOnce(context.Background(), true)
	if err != nil || len(res) != 1 || res[0].Changed {
		t.Fatalf("second run: res=%+v err=%v", res, err)
	}
	if cf.count("PUT ") != 0 || cf.count("POST ") != 0 {
		t.Fatalf("no-op run must not write to Cloudflare: %v", cf.reqs)
	}
	fiAfter, _ := os.Stat(StatePath(dir))
	if !fiAfter.ModTime().Equal(fiBefore.ModTime()) {
		t.Fatalf("no-op run rewrote ddns.json (mtime %v -> %v)", fiBefore.ModTime(), fiAfter.ModTime())
	}
	_ = before

	// IP changes: PUT preserves proxied=true from existing record.
	curIP = "2602:fdb7:0:aa3::99"
	cf.reqs = nil
	res, err = m.RunOnce(context.Background(), true)
	if err != nil || len(res) != 1 || !res[0].Changed {
		t.Fatalf("third run: res=%+v err=%v", res, err)
	}
	if cf.count("PUT /zones/zone1/dns_records/rec1") != 1 {
		t.Fatalf("expected PUT, reqs=%v", cf.reqs)
	}
	if cf.records[0].Content != "2602:fdb7:0:aa3::99" || !cf.records[0].Proxied {
		t.Fatalf("updated record unexpected: %+v", cf.records[0])
	}
	if v := m.View(); v.Records[0].LastIP != curIP || v.Records[0].Status != "ok" {
		t.Fatalf("view state not updated: %+v", v.Records[0])
	}

	// API error surfaces and persists error state.
	cf.mu.Lock()
	cf.failNext = true
	cf.mu.Unlock()
	curIP = "2602:fdb7:0:aa3::100"
	res, err = m.RunOnce(context.Background(), true)
	if err == nil || res[0].Error == "" {
		t.Fatalf("expected error, res=%+v err=%v", res, err)
	}
	if !strings.Contains(res[0].Error, "81057") {
		t.Fatalf("error detail missing: %q", res[0].Error)
	}
	if v := m.View(); v.Records[0].Status != "error" || !strings.Contains(v.Records[0].LastError, "record already exists") {
		t.Fatalf("error state not recorded: %+v", v.Records[0])
	}
	// Recovery on next run.
	res, err = m.RunOnce(context.Background(), true)
	if err != nil || !res[0].Changed {
		t.Fatalf("recovery run: res=%+v err=%v", res, err)
	}
	if v := m.View(); v.Records[0].Status != "ok" || v.Records[0].LastError != "" {
		t.Fatalf("recovery not recorded: %+v", v.Records[0])
	}

	// Reload from disk: runtime state and credentials survive.
	m2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	v2 := m2.View()
	if v2.Token != "****" || v2.Records[0].LastIP != "2602:fdb7:0:aa3::100" || v2.Records[0].Status != "ok" {
		t.Fatalf("reload view unexpected: %+v", v2)
	}

	// Masked/empty secret keeps previous token on update.
	v3, err := m2.Update(Config{Provider: "cloudflare", Token: "****", Records: []Record{{ID: v2.Records[0].ID, Name: "nas.example.com", Type: "AAAA", Enabled: true}}})
	if err != nil {
		t.Fatalf("masked update: %v", err)
	}
	m2.mu.Lock()
	tok := m2.cfg.Token
	m2.mu.Unlock()
	if tok != "cf-secret-token" {
		t.Fatalf("masked update lost token: %q", tok)
	}
	if v3.Records[0].LastIP != "2602:fdb7:0:aa3::100" {
		t.Fatalf("update lost runtime state: %+v", v3.Records[0])
	}
}

// --- fake Aliyun ------------------------------------------------------------

type fakeAli struct {
	mu      sync.Mutex
	ak, sk  string
	records []aliRecord
	actions []string
	lastErr string
	blockCh chan struct{}
}

func (f *fakeAli) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	block := f.blockCh
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	q := r.URL.Query()
	params := map[string]string{}
	for k := range q {
		if k == "Signature" {
			continue
		}
		params[k] = q.Get(k)
	}
	// Verify signature using the documented algorithm (same as vector test).
	want := aliyunSign(params, f.sk, http.MethodGet)
	if q.Get("Signature") != want || q.Get("AccessKeyId") != f.ak {
		f.mu.Lock()
		f.lastErr = "bad signature"
		f.mu.Unlock()
		w.WriteHeader(400)
		_ = json.NewEncoder(w).Encode(map[string]any{"Code": "SignatureDoesNotMatch", "Message": "bad signature"})
		return
	}
	action := q.Get("Action")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actions = append(f.actions, action)
	switch action {
	case "DescribeSubDomainRecords":
		var out []aliRecord
		for _, rec := range f.records {
			if rec.RR+"."+rec.DomainName == q.Get("SubDomain") && rec.Type == q.Get("Type") {
				out = append(out, rec)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"RequestId": "r1", "TotalCount": len(out), "DomainRecords": map[string]any{"Record": out}})
	case "UpdateDomainRecord":
		for i := range f.records {
			if f.records[i].RecordID == q.Get("RecordId") {
				f.records[i].Value = q.Get("Value")
				f.records[i].RR = q.Get("RR")
				if ttl := q.Get("TTL"); ttl != "" {
					fmt.Sscanf(ttl, "%d", &f.records[i].TTL)
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"RequestId": "r2", "RecordId": q.Get("RecordId")})
	case "AddDomainRecord":
		rec := aliRecord{DomainName: q.Get("DomainName"), RecordID: "ali-new", RR: q.Get("RR"), Type: q.Get("Type"), Value: q.Get("Value"), Line: "default"}
		fmt.Sscanf(q.Get("TTL"), "%d", &rec.TTL)
		f.records = append(f.records, rec)
		_ = json.NewEncoder(w).Encode(map[string]any{"RequestId": "r3", "RecordId": "ali-new"})
	default:
		w.WriteHeader(400)
		_ = json.NewEncoder(w).Encode(map[string]any{"Code": "InvalidAction", "Message": "unknown"})
	}
}

func TestAliyunLifecycle(t *testing.T) {
	fa := &fakeAli{ak: "AKID", sk: "SECRET", records: []aliRecord{{DomainName: "example.com", RecordID: "old1", RR: "nas", Type: "AAAA", Value: "2602::1", TTL: 600, Line: "telecom"}}}
	srv := httptest.NewServer(fa)
	defer srv.Close()

	dir := t.TempDir()
	m, _ := Open(dir)
	m.aliBase = srv.URL
	curIP := "2602::1"
	m.resolveIP = func(ctx context.Context, typ, ipURL string) (string, error) { return curIP, nil }
	_, err := m.Update(Config{Provider: "aliyun", AccessKeyID: "AKID", AccessKeySecret: "SECRET", Records: []Record{{Name: "nas.example.com", Type: "AAAA", Enabled: true, Zone: "example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Same value: describe only, no update.
	res, err := m.RunOnce(context.Background(), true)
	if err != nil || res[0].Changed {
		t.Fatalf("noop: %+v %v", res, err)
	}
	if len(fa.actions) != 1 || fa.actions[0] != "DescribeSubDomainRecords" {
		t.Fatalf("unexpected actions: %v", fa.actions)
	}
	// Changed IP: UpdateDomainRecord preserving RR and Line.
	curIP = "2602::2"
	fa.actions = nil
	res, err = m.RunOnce(context.Background(), true)
	if err != nil || !res[0].Changed {
		t.Fatalf("update: %+v %v", res, err)
	}
	if len(fa.actions) != 2 || fa.actions[1] != "UpdateDomainRecord" {
		t.Fatalf("unexpected actions: %v", fa.actions)
	}
	if fa.records[0].Value != "2602::2" || fa.records[0].Line != "telecom" || fa.records[0].RR != "nas" {
		t.Fatalf("record not updated properly: %+v", fa.records[0])
	}
	// Missing record: AddDomainRecord with RR derived from name/zone.
	fa.records = nil
	curIP = "2602::3"
	fa.actions = nil
	res, err = m.RunOnce(context.Background(), true)
	if err != nil || !res[0].Changed {
		t.Fatalf("add: %+v %v", res, err)
	}
	if len(fa.records) != 1 || fa.records[0].RR != "nas" || fa.records[0].DomainName != "example.com" || fa.records[0].Value != "2602::3" {
		t.Fatalf("added record unexpected: %+v", fa.records)
	}
	// Wrong secret -> signature error surfaced.
	fa.sk = "DIFFERENT"
	curIP = "2602::4"
	_, err = m.RunOnce(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "SignatureDoesNotMatch") {
		t.Fatalf("expected signature error, got %v", err)
	}
}

func TestAliyunAddWithoutZoneFails(t *testing.T) {
	fa := &fakeAli{ak: "AKID", sk: "SECRET"}
	srv := httptest.NewServer(fa)
	defer srv.Close()
	m, _ := Open(t.TempDir())
	m.aliBase = srv.URL
	m.resolveIP = func(ctx context.Context, typ, ipURL string) (string, error) { return "2602::1", nil }
	_, err := m.Update(Config{Provider: "aliyun", AccessKeyID: "AKID", AccessKeySecret: "SECRET", Records: []Record{{Name: "nas.example.com", Type: "AAAA", Enabled: true}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.RunOnce(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "根域名") {
		t.Fatalf("expected zone error, got %v", err)
	}
}

func TestConfigValidationAndNormalization(t *testing.T) {
	m, _ := Open(t.TempDir())
	bad := []Config{
		{Provider: "route53"},
		{Provider: "cloudflare", Token: "t", Records: []Record{{Name: "bad name", Type: "AAAA"}}},
		{Provider: "cloudflare", Token: "t", Records: []Record{{Name: "a.example.com", Type: "CNAME"}}},
		{Provider: "cloudflare", Token: "t", Records: []Record{{Name: "a.example.com", Type: "AAAA"}, {Name: "a.example.com", Type: "AAAA"}}},
		{Provider: "cloudflare", Token: "t", Records: []Record{{Name: "a.example.com", Type: "AAAA", Zone: "other.com"}}},
		{Provider: "cloudflare", Records: []Record{{Name: "a.example.com", Type: "AAAA"}}},
		{Provider: "aliyun", AccessKeyID: "x", Records: []Record{{Name: "a.example.com", Type: "AAAA"}}},
		{Provider: "cloudflare", Token: "t", IPURL: "ftp://x"},
	}
	for i, c := range bad {
		if _, err := m.Update(c); err == nil {
			t.Errorf("case %d should fail: %+v", i, c)
		}
	}
	v, err := m.Update(Config{Provider: "cloudflare", Token: "tok", Records: []Record{{Name: "A.Example.COM.", Type: "aaaa", Enabled: true, IntervalSec: 5, TTL: 30}}})
	if err != nil {
		t.Fatal(err)
	}
	r := v.Records[0]
	if r.Name != "a.example.com" || r.Type != "AAAA" || r.IntervalSec != minInterval || r.TTL != 60 {
		t.Fatalf("normalization wrong: %+v", r)
	}
	if !validDNSName("*.example.com") || validDNSName("-bad.example.com") || validDNSName("localhost") {
		t.Fatal("validDNSName mismatch")
	}
}

func TestRunOnceRejectsConcurrentCycle(t *testing.T) {
	block := make(chan struct{})
	cf := &fakeCF{token: "tok", zones: map[string]string{"example.com": "z1"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
		cf.ServeHTTP(w, r)
	}))
	defer srv.Close()
	m, _ := Open(t.TempDir())
	m.cfBase = srv.URL
	m.resolveIP = func(ctx context.Context, typ, ipURL string) (string, error) { return "2602::1", nil }
	if _, err := m.Update(Config{Provider: "cloudflare", Token: "tok", Records: []Record{{Name: "a.example.com", Type: "AAAA", Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := m.RunOnce(context.Background(), true)
		done <- err
	}()
	// Wait until the first cycle is in flight.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if m.View().Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first cycle did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := m.RunOnce(context.Background(), true); err == nil || !strings.Contains(err.Error(), "正在执行") {
		t.Fatalf("expected concurrent rejection, got %v", err)
	}
	close(block)
	if err := <-done; err != nil {
		t.Fatalf("first cycle failed: %v", err)
	}
}

func TestSchedulerRunsDueRecords(t *testing.T) {
	cf := &fakeCF{token: "tok", zones: map[string]string{"example.com": "z1"}}
	srv := httptest.NewServer(cf)
	defer srv.Close()
	m, _ := Open(t.TempDir())
	m.cfBase = srv.URL
	var calls int32
	m.resolveIP = func(ctx context.Context, typ, ipURL string) (string, error) {
		atomic.AddInt32(&calls, 1)
		return "2602::1", nil
	}
	if _, err := m.Update(Config{Provider: "cloudflare", Token: "tok", Records: []Record{{Name: "a.example.com", Type: "AAAA", Enabled: true, IntervalSec: minInterval}}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	deadline := time.Now().Add(8 * time.Second)
	for {
		cf.mu.Lock()
		nRecs := len(cf.records)
		cf.mu.Unlock()
		if nRecs >= 1 && atomic.LoadInt32(&calls) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("scheduler did not create record in time (calls=%d records=%d)", atomic.LoadInt32(&calls), nRecs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not stop on cancel")
	}
	cf.mu.Lock()
	gotRecs := append([]cfRecord(nil), cf.records...)
	cf.mu.Unlock()
	if len(gotRecs) != 1 {
		t.Fatalf("scheduler did not create record: %+v", gotRecs)
	}
}

func TestProviderSwitchAndClearCredentials(t *testing.T) {
	m, _ := Open(t.TempDir())
	if _, err := m.Update(Config{Provider: "cloudflare", Token: "cf-tok", Records: []Record{{Name: "a.example.com", Type: "AAAA", Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	// Switching to aliyun drops the Cloudflare token and requires Aliyun keys.
	if _, err := m.Update(Config{Provider: "aliyun", AccessKeyID: "AK", AccessKeySecret: "SK", Records: []Record{{Name: "a.example.com", Type: "AAAA", Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	if m.cfg.Token != "" {
		t.Fatalf("cloudflare token survived provider switch: %q", m.cfg.Token)
	}
	m.mu.Unlock()
	v, err := m.Update(Config{Provider: "cloudflare", Token: "cf-tok2", Records: []Record{{Name: "a.example.com", Type: "AAAA", Enabled: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if v.AccessKeyID != "" || v.AccessKeySecret != "" {
		t.Fatalf("aliyun creds survived provider switch: %+v", v)
	}
	// Clearing provider (with no records) wipes all stored secrets.
	v, err = m.Update(Config{Provider: "", Records: nil})
	if err != nil {
		t.Fatal(err)
	}
	if v.Token != "" || v.AccessKeySecret != "" || v.Provider != "" {
		t.Fatalf("secrets not cleared: %+v", v)
	}
}

func TestUpdateIPURLValidation(t *testing.T) {
	m, _ := Open(t.TempDir())
	_, err := m.Update(Config{Provider: "cloudflare", Token: "t", IPURL: "https://api6.ipify.org"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Update(Config{Provider: "cloudflare", Token: "t", IPURL: "javascript:alert(1)"}); err == nil {
		t.Fatal("non-http IPURL must be rejected")
	}
}

// Benchmark helpers.

func BenchmarkViewMasked(b *testing.B) {
	cfg := Config{Provider: "cloudflare", Token: "tok", Records: make([]Record, 20)}
	for i := range cfg.Records {
		cfg.Records[i] = Record{ID: fmt.Sprintf("id%d", i), Name: fmt.Sprintf("r%d.example.com", i), Type: "AAAA", Enabled: true, LastIP: "2602::1"}
	}
	m := NewManager(b.TempDir())
	m.cfg = cfg
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = m.View()
	}
}

func BenchmarkSaveConfig20Records(b *testing.B) {
	dir := b.TempDir()
	m := NewManager(dir)
	m.cfg = Config{Provider: "cloudflare", Token: "tok", Records: make([]Record, 20)}
	for i := range m.cfg.Records {
		m.cfg.Records[i] = Record{ID: fmt.Sprintf("id%d", i), Name: fmt.Sprintf("r%d.example.com", i), Type: "AAAA", Enabled: true}
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := m.saveLocked(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRunOnceCloudflareNoop(b *testing.B) {
	cf := &fakeCF{token: "tok", zones: map[string]string{"example.com": "z1"}}
	cf.records = []cfRecord{{ID: "rec1", Name: "nas.example.com", Type: "AAAA", Content: "2602::1", TTL: 1}}
	cf.zoneOf = map[string]string{"rec1": "z1"}
	srv := httptest.NewServer(cf)
	defer srv.Close()
	m, _ := Open(b.TempDir())
	m.cfBase = srv.URL
	m.resolveIP = func(ctx context.Context, typ, ipURL string) (string, error) { return "2602::1", nil }
	_, _ = m.Update(Config{Provider: "cloudflare", Token: "tok", Records: []Record{{Name: "nas.example.com", Type: "AAAA", Enabled: true}}})
	// Warm zone cache.
	_, _ = m.RunOnce(context.Background(), true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := m.RunOnce(context.Background(), true); err != nil {
			b.Fatal(err)
		}
	}
}
