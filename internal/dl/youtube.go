package dl

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ytClientProfile struct {
	Name         string
	ClientNameID string
	Version      string
	SDK          int
	UA           string
	IsAndroid    bool
	IsIOS        bool
	DeviceMake   string
	DeviceModel  string
	OSName       string
	OSVersion    string
}

// Ordered fallback matrix verified end-to-end on the Dallas target (IPv6-first).
// ANDROID 20.10.38 / 20.05.28 (SDK 35) lead so unrestricted videos expose full 2K/4K
// VP9/AV1 alongside H.264. IOS_PRODUCER 0.147.945 (clientName 92, synced with yt-dlp
// master) has no GVS PO-Token requirement and returns full-length 144p–1080p H.264+AAC
// streams even on videos where ANDROID/IOS hit Google's anonymous ~60s GVS 403 wall,
// without needing cookies or a PO Token. IOS 20.10.4 / 20.03.02 and legacy ANDROID_VR
// 1.60–1.63 remain as secondary fallbacks.
var ytProfiles = []ytClientProfile{
	{
		Name: "ANDROID", ClientNameID: "3", Version: "20.10.38", SDK: 35,
		UA:        "com.google.android.youtube/20.10.38 (Linux; U; Android 15) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID", ClientNameID: "3", Version: "20.05.28", SDK: 35,
		UA:        "com.google.android.youtube/20.05.28 (Linux; U; Android 15) gzip",
		IsAndroid: true,
	},
	{
		Name: "IOS_PRODUCER", ClientNameID: "92", Version: "0.147.945",
		UA:          "com.google.ios.youtubeproducer/0.147.945 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
		IsIOS:       true,
		DeviceMake:  "Apple",
		DeviceModel: "iPhone16,2",
		OSName:      "iPhone",
		OSVersion:   "18.3.2.22D82",
	},
	{
		Name: "IOS", ClientNameID: "5", Version: "20.10.4",
		UA:          "com.google.ios.youtube/20.10.4 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
		IsIOS:       true,
		DeviceMake:  "Apple",
		DeviceModel: "iPhone16,2",
		OSName:      "iPhone",
		OSVersion:   "18.3.2.22D82",
	},
	{
		Name: "IOS", ClientNameID: "5", Version: "20.03.02",
		UA:          "com.google.ios.youtube/20.03.02 (iPhone16,2; U; CPU iOS 18_3 like Mac OS X;)",
		IsIOS:       true,
		DeviceMake:  "Apple",
		DeviceModel: "iPhone16,2",
		OSName:      "iPhone",
		OSVersion:   "18.3.22D63",
	},
	{
		Name: "ANDROID_VR", ClientNameID: "28", Version: "1.60.19", SDK: 30,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.60.19 (Linux; U; Android 11) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", ClientNameID: "28", Version: "1.61.22", SDK: 30,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.61.22 (Linux; U; Android 11) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", ClientNameID: "28", Version: "1.62.20", SDK: 30,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.62.20 (Linux; U; Android 11) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", ClientNameID: "28", Version: "1.63.10", SDK: 30,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.63.10 (Linux; U; Android 11) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", ClientNameID: "28", Version: "1.63.10", SDK: 32,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.63.10 (Linux; U; Android 12L) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", ClientNameID: "28", Version: "1.60.19", SDK: 32,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.60.19 (Linux; U; Android 12L) gzip",
		IsAndroid: true,
	},
}

type ytFormat struct {
	Itag             int    `json:"itag"`
	URL              string `json:"url"`
	MimeType         string `json:"mimeType"`
	Bitrate          int64  `json:"bitrate"`
	AverageBitrate   int64  `json:"averageBitrate"`
	ContentLength    string `json:"contentLength"`
	ApproxDurationMs string `json:"approxDurationMs"`
	QualityLabel     string `json:"qualityLabel"`
	Width            int    `json:"width"`
	Height           int    `json:"height"`
	FPS              int    `json:"fps"`
}

func (f ytFormat) lengthBytes() int64 {
	n, _ := strconv.ParseInt(f.ContentLength, 10, 64)
	return n
}

type ytPlayerResp struct {
	PlayabilityStatus struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"playabilityStatus"`
	VideoDetails struct {
		VideoID       string `json:"videoId"`
		Title         string `json:"title"`
		Author        string `json:"author"`
		LengthSeconds string `json:"lengthSeconds"`
		Thumbnail     struct {
			Thumbnails []struct {
				URL    string `json:"url"`
				Width  int    `json:"width"`
				Height int    `json:"height"`
			} `json:"thumbnails"`
		} `json:"thumbnail"`
	} `json:"videoDetails"`
	StreamingData struct {
		ExpiresInSeconds string     `json:"expiresInSeconds"`
		Formats          []ytFormat `json:"formats"`
		AdaptiveFormats  []ytFormat `json:"adaptiveFormats"`
	} `json:"streamingData"`
}

func (s *Service) youtubeInnertubeURL() string {
	if base := s.cfg().APIBase; base != "" {
		return strings.TrimRight(base, "/") + "/youtubei/v1/player?prettyPrint=false"
	}
	return "https://www.youtube.com/youtubei/v1/player?prettyPrint=false"
}

// ytSAPISIDHash builds YouTube's Authorization header from a browser Cookie string
// (SAPISID / __Secure-1PAPISID / __Secure-3PAPISID) for the given origin and unix timestamp.
func ytSAPISIDHash(cookieHeader, origin string, nowSec int64) string {
	if cookieHeader == "" || origin == "" {
		return ""
	}
	var sapisid, s1p, s3p string
	for _, part := range strings.Split(cookieHeader, ";") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "SAPISID":
			sapisid = v
		case "__Secure-1PAPISID":
			s1p = v
		case "__Secure-3PAPISID":
			s3p = v
		}
	}
	if sapisid == "" {
		sapisid = s3p
	}
	hashOne := func(scheme, val string) string {
		if val == "" {
			return ""
		}
		sum := sha1.Sum([]byte(fmt.Sprintf("%d %s %s", nowSec, val, origin)))
		return fmt.Sprintf("%s %d_%s", scheme, nowSec, hex.EncodeToString(sum[:]))
	}
	var parts []string
	if h := hashOne("SAPISIDHASH", sapisid); h != "" {
		parts = append(parts, h)
	}
	if h := hashOne("SAPISID1PHASH", s1p); h != "" {
		parts = append(parts, h)
	}
	if h := hashOne("SAPISID3PHASH", s3p); h != "" {
		parts = append(parts, h)
	}
	return strings.Join(parts, " ")
}

// attachYouTubePoToken appends &pot=<token> to YouTube GVS videoplayback URLs when configured.
// Google requires GVS PO tokens on media URLs in addition to serviceIntegrityDimensions on /player.
func attachYouTubePoToken(rawURL, poToken string) string {
	pt := strings.TrimSpace(poToken)
	if pt == "" || rawURL == "" || !strings.Contains(rawURL, "/videoplayback") {
		return rawURL
	}
	if strings.Contains(rawURL, "&pot=") || strings.Contains(rawURL, "?pot=") {
		return rawURL
	}
	sep := "&"
	if !strings.Contains(rawURL, "?") {
		sep = "?"
	}
	return rawURL + sep + "pot=" + url.QueryEscape(pt)
}

func isDialNetErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

func (s *Service) requestYouTube(ctx context.Context, client *http.Client, vid string, prof ytClientProfile) (*ytPlayerResp, error) {
	c := map[string]any{
		"clientName":    prof.Name,
		"clientVersion": prof.Version,
		"hl":            "en",
		"gl":            "US",
	}
	if prof.IsAndroid {
		c["androidSdkVersion"] = prof.SDK
		c["osName"] = "Android"
	} else if prof.IsIOS {
		c["deviceMake"] = prof.DeviceMake
		c["deviceModel"] = prof.DeviceModel
		c["userAgent"] = prof.UA
		c["osName"] = prof.OSName
		c["osVersion"] = prof.OSVersion
	}
	bodyMap := map[string]any{
		"context":        map[string]any{"client": c},
		"videoId":        vid,
		"contentCheckOk": true,
		"racyCheckOk":    true,
	}
	poToken := strings.TrimSpace(s.cfg().YouTubePoToken)
	if poToken != "" {
		bodyMap["serviceIntegrityDimensions"] = map[string]any{"poToken": poToken}
	}
	b, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, s.youtubeInnertubeURL(), bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", prof.UA)
	if prof.ClientNameID != "" {
		req.Header.Set("X-YouTube-Client-Name", prof.ClientNameID)
		req.Header.Set("X-YouTube-Client-Version", prof.Version)
	}
	// Go's net/http adds "Accept-Encoding: gzip" automatically; combined with Go's TLS
	// fingerprint Google's Innertube flags ANDROID 20.x as a bot (LOGIN_REQUIRED).
	// Explicit identity keeps the response plain and avoids that check (verified on the
	// Dallas target: 39 plain URLs vs 0 with default gzip).
	req.Header.Set("Accept-Encoding", "identity")
	if ck := strings.TrimSpace(s.cfg().YouTubeCookie); ck != "" {
		const ytOrigin = "https://www.youtube.com"
		req.Header.Set("Cookie", ck)
		req.Header.Set("Origin", ytOrigin)
		req.Header.Set("X-Origin", ytOrigin)
		if auth := ytSAPISIDHash(ck, ytOrigin, time.Now().Unix()); auth != "" {
			req.Header.Set("Authorization", auth)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("YouTube player API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	var out ytPlayerResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode YouTube player response: %w", err)
	}
	if poToken != "" {
		for i := range out.StreamingData.Formats {
			out.StreamingData.Formats[i].URL = attachYouTubePoToken(out.StreamingData.Formats[i].URL, poToken)
		}
		for i := range out.StreamingData.AdaptiveFormats {
			out.StreamingData.AdaptiveFormats[i].URL = attachYouTubePoToken(out.StreamingData.AdaptiveFormats[i].URL, poToken)
		}
	}
	return &out, nil
}

// probeYouTubeMediaURL verifies that a player response hands out media URLs that
// actually answer 200/206. Google sometimes returns status=OK with signed URLs that
// immediately answer 403 (PO-token-throttled); retrying the same URLs cannot succeed.
func (s *Service) probeYouTubeMediaURL(ctx context.Context, client *http.Client, mediaURL string, prof ytClientProfile) bool {
	if mediaURL == "" || s.cfg().APIBase != "" {
		return true // skip live probe against local mock servers
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", prof.UA)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	if ck := strings.TrimSpace(s.cfg().YouTubeCookie); ck != "" {
		req.Header.Set("Cookie", ck)
	}
	req.Header.Set("Range", "bytes=0-1023")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	io.CopyN(io.Discard, resp.Body, 1024)
	resp.Body.Close()
	return resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK
}

// probeYouTubeQuota checks whether Google allows fetching the tail of the media stream
// (catching BOTH the anonymous 5 MiB byte quota AND the ~60-second GVS PO-Token cutoff
// that rejects ranges past ~60s even on <5 MiB streams like 480p or 128k AAC).
func (s *Service) probeYouTubeQuota(ctx context.Context, client *http.Client, mediaURL string, totalBytes int64, prof ytClientProfile) bool {
	if mediaURL == "" {
		return true
	}
	var start, end int64
	switch {
	case totalBytes >= 256<<10:
		// Probe the final 64 KiB: succeeds iff the stream can be downloaded all the way to EOF.
		start = totalBytes - 65536
		end = totalBytes - 1
	case totalBytes > 0:
		// Tiny stream (<256 KiB): never subject to byte/60s cutoffs.
		return true
	default:
		// Unknown content length fallback: probe 64 KiB past 5 MiB.
		start = 5 << 20
		end = start + 65535
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return true
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req.Header.Set("User-Agent", prof.UA)
	req.Header.Set("Accept-Encoding", "identity")
	if ck := strings.TrimSpace(s.cfg().YouTubeCookie); ck != "" {
		req.Header.Set("Cookie", ck)
	}
	resp, err := client.Do(req)
	if err != nil {
		return true // never misreport a quota limit on transient network error
	}
	io.CopyN(io.Discard, resp.Body, 64)
	resp.Body.Close()
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return true // metadata contentLength slightly larger than real file
	}
	// Only a real 206 starting at our requested offset proves full-stream access; a 403
	// confirms Google's GVS cutoff, and a 200 means the CDN ignored Range.
	wantPrefix := fmt.Sprintf("bytes %d-", start)
	return resp.StatusCode == http.StatusPartialContent &&
		strings.HasPrefix(resp.Header.Get("Content-Range"), wantPrefix)
}

func ytFirstProbeURL(r *ytPlayerResp) string {
	for _, f := range r.StreamingData.AdaptiveFormats {
		if f.URL != "" && strings.Contains(f.MimeType, "audio/mp4") {
			return f.URL
		}
	}
	for _, f := range r.StreamingData.AdaptiveFormats {
		if f.URL != "" {
			return f.URL
		}
	}
	for _, f := range r.StreamingData.Formats {
		if f.URL != "" {
			return f.URL
		}
	}
	return ""
}

// ytQuotaProbeTarget picks the largest MP4 video (or fallback audio/prog) stream >= 256 KiB
// for the tail-64KiB GVS quota probe.
func ytQuotaProbeTarget(r *ytPlayerResp) (string, int64) {
	var bestURL string
	var bestLen int64
	for _, f := range r.StreamingData.AdaptiveFormats {
		if f.URL != "" && strings.Contains(f.MimeType, "video/mp4") {
			if n := f.lengthBytes(); n >= 256<<10 && n > bestLen {
				bestURL, bestLen = f.URL, n
			}
		}
	}
	if bestURL != "" {
		return bestURL, bestLen
	}
	for _, f := range r.StreamingData.AdaptiveFormats {
		if f.URL != "" && strings.Contains(f.MimeType, "audio/mp4") {
			if n := f.lengthBytes(); n >= 256<<10 && n > bestLen {
				bestURL, bestLen = f.URL, n
			}
		}
	}
	if bestURL != "" {
		return bestURL, bestLen
	}
	for _, f := range r.StreamingData.Formats {
		if f.URL != "" {
			if n := f.lengthBytes(); n >= 256<<10 && n > bestLen {
				bestURL, bestLen = f.URL, n
			}
		}
	}
	return bestURL, bestLen
}

func (s *Service) parseYouTube(ctx context.Context, rawURL string) (*MediaInfo, error) {
	vid := ExtractYouTubeID(rawURL)
	if vid == "" {
		return nil, fmt.Errorf("cannot extract YouTube video ID from: %s", rawURL)
	}

	// Prefer IPv6 (tcp6) first when no proxy/mock is configured: many VPS hosts route IPv4
	// through shared WARP/datacenter NAT that Google flags with LOGIN_REQUIRED, while their
	// dedicated IPv6 passes cleanly. We also pin the winning IP family onto every optionPlan
	// so googlevideo.com media requests never mismatch the signed ip= parameter.
	cfg := s.cfg()
	networks := []string{""}
	if cfg.ProxyURL == "" && cfg.APIBase == "" {
		networks = []string{"tcp6", "tcp4"}
	}

	var (
		chosen          *ytPlayerResp
		chosenProf      ytClientProfile
		chosenNet       string
		chosenQuotaOK   = true
		limitedFallback *ytPlayerResp
		limitedProf     ytClientProfile
		limitedNet      string
		reasons         []string
	)

	for _, netName := range networks {
		client, err := s.clientForNetwork(false, netName)
		if err != nil {
			return nil, err
		}
		var netReasons []string
		triedAltFamilies := map[string]bool{}
		for i, prof := range ytProfiles {
			// If we already found a working (but tail-quota-limited) stream, try up to two
			// distinct alternate client families (e.g. IOS_PRODUCER, then IOS) on the same
			// network to find a non-PO-token-gated client without wasting retries on duplicates.
			if limitedFallback != nil {
				if netName == limitedNet {
					if prof.Name == limitedProf.Name || triedAltFamilies[prof.Name] || len(triedAltFamilies) >= 2 {
						continue
					}
					triedAltFamilies[prof.Name] = true
				} else if i > 0 {
					break
				}
			}
			// When all 5 leading profiles (ANDROID + IOS_PRODUCER + IOS) on this network are
			// blocked by Google's bot challenge, legacy ANDROID_VR profiles are blocked too.
			if i >= 5 && len(netReasons) >= 5 {
				allBot := true
				for _, rsn := range netReasons {
					if !strings.Contains(rsn, "LOGIN_REQUIRED") {
						allBot = false
						break
					}
				}
				if allBot {
					break
				}
			}
			attempts := 1
			if (prof.Name == "ANDROID" && i == 0) || prof.Name == "IOS_PRODUCER" || (prof.Name == "IOS" && i == 3) {
				attempts = 2
			}
			var lastReason string
			dialFailed := false
			for a := 0; a < attempts; a++ {
				r, err := s.requestYouTube(ctx, client, vid, prof)
				retryable := false
				if err != nil {
					tag := prof.Name
					if netName != "" {
						tag = netName + "/" + prof.Name
					}
					lastReason = tag + ": " + err.Error()
					if netName == "tcp6" && isDialNetErr(err) {
						// IPv6 unreachable on this host: skip straight to tcp4 without retries.
						dialFailed = true
						break
					}
					retryable = true
				} else {
					usable := 0
					for _, f := range append(append([]ytFormat(nil), r.StreamingData.Formats...), r.StreamingData.AdaptiveFormats...) {
						if f.URL != "" {
							usable++
						}
					}
					if r.PlayabilityStatus.Status == "OK" && usable > 0 {
						if s.probeYouTubeMediaURL(ctx, client, ytFirstProbeURL(r), prof) {
							quotaOK := true
							if cfg.APIBase == "" {
								if qURL, qLen := ytQuotaProbeTarget(r); qURL != "" {
									quotaOK = s.probeYouTubeQuota(ctx, client, qURL, qLen, prof)
								}
							}
							if quotaOK {
								chosen, chosenProf, chosenNet, chosenQuotaOK = r, prof, netName, true
								break
							}
							if limitedFallback == nil {
								limitedFallback, limitedProf, limitedNet = r, prof, netName
							}
							lastReason = fmt.Sprintf("%s(前段可用但后段 403/GVS 限流)", prof.Name)
							break
						}
						lastReason = fmt.Sprintf("%s(OK 但媒体直链 403，需换签名)", prof.Name)
						retryable = true
					} else {
						rsn := r.PlayabilityStatus.Status
						if r.PlayabilityStatus.Reason != "" {
							rsn += ": " + r.PlayabilityStatus.Reason
						}
						lastReason = fmt.Sprintf("%s(%s, 可用直链%d)", prof.Name, rsn, usable)
						retryable = r.PlayabilityStatus.Status == "LOGIN_REQUIRED"
					}
				}
				if a+1 < attempts && retryable {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(time.Duration(a+1) * 250 * time.Millisecond):
					}
					continue
				}
				break
			}
			if lastReason != "" {
				netReasons = append(netReasons, lastReason)
				reasons = append(reasons, lastReason)
			}
			if chosen != nil || dialFailed {
				break
			}
		}
		if chosen != nil {
			break
		}
	}
	if chosen == nil && limitedFallback != nil {
		chosen, chosenProf, chosenNet, chosenQuotaOK = limitedFallback, limitedProf, limitedNet, false
	}
	if chosen == nil {
		return nil, fmt.Errorf("YouTube 暂时被 Google 风控（当前出口 IP 触发 bot 校验或签名 403），通常 1–2 分钟后自动恢复，请稍后重试；也可在设置中填写 YouTube PO Token / Cookie 或配置干净代理: %s", strings.Join(reasons, "; "))
	}

	durSec, _ := strconv.ParseInt(chosen.VideoDetails.LengthSeconds, 10, 64)
	info := &MediaInfo{
		Site:        "youtube",
		ID:          vid,
		PageURL:     "https://www.youtube.com/watch?v=" + vid,
		Title:       chosen.VideoDetails.Title,
		Uploader:    chosen.VideoDetails.Author,
		DurationSec: durSec,
		plans:       map[string]optionPlan{},
	}
	thumbs := chosen.VideoDetails.Thumbnail.Thumbnails
	if len(thumbs) > 0 {
		info.Cover = thumbs[len(thumbs)-1].URL
	}

	headers := http.Header{}
	headers.Set("User-Agent", chosenProf.UA)
	headers.Set("Accept", "*/*")
	headers.Set("Accept-Encoding", "identity")
	if ck := strings.TrimSpace(s.cfg().YouTubeCookie); ck != "" {
		headers.Set("Cookie", ck)
	}

	// Best audio for mux: prefer audio/mp4 (AAC), highest bitrate.
	var allFmts []ytFormat
	allFmts = append(allFmts, chosen.StreamingData.Formats...)
	allFmts = append(allFmts, chosen.StreamingData.AdaptiveFormats...)

	var bestAAC *ytFormat
	for i := range chosen.StreamingData.AdaptiveFormats {
		f := &chosen.StreamingData.AdaptiveFormats[i]
		if f.URL != "" && strings.Contains(f.MimeType, "audio/mp4") {
			if bestAAC == nil || f.Bitrate > bestAAC.Bitrate {
				bestAAC = f
			}
		}
	}

	var options []Option
	addOpt := func(o Option, p optionPlan) {
		p.dialNetwork = chosenNet
		info.plans[o.ID] = p
		options = append(options, o)
	}

	// Collect MP4 adaptive video formats (H.264/avc1, VP9/vp09, AV1/av01).
	// Put universally playable H.264 streams FIRST (highest resolution -> lowest), followed by
	// high-efficiency 2K/4K VP9/AV1 streams, so users clicking the top HD option get a file
	// with both video and audio on stock Windows/macOS/mobile players instead of audio-only.
	ytCodecRank := func(mime string) (string, int, bool) {
		switch {
		case strings.Contains(mime, "avc1"):
			return "H.264", 3, true
		case strings.Contains(mime, "vp09") || strings.Contains(mime, "vp9"):
			return "VP9", 2, true
		case strings.Contains(mime, "av01"):
			return "AV1", 1, true
		default:
			return "", 0, false
		}
	}
	var mp4Videos []ytFormat
	for _, f := range chosen.StreamingData.AdaptiveFormats {
		if f.URL != "" && strings.Contains(f.MimeType, "video/mp4") {
			if _, _, ok := ytCodecRank(f.MimeType); ok {
				mp4Videos = append(mp4Videos, f)
			}
		}
	}
	sort.Slice(mp4Videos, func(i, j int) bool {
		_, ri, _ := ytCodecRank(mp4Videos[i].MimeType)
		_, rj, _ := ytCodecRank(mp4Videos[j].MimeType)
		iCompat := ri == 3 // H.264 plays natively everywhere (Windows Media Player/QuickTime/phones)
		jCompat := rj == 3
		if iCompat != jCompat {
			return iCompat
		}
		if mp4Videos[i].Height != mp4Videos[j].Height {
			return mp4Videos[i].Height > mp4Videos[j].Height
		}
		if mp4Videos[i].FPS != mp4Videos[j].FPS {
			return mp4Videos[i].FPS > mp4Videos[j].FPS
		}
		if ri != rj {
			return ri > rj
		}
		return mp4Videos[i].Bitrate > mp4Videos[j].Bitrate
	})

	fmtQual := func(f ytFormat) string {
		ql := f.QualityLabel
		if ql == "" {
			ql = fmt.Sprintf("%dp", f.Height)
		}
		if f.FPS > 30 && !strings.Contains(ql, strconv.Itoa(f.FPS)) {
			ql = fmt.Sprintf("%dp%d", f.Height, f.FPS)
		}
		return ql
	}

	// 1) Muxed video+audio MP4 options (H.264 universal first, then 2K/4K VP9/AV1).
	if bestAAC != nil {
		for _, f := range mp4Videos {
			codecName, _, _ := ytCodecRank(f.MimeType)
			ql := fmtQual(f)
			noteMux := "全平台兼容（Windows/手机直接播放）· 边下边封装"
			if codecName != "H.264" {
				noteMux = fmt.Sprintf("高阶编码 %s（浏览器预览可看；Windows 自带播放器缺解码器会黑屏仅音频，请用 VLC/PotPlayer 或装扩展）", codecName)
			}
			size := f.lengthBytes()
			if size > 0 {
				size += bestAAC.lengthBytes()
			}
			id := fmt.Sprintf("mux:%d", f.Itag)
			addOpt(Option{
				ID:        id,
				Label:     fmt.Sprintf("%s · %s+AAC MP4 实时合并", ql, codecName),
				Kind:      "mux",
				Ext:       "mp4",
				Quality:   f.Height*1000 + f.FPS,
				Codec:     codecName + "+AAC",
				SizeBytes: size,
				Note:      noteMux,
			}, optionPlan{
				videoURLs: []string{f.URL},
				audioURLs: []string{bestAAC.URL},
				headers:   headers,
				filename:  sanitizeTitleExt(fmt.Sprintf("%s [%s %s]", info.Title, ql, codecName), "mp4"),
				ext:       "mp4",
			})
		}
	}

	// 2) Progressive single-file formats (have audio built in).
	for _, f := range chosen.StreamingData.Formats {
		if f.URL == "" {
			continue
		}
		ql := f.QualityLabel
		if ql == "" {
			ql = fmt.Sprintf("%dp", f.Height)
		}
		id := fmt.Sprintf("prog:%d", f.Itag)
		addOpt(Option{
			ID:        id,
			Label:     fmt.Sprintf("%s · 单文件 MP4 (自带声音)", ql),
			Kind:      "prog",
			Ext:       "mp4",
			Quality:   f.Height,
			Codec:     "H.264",
			SizeBytes: f.lengthBytes(),
			Note:      "全平台兼容 · 无需合并，进度条可直接拖动",
		}, optionPlan{
			directURLs:  []string{f.URL},
			headers:     headers,
			filename:    sanitizeTitleExt(fmt.Sprintf("%s [%s]", info.Title, ql), "mp4"),
			ext:         "mp4",
			contentType: "video/mp4",
			sizeHint:    f.lengthBytes(),
		})
	}

	// 3) Audio-only m4a formats.
	var audios []ytFormat
	for _, f := range chosen.StreamingData.AdaptiveFormats {
		if f.URL != "" && strings.Contains(f.MimeType, "audio/mp4") {
			audios = append(audios, f)
		}
	}
	sort.Slice(audios, func(i, j int) bool { return audios[i].Bitrate > audios[j].Bitrate })
	for _, f := range audios {
		id := fmt.Sprintf("aonly:%d", f.Itag)
		addOpt(Option{
			ID:        id,
			Label:     fmt.Sprintf("纯音频 · AAC %d kbps (m4a)", f.Bitrate/1000),
			Kind:      "aonly",
			Ext:       "m4a",
			Codec:     "AAC",
			SizeBytes: f.lengthBytes(),
		}, optionPlan{
			directURLs:  []string{f.URL},
			headers:     headers,
			filename:    sanitizeTitleExt(info.Title, "m4a"),
			ext:         "m4a",
			contentType: "audio/mp4",
			sizeHint:    f.lengthBytes(),
		})
	}

	// 4) Video-only stream options (kept separate below audio so users don't accidentally click silent streams).
	for _, f := range mp4Videos {
		codecName, _, _ := ytCodecRank(f.MimeType)
		ql := fmtQual(f)
		idV := fmt.Sprintf("vonly:%d", f.Itag)
		addOpt(Option{
			ID:        idV,
			Label:     fmt.Sprintf("%s · 纯视频流 %s (无声)", ql, codecName),
			Kind:      "vonly",
			Ext:       "mp4",
			Quality:   f.Height,
			Codec:     codecName,
			SizeBytes: f.lengthBytes(),
			Note:      "不含音轨（供剪辑/外部混流）",
		}, optionPlan{
			directURLs:  []string{f.URL},
			headers:     headers,
			filename:    sanitizeTitleExt(fmt.Sprintf("%s [%s %s] 纯视频", info.Title, ql, codecName), "mp4"),
			ext:         "mp4",
			contentType: "video/mp4",
			sizeHint:    f.lengthBytes(),
		})
	}

	if len(options) == 0 {
		return nil, errors.New("YouTube 返回了播放状态但没有可直连的 H.264/VP9/AV1 MP4 格式")
	}
	if !chosenQuotaOK {
		info.Warning = "当前视频/出口触发 Google 匿名 GVS 风控（未提供有效 PO Token 时后段流返回 403，通常仅前 ~60 秒或前 5 MiB 可预览，完整下载会中途中断）。请在面板「设置 → YouTube PO Token」填写有效的 GVS PO Token（或切换干净代理 IP）后重新解析下载。"
		for i := range options {
			if options[i].SizeBytes >= 256<<10 || options[i].SizeBytes <= 0 {
				if options[i].Note != "" {
					options[i].Note += " · "
				}
				options[i].Note += "[受限: Google 匿名 GVS 仅放行前段，完整下载需 PO Token]"
			}
		}
	}
	info.Options = options
	return info, nil
}
