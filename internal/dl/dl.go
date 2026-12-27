package dl

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"nano/internal/core"
	"nano/internal/mp4"
)

const (
	browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	cacheTTL  = 15 * time.Minute
	maxCache  = 32
)

type Config struct {
	BilibiliCookie  string
	YouTubeCookie   string
	YouTubePoToken  string
	InstagramCookie string
	TwitterCookie   string
	DouyinCookie    string
	ProxyURL        string
	APIBase         string // testing override: route upstream APIs to local mock server when set
}

type Option struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Kind      string `json:"kind"` // mux, prog, vonly, aonly, http
	Ext       string `json:"ext"`
	Quality   int    `json:"quality,omitempty"`
	Codec     string `json:"codec,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Note      string `json:"note,omitempty"`
}

type MediaInfo struct {
	Site        string   `json:"site"`
	ID          string   `json:"id"`
	PageURL     string   `json:"page_url"`
	Title       string   `json:"title"`
	Uploader    string   `json:"uploader,omitempty"`
	DurationSec int64    `json:"duration_sec,omitempty"`
	Cover       string   `json:"cover,omitempty"`
	Warning     string   `json:"warning,omitempty"`
	Options     []Option `json:"options"`

	plans    map[string]optionPlan
	parsedAt time.Time
}

type optionPlan struct {
	videoURLs   []string
	audioURLs   []string
	directURLs  []string
	hlsURL      string
	headers     http.Header
	filename    string
	ext         string
	contentType string
	sizeHint    int64
	dialNetwork string // optional "tcp6" or "tcp4" pinned to match API-signed IP family
	allowH2     bool   // true for sites requiring HTTP/2 (e.g. Instagram/Meta)
}

type StreamPlan struct {
	Filename      string
	ContentType   string
	StatusCode    int
	ContentLength int64
	ContentRange  string
	AcceptRanges  string
	IsMux         bool

	body   io.Reader
	closer io.Closer
	muxFn  func(ctx context.Context, w io.Writer) (int64, error)
}

func (p *StreamPlan) Close() {
	if p.closer != nil {
		_ = p.closer.Close()
		p.closer = nil
	} else if c, ok := p.body.(io.Closer); ok {
		_ = c.Close()
	}
}

// Stream pumps data to w. Caller must send headers to the HTTP client before calling Stream.
func (p *StreamPlan) Stream(ctx context.Context, w io.Writer) (int64, error) {
	if p.IsMux {
		return p.muxFn(ctx, w)
	}
	defer p.Close()
	if p.body == nil {
		return 0, nil
	}
	buf := make([]byte, 32*1024)
	cw := &countingWriter{w: w}
	_, err := io.CopyBuffer(cw, p.body, buf)
	return cw.n, err
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type cacheEntry struct {
	info *MediaInfo
	keys []string
}

type Service struct {
	cfgFn func() Config

	mu        sync.Mutex
	cache     map[string]*cacheEntry
	cacheKeys []string // LRU order of keys

	biliJar http.CookieJar

	wbiMixin  string
	wbiExp    time.Time
	xGuestTok string
	xGuestExp time.Time
}

func NewService(cfgFn func() Config) *Service {
	jar, _ := cookiejar.New(nil)
	return &Service{
		cfgFn:   cfgFn,
		cache:   map[string]*cacheEntry{},
		biliJar: jar,
	}
}

func (s *Service) cfg() Config {
	if s.cfgFn == nil {
		return Config{}
	}
	return s.cfgFn()
}

func (s *Service) client(useBiliJar bool) (*http.Client, error) {
	return s.clientForNetwork(useBiliJar, "")
}

// clientForNetwork builds an HTTP/1.1 client optionally pinned to "tcp6" or "tcp4".
// Pinning ensures media requests use the exact IP family that signed the upstream URL
// (avoiding dual-stack WARP IPv4 bot checks and IP-mismatch 302/403 redirects).
func (s *Service) clientForNetwork(useBiliJar bool, dialNetwork string) (*http.Client, error) {
	return s.clientWithOpts(useBiliJar, dialNetwork, false)
}

// clientWithOpts builds an HTTP client with optional Bilibili jar, IP-family pinning, and HTTP/2 opt-in.
func (s *Service) clientWithOpts(useBiliJar bool, dialNetwork string, allowH2 bool) (*http.Client, error) {
	cfg := s.cfg()
	dialTimeout := 10 * time.Second
	if dialNetwork == "tcp6" {
		// Fail fast on IPv4-only / broken-IPv6 hosts so fallback to tcp4 is seamless.
		dialTimeout = 4 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	dialFn := dialer.DialContext
	if cfg.ProxyURL == "" && (dialNetwork == "tcp6" || dialNetwork == "tcp4") {
		netName := dialNetwork
		dialFn = func(ctx context.Context, _ string, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, netName, addr)
		}
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialFn,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       45 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		// Many video CDNs apply anti-bot rules to Go's HTTP/2 fingerprint while allowing HTTP/1.1,
		// whereas Meta/Instagram rate-limits HTTP/1.1 and requires HTTP/2 (allowH2=true).
		ForceAttemptHTTP2: allowH2,
	}
	if !allowH2 {
		tr.TLSNextProto = map[string]func(authority string, c *tls.Conn) http.RoundTripper{}
	}
	if cfg.ProxyURL != "" {
		u, err := url.Parse(cfg.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("invalid download proxy URL: %w", err)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	c := &http.Client{Transport: tr}
	if useBiliJar {
		c.Jar = s.biliJar
	}
	return c, nil
}

// ClearCache evicts all cached parse results (e.g. after updating cookies, PO token, or proxy).
func (s *Service) ClearCache() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cache = map[string]*cacheEntry{}
	s.cacheKeys = nil
	s.xGuestTok = ""
	s.xGuestExp = time.Time{}
}

// ExtractURL pulls the first http(s) URL out of pasted share text, or trims raw input.
func ExtractURL(input string) string {
	input = strings.TrimSpace(input)
	re := regexp.MustCompile(`https?://[^\s"'<>，。；、）)\]】]+`)
	if m := re.FindString(input); m != "" {
		return strings.TrimRight(m, ".,;，。；")
	}
	return strings.Trim(input, `"' `)
}

// cacheInvalidate drops cached format URLs so the next Parse/OpenStream fetches fresh signatures.
func (s *Service) cacheInvalidate(site, id, rawURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := cacheKeysFor(site, id, rawURL)
	if site == "youtube" && id != "" {
		keys = append(keys, "url:https://www.youtube.com/watch?v="+id)
	}
	for _, k := range keys {
		if e, ok := s.cache[k]; ok {
			s.evictLocked(e)
		}
	}
}

func cacheKeysFor(site, id, rawURL string) []string {
	keys := []string{"url:" + rawURL}
	if id != "" {
		keys = append(keys, site+":"+id)
	}
	return keys
}

func (s *Service) cachePut(info *MediaInfo, rawInputKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := cacheKeysFor(info.Site, info.ID, rawInputKey)
	keys = append(keys, "url:"+info.PageURL)
	entry := &cacheEntry{info: info, keys: keys}
	// Evict old entries with same key or overflow cap.
	for _, k := range keys {
		if old, ok := s.cache[k]; ok {
			s.evictLocked(old)
		}
	}
	s.cache[keys[0]] = entry
	for _, k := range keys[1:] {
		s.cache[k] = entry
	}
	s.cacheKeys = append(s.cacheKeys, keys[0])
	for len(s.cache) > maxCache*len(keys) && len(s.cacheKeys) > 1 {
		oldest := s.cacheKeys[0]
		s.cacheKeys = s.cacheKeys[1:]
		if e, ok := s.cache[oldest]; ok {
			s.evictLocked(e)
		}
	}
}

func (s *Service) evictLocked(e *cacheEntry) {
	for _, k := range e.keys {
		if s.cache[k] == e {
			delete(s.cache, k)
		}
	}
}

func (s *Service) cacheGet(site, id, rawURL string) *MediaInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range []string{"url:" + rawURL, site + ":" + id} {
		if e, ok := s.cache[k]; ok {
			if time.Since(e.info.parsedAt) < cacheTTL {
				return e.info
			}
			s.evictLocked(e)
		}
	}
	return nil
}

// Parse resolves a Bilibili, YouTube, or direct HTTP URL into a download plan with format options.
func (s *Service) Parse(ctx context.Context, input string) (*MediaInfo, error) {
	rawURL := ExtractURL(input)
	if rawURL == "" {
		return nil, errors.New("empty URL")
	}
	site, id := ClassifyURL(rawURL)

	// Serve from warm cache if fresh (avoids hammering API on repeated UI clicks).
	if site != "http" {
		if info := s.cacheGet(site, id, rawURL); info != nil {
			return info, nil
		}
	}

	var info *MediaInfo
	var err error
	switch site {
	case "bilibili":
		info, err = s.parseBilibili(ctx, rawURL)
	case "youtube":
		info, err = s.parseYouTube(ctx, rawURL)
	case "twitter":
		info, err = s.parseTwitter(ctx, rawURL)
	case "instagram":
		info, err = s.parseInstagram(ctx, rawURL)
	case "douyin":
		info, err = s.parseDouyin(ctx, rawURL)
	case "hls":
		info, err = s.parseHLS(ctx, rawURL)
	default:
		info, err = s.parseGenericHTTP(ctx, rawURL)
	}
	if err != nil {
		return nil, err
	}
	info.parsedAt = time.Now()
	if info.PageURL == "" {
		info.PageURL = rawURL
	}
	s.cachePut(info, rawURL)
	return info, nil
}

var (
	bvRe  = regexp.MustCompile(`BV[0-9A-Za-z]{10}`)
	avRe  = regexp.MustCompile(`(?i)\bav(\d{1,12})\b`)
	ytRe1 = regexp.MustCompile(`(?:[?&]v=|youtu\.be/|shorts/|live/|embed/)([A-Za-z0-9_-]{11})`)
	ytID  = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
)

// ClassifyURL returns (site, id); site is "bilibili", "youtube", "twitter", "instagram", "douyin", "hls", or "http".
func ClassifyURL(raw string) (site string, id string) {
	u := strings.ToLower(raw)
	if parsed, err := url.Parse(raw); err == nil && parsed.Hostname() != "" {
		host := parsed.Hostname()
		if isTwitterHost(host) {
			return "twitter", extractTweetID(raw)
		}
		if isInstagramHost(host) {
			return "instagram", extractIGShortcode(raw)
		}
		if isDouyinHost(host) {
			did, _ := extractDouyinID(raw)
			return "douyin", did
		}
	}
	if strings.Contains(u, "bilibili.com") || strings.Contains(u, "b23.tv") || strings.Contains(u, "bili2233.cn") {
		if bv := bvRe.FindString(raw); bv != "" {
			return "bilibili", bv
		}
		if m := avRe.FindStringSubmatch(raw); len(m) > 1 {
			return "bilibili", "av" + m[1]
		}
		return "bilibili", ""
	}
	if yt := ExtractYouTubeID(raw); yt != "" {
		return "youtube", yt
	}
	if bv := bvRe.FindString(raw); bv != "" && !strings.HasPrefix(u, "http") {
		return "bilibili", bv
	}
	if isHLSURL(raw) {
		return "hls", raw
	}
	return "http", raw
}

func ExtractYouTubeID(raw string) string {
	if m := ytRe1.FindStringSubmatch(raw); len(m) > 1 {
		return m[1]
	}
	t := strings.TrimSpace(raw)
	if ytID.MatchString(t) {
		return t
	}
	return ""
}

func (s *Service) parseGenericHTTP(ctx context.Context, rawURL string) (*MediaInfo, error) {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return nil, fmt.Errorf("unrecognized URL (not Bilibili, YouTube or http link): %s", rawURL)
	}
	client, err := s.client(false)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	u, _ := url.Parse(rawURL)
	filename := "download.bin"
	if u != nil && path.Base(u.Path) != "/" && path.Base(u.Path) != "." {
		filename = path.Base(u.Path)
	}
	var size int64 = -1
	ctype := "application/octet-stream"

	req, err := http.NewRequestWithContext(cctx, http.MethodHead, rawURL, nil)
	if err == nil {
		req.Header.Set("User-Agent", browserUA)
		if resp, err := client.Do(req); err == nil {
			io.CopyN(io.Discard, resp.Body, 1024)
			resp.Body.Close()
			if resp.StatusCode < 400 {
				size = resp.ContentLength
				if ct := resp.Header.Get("Content-Type"); ct != "" {
					ctype = strings.SplitN(ct, ";", 2)[0]
				}
				if cd := resp.Header.Get("Content-Disposition"); cd != "" {
					if _, params, err := mime.ParseMediaType(cd); err == nil && params["filename"] != "" {
						filename = params["filename"]
					}
				}
			}
		}
	}
	ext := strings.TrimPrefix(strings.ToLower(path.Ext(filename)), ".")
	if ext == "" || len(ext) > 5 {
		ext = "bin"
	}
	opt := Option{
		ID:        "http",
		Label:     "HTTP 直链原样下载",
		Kind:      "http",
		Ext:       ext,
		SizeBytes: size,
	}
	info := &MediaInfo{
		Site:    "http",
		ID:      rawURL,
		PageURL: rawURL,
		Title:   filename,
		Options: []Option{opt},
		plans: map[string]optionPlan{
			"http": {
				directURLs:  []string{rawURL},
				headers:     http.Header{"User-Agent": {browserUA}, "Accept": {"*/*"}, "Accept-Encoding": {"identity"}},
				filename:    filename,
				ext:         ext,
				contentType: ctype,
				sizeHint:    size,
			},
		},
	}
	return info, nil
}

// parseHTTPByteRange parses a single HTTP byte-range header ("bytes=start-", "bytes=start-end",
// or "bytes=-suffix") against total bytes.
func parseHTTPByteRange(hdr string, total int64) (start, end int64, ok, unsatisfiable bool) {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" || total <= 0 {
		return 0, 0, false, false
	}
	if !strings.HasPrefix(hdr, "bytes=") {
		return 0, 0, false, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(hdr, "bytes="))
	if strings.Contains(spec, ",") {
		spec = strings.TrimSpace(strings.SplitN(spec, ",", 2)[0])
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false, false
	}
	sStr, eStr := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if sStr == "" {
		// Suffix range: bytes=-N
		suf, err := strconv.ParseInt(eStr, 10, 64)
		if err != nil || suf <= 0 {
			return 0, 0, false, true
		}
		if suf >= total {
			return 0, total - 1, true, false
		}
		return total - suf, total - 1, true, false
	}
	st, err := strconv.ParseInt(sStr, 10, 64)
	if err != nil || st < 0 {
		return 0, 0, false, true
	}
	if st >= total {
		return 0, 0, false, true
	}
	if eStr == "" {
		return st, total - 1, true, false
	}
	en, err := strconv.ParseInt(eStr, 10, 64)
	if err != nil || en < st {
		return 0, 0, false, true
	}
	if en >= total {
		en = total - 1
	}
	return st, en, true, false
}

// OpenStream prepares a stream for the given option ID. For single-stream options it opens
// the upstream connection immediately (passing through clientRange for seeking).
func (s *Service) OpenStream(ctx context.Context, input, optID, clientRange string) (*StreamPlan, error) {
	return s.OpenStreamAt(ctx, input, optID, clientRange, 0)
}

type muxCloser struct {
	s *mp4.MuxSession
}

func (m muxCloser) Close() error {
	if m.s != nil {
		m.s.Close()
	}
	return nil
}

// prepareMuxWithFallback tries video + audio mirror combinations until PrepareMux succeeds,
// validating upstream availability and init boxes before the HTTP caller commits 200 headers.
func prepareMuxWithFallback(ctx context.Context, client *http.Client, vURLs, aURLs []string, hdr http.Header, durMs int64, startSec float64) (*mp4.MuxSession, error) {
	if len(vURLs) == 0 {
		return nil, errors.New("no video source URLs")
	}
	audioCandidates := aURLs
	if len(audioCandidates) == 0 {
		audioCandidates = []string{""}
	}
	var lastErr error
	for _, vu := range vURLs {
		for _, au := range audioCandidates {
			mo := mp4.MuxOptions{
				Client:     client,
				Video:      mp4.Source{URL: vu, Header: hdr},
				DurationMs: durMs,
				StartSec:   startSec,
			}
			if au != "" {
				mo.Audio = &mp4.Source{URL: au, Header: hdr}
			}
			sess, err := mp4.PrepareMux(ctx, mo)
			if err == nil {
				return sess, nil
			}
			lastErr = err
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// If video init itself failed, trying different audio mirrors won't fix this video URL.
			if strings.HasPrefix(err.Error(), "video init:") {
				break
			}
		}
	}
	return nil, fmt.Errorf("all mux sources failed: %w", lastErr)
}

// OpenStreamAt prepares a stream starting at optional startSec (used for live DASH mux seeking via sidx).
func (s *Service) OpenStreamAt(ctx context.Context, input, optID, clientRange string, startSec float64) (*StreamPlan, error) {
	rawURL := ExtractURL(input)
	site, id := ClassifyURL(rawURL)
	fromCache := false
	info := s.cacheGet(site, id, rawURL)
	if info != nil {
		fromCache = true
	} else {
		var err error
		info, err = s.Parse(ctx, rawURL)
		if err != nil {
			return nil, err
		}
	}
	plan, ok := info.plans[optID]
	if !ok {
		return nil, fmt.Errorf("option %q not found for this video (re-parse URL)", optID)
	}
	if startSec < 0 {
		startSec = 0
	}

	switch planContentKind(info, optID) {
	case "mux":
		client, err := s.clientWithOpts(info.Site == "bilibili", plan.dialNetwork, plan.allowH2)
		if err != nil {
			return nil, err
		}
		durMs := info.DurationSec * 1000
		sess, err := prepareMuxWithFallback(ctx, client, plan.videoURLs, plan.audioURLs, plan.headers, durMs, startSec)
		if err != nil && fromCache && (info.Site == "youtube" || info.Site == "bilibili" || info.Site == "instagram") && strings.Contains(err.Error(), "403") {
			// Cached signed URL expired: re-parse once to fetch fresh signatures before giving up.
			s.cacheInvalidate(info.Site, info.ID, rawURL)
			if fresh, ferr := s.Parse(ctx, rawURL); ferr == nil {
				if fp, ok2 := fresh.plans[optID]; ok2 {
					plan = fp
					durMs = fresh.DurationSec * 1000
					if fc, cerr := s.clientWithOpts(info.Site == "bilibili", plan.dialNetwork, plan.allowH2); cerr == nil {
						client = fc
					}
					sess, err = prepareMuxWithFallback(ctx, client, plan.videoURLs, plan.audioURLs, plan.headers, durMs, startSec)
				}
			}
		}
		if err != nil {
			return nil, err
		}
		sp := &StreamPlan{
			Filename:      plan.filename,
			ContentType:   "video/mp4",
			StatusCode:    http.StatusOK,
			ContentLength: -1,
			AcceptRanges:  "none",
			IsMux:         true,
			closer:        muxCloser{s: sess},
		}
		sp.muxFn = func(mctx context.Context, w io.Writer) (int64, error) {
			return sess.WriteTo(mctx, w)
		}
		return sp, nil
	case "hls":
		client, err := s.clientForNetwork(false, plan.dialNetwork)
		if err != nil {
			return nil, err
		}
		hlsURL := plan.hlsURL
		hdr := plan.headers
		sp := &StreamPlan{
			Filename:      plan.filename,
			ContentType:   "video/mp2t",
			StatusCode:    http.StatusOK,
			ContentLength: -1,
			AcceptRanges:  "none",
			IsMux:         true,
		}
		sp.muxFn = func(mctx context.Context, w io.Writer) (int64, error) {
			return s.streamHLS(mctx, client, hlsURL, hdr, w)
		}
		return sp, nil
	default:
		// Single stream: try primary then backup URLs until one returns 200/206.
		urls := plan.directURLs
		client, err := s.clientWithOpts(info.Site == "bilibili", plan.dialNetwork, plan.allowH2)
		if err != nil {
			return nil, err
		}
		// Bilibili DASH single streams (.m4s) reject plain GET/open-ended ranges, and YouTube
		// ANDROID 20.x googlevideo URLs answer 403 to any Range > 1 MiB, open-ended Range, or
		// plain GET. Use the 1 MiB closed-range reader for both, honoring full HTTP Range semantics
		// (start-, start-end, -suffix, 416).
		kind := planContentKind(info, optID)
		if info.Site == "youtube" || (info.Site == "bilibili" && (kind == "aonly" || kind == "vonly")) {
			hintTotal := plan.sizeHint
			var reqStart, reqEnd int64
			hasRange, badRange := false, false
			if clientRange != "" {
				if hintTotal > 0 {
					reqStart, reqEnd, hasRange, badRange = parseHTTPByteRange(clientRange, hintTotal)
					if badRange {
						return &StreamPlan{
							Filename:      plan.filename,
							ContentType:   plan.contentType,
							StatusCode:    http.StatusRequestedRangeNotSatisfiable,
							ContentLength: 0,
							ContentRange:  fmt.Sprintf("bytes */%d", hintTotal),
							AcceptRanges:  "bytes",
						}, nil
					}
				} else if spec := strings.TrimPrefix(strings.TrimSpace(clientRange), "bytes="); spec != strings.TrimSpace(clientRange) {
					if n, err := strconv.ParseInt(strings.TrimSpace(strings.SplitN(spec, "-", 2)[0]), 10, 64); err == nil && n >= 0 {
						reqStart = n
						reqEnd = -1
						hasRange = true
					}
				}
			}
			var lastErr error
			for _, u := range urls {
				rr, total, err := mp4.OpenRangeReaderFrom(ctx, client, u, plan.headers, 0, reqStart)
				if err != nil {
					lastErr = err
					continue
				}
				if clientRange != "" && hintTotal <= 0 && total > 0 {
					var okR bool
					reqStart, reqEnd, okR, badRange = parseHTTPByteRange(clientRange, total)
					if badRange {
						_ = rr.Close()
						return &StreamPlan{
							Filename:      plan.filename,
							ContentType:   plan.contentType,
							StatusCode:    http.StatusRequestedRangeNotSatisfiable,
							ContentLength: 0,
							ContentRange:  fmt.Sprintf("bytes */%d", total),
							AcceptRanges:  "bytes",
						}, nil
					}
					if okR && reqStart != 0 {
						_ = rr.Close()
						rr, total, err = mp4.OpenRangeReaderFrom(ctx, client, u, plan.headers, 0, reqStart)
						if err != nil {
							lastErr = err
							continue
						}
					}
					hasRange = okR
				}
				st := http.StatusOK
				cr := ""
				clen := total
				var body io.Reader = rr
				if hasRange && total > 0 {
					end := reqEnd
					if end < 0 || end >= total {
						end = total - 1
					}
					st = http.StatusPartialContent
					clen = end - reqStart + 1
					cr = fmt.Sprintf("bytes %d-%d/%d", reqStart, end, total)
					if clen < total-reqStart {
						body = io.LimitReader(rr, clen)
					}
				}
				return &StreamPlan{
					Filename:      plan.filename,
					ContentType:   plan.contentType,
					StatusCode:    st,
					ContentLength: clen,
					ContentRange:  cr,
					AcceptRanges:  "bytes",
					body:          body,
					closer:        rr,
				}, nil
			}
			return nil, fmt.Errorf("all source URLs failed: %w", lastErr)
		}
		var lastErr error
		for _, u := range urls {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				lastErr = err
				continue
			}
			h := plan.headers.Clone()
			if h.Get("Accept-Encoding") == "" {
				h.Set("Accept-Encoding", "identity")
			}
			req.Header = h
			if clientRange != "" {
				req.Header.Set("Range", clientRange)
			}
			resp, err := client.Do(req)
			if err != nil {
				lastErr = err
				continue
			}
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
				io.CopyN(io.Discard, resp.Body, 2048)
				resp.Body.Close()
				lastErr = fmt.Errorf("upstream HTTP %d", resp.StatusCode)
				continue
			}
			ct := resp.Header.Get("Content-Type")
			if ct == "" || strings.Contains(ct, "text/html") {
				ct = plan.contentType
			}
			return &StreamPlan{
				Filename:      plan.filename,
				ContentType:   ct,
				StatusCode:    resp.StatusCode,
				ContentLength: resp.ContentLength,
				ContentRange:  resp.Header.Get("Content-Range"),
				AcceptRanges:  resp.Header.Get("Accept-Ranges"),
				body:          resp.Body,
			}, nil
		}
		return nil, fmt.Errorf("all source URLs failed: %w", lastErr)
	}
}

func planContentKind(info *MediaInfo, optID string) string {
	for _, o := range info.Options {
		if o.ID == optID {
			return o.Kind
		}
	}
	return ""
}

// ResolveFilenameContentType returns safe headers values.
func ContentDisposition(filename string) string {
	esc := url.PathEscape(filename)
	// ASCII fallback filename
	ascii := strings.Map(func(r rune) rune {
		if r >= 32 && r < 127 && r != '"' && r != '\\' {
			return r
		}
		return '_'
	}, filename)
	if ascii == "" {
		ascii = "download.mp4"
	}
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, ascii, esc)
}

// BufferedWriter flushes periodically during streaming so browsers start immediately.
type FlushingWriter struct {
	f  http.Flusher
	bw *bufio.Writer
	n  int
}

func NewFlushingWriter(w io.Writer) *FlushingWriter {
	fw := &FlushingWriter{bw: bufio.NewWriterSize(w, 64*1024)}
	if f, ok := w.(http.Flusher); ok {
		fw.f = f
	}
	return fw
}

func (fw *FlushingWriter) Write(p []byte) (int, error) {
	n, err := fw.bw.Write(p)
	fw.n += n
	if fw.n >= 256*1024 {
		fw.Flush()
		fw.n = 0
	}
	return n, err
}

func (fw *FlushingWriter) Flush() {
	core.TouchActivity()
	_ = fw.bw.Flush()
	if fw.f != nil {
		fw.f.Flush()
	}
}

func sanitizeTitleExt(title, ext string) string {
	title = core.SanitizeFilename(title, 90)
	if ext == "" {
		ext = "mp4"
	}
	return title + "." + ext
}

func qnLabel(qn int) string {
	switch qn {
	case 127, 125:
		return "8K 超高清"
	case 120:
		return "4K 超清"
	case 116:
		return "1080P 60帧"
	case 112:
		return "1080P 高码率"
	case 80:
		return "1080P 高清"
	case 74:
		return "720P 60帧"
	case 64:
		return "720P 高清"
	case 32:
		return "480P 清晰"
	case 16:
		return "360P 流畅"
	default:
		return "清晰度 " + strconv.Itoa(qn)
	}
}
