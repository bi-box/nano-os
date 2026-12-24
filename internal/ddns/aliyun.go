package ddns

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

type aliRecord struct {
	DomainName string `json:"DomainName"`
	RecordID   string `json:"RecordId"`
	RR         string `json:"RR"`
	Type       string `json:"Type"`
	Value      string `json:"Value"`
	TTL        int    `json:"TTL"`
	Line       string `json:"Line"`
	Locked     bool   `json:"Locked"`
}

type aliEnvelope struct {
	RequestID     string `json:"RequestId"`
	Code          string `json:"Code"`
	Message       string `json:"Message"`
	TotalCount    int    `json:"TotalCount"`
	RecordID      string `json:"RecordId"`
	DomainRecords struct {
		Record []aliRecord `json:"Record"`
	} `json:"DomainRecords"`
}

// percentEncode implements Aliyun's POP RFC3986 encoding: unreserved
// characters A-Z a-z 0-9 - _ . ~ stay as-is, everything else is %XX.
func percentEncode(s string) string {
	e := url.QueryEscape(s)
	e = strings.ReplaceAll(e, "+", "%20")
	e = strings.ReplaceAll(e, "*", "%2A")
	e = strings.ReplaceAll(e, "%7E", "~")
	return e
}

// aliyunSign computes the RPC signature:
//
//	StringToSign = METHOD & percentEncode("/") & percentEncode(CanonicalQuery)
//	Signature    = Base64(HMAC-SHA1(AccessKeySecret + "&", StringToSign))
func aliyunSign(params map[string]string, secret, method string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(percentEncode(k))
		b.WriteByte('=')
		b.WriteString(percentEncode(params[k]))
	}
	sts := method + "&" + percentEncode("/") + "&" + percentEncode(b.String())
	mac := hmac.New(sha1.New, []byte(secret+"&"))
	mac.Write([]byte(sts))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (m *Manager) aliCall(ctx context.Context, cfg *Config, action string, extra map[string]string) (*aliEnvelope, error) {
	if cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		return nil, errors.New("缺少阿里云 AccessKey 凭证")
	}
	var nb [12]byte
	if _, err := rand.Read(nb[:]); err != nil {
		return nil, err
	}
	params := map[string]string{
		"Action":           action,
		"Format":           "JSON",
		"Version":          "2015-01-09",
		"AccessKeyId":      cfg.AccessKeyID,
		"SignatureMethod":  "HMAC-SHA1",
		"SignatureVersion": "1.0",
		"SignatureNonce":   hex.EncodeToString(nb[:]),
		"Timestamp":        m.now().UTC().Format("2006-01-02T15:04:05Z"),
	}
	for k, v := range extra {
		params[k] = v
	}
	sig := aliyunSign(params, cfg.AccessKeySecret, http.MethodGet)
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var q strings.Builder
	for i, k := range keys {
		if i > 0 {
			q.WriteByte('&')
		}
		q.WriteString(percentEncode(k))
		q.WriteByte('=')
		q.WriteString(percentEncode(params[k]))
	}
	q.WriteString("&Signature=")
	q.WriteString(percentEncode(sig))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(m.aliBase, "/")+"/?"+q.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	var env aliEnvelope
	_ = json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || env.Code != "" {
		msg := strings.TrimSpace(env.Code + " " + env.Message)
		if msg == "" {
			msg = truncate(strings.TrimSpace(string(raw)), 180)
		}
		return nil, fmt.Errorf("aliyun HTTP %d: %s", resp.StatusCode, msg)
	}
	return &env, nil
}

func aliyunRR(name, zone string) (string, error) {
	if zone == "" {
		return "", errors.New("未找到现有记录且未填写根域名(zone)，无法自动新增")
	}
	if name == zone {
		return "@", nil
	}
	if !strings.HasSuffix(name, "."+zone) {
		return "", fmt.Errorf("记录 %s 不属于根域名 %s", name, zone)
	}
	rr := strings.TrimSuffix(name, "."+zone)
	if rr == "" {
		return "@", nil
	}
	return rr, nil
}

func (m *Manager) syncAliyun(ctx context.Context, cfg *Config, rec *Record, ip string) (bool, string, error) {
	desc, err := m.aliCall(ctx, cfg, "DescribeSubDomainRecords", map[string]string{
		"SubDomain":  rec.Name,
		"Type":       rec.Type,
		"PageNumber": "1",
		"PageSize":   "20",
	})
	if err != nil {
		return false, "", err
	}
	recs := desc.DomainRecords.Record
	for _, r := range recs {
		if strings.EqualFold(r.Value, ip) {
			return false, "记录已是最新 " + ip, nil
		}
	}
	if len(recs) > 0 {
		cur := recs[0]
		rr := cur.RR
		if rr == "" {
			zone := rec.Zone
			if zone == "" {
				zone = cur.DomainName
			}
			rr, err = aliyunRR(rec.Name, zone)
			if err != nil {
				return false, "", err
			}
		}
		ttl := rec.TTL
		if ttl <= 0 {
			ttl = cur.TTL
		}
		if ttl <= 0 {
			ttl = 600
		}
		extra := map[string]string{
			"RecordId": cur.RecordID,
			"RR":       rr,
			"Type":     rec.Type,
			"Value":    ip,
			"TTL":      fmt.Sprintf("%d", ttl),
		}
		if cur.Line != "" {
			extra["Line"] = cur.Line
		}
		if _, err := m.aliCall(ctx, cfg, "UpdateDomainRecord", extra); err != nil {
			return false, "", err
		}
		return true, fmt.Sprintf("已更新 %s %s: %s → %s", rec.Type, rec.Name, cur.Value, ip), nil
	}
	rr, err := aliyunRR(rec.Name, rec.Zone)
	if err != nil {
		return false, "", err
	}
	ttl := rec.TTL
	if ttl <= 0 {
		ttl = 600
	}
	if _, err := m.aliCall(ctx, cfg, "AddDomainRecord", map[string]string{
		"DomainName": rec.Zone,
		"RR":         rr,
		"Type":       rec.Type,
		"Value":      ip,
		"TTL":        fmt.Sprintf("%d", ttl),
	}); err != nil {
		return false, "", err
	}
	return true, fmt.Sprintf("已新增 %s %s → %s", rec.Type, rec.Name, ip), nil
}
