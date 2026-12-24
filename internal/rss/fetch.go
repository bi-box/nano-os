package rss

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

const (
	// maxDocumentBytes is the hard cap on a single feed document (decompressed).
	maxDocumentBytes = 2 << 20
	// defaultFetchTimeout bounds one feed fetch.
	defaultFetchTimeout = 20 * time.Second
)

var errTooLarge = errors.New("订阅源响应超过 2 MiB 上限，已中止")

// limitReader fails (instead of silently truncating) once more than n bytes are read.
type limitReader struct {
	r io.Reader
	n int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, errTooLarge
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	m, err := l.r.Read(p)
	l.n -= int64(m)
	if err == io.EOF && l.n < 0 {
		return m, errTooLarge
	}
	return m, err
}

// Client fetches and parses feeds with strict size/time limits.
type Client struct {
	HTTP       *http.Client
	MaxBytes   int64
	MaxEntries int
	UserAgent  string
}

// NewClient returns a client tuned for the 64 MiB target: short timeouts, at
// most 4 idle connections, HTTP/2 enabled, redirects capped at 5 hops.
func NewClient() *Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       30 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &Client{
		HTTP: &http.Client{
			Transport: tr,
			Timeout:   25 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("重定向次数过多")
				}
				if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
					return errors.New("禁止重定向到非 HTTP(S) 地址")
				}
				return nil
			},
		},
		MaxBytes:   maxDocumentBytes,
		MaxEntries: defaultMaxEntries,
		UserAgent:  "NanoEngine-RSS/1.0",
	}
}

// Outcome is the result of one conditional GET + parse.
type Outcome struct {
	NotModified  bool
	ETag         string
	LastModified string
	Feed         *ParsedFeed
	Bytes        int64
}

// Fetch performs a conditional GET (ETag / Last-Modified) and streaming parse.
func (c *Client) Fetch(ctx context.Context, f Feed) (Outcome, error) {
	if c == nil {
		c = NewClient()
	}
	if c.HTTP == nil {
		c.HTTP = NewClient().HTTP
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return Outcome{}, fmt.Errorf("构造请求失败: %w", err)
	}
	ua := c.UserAgent
	if ua == "" {
		ua = "NanoEngine-RSS/1.0"
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml;q=0.9, text/xml;q=0.9, */*;q=0.5")
	if f.ETag != "" {
		req.Header.Set("If-None-Match", f.ETag)
	}
	if f.LastModified != "" {
		req.Header.Set("If-Modified-Since", f.LastModified)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Outcome{}, fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return Outcome{NotModified: true, ETag: f.ETag, LastModified: f.LastModified}, nil
	}
	if resp.StatusCode != http.StatusOK {
		// Drain at most 512 bytes so the connection can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return Outcome{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	limit := c.MaxBytes
	if limit <= 0 {
		limit = maxDocumentBytes
	}
	lr := &limitReader{r: resp.Body, n: limit}
	// LimitReader-style hard cap: n+1 detection so exactly-limit docs pass.
	lr.n = limit + 1
	feed, err := parseLimit(lr, c.MaxEntries)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			return Outcome{}, errTooLarge
		}
		return Outcome{}, err
	}
	consumed := limit + 1 - lr.n
	if consumed > limit {
		return Outcome{}, errTooLarge
	}
	return Outcome{
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
		Feed:         feed,
		Bytes:        consumed,
	}, nil
}
