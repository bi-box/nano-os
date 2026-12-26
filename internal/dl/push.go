package dl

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
	"strings"
	"time"

	"nano/internal/core"
	"nano/internal/s3"
)

// WebDAVConfig stores a user's optional WebDAV push destination in data/webdav.json (0600).
type WebDAVConfig struct {
	Endpoint string `json:"endpoint"` // e.g. https://dav.example.com/videos
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

func WebDAVConfigPath(dataDir string) string {
	return filepath.Join(dataDir, "webdav.json")
}

func LoadWebDAVConfig(dataDir string) (*WebDAVConfig, error) {
	b, err := os.ReadFile(WebDAVConfigPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c WebDAVConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	c.Endpoint = strings.TrimRight(strings.TrimSpace(c.Endpoint), "/")
	return &c, nil
}

func SaveWebDAVConfig(dataDir string, c *WebDAVConfig) error {
	c.Endpoint = strings.TrimRight(strings.TrimSpace(c.Endpoint), "/")
	if !strings.HasPrefix(c.Endpoint, "http://") && !strings.HasPrefix(c.Endpoint, "https://") {
		return errors.New("WebDAV endpoint 必须以 http:// 或 https:// 开头")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp := WebDAVConfigPath(dataDir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, WebDAVConfigPath(dataDir))
}

func (c *WebDAVConfig) Masked() WebDAVConfig {
	cp := *c
	if cp.Password != "" {
		cp.Password = "****"
	}
	return cp
}

// PushResult summarizes a zero-disk streaming push to WebDAV or S3.
type PushResult struct {
	Target   string `json:"target"`
	Filename string `json:"filename"`
	Bytes    int64  `json:"bytes"`
	Elapsed  string `json:"elapsed"`
}

// PushWebDAV streams a parsed media option (including live fMP4 mux or HLS) straight to a
// WebDAV endpoint via HTTP PUT + io.Pipe, consuming zero local disk space.
func (s *Service) PushWebDAV(ctx context.Context, input, optID string, cfg WebDAVConfig, filename string, logf func(string, ...any)) (*PushResult, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	cfg.Endpoint = strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if !strings.HasPrefix(cfg.Endpoint, "http://") && !strings.HasPrefix(cfg.Endpoint, "https://") {
		return nil, errors.New("invalid WebDAV endpoint")
	}
	sp, err := s.OpenStream(ctx, input, optID, "")
	if err != nil {
		return nil, err
	}
	defer sp.Close()

	if filename == "" {
		filename = sp.Filename
	}
	filename = core.SanitizeFilename(filename, 160)
	destURL := cfg.Endpoint + "/" + url.PathEscape(filename)

	pr, pw := io.Pipe()
	streamErr := make(chan error, 1)
	var streamedBytes int64
	start := time.Now()

	go func() {
		n, err := sp.Stream(ctx, pw)
		streamedBytes = n
		_ = pw.CloseWithError(err)
		streamErr <- err
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, destURL, pr)
	if err != nil {
		_ = pr.Close()
		return nil, err
	}
	if sp.ContentType != "" {
		req.Header.Set("Content-Type", sp.ContentType)
	}
	if sp.ContentLength > 0 && !sp.IsMux {
		req.ContentLength = sp.ContentLength
	}
	if cfg.Username != "" || cfg.Password != "" {
		req.SetBasicAuth(cfg.Username, cfg.Password)
	}

	client, err := s.client(false)
	if err != nil {
		_ = pr.Close()
		return nil, err
	}
	logf("WebDAV 零盘直传开始: %s -> %s\n", filename, cfg.Endpoint)
	resp, err := client.Do(req)
	if err != nil {
		_ = pr.Close()
		<-streamErr
		return nil, fmt.Errorf("WebDAV PUT failed: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	serr := <-streamErr
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("WebDAV PUT HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if serr != nil {
		return nil, fmt.Errorf("upstream stream error: %w", serr)
	}
	elapsed := time.Since(start).Round(10 * time.Millisecond)
	logf("WebDAV 零盘直传完成: %s (%s, %s)\n", filename, core.FormatBytes(uint64(streamedBytes)), elapsed)
	return &PushResult{Target: destURL, Filename: filename, Bytes: streamedBytes, Elapsed: elapsed.String()}, nil
}

// PushS3 streams a parsed media option (including fMP4 mux or HLS) directly into S3/R2/B2
// using s3.UploadStream (5 MiB reusable buffer, zero local disk usage).
func (s *Service) PushS3(ctx context.Context, input, optID string, tgt s3.Target, filename string, partSize int, logf func(string, ...any)) (*PushResult, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if err := tgt.Validate(); err != nil {
		return nil, err
	}
	sp, err := s.OpenStream(ctx, input, optID, "")
	if err != nil {
		return nil, err
	}
	defer sp.Close()

	if filename == "" {
		filename = sp.Filename
	}
	filename = core.SanitizeFilename(filename, 160)
	key := strings.Trim(tgt.Prefix, "/") + "/media/" + filename
	key = strings.TrimPrefix(key, "/")

	pr, pw := io.Pipe()
	streamErr := make(chan error, 1)
	go func() {
		_, err := sp.Stream(ctx, pw)
		_ = pw.CloseWithError(err)
		streamErr <- err
	}()

	client, err := s.client(false)
	if err != nil {
		_ = pr.Close()
		return nil, err
	}
	start := time.Now()
	logf("S3 零盘流式搬运开始: %s -> %s/%s/%s\n", filename, tgt.Endpoint, tgt.Bucket, key)
	uploaded, uerr := s3.UploadStream(ctx, s3.StreamOptions{
		Endpoint:    tgt.Endpoint,
		Bucket:      tgt.Bucket,
		Key:         key,
		ContentType: sp.ContentType,
		Creds: s3.Credentials{
			AccessKey: tgt.AccessKey,
			SecretKey: tgt.SecretKey,
			Region:    tgt.Region,
		},
		PartSize: partSize,
		Client:   client,
		OnProgress: func(b int64) {
			logf("S3 已推送 %s\n", core.FormatBytes(uint64(b)))
		},
	}, pr)
	_ = pr.Close()
	serr := <-streamErr
	if uerr != nil {
		return nil, uerr
	}
	if serr != nil {
		return nil, serr
	}
	elapsed := time.Since(start).Round(10 * time.Millisecond)
	logf("S3 零盘流式搬运完成: %s (%s, %s)\n", key, core.FormatBytes(uint64(uploaded)), elapsed)
	return &PushResult{
		Target:   fmt.Sprintf("%s/%s/%s", tgt.Endpoint, tgt.Bucket, key),
		Filename: filename,
		Bytes:    uploaded,
		Elapsed:  elapsed.String(),
	}, nil
}
