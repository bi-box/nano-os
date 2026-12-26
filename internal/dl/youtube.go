package dl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ytClientProfile struct {
	Name       string
	Version    string
	SDK        int
	UA         string
	IsAndroid  bool
	DeviceName string
}

// Ordered fallback matrix verified end-to-end on the Dallas target.
// 2026-12-24 21:45: Google started returning LOGIN_REQUIRED ("Sign in to confirm you're not
// a bot") for every ANDROID_VR profile from the box's egress IP. ANDROID 20.10.38 / 20.05.28
// (SDK 35) return plain URLs (no signatureCipher) for all tested videos and their googlevideo
// media answers Range 206 at 2–5 MB/s, so they lead the matrix; the ANDROID_VR profiles are
// retained as fallbacks in case VR access recovers. ANDROID < 20.05 and IOS return HTTP 400
// FAILED_PRECONDITION, and ANDROID_VR >= 1.64 media answers 403, so those stay excluded.
var ytProfiles = []ytClientProfile{
	{
		Name: "ANDROID", Version: "20.10.38", SDK: 35,
		UA:        "com.google.android.youtube/20.10.38 (Linux; U; Android 15) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID", Version: "20.05.28", SDK: 35,
		UA:        "com.google.android.youtube/20.05.28 (Linux; U; Android 15) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", Version: "1.60.19", SDK: 30,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.60.19 (Linux; U; Android 11) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", Version: "1.61.22", SDK: 30,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.61.22 (Linux; U; Android 11) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", Version: "1.62.20", SDK: 30,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.62.20 (Linux; U; Android 11) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", Version: "1.63.10", SDK: 30,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.63.10 (Linux; U; Android 11) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", Version: "1.63.10", SDK: 32,
		UA:        "com.google.android.apps.youtube.vr.oculus/1.63.10 (Linux; U; Android 12L) gzip",
		IsAndroid: true,
	},
	{
		Name: "ANDROID_VR", Version: "1.60.19", SDK: 32,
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
	}
	bodyMap := map[string]any{
		"context":        map[string]any{"client": c},
		"videoId":        vid,
		"contentCheckOk": true,
		"racyCheckOk":    true,
	}
	if pt := strings.TrimSpace(s.cfg().YouTubePoToken); pt != "" {
		bodyMap["serviceIntegrityDimensions"] = map[string]any{"poToken": pt}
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
	// Go's net/http adds "Accept-Encoding: gzip" automatically; combined with Go's TLS
	// fingerprint Google's Innertube flags ANDROID 20.x as a bot (LOGIN_REQUIRED).
	// Explicit identity keeps the response plain and avoids that check (verified on the
	// Dallas target: 39 plain URLs vs 0 with default gzip).
	req.Header.Set("Accept-Encoding", "identity")
	if ck := strings.TrimSpace(s.cfg().YouTubeCookie); ck != "" {
		req.Header.Set("Cookie", ck)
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

// probeYouTubeQuota checks whether the egress IP is subject to Google's anonymous
// 5 MiB streaming quota (range past 5 MiB answers 403 even with a fresh signature).
func (s *Service) probeYouTubeQuota(ctx context.Context, client *http.Client, mediaURL string, prof ytClientProfile) bool {
	if mediaURL == "" {
		return true
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return true
	}
	req.Header.Set("Range", "bytes=5242880-6291455")
	req.Header.Set("User-Agent", prof.UA)
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return true // never misreport a quota limit on transient network error
	}
	io.CopyN(io.Discard, resp.Body, 64)
	resp.Body.Close()
	// Only a real 206 starting at 5 MiB proves the quota is lifted; a 200 means the
	// CDN ignored Range and must not be treated as a passing probe.
	return resp.StatusCode == http.StatusPartialContent &&
		strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes 5242880-")
}

func ytFirstAudioURL(r *ytPlayerResp) string {
	for _, f := range r.StreamingData.AdaptiveFormats {
		if f.URL != "" && strings.Contains(f.MimeType, "audio/mp4") {
			return f.URL
		}
	}
	return ""
}

func (s *Service) parseYouTube(ctx context.Context, rawURL string) (*MediaInfo, error) {
	vid := ExtractYouTubeID(rawURL)
	if vid == "" {
		return nil, fmt.Errorf("cannot extract YouTube video ID from: %s", rawURL)
	}
	client, err := s.client(false)
	if err != nil {
		return nil, err
	}

	var chosen *ytPlayerResp
	var chosenProf ytClientProfile
	var reasons []string
	for i, prof := range ytProfiles {
		// When both ANDROID 20.x profiles are blocked by Google's bot challenge, the legacy
		// ANDROID_VR profiles are blocked too. Stop early instead of hammering the egress IP.
		if i >= 2 && len(reasons) >= 2 {
			allBot := true
			for _, rsn := range reasons {
				if !strings.Contains(rsn, "LOGIN_REQUIRED") {
					allBot = false
					break
				}
			}
			if allBot {
				break
			}
		}
		// Google intermittently answers the ANDROID 20.x player API with LOGIN_REQUIRED
		// or hands out signed URLs that return 403. Retry transient challenges on the
		// leading profiles before falling through.
		attempts := 1
		if prof.Name == "ANDROID" {
			attempts = 3
		}
		var lastReason string
		for a := 0; a < attempts; a++ {
			r, err := s.requestYouTube(ctx, client, vid, prof)
			retryable := false
			if err != nil {
				lastReason = prof.Name + ": " + err.Error()
				retryable = true
			} else {
				usable := 0
				for _, f := range append(append([]ytFormat(nil), r.StreamingData.Formats...), r.StreamingData.AdaptiveFormats...) {
					if f.URL != "" {
						usable++
					}
				}
				if r.PlayabilityStatus.Status == "OK" && usable > 0 {
					if s.probeYouTubeMediaURL(ctx, client, ytFirstAudioURL(r), prof) {
						chosen, chosenProf = r, prof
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
				case <-time.After(time.Duration(a+1) * 350 * time.Millisecond):
				}
				continue
			}
			break
		}
		reasons = append(reasons, lastReason)
		if chosen != nil {
			break
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("YouTube 暂时被 Google 风控（当前出口 IP 触发 bot 校验或签名 403），通常 1–2 分钟后自动恢复，请稍后重试；也可在设置中填写 YouTube Cookie: %s", strings.Join(reasons, "; "))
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
		info.plans[o.ID] = p
		options = append(options, o)
	}

	// Progressive formats (have audio built in).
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
			Note:      "无需合并，进度条可直接拖动",
		}, optionPlan{
			directURLs:  []string{f.URL},
			headers:     headers,
			filename:    sanitizeTitleExt(fmt.Sprintf("%s [%s]", info.Title, ql), "mp4"),
			ext:         "mp4",
			contentType: "video/mp4",
			sizeHint:    f.lengthBytes(),
		})
	}

	// Collect MP4 adaptive video formats (H.264/avc1, VP9/vp09, AV1/av01) so 1440p/2160p (4K)
	// streams are exposed alongside universal 1080p H.264. Sorted by resolution, fps, codec
	// compatibility (avc1 > vp09 > av01), then bitrate descending.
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
		if mp4Videos[i].Height != mp4Videos[j].Height {
			return mp4Videos[i].Height > mp4Videos[j].Height
		}
		if mp4Videos[i].FPS != mp4Videos[j].FPS {
			return mp4Videos[i].FPS > mp4Videos[j].FPS
		}
		_, ri, _ := ytCodecRank(mp4Videos[i].MimeType)
		_, rj, _ := ytCodecRank(mp4Videos[j].MimeType)
		if ri != rj {
			return ri > rj
		}
		return mp4Videos[i].Bitrate > mp4Videos[j].Bitrate
	})

	for _, f := range mp4Videos {
		codecName, _, _ := ytCodecRank(f.MimeType)
		ql := f.QualityLabel
		if ql == "" {
			ql = fmt.Sprintf("%dp", f.Height)
		}
		if f.FPS > 30 && !strings.Contains(ql, strconv.Itoa(f.FPS)) {
			ql = fmt.Sprintf("%dp%d", f.Height, f.FPS)
		}
		noteMux := "边下边封装，不占服务器硬盘"
		if codecName != "H.264" {
			noteMux = "高画质 " + codecName + "（需播放器支持）· 边下边封装"
		}
		// Muxed with best AAC audio (only offer mux if we have AAC audio).
		if bestAAC != nil {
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
		// Video-only stream option (for external editors).
		idV := fmt.Sprintf("vonly:%d", f.Itag)
		addOpt(Option{
			ID:        idV,
			Label:     fmt.Sprintf("%s · 纯视频流 %s (无声)", ql, codecName),
			Kind:      "vonly",
			Ext:       "mp4",
			Quality:   f.Height,
			Codec:     codecName,
			SizeBytes: f.lengthBytes(),
			Note:      "不含音轨",
		}, optionPlan{
			directURLs:  []string{f.URL},
			headers:     headers,
			filename:    sanitizeTitleExt(fmt.Sprintf("%s [%s %s] 纯视频", info.Title, ql, codecName), "mp4"),
			ext:         "mp4",
			contentType: "video/mp4",
			sizeHint:    f.lengthBytes(),
		})
	}

	// Audio-only m4a formats.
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

	if len(options) == 0 {
		return nil, errors.New("YouTube 返回了播放状态但没有可直连的 H.264/VP9/AV1 MP4 格式")
	}
	// Surface Google's anonymous 5 MiB quota before the user downloads and ends up with
	// a truncated fMP4 that plays audio but loses the video track.
	quotaOK := true
	if s.cfg().APIBase == "" && len(mp4Videos) > 0 {
		quotaOK = s.probeYouTubeQuota(ctx, client, mp4Videos[0].URL, chosenProf)
		if quotaOK && len(mp4Videos) > 1 {
			quotaOK = s.probeYouTubeQuota(ctx, client, mp4Videos[1].URL, chosenProf)
		}
	}
	if !quotaOK {
		info.Warning = "当前 YouTube 出口被 Google 匿名风控限制：单个视频流仅前 5 MiB 可用，高清合并流会中途断裂（画面丢失、只剩声音）。请在面板「设置 → YouTube Cookie」填写你自己的 Cookie 解锁，或改选 360p 及以下低清档。"
		for i := range options {
			if (options[i].Kind == "mux" || options[i].Kind == "vonly") && options[i].SizeBytes > 5<<20 {
				if options[i].Note != "" {
					options[i].Note += " · "
				}
				options[i].Note += "[受限: 当前出口 5 MiB 配额，可能只剩声音]"
			}
		}
	}
	info.Options = options
	return info, nil
}
