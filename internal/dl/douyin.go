package dl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"nano/internal/mp4"
)

const douyinMobileUA = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.6 Mobile/15E148 Safari/604.1"

var (
	douyinIDPathRe = regexp.MustCompile(`/(?:video|note|slides|share/video|share/note|share/slides)/(\d{10,25})`)
	douyinModalRe  = regexp.MustCompile(`[?&]modal_id=(\d{10,25})`)
)

func isDouyinHost(host string) bool {
	h := strings.ToLower(strings.TrimPrefix(host, "www."))
	switch h {
	case "douyin.com", "v.douyin.com", "m.douyin.com", "iesdouyin.com":
		return true
	}
	return strings.HasSuffix(h, ".douyin.com") || strings.HasSuffix(h, ".iesdouyin.com")
}

func extractDouyinID(raw string) (id string, isNote bool) {
	if m := douyinIDPathRe.FindStringSubmatch(raw); len(m) > 1 {
		id = m[1]
		low := strings.ToLower(raw)
		isNote = strings.Contains(low, "/note/") || strings.Contains(low, "/slides/")
		return id, isNote
	}
	if m := douyinModalRe.FindStringSubmatch(raw); len(m) > 1 {
		return m[1], false
	}
	return "", false
}

func (s *Service) parseDouyin(ctx context.Context, rawURL string) (*MediaInfo, error) {
	client, err := s.client(false)
	if err != nil {
		return nil, err
	}

	awemeID, isNote := extractDouyinID(rawURL)
	// Resolve v.douyin.com short links (or any link missing numeric ID) via redirect.
	if awemeID == "" {
		resolved, rerr := s.resolveRedirectURL(ctx, client, rawURL, douyinMobileUA, 6)
		if rerr == nil && resolved != "" {
			awemeID, isNote = extractDouyinID(resolved)
		}
	}
	if awemeID == "" {
		return nil, errors.New("无法从抖音链接提取作品 ID，请粘贴抖音分享口令、v.douyin.com 短链或 douyin.com/video/链接")
	}

	cfg := s.cfg()
	iesBase := "https://www.iesdouyin.com"
	playBase := "https://aweme.snssdk.com"
	webBase := "https://www.douyin.com"
	if ab := strings.TrimRight(cfg.APIBase, "/"); ab != "" {
		iesBase = ab
		playBase = ab
		webBase = ab
	}

	var item map[string]any
	var lastErr error

	// 1. Primary 0-Cookie method: Mobile share page SSR window._ROUTER_DATA.
	paths := []string{"/share/video/" + awemeID + "/", "/share/note/" + awemeID + "/"}
	if isNote {
		paths = []string{"/share/note/" + awemeID + "/", "/share/video/" + awemeID + "/"}
	}
	for _, p := range paths {
		it, err := fetchDouyinRouterItem(ctx, client, iesBase+p)
		if err == nil && len(it) > 0 {
			item = it
			break
		}
		if err != nil {
			lastErr = err
		}
	}

	// 2. Fallback: Web detail API (especially when user provides DouyinCookie).
	if len(item) == 0 && strings.TrimSpace(cfg.DouyinCookie) != "" {
		if it, err := fetchDouyinWebDetail(ctx, client, webBase, awemeID, strings.TrimSpace(cfg.DouyinCookie)); err == nil && len(it) > 0 {
			item = it
		} else if err != nil && lastErr == nil {
			lastErr = err
		}
	}

	if len(item) == 0 {
		if lastErr != nil {
			return nil, fmt.Errorf("抖音解析失败: %w（作品可能已删除、设为私密或需在设置填入抖音 Cookie）", lastErr)
		}
		return nil, errors.New("抖音返回空作品数据（可能已删除或设为私密）")
	}

	return s.buildDouyinMediaInfo(ctx, client, awemeID, playBase, item), nil
}

func fetchDouyinRouterItem(ctx context.Context, client *http.Client, shareURL string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, shareURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", douyinMobileUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("抖音分享页 HTTP %d", resp.StatusCode)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 3<<20))
	rawJSON, ok := extractDouyinRouterJSON(string(b))
	if !ok {
		return nil, errors.New("抖音分享页未包含 _ROUTER_DATA")
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &root); err != nil {
		return nil, fmt.Errorf("解析抖音 _ROUTER_DATA 失败: %w", err)
	}
	ld := mapAt(root, "loaderData")
	for _, v := range ld {
		vm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if items := sliceAt(vm, "videoInfoRes", "item_list"); len(items) > 0 {
			if it, ok := items[0].(map[string]any); ok {
				return it, nil
			}
		}
		// Some note pages store under noteInfoRes or itemInfo.
		if items := sliceAt(vm, "noteInfoRes", "item_list"); len(items) > 0 {
			if it, ok := items[0].(map[string]any); ok {
				return it, nil
			}
		}
	}
	return nil, errors.New("抖音 _ROUTER_DATA 中 item_list 为空")
}

func extractDouyinRouterJSON(htmlText string) (string, bool) {
	idx := strings.Index(htmlText, "window._ROUTER_DATA")
	if idx < 0 {
		return "", false
	}
	sub := htmlText[idx:]
	eq := strings.IndexByte(sub, '=')
	if eq < 0 {
		return "", false
	}
	sub = strings.TrimSpace(sub[eq+1:])
	end := strings.Index(sub, "</script>")
	if end < 0 {
		return "", false
	}
	raw := strings.TrimSpace(sub[:end])
	raw = strings.TrimSuffix(raw, ";")
	if !strings.HasPrefix(raw, "{") {
		return "", false
	}
	return raw, true
}

func fetchDouyinWebDetail(ctx context.Context, client *http.Client, webBase, awemeID, cookie string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, webBase+"/aweme/v1/web/aweme/detail/?aweme_id="+url.QueryEscape(awemeID), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Referer", "https://www.douyin.com/video/"+awemeID)
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("抖音 Web API HTTP %d", resp.StatusCode)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	detail := mapAt(m, "aweme_detail")
	if len(detail) == 0 {
		return nil, errors.New("抖音 Web API 返回空 aweme_detail")
	}
	return detail, nil
}

func (s *Service) buildDouyinMediaInfo(ctx context.Context, client *http.Client, awemeID, playBase string, item map[string]any) *MediaInfo {
	desc := strings.ReplaceAll(strings.TrimSpace(strAt(item, "desc")), "\n", " ")
	author := strings.TrimSpace(strAt(item, "author", "nickname"))
	title := desc
	if title == "" {
		if author != "" {
			title = author + " 的抖音作品"
		} else {
			title = "抖音作品 " + awemeID
		}
	} else {
		r := []rune(title)
		if len(r) > 72 {
			title = string(r[:72]) + "…"
		}
	}

	durMs := int64(numAt(item, "duration"))
	if durMs <= 0 {
		durMs = int64(numAt(item, "video", "duration"))
	}
	durSec := durMs / 1000
	if durSec == 0 && durMs > 0 {
		durSec = 1
	}

	cover := firstURLFromList(sliceAt(item, "video", "origin_cover", "url_list"))
	if cover == "" {
		cover = firstURLFromList(sliceAt(item, "video", "cover", "url_list"))
	}

	hdr := http.Header{
		"User-Agent": {douyinMobileUA},
		"Accept":     {"*/*"},
	}

	info := &MediaInfo{
		Site:        "douyin",
		ID:          awemeID,
		PageURL:     "https://www.douyin.com/video/" + awemeID,
		Title:       title,
		Uploader:    author,
		DurationSec: durSec,
		Cover:       cover,
		plans:       map[string]optionPlan{},
	}

	// Case A: 图文 / Photo Slide post (images[] non-empty).
	images := sliceAt(item, "images")
	if len(images) > 0 {
		info.PageURL = "https://www.douyin.com/note/" + awemeID
		for i, raw := range images {
			im, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			urls := pickDouyinImageURLs(sliceAt(im, "url_list"))
			if len(urls) == 0 {
				continue
			}
			if info.Cover == "" {
				info.Cover = urls[0]
			}
			ext := "jpg"
			ctype := "image/jpeg"
			if strings.Contains(strings.ToLower(urls[0]), ".webp") {
				ext, ctype = "webp", "image/webp"
			} else if strings.Contains(strings.ToLower(urls[0]), ".png") {
				ext, ctype = "png", "image/png"
			}
			w := int(numAt(im, "width"))
			h := int(numAt(im, "height"))
			dim := ""
			if w > 0 && h > 0 {
				dim = fmt.Sprintf(" (%dx%d)", w, h)
			}
			optID := fmt.Sprintf("img:%d", i+1)
			info.Options = append(info.Options, Option{
				ID:      optID,
				Label:   fmt.Sprintf("[图 %d] 高清无水印原图%s", i+1, dim),
				Kind:    "image",
				Ext:     ext,
				Quality: h,
				Note:    "抖音图文无水印",
			})
			info.plans[optID] = optionPlan{
				directURLs:  urls,
				headers:     hdr,
				filename:    sanitizeTitleExt(fmt.Sprintf("%s [图%d]", title, i+1), ext),
				ext:         ext,
				contentType: ctype,
			}
		}
	} else if vidObj := mapAt(item, "video"); vidObj != nil {
		// Case B: Video post (watermark-free).
		type dyCand struct {
			id      string
			label   string
			codec   string
			urls    []string
			w, h    int
			size    int64
			bitrate int64
			isH265  bool
			note    string
		}
		var cands []dyCand
		seenURL := map[string]bool{}

		// 1. Parse bit_rate[] tiers when present (Web API or rich share payloads).
		for i, raw := range sliceAt(vidObj, "bit_rate") {
			bm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			pa := mapAt(bm, "play_addr")
			urls := douyinNoWMURLs(sliceAt(pa, "url_list"))
			if len(urls) == 0 || seenURL[urls[0]] {
				continue
			}
			seenURL[urls[0]] = true
			w := int(numAt(pa, "width"))
			h := int(numAt(pa, "height"))
			sz := int64(numAt(pa, "data_size"))
			br := int64(numAt(bm, "bit_rate"))
			h265 := numAt(bm, "is_h265") >= 1
			codec := "H.264+AAC"
			if h265 {
				codec = "HEVC+AAC"
			}
			resLbl := formatResLabel(w, h, int(numAt(vidObj, "width")), int(numAt(vidObj, "height")))
			note := "抖音无水印 MP4"
			if br > 0 {
				note = fmt.Sprintf("抖音无水印 MP4 · %d kbps", br/1000)
			}
			cands = append(cands, dyCand{
				id:      fmt.Sprintf("br:%d", i),
				label:   resLbl + " 无水印 · 单文件 MP4",
				codec:   codec,
				urls:    urls,
				w:       w,
				h:       h,
				size:    sz,
				bitrate: br,
				isH265:  h265,
				note:    note,
			})
		}

		// Sort H.264 universal tiers first, then by resolution/bitrate DESC.
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].isH265 != cands[j].isH265 {
				return !cands[i].isH265
			}
			ai, aj := cands[i].w*cands[i].h, cands[j].w*cands[j].h
			if ai != aj {
				return ai > aj
			}
			return cands[i].bitrate > cands[j].bitrate
		})

		// 2. Always offer aweme/v1/play/?video_id=<uri>&ratio=1080p when video URI is present and no bit_rate[] list was returned.
		playAddr := mapAt(vidObj, "play_addr")
		vidURI := strings.TrimSpace(strAt(playAddr, "uri"))
		origW := int(numAt(vidObj, "width"))
		origH := int(numAt(vidObj, "height"))
		if len(cands) == 0 && vidURI != "" {
			u1080 := fmt.Sprintf("%s/aweme/v1/play/?video_id=%s&ratio=1080p&line=0", playBase, url.QueryEscape(vidURI))
			u1080Bak := fmt.Sprintf("%s/aweme/v1/play/?video_id=%s&ratio=1080p&line=1", playBase, url.QueryEscape(vidURI))
			sz1080 := probeStreamTotalSize(ctx, client, u1080, hdr)
			res1080 := "1080P"
			if origW > 0 && origH > 0 {
				res1080 = formatResLabel(origW, origH, 0, 0)
				if !strings.Contains(res1080, "1080") && !strings.Contains(res1080, "4K") {
					res1080 = "1080P 高清"
				}
			}
			cands = append(cands, dyCand{
				id:    "play:1080p",
				label: res1080 + " 无水印 · 单文件 MP4",
				codec: "H.264+AAC",
				urls:  []string{u1080, u1080Bak},
				w:     origW,
				h:     1080,
				size:  sz1080,
				note:  "抖音高清无水印直链 (自带声音)",
			})
			seenURL[u1080] = true

			// Also offer the default play_addr (playwm -> play, usually 720p) as a smaller/backup tier if distinct.
			noWM := douyinNoWMURLs(sliceAt(playAddr, "url_list"))
			if len(noWM) > 0 && !seenURL[noWM[0]] {
				szDef := int64(numAt(playAddr, "data_size"))
				if szDef <= 0 {
					szDef = probeStreamTotalSize(ctx, client, noWM[0], hdr)
				}
				if szDef <= 0 || szDef != sz1080 {
					cands = append(cands, dyCand{
						id:    "play:720p",
						label: "720P 标准无水印 · 单文件 MP4",
						codec: "H.264+AAC",
						urls:  noWM,
						w:     720,
						h:     720,
						size:  szDef,
						note:  "抖音无水印备用档位 (体积更小)",
					})
				}
			}
		} else if len(cands) == 0 {
			// Fallback when play_addr only has url_list without uri.
			noWM := douyinNoWMURLs(sliceAt(playAddr, "url_list"))
			if len(noWM) > 0 {
				sz := int64(numAt(playAddr, "data_size"))
				if sz <= 0 {
					sz = probeStreamTotalSize(ctx, client, noWM[0], hdr)
				}
				cands = append(cands, dyCand{
					id:    "play:default",
					label: formatResLabel(origW, origH, 0, 0) + " 无水印 · 单文件 MP4",
					codec: "H.264+AAC",
					urls:  noWM,
					w:     origW,
					h:     origH,
					size:  sz,
					note:  "抖音无水印 MP4 (自带声音)",
				})
			}
		}

		for _, c := range cands {
			info.Options = append(info.Options, Option{
				ID:        c.id,
				Label:     c.label,
				Kind:      "prog",
				Ext:       "mp4",
				Quality:   c.h,
				Codec:     c.codec,
				SizeBytes: c.size,
				Note:      c.note,
			})
			info.plans[c.id] = optionPlan{
				directURLs:  c.urls,
				headers:     hdr,
				filename:    sanitizeTitleExt(title, "mp4"),
				ext:         "mp4",
				contentType: "video/mp4",
				sizeHint:    c.size,
			}
		}
	}

	// Optional background music / original audio track.
	musicURLs := allURLsFromList(sliceAt(item, "music", "play_url", "url_list"))
	if len(musicURLs) > 0 {
		ext := "mp3"
		ctype := "audio/mpeg"
		if strings.Contains(strings.ToLower(musicURLs[0]), ".m4a") {
			ext, ctype = "m4a", "audio/mp4"
		}
		mTitle := strings.TrimSpace(strAt(item, "music", "title"))
		note := "抖音背景原声"
		if mTitle != "" {
			note = mTitle
		}
		info.Options = append(info.Options, Option{
			ID:    "aonly:music",
			Label: "纯音频 · 原声音乐 (" + ext + ")",
			Kind:  "aonly",
			Ext:   ext,
			Codec: strings.ToUpper(ext),
			Note:  note,
		})
		info.plans["aonly:music"] = optionPlan{
			directURLs:  musicURLs,
			headers:     hdr,
			filename:    sanitizeTitleExt(title, ext),
			ext:         ext,
			contentType: ctype,
		}
	}

	return info
}

func douyinNoWMURLs(list []any) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range list {
		u, ok := raw.(string)
		if !ok {
			continue
		}
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		u = strings.Replace(u, "/playwm/", "/play/", 1)
		u = strings.Replace(u, "playwm", "play", 1)
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

func pickDouyinImageURLs(list []any) []string {
	var jpgs, others []string
	seen := map[string]bool{}
	for _, raw := range list {
		u, ok := raw.(string)
		if !ok {
			continue
		}
		u = strings.TrimSpace(u)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		low := strings.ToLower(u)
		if strings.Contains(low, ".jpeg") || strings.Contains(low, ".jpg") || strings.Contains(low, ".png") {
			jpgs = append(jpgs, u)
		} else {
			others = append(others, u)
		}
	}
	return append(jpgs, others...)
}

func firstURLFromList(list []any) string {
	for _, raw := range list {
		if u, ok := raw.(string); ok && strings.TrimSpace(u) != "" {
			return strings.TrimSpace(u)
		}
	}
	return ""
}

func allURLsFromList(list []any) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range list {
		if u, ok := raw.(string); ok {
			u = strings.TrimSpace(u)
			if u != "" && !seen[u] {
				seen[u] = true
				out = append(out, u)
			}
		}
	}
	return out
}

// probeStreamTotalSize performs a tiny 1-byte Range request (bounded by 4s) to discover the
// exact file size behind a redirect (like Douyin's aweme.snssdk.com/aweme/v1/play/).
func probeStreamTotalSize(ctx context.Context, client *http.Client, rawURL string, hdr http.Header) int64 {
	pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0
	}
	req.Header = hdr.Clone()
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	io.CopyN(io.Discard, resp.Body, 64)
	if resp.StatusCode == http.StatusPartialContent {
		if _, _, total, ok := mp4.ParseContentRange(resp.Header.Get("Content-Range")); ok && total > 0 {
			return total
		}
	}
	if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 {
		return resp.ContentLength
	}
	return 0
}
