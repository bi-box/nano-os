package dl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	igWebAppID       = "936619743392459"
	igASBDID         = "359341"
	igDocIDLoggedOut = "27130156389949648"
	igDocIDPostLoad  = "8845758582119845"
)

var (
	igShortcodeRe = regexp.MustCompile(`/(?:p|reel|reels|tv)/([A-Za-z0-9_-]{5,45})`)
	igShareRe     = regexp.MustCompile(`/share/(?:(?:p|reel|reels|tv)/)?([A-Za-z0-9_-]{5,45})`)
	igStoryRe     = regexp.MustCompile(`/stories/([^/?#]+)(?:/(\d+))?`)
	igEqmcRe      = regexp.MustCompile(`<script[^>]*id="__eqmc"[^>]*>(\{[^<]+\})</script>`)
	igLSDRe       = regexp.MustCompile(`\["LSD",\[\],\{"token":"([^"]+)"`)
	igEmbedInitRe = regexp.MustCompile(`"init",\[\],\[(\{.*?\})\]\],`)
	igDashRepRe   = regexp.MustCompile(`(?s)<Representation\b([^>]*)>(.*?)</Representation>`)
	igBaseURLRe   = regexp.MustCompile(`(?s)<BaseURL[^>]*>([^<]+)</BaseURL>`)
	igMPDDurRe    = regexp.MustCompile(`mediaPresentationDuration="([^"]+)"`)
	igAttrRe      = regexp.MustCompile(`([A-Za-z0-9_:.-]+)="([^"]*)"`)
	igISO8601Re   = regexp.MustCompile(`PT(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?`)
)

func isInstagramHost(host string) bool {
	h := strings.ToLower(strings.TrimPrefix(host, "www."))
	h = strings.TrimPrefix(h, "m.")
	switch h {
	case "instagram.com", "instagr.am", "ddinstagram.com", "kkinstagram.com", "vxinstagram.com":
		return true
	}
	return false
}

func extractIGShortcode(raw string) string {
	if igShareRe.MatchString(raw) {
		return ""
	}
	if m := igShortcodeRe.FindStringSubmatch(raw); len(m) > 1 {
		return m[1]
	}
	return ""
}

func igShortcodeToPK(sc string) string {
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	if len(sc) > 28 {
		sc = sc[:len(sc)-28]
	}
	n := big.NewInt(0)
	base := big.NewInt(64)
	for i := 0; i < len(sc); i++ {
		idx := strings.IndexByte(alpha, sc[i])
		if idx < 0 {
			continue
		}
		n.Mul(n, base)
		n.Add(n, big.NewInt(int64(idx)))
	}
	return n.String()
}

type igDashStream struct {
	URL           string
	MimeType      string
	Codecs        string
	Width         int
	Height        int
	Bandwidth     int64
	ContentLength int64
	QualityLabel  string
}

func parseIGDashMPD(mpd string) (durSec int64, videos []igDashStream, audios []igDashStream) {
	if m := igMPDDurRe.FindStringSubmatch(mpd); len(m) > 1 {
		durSec = parseISO8601Duration(m[1])
	}
	for _, rep := range igDashRepRe.FindAllStringSubmatch(mpd, -1) {
		attrs := map[string]string{}
		for _, am := range igAttrRe.FindAllStringSubmatch(rep[1], -1) {
			attrs[am[1]] = am[2]
		}
		bm := igBaseURLRe.FindStringSubmatch(rep[2])
		if len(bm) < 2 {
			continue
		}
		u := strings.TrimSpace(html.UnescapeString(bm[1]))
		if u == "" {
			continue
		}
		mimeType := strings.ToLower(attrs["mimeType"])
		codecs := attrs["codecs"]
		w, _ := strconv.Atoi(attrs["width"])
		h, _ := strconv.Atoi(attrs["height"])
		bw, _ := strconv.ParseInt(attrs["bandwidth"], 10, 64)
		clen, _ := strconv.ParseInt(attrs["FBContentLength"], 10, 64)
		st := igDashStream{
			URL:           u,
			MimeType:      mimeType,
			Codecs:        codecs,
			Width:         w,
			Height:        h,
			Bandwidth:     bw,
			ContentLength: clen,
			QualityLabel:  attrs["FBQualityLabel"],
		}
		lowC := strings.ToLower(codecs)
		if strings.HasPrefix(mimeType, "audio/") || strings.Contains(lowC, "mp4a") || strings.Contains(lowC, "opus") {
			audios = append(audios, st)
		} else if strings.HasPrefix(mimeType, "video/") || w > 0 || strings.Contains(lowC, "avc") || strings.Contains(lowC, "vp09") || strings.Contains(lowC, "av01") || strings.Contains(lowC, "hev") || strings.Contains(lowC, "hvc") {
			videos = append(videos, st)
		}
	}
	sort.Slice(videos, func(i, j int) bool {
		ai, aj := videos[i].Width*videos[i].Height, videos[j].Width*videos[j].Height
		if ai != aj {
			return ai > aj
		}
		return videos[i].Bandwidth > videos[j].Bandwidth
	})
	sort.Slice(audios, func(i, j int) bool { return audios[i].Bandwidth > audios[j].Bandwidth })
	return durSec, videos, audios
}

func parseISO8601Duration(s string) int64 {
	m := igISO8601Re.FindStringSubmatch(s)
	if len(m) < 4 {
		return 0
	}
	var total float64
	if m[1] != "" {
		h, _ := strconv.ParseFloat(m[1], 64)
		total += h * 3600
	}
	if m[2] != "" {
		mn, _ := strconv.ParseFloat(m[2], 64)
		total += mn * 60
	}
	if m[3] != "" {
		sc, _ := strconv.ParseFloat(m[3], 64)
		total += sc
	}
	if total > 0 && total < 1 {
		return 1
	}
	return int64(total + 0.5)
}

func (s *Service) igClient(dialNetwork string, allowH2 bool) (*http.Client, error) {
	c, err := s.clientWithOpts(false, dialNetwork, allowH2)
	if err != nil {
		return nil, err
	}
	jar, _ := cookiejar.New(nil)
	c.Jar = jar
	return c, nil
}

func (s *Service) parseInstagram(ctx context.Context, rawURL string) (*MediaInfo, error) {
	cfg := s.cfg()
	base := "https://www.instagram.com"
	allowH2 := true
	if ab := strings.TrimRight(cfg.APIBase, "/"); ab != "" {
		base = ab
		allowH2 = false
	}

	// Resolve /share/... redirect using curl UA (Instagram returns HTML instead of 302 to browser UAs).
	if igShareRe.MatchString(rawURL) {
		if c, err := s.igClient("", allowH2); err == nil {
			if resolved, rerr := s.resolveRedirectURL(ctx, c, rawURL, "curl/7.88.1", 5); rerr == nil && resolved != "" {
				rawURL = resolved
			}
		}
	}

	// Handle Stories URLs (/stories/<user>/<id>) when InstagramCookie is provided.
	if sm := igStoryRe.FindStringSubmatch(rawURL); len(sm) >= 2 {
		return s.parseInstagramStory(ctx, base, allowH2, rawURL, sm[1], sm[2])
	}

	sc := extractIGShortcode(rawURL)
	if sc == "" {
		return nil, errors.New("无法从 Instagram 链接提取帖子/Reels 短码，请粘贴 /p/、/reel/、/reels/、/tv/ 或 /share/ 链接")
	}
	pk := igShortcodeToPK(sc)
	cookie := strings.TrimSpace(cfg.InstagramCookie)

	// Meta heavily rate-limits datacenter IPv6 ranges while permitting IPv4 over HTTP/2.
	// Try IPv4 first, then IPv6 when connecting directly; when proxy or test APIBase is set, use default.
	networks := []string{""}
	if cfg.ProxyURL == "" && cfg.APIBase == "" {
		networks = []string{"tcp4", "tcp6"}
	}

	var lastErr error
	var gatedErr string
	for _, netName := range networks {
		c, err := s.igClient(netName, allowH2)
		if err != nil {
			lastErr = err
			continue
		}

		// 1. Authenticated Web/Mobile API if user configured Instagram Cookie with sessionid.
		if cookie != "" && extractCookieVal(cookie, "sessionid") != "" {
			if prod, err := fetchIGMediaInfoAuth(ctx, c, base, pk, cookie); err == nil && prod != nil {
				info := buildIGMediaInfo(sc, rawURL, prod, netName, allowH2)
				if len(info.Options) > 0 {
					return info, nil
				}
			} else if err != nil {
				lastErr = err
			}
		}

		// 2. Logged-out 0-cookie primary: GET / -> get_ruling_for_content -> POST /api/graphql (doc_id 27130156389949648).
		prod, gated, err := fetchIGLoggedOutGraphQL(ctx, c, base, sc, pk)
		if err == nil && prod != nil {
			info := buildIGMediaInfo(sc, rawURL, prod, netName, allowH2)
			if len(info.Options) > 0 {
				return info, nil
			}
		}
		if gated != "" {
			gatedErr = gated
		}
		if err != nil {
			lastErr = err
		}

		// 3. Fallback: /p/<sc>/embed/captioned/ HTML extraction.
		if scMedia, err := fetchIGEmbedMedia(ctx, c, base, sc); err == nil && scMedia != nil {
			info := buildIGShortcodeMediaInfo(sc, rawURL, scMedia, netName, allowH2)
			if len(info.Options) > 0 {
				return info, nil
			}
		}
	}

	if gatedErr != "" {
		return nil, errors.New(gatedErr)
	}
	if len(sc) > 28 && cookie == "" {
		return nil, errors.New("该 Instagram 帖子为私密/仅关注可见内容，请在面板「设置 → Instagram Cookie」填写含 sessionid 的 Cookie 后重试")
	}
	if lastErr != nil {
		return nil, fmt.Errorf("Instagram 解析失败: %w（若服务器 IP 被 Meta 限流或帖子需登录，请在「设置 → Instagram Cookie」填入 sessionid Cookie 或切换下载代理）", lastErr)
	}
	return nil, errors.New("Instagram 返回空媒体数据，请在「设置 → Instagram Cookie」填入有效 Cookie 后重试")
}

func (s *Service) parseInstagramStory(ctx context.Context, base string, allowH2 bool, rawURL, username, storyID string) (*MediaInfo, error) {
	cookie := strings.TrimSpace(s.cfg().InstagramCookie)
	if cookie == "" || extractCookieVal(cookie, "sessionid") == "" {
		return nil, errors.New("Instagram Stories 必须登录才能获取，请在面板「设置 → Instagram Cookie」填写含 sessionid 的 Cookie 后重试")
	}
	netName := ""
	if s.cfg().ProxyURL == "" && s.cfg().APIBase == "" {
		netName = "tcp4"
	}
	c, err := s.igClient(netName, allowH2)
	if err != nil {
		return nil, err
	}
	var reelTarget string
	if strings.EqualFold(username, "highlights") {
		if storyID == "" {
			return nil, errors.New("Instagram Highlight 链接缺少编号")
		}
		reelTarget = "highlight:" + storyID
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/users/web_profile_info/?username="+url.QueryEscape(username), nil)
		if err != nil {
			return nil, err
		}
		applyIGAuthHeaders(req, base, cookie)
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		resp.Body.Close()
		var prof map[string]any
		_ = json.Unmarshal(b, &prof)
		uid := strAt(prof, "data", "user", "id")
		if uid == "" {
			return nil, fmt.Errorf("无法获取 Instagram 用户 @%s 编号（Cookie 可能已失效）", username)
		}
		reelTarget = uid
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/feed/reels_media/?reel_ids="+url.QueryEscape(reelTarget), nil)
	if err != nil {
		return nil, err
	}
	applyIGAuthHeaders(req, base, cookie)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Instagram Story API HTTP %d", resp.StatusCode)
	}
	var res map[string]any
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, err
	}
	reel := mapAt(res, "reels", reelTarget)
	items := sliceAt(reel, "items")
	if len(items) == 0 {
		return nil, errors.New("未找到可用的 Instagram Story（可能已过期或无权查看）")
	}
	// If a specific story ID was requested, try matching it first; otherwise expose as carousel.
	if storyID != "" && !strings.EqualFold(username, "highlights") {
		for _, raw := range items {
			im, ok := raw.(map[string]any)
			if ok && (strAt(im, "pk") == storyID || strings.HasPrefix(strAt(im, "id"), storyID+"_")) {
				return buildIGMediaInfo(storyID, rawURL, im, netName, allowH2), nil
			}
		}
	}
	synthetic := map[string]any{
		"user":           mapAt(reel, "user"),
		"title":          firstNonEmpty(strAt(reel, "title"), "Story by "+username),
		"carousel_media": items,
	}
	id := storyID
	if id == "" {
		id = username
	}
	return buildIGMediaInfo(id, rawURL, synthetic, netName, allowH2), nil
}

func applyIGAuthHeaders(req *http.Request, base, cookie string) {
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("X-IG-App-ID", igWebAppID)
	req.Header.Set("X-ASBD-ID", igASBDID)
	req.Header.Set("X-IG-WWW-Claim", "0")
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	req.Header.Set("Cookie", cookie)
	if csrf := extractCookieVal(cookie, "csrftoken"); csrf != "" {
		req.Header.Set("X-CSRFToken", csrf)
	}
}

func fetchIGMediaInfoAuth(ctx context.Context, c *http.Client, base, pk, cookie string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/media/"+url.PathEscape(pk)+"/info/", nil)
	if err != nil {
		return nil, err
	}
	applyIGAuthHeaders(req, base, cookie)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("IG media info HTTP %d", resp.StatusCode)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	items := sliceAt(m, "items")
	if len(items) == 0 {
		return nil, errors.New("IG media info empty")
	}
	prod, _ := items[0].(map[string]any)
	return prod, nil
}

func fetchIGLoggedOutGraphQL(ctx context.Context, c *http.Client, base, sc, pk string) (map[string]any, string, error) {
	// Step 1: GET / to extract LSD token.
	var lsd string
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/", nil); err == nil {
		req.Header.Set("User-Agent", browserUA)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")
		if resp, err := c.Do(req); err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
			resp.Body.Close()
			s := string(b)
			if m := igEqmcRe.FindStringSubmatch(s); len(m) > 1 {
				var eq map[string]any
				if json.Unmarshal([]byte(m[1]), &eq) == nil {
					lsd, _ = eq["l"].(string)
				}
			}
			if lsd == "" {
				if m := igLSDRe.FindStringSubmatch(s); len(m) > 1 {
					lsd = m[1]
				}
			}
		}
	}
	if lsd == "" {
		lsd = "AVqbxe3J_YA"
	}

	// Step 2: GET get_ruling_for_content to receive csrftoken cookie and check age/region gates.
	var gatedMsg string
	rulingURL := fmt.Sprintf("%s/api/v1/web/get_ruling_for_content/?content_type=MEDIA&target_id=%s", base, url.QueryEscape(pk))
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, rulingURL, nil); err == nil {
		req.Header.Set("User-Agent", browserUA)
		req.Header.Set("X-IG-App-ID", igWebAppID)
		req.Header.Set("X-ASBD-ID", igASBDID)
		req.Header.Set("X-IG-WWW-Claim", "0")
		req.Header.Set("Origin", base)
		req.Header.Set("Accept", "*/*")
		if resp, err := c.Do(req); err == nil {
			rb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			var rm map[string]any
			if json.Unmarshal(rb, &rm) == nil {
				t := strings.TrimSpace(strAt(rm, "title"))
				d := strings.TrimSpace(strAt(rm, "description"))
				if strings.Contains(strings.ToLower(t), "restricted") {
					gatedMsg = fmt.Sprintf("该 Instagram 内容受限制 (%s)；请在面板「设置 → Instagram Cookie」填写含 sessionid 的 Cookie 后重试", firstNonEmpty(d, t))
				}
			}
		}
	}

	var csrf string
	if uBase, err := url.Parse(base + "/"); err == nil && c.Jar != nil {
		for _, ck := range c.Jar.Cookies(uBase) {
			if ck.Name == "csrftoken" {
				csrf = ck.Value
				break
			}
		}
	}

	// Step 3: POST /api/graphql with PolarisLoggedOutDesktopWWWPostRootContentQuery.
	postGQL := func(friendly, docID, vars string) (map[string]any, error) {
		form := url.Values{}
		form.Set("lsd", lsd)
		form.Set("fb_api_caller_class", "RelayModern")
		form.Set("fb_api_req_friendly_name", friendly)
		form.Set("server_timestamps", "true")
		form.Set("variables", vars)
		form.Set("doc_id", docID)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/graphql", strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", browserUA)
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-IG-App-ID", igWebAppID)
		req.Header.Set("X-ASBD-ID", igASBDID)
		req.Header.Set("X-IG-WWW-Claim", "0")
		req.Header.Set("X-FB-Friendly-Name", friendly)
		req.Header.Set("X-FB-LSD", lsd)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Sec-Fetch-Dest", "empty")
		req.Header.Set("Origin", base)
		req.Header.Set("Referer", fmt.Sprintf("%s/p/%s/", base, sc))
		if csrf != "" {
			req.Header.Set("X-CSRFToken", csrf)
		}
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("IG GraphQL HTTP %d", resp.StatusCode)
		}
		var out map[string]any
		if err := json.Unmarshal(b, &out); err != nil {
			return nil, errors.New("IG GraphQL returned non-JSON response")
		}
		if errs := sliceAt(out, "errors"); len(errs) > 0 {
			if em, ok := errs[0].(map[string]any); ok {
				if msg := strAt(em, "message"); msg != "" {
					return nil, errors.New("IG GraphQL: " + msg)
				}
			}
		}
		return out, nil
	}

	out, err := postGQL("PolarisLoggedOutDesktopWWWPostRootContentQuery", igDocIDLoggedOut, fmt.Sprintf(`{"media_id":%q}`, pk))
	if err == nil {
		if prod := mapAt(out, "data", "xig_polaris_media", "if_not_gated_logged_out"); len(prod) > 0 {
			return prod, "", nil
		}
	}

	// Secondary GraphQL fallback: PolarisPostActionLoadPostQueryQuery -> xdt_shortcode_media.
	if out2, err2 := postGQL("PolarisPostActionLoadPostQueryQuery", igDocIDPostLoad,
		fmt.Sprintf(`{"shortcode":%q,"fetch_tagged_user_count":null,"hoisted_comment_id":null,"hoisted_reply_id":null}`, sc)); err2 == nil {
		if sm := mapAt(out2, "data", "xdt_shortcode_media"); len(sm) > 0 {
			return convertShortcodeMediaToProduct(sm), "", nil
		}
	}

	if gatedMsg != "" {
		return nil, gatedMsg, errors.New(gatedMsg)
	}
	if err != nil {
		return nil, "", err
	}
	return nil, "", errors.New("IG GraphQL 未返回媒体内容")
}

func fetchIGEmbedMedia(ctx context.Context, c *http.Client, base, sc string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/p/%s/embed/captioned/", base, sc), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("IG embed HTTP %d", resp.StatusCode)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	m := igEmbedInitRe.FindSubmatch(b)
	if len(m) < 2 {
		return nil, errors.New("IG embed init data not found")
	}
	var outer map[string]any
	if err := json.Unmarshal(m[1], &outer); err != nil {
		return nil, err
	}
	ctxStr, _ := outer["contextJSON"].(string)
	if ctxStr == "" {
		return nil, errors.New("IG embed missing contextJSON")
	}
	var inner map[string]any
	if err := json.Unmarshal([]byte(ctxStr), &inner); err != nil {
		return nil, err
	}
	if sm := mapAt(inner, "gql_data", "shortcode_media"); len(sm) > 0 {
		return sm, nil
	}
	if sm := mapAt(inner, "gql_data", "xdt_shortcode_media"); len(sm) > 0 {
		return sm, nil
	}
	return nil, errors.New("IG embed has no gql_data")
}

func convertShortcodeMediaToProduct(sm map[string]any) map[string]any {
	prod := map[string]any{
		"title":           strAt(sm, "title"),
		"video_duration":  numAt(sm, "video_duration"),
		"original_width":  numAt(sm, "dimensions", "width"),
		"original_height": numAt(sm, "dimensions", "height"),
	}
	if owner := mapAt(sm, "owner"); owner != nil {
		prod["user"] = map[string]any{
			"username":  strAt(owner, "username"),
			"full_name": strAt(owner, "full_name"),
		}
	}
	if edges := sliceAt(sm, "edge_media_to_caption", "edges"); len(edges) > 0 {
		if e0, ok := edges[0].(map[string]any); ok {
			if txt := strAt(e0, "node", "text"); txt != "" {
				prod["caption"] = map[string]any{"text": txt}
			}
		}
	}
	if vu := strAt(sm, "video_url"); vu != "" {
		prod["video_versions"] = []any{
			map[string]any{
				"url":    vu,
				"width":  numAt(sm, "dimensions", "width"),
				"height": numAt(sm, "dimensions", "height"),
			},
		}
	}
	if du := strAt(sm, "display_url"); du != "" {
		prod["image_versions2"] = map[string]any{
			"candidates": []any{
				map[string]any{
					"url":    du,
					"width":  numAt(sm, "dimensions", "width"),
					"height": numAt(sm, "dimensions", "height"),
				},
			},
		}
	}
	if edges := sliceAt(sm, "edge_sidecar_to_children", "edges"); len(edges) > 0 {
		var items []any
		for _, e := range edges {
			if em, ok := e.(map[string]any); ok {
				if node := mapAt(em, "node"); node != nil {
					items = append(items, convertShortcodeMediaToProduct(node))
				}
			}
		}
		if len(items) > 0 {
			prod["carousel_media"] = items
		}
	}
	return prod
}

func buildIGShortcodeMediaInfo(sc, rawURL string, sm map[string]any, dialNet string, allowH2 bool) *MediaInfo {
	return buildIGMediaInfo(sc, rawURL, convertShortcodeMediaToProduct(sm), dialNet, allowH2)
}

func buildIGMediaInfo(sc, rawURL string, prod map[string]any, dialNet string, allowH2 bool) *MediaInfo {
	username := strAt(prod, "user", "username")
	fullName := strAt(prod, "user", "full_name")
	uploader := fullName
	if username != "" {
		if uploader != "" && uploader != username {
			uploader += " (@" + username + ")"
		} else {
			uploader = "@" + username
		}
	}
	caption := strings.ReplaceAll(strings.TrimSpace(strAt(prod, "caption", "text")), "\n", " ")
	title := firstNonEmpty(strAt(prod, "title"), caption)
	if title == "" {
		if username != "" {
			title = "Instagram @" + username + " (" + sc + ")"
		} else {
			title = "Instagram " + sc
		}
	} else {
		r := []rune(title)
		if len(r) > 72 {
			title = string(r[:72]) + "…"
		}
	}

	hdr := http.Header{
		"User-Agent": {browserUA},
		"Referer":    {"https://www.instagram.com/"},
		"Accept":     {"*/*"},
	}

	info := &MediaInfo{
		Site:        "instagram",
		ID:          sc,
		PageURL:     rawURL,
		Title:       title,
		Uploader:    uploader,
		DurationSec: int64(numAt(prod, "video_duration") + 0.5),
		Cover:       igBestImageURL(prod),
		plans:       map[string]optionPlan{},
	}

	addItem := func(idx int, multi bool, item map[string]any) {
		prefix := ""
		fileSuffix := ""
		if multi {
			prefix = fmt.Sprintf("[项 %d] ", idx)
			fileSuffix = fmt.Sprintf(" [%d]", idx)
		}
		origW := int(numAt(item, "original_width"))
		origH := int(numAt(item, "original_height"))
		itemDur := int64(numAt(item, "video_duration") + 0.5)

		// Collect progressive video_versions (deduplicated by URL).
		type igProg struct {
			url  string
			w, h int
		}
		var progs []igProg
		seenURL := map[string]bool{}
		for _, raw := range sliceAt(item, "video_versions") {
			vm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			vu := strings.TrimSpace(strAt(vm, "url"))
			if vu == "" || seenURL[vu] {
				continue
			}
			seenURL[vu] = true
			progs = append(progs, igProg{
				url: vu,
				w:   int(numAt(vm, "width")),
				h:   int(numAt(vm, "height")),
			})
		}
		sort.Slice(progs, func(i, j int) bool { return progs[i].w*progs[i].h > progs[j].w*progs[j].h })

		// Parse optional video_dash_manifest for exact duration, high-res H.264+AAC mux, and audio-only.
		var dashDur int64
		var dashVids, dashAuds []igDashStream
		if mpd := strAt(item, "video_dash_manifest"); mpd != "" {
			dashDur, dashVids, dashAuds = parseIGDashMPD(mpd)
			if dashDur > itemDur {
				itemDur = dashDur
			}
		}
		if itemDur > info.DurationSec {
			info.DurationSec = itemDur
		}

		// Pick best H.264 DASH video (fallback to first video if non-H.264 only) + best AAC audio.
		var bestDashV *igDashStream
		for i := range dashVids {
			if strings.Contains(strings.ToLower(dashVids[i].Codecs), "avc") || dashVids[i].Codecs == "" {
				bestDashV = &dashVids[i]
				break
			}
		}
		if bestDashV == nil && len(dashVids) > 0 {
			bestDashV = &dashVids[0]
		}
		var bestDashA *igDashStream
		if len(dashAuds) > 0 {
			bestDashA = &dashAuds[0]
		}

		// Build DASH option (if present) and progressive option(s), then order so universal
		// H.264+AAC (全平台兼容) is ALWAYS placed first — preventing stock Windows players from
		// hitting VP9/AV1/HEVC audio-only playback by default.
		var dashOpt *Option
		var dashPlan optionPlan
		dashIsUniversal := false
		hasAudio, _ := item["has_audio"].(bool)

		if bestDashV != nil {
			resLbl := formatResLabel(bestDashV.Width, bestDashV.Height, origW, origH)
			estSize := bestDashV.ContentLength
			if bestDashA != nil && bestDashA.ContentLength > 0 && estSize > 0 {
				estSize += bestDashA.ContentLength
			}
			if estSize <= 0 && itemDur > 0 && bestDashV.Bandwidth > 0 {
				bw := bestDashV.Bandwidth
				if bestDashA != nil {
					bw += bestDashA.Bandwidth
				}
				estSize = bw * itemDur / 8
			}
			vCodec := "H.264"
			lowC := strings.ToLower(bestDashV.Codecs)
			switch {
			case strings.Contains(lowC, "vp09") || strings.Contains(lowC, "vp9"):
				vCodec = "VP9"
			case strings.Contains(lowC, "av01"):
				vCodec = "AV1"
			case strings.Contains(lowC, "hev") || strings.Contains(lowC, "hvc"):
				vCodec = "HEVC"
			}
			if bestDashA != nil {
				optID := fmt.Sprintf("mux:%d", idx)
				note := "Instagram 高码率 DASH 音视频实时合并"
				if bestDashV.Bandwidth > 0 {
					note = fmt.Sprintf("Instagram 高清 DASH · %d kbps", bestDashV.Bandwidth/1000)
				}
				dashOpt = &Option{
					ID:        optID,
					Label:     prefix + resLbl + " 高清 · " + vCodec + "+AAC MP4 实时合并",
					Kind:      "mux",
					Ext:       "mp4",
					Quality:   bestDashV.Height,
					Codec:     vCodec + "+AAC",
					SizeBytes: estSize,
					Note:      note,
				}
				dashPlan = optionPlan{
					videoURLs:   []string{bestDashV.URL},
					audioURLs:   []string{bestDashA.URL},
					headers:     hdr,
					filename:    sanitizeTitleExt(title+fileSuffix+" ["+resLbl+"]", "mp4"),
					ext:         "mp4",
					contentType: "video/mp4",
					sizeHint:    estSize,
					dialNetwork: dialNet,
					allowH2:     allowH2,
				}
				dashIsUniversal = (vCodec == "H.264")
			} else if !hasAudio || len(progs) == 0 {
				// Silent clip (no audio track at all) or no progressive fallback: direct high-res MP4.
				optID := fmt.Sprintf("dash:%d", idx)
				note := "Instagram 高清原画 MP4 (原视频无音轨)"
				if bestDashV.Bandwidth > 0 {
					note = fmt.Sprintf("Instagram 高清原画 MP4 (无音轨) · %d kbps", bestDashV.Bandwidth/1000)
				}
				dashOpt = &Option{
					ID:        optID,
					Label:     prefix + resLbl + " 高清原画 · 单文件 MP4",
					Kind:      "prog",
					Ext:       "mp4",
					Quality:   bestDashV.Height,
					Codec:     vCodec,
					SizeBytes: estSize,
					Note:      note,
				}
				dashPlan = optionPlan{
					directURLs:  []string{bestDashV.URL},
					headers:     hdr,
					filename:    sanitizeTitleExt(title+fileSuffix+" ["+resLbl+"]", "mp4"),
					ext:         "mp4",
					contentType: "video/mp4",
					sizeHint:    estSize,
					dialNetwork: dialNet,
					allowH2:     allowH2,
				}
				dashIsUniversal = (vCodec == "H.264")
			}
		}

		appendProgs := func() {
			for j, pv := range progs {
				resLbl := "标准单文件"
				if pv.w > 0 && pv.h > 0 {
					resLbl = formatResLabel(pv.w, pv.h, 0, 0)
				} else if bestDashV == nil && origW > 0 && origH > 0 {
					resLbl = formatResLabel(origW, origH, 0, 0)
				}
				optID := fmt.Sprintf("prog:%d:%d", idx, j)
				info.Options = append(info.Options, Option{
					ID:      optID,
					Label:   prefix + resLbl + " · 单文件 MP4 (自带声音)",
					Kind:    "prog",
					Ext:     "mp4",
					Quality: pv.h,
					Codec:   "H.264+AAC",
					Note:    "Instagram 单文件直链 (支持快进)",
				})
				info.plans[optID] = optionPlan{
					directURLs:  []string{pv.url},
					headers:     hdr,
					filename:    sanitizeTitleExt(title+fileSuffix+" ["+resLbl+"]", "mp4"),
					ext:         "mp4",
					contentType: "video/mp4",
					dialNetwork: dialNet,
					allowH2:     allowH2,
				}
			}
		}

		if dashOpt != nil && dashIsUniversal {
			info.Options = append(info.Options, *dashOpt)
			info.plans[dashOpt.ID] = dashPlan
			appendProgs()
		} else {
			appendProgs()
			if dashOpt != nil {
				info.Options = append(info.Options, *dashOpt)
				info.plans[dashOpt.ID] = dashPlan
			}
		}

		// If no video in this item, expose highest-resolution photo.
		if len(progs) == 0 && bestDashV == nil {
			imgURL, iw, ih := igBestImageCandidate(item)
			if imgURL != "" {
				dim := ""
				if iw > 0 && ih > 0 {
					dim = fmt.Sprintf(" (%dx%d)", iw, ih)
				}
				optID := fmt.Sprintf("img:%d", idx)
				info.Options = append(info.Options, Option{
					ID:      optID,
					Label:   prefix + "高清原图" + dim,
					Kind:    "image",
					Ext:     "jpg",
					Quality: ih,
					Note:    "Instagram 原图直链",
				})
				info.plans[optID] = optionPlan{
					directURLs:  []string{imgURL},
					headers:     hdr,
					filename:    sanitizeTitleExt(title+fileSuffix, "jpg"),
					ext:         "jpg",
					contentType: "image/jpeg",
					dialNetwork: dialNet,
					allowH2:     allowH2,
				}
			}
		}

		// Audio-only track for single video posts when DASH audio is available.
		if !multi && bestDashA != nil {
			estSize := bestDashA.ContentLength
			if estSize <= 0 && itemDur > 0 && bestDashA.Bandwidth > 0 {
				estSize = bestDashA.Bandwidth * itemDur / 8
			}
			kbps := bestDashA.Bandwidth / 1000
			lbl := "纯音频 · AAC (m4a)"
			if kbps > 0 {
				lbl = fmt.Sprintf("纯音频 · AAC %d kbps (m4a)", kbps)
			}
			info.Options = append(info.Options, Option{
				ID:        "aonly:0",
				Label:     lbl,
				Kind:      "aonly",
				Ext:       "m4a",
				Codec:     "AAC",
				SizeBytes: estSize,
				Note:      "Instagram DASH 音轨",
			})
			info.plans["aonly:0"] = optionPlan{
				directURLs:  []string{bestDashA.URL},
				headers:     hdr,
				filename:    sanitizeTitleExt(title, "m4a"),
				ext:         "m4a",
				contentType: "audio/mp4",
				sizeHint:    estSize,
				dialNetwork: dialNet,
				allowH2:     allowH2,
			}
		}
	}

	if cm := sliceAt(prod, "carousel_media"); len(cm) > 0 {
		for i, raw := range cm {
			if im, ok := raw.(map[string]any); ok {
				addItem(i+1, true, im)
			}
		}
	} else {
		addItem(1, false, prod)
	}
	return info
}

func igBestImageURL(m map[string]any) string {
	u, _, _ := igBestImageCandidate(m)
	return u
}

func igBestImageCandidate(m map[string]any) (string, int, int) {
	var bestURL string
	bestW, bestH := 0, 0
	for _, raw := range sliceAt(m, "image_versions2", "candidates") {
		cm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		u := strings.TrimSpace(strAt(cm, "url"))
		w := int(numAt(cm, "width"))
		h := int(numAt(cm, "height"))
		if u == "" {
			continue
		}
		if bestURL == "" || w*h > bestW*bestH {
			bestURL, bestW, bestH = u, w, h
		}
	}
	if bestURL == "" {
		bestURL = firstNonEmpty(strAt(m, "display_uri"), strAt(m, "display_url"))
	}
	return bestURL, bestW, bestH
}
