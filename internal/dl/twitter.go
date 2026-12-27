package dl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	xBearerToken = "Bearer AAAAAAAAAAAAAAAAAAAAANRILgAAAAAAnNwIzUejRCOuH5E6I8xnZz4puTs%3D1Zv7ttfk8LF81IUq16cHjhLTvJu4FA33AGWWjCpTnA"
	xGraphQLPath = "/graphql/2ICDjqPd81tulZcYrtpTuQ/TweetResultByRestId"
	xWebGQLPath  = "/i/api/graphql/2ICDjqPd81tulZcYrtpTuQ/TweetResultByRestId"
	xGQLFeatures = `{"creator_subscriptions_tweet_preview_api_enabled":true,"tweetypie_unmention_optimization_enabled":true,"responsive_web_edit_tweet_api_enabled":true,"graphql_is_translatable_rweb_tweet_is_translatable_enabled":true,"view_counts_everywhere_api_enabled":true,"longform_notetweets_consumption_enabled":true,"responsive_web_twitter_article_tweet_consumption_enabled":false,"tweet_awards_web_tipping_enabled":false,"freedom_of_speech_not_reach_fetch_enabled":true,"standardized_nudges_misinfo":true,"tweet_with_visibility_results_prefer_gql_limited_actions_policy_enabled":true,"longform_notetweets_rich_text_read_enabled":true,"longform_notetweets_inline_media_enabled":true,"responsive_web_graphql_exclude_directive_enabled":true,"verified_phone_label_enabled":false,"responsive_web_media_download_video_enabled":false,"responsive_web_graphql_skip_user_profile_image_extensions_enabled":false,"responsive_web_graphql_timeline_navigation_enabled":true,"responsive_web_enhance_cards_enabled":false}`
	xGQLToggles  = `{"withArticleRichContentState":false}`
)

var (
	xStatusIDRe   = regexp.MustCompile(`/(?:status|statuses)/(\d{5,25})`)
	xVidResRe     = regexp.MustCompile(`/vid/(?:[a-z0-9]+/)?(\d{2,4})x(\d{2,4})/`)
	xTrailingTco  = regexp.MustCompile(`\s*https?://t\.co/[A-Za-z0-9]+`)
	xMediaIndexRe = regexp.MustCompile(`/(?:video|photo)/(\d+)`)
)

func isTwitterHost(host string) bool {
	h := strings.ToLower(strings.TrimPrefix(host, "www."))
	h = strings.TrimPrefix(h, "mobile.")
	switch h {
	case "x.com", "twitter.com", "fxtwitter.com", "vxtwitter.com", "fixupx.com", "fixvx.com", "twittpr.com", "t.co":
		return true
	}
	return false
}

func extractTweetID(raw string) string {
	if m := xStatusIDRe.FindStringSubmatch(raw); len(m) > 1 {
		return m[1]
	}
	return ""
}

type xParsedMedia struct {
	Kind       string // "video", "gif", "photo"
	Thumb      string
	Width      int
	Height     int
	DurationMs int64
	PhotoURL   string
	Variants   []xVideoVariant
}

type xVideoVariant struct {
	URL         string
	ContentType string
	Bitrate     int64
	Width       int
	Height      int
}

type xTweetData struct {
	ID       string
	Text     string
	Author   string
	Handle   string
	GatedMsg string
	Media    []xParsedMedia
}

func (s *Service) parseTwitter(ctx context.Context, rawURL string) (*MediaInfo, error) {
	client, err := s.client(false)
	if err != nil {
		return nil, err
	}

	// Resolve t.co short links first.
	if u, err := url.Parse(rawURL); err == nil && strings.EqualFold(u.Hostname(), "t.co") {
		resolved, rerr := s.resolveRedirectURL(ctx, client, rawURL, browserUA, 5)
		if rerr == nil && resolved != "" && resolved != rawURL {
			if site, _ := ClassifyURL(resolved); site != "twitter" && site != "http" {
				return s.Parse(ctx, resolved)
			}
			rawURL = resolved
		}
	}

	twid := extractTweetID(rawURL)
	if twid == "" {
		return nil, errors.New("无法从 X (Twitter) 链接提取推文 ID，请粘贴包含 /status/数字 的推文链接")
	}

	cfg := s.cfg()
	cookie := strings.TrimSpace(cfg.TwitterCookie)
	var data *xTweetData
	var gatedMsg string
	var lastErr error

	// 1. Official X GraphQL TweetResultByRestId (cookie auth if provided, otherwise 0-cookie guest token).
	if td, err := s.fetchTwitterGraphQL(ctx, client, twid, cookie); err == nil && td != nil {
		if len(td.Media) > 0 {
			data = td
		} else if td.GatedMsg != "" {
			gatedMsg = td.GatedMsg
		} else {
			lastErr = errors.New("该推文不包含可下载的视频或图片")
		}
	} else if err != nil {
		lastErr = err
	}

	// 2. Fallback 1: Official Twitter Syndication API (0-cookie).
	if data == nil {
		if td, err := s.fetchTwitterSyndication(ctx, client, twid); err == nil && td != nil && len(td.Media) > 0 {
			data = td
		} else if err != nil && lastErr == nil {
			lastErr = err
		}
	}

	// 3. Fallback 2: FxTwitter public JSON API (0-cookie, resilient on datacenter IPs).
	if data == nil && cfg.APIBase == "" {
		if td, err := s.fetchTwitterFx(ctx, client, twid); err == nil && td != nil && len(td.Media) > 0 {
			data = td
		} else if err != nil && lastErr == nil {
			lastErr = err
		}
	}

	if data == nil {
		if gatedMsg != "" {
			return nil, errors.New(gatedMsg)
		}
		if lastErr != nil {
			return nil, fmt.Errorf("X (Twitter) 解析失败: %w", lastErr)
		}
		return nil, errors.New("未在该推文中找到视频或图片（可能为纯文本推文、已删除或需登录查看）")
	}

	return buildTwitterMediaInfo(twid, rawURL, data), nil
}

func (s *Service) xGuestToken(ctx context.Context, client *http.Client, forceRefresh bool) (string, error) {
	if !forceRefresh {
		s.mu.Lock()
		tok, exp := s.xGuestTok, s.xGuestExp
		s.mu.Unlock()
		if tok != "" && time.Now().Before(exp) {
			return tok, nil
		}
	}
	base := "https://api.x.com"
	if ab := strings.TrimRight(s.cfg().APIBase, "/"); ab != "" {
		base = ab
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/1.1/guest/activate.json", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", xBearerToken)
	req.Header.Set("User-Agent", browserUA)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("X guest token HTTP %d", resp.StatusCode)
	}
	var out struct {
		GuestToken string `json:"guest_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.GuestToken == "" {
		return "", errors.New("X guest token 解析失败")
	}
	s.mu.Lock()
	s.xGuestTok = out.GuestToken
	s.xGuestExp = time.Now().Add(25 * time.Minute)
	s.mu.Unlock()
	return out.GuestToken, nil
}

func (s *Service) fetchTwitterGraphQL(ctx context.Context, client *http.Client, twid, cookie string) (*xTweetData, error) {
	vars := fmt.Sprintf(`{"tweetId":%q,"withCommunity":false,"includePromotedContent":false,"withVoice":false}`, twid)
	q := "variables=" + url.QueryEscape(vars) + "&features=" + url.QueryEscape(xGQLFeatures) + "&fieldToggles=" + url.QueryEscape(xGQLToggles)

	doCall := func(useAuth bool, guestTok string) ([]byte, int, error) {
		var ep string
		if ab := strings.TrimRight(s.cfg().APIBase, "/"); ab != "" {
			ep = ab + xGraphQLPath + "?" + q
		} else if useAuth {
			ep = "https://x.com" + xWebGQLPath + "?" + q
		} else {
			ep = "https://api.x.com" + xGraphQLPath + "?" + q
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Authorization", xBearerToken)
		req.Header.Set("User-Agent", browserUA)
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")
		req.Header.Set("X-Twitter-Active-User", "yes")
		req.Header.Set("X-Twitter-Client-Language", "en")
		if useAuth {
			req.Header.Set("Cookie", cookie)
			req.Header.Set("X-Twitter-Auth-Type", "OAuth2Session")
			if ct0 := extractCookieVal(cookie, "ct0"); ct0 != "" {
				req.Header.Set("X-CSRF-Token", ct0)
			}
		} else {
			req.Header.Set("X-Guest-Token", guestTok)
			req.Header.Set("Cookie", "guest_id="+url.QueryEscape("v1:"+guestTok))
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		return b, resp.StatusCode, nil
	}

	var body []byte
	var status int
	var err error
	if cookie != "" && extractCookieVal(cookie, "auth_token") != "" {
		body, status, err = doCall(true, "")
	}
	if err != nil || status != http.StatusOK || len(body) == 0 {
		gt, gerr := s.xGuestToken(ctx, client, false)
		if gerr != nil {
			if err != nil {
				return nil, err
			}
			return nil, gerr
		}
		body, status, err = doCall(false, gt)
		if err == nil && (status == http.StatusForbidden || status == http.StatusTooManyRequests) {
			if gt2, gerr2 := s.xGuestToken(ctx, client, true); gerr2 == nil {
				body, status, err = doCall(false, gt2)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("X GraphQL HTTP %d", status)
	}
	return parseXGraphQLPayload(twid, body, cookie != "")
}

func parseXGraphQLPayload(twid string, body []byte, hasCookie bool) (*xTweetData, error) {
	var top struct {
		Data struct {
			TweetResult struct {
				Result map[string]any `json:"result"`
			} `json:"tweetResult"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, err
	}
	res := top.Data.TweetResult.Result
	if len(res) == 0 {
		return nil, errors.New("X GraphQL 返回空数据")
	}
	return extractXTweetResult(twid, res, hasCookie), nil
}

func extractXTweetResult(twid string, res map[string]any, hasCookie bool) *xTweetData {
	td := &xTweetData{ID: twid}
	typename, _ := res["__typename"].(string)
	if typename == "TweetWithVisibilityResults" {
		if inner, ok := res["tweet"].(map[string]any); ok {
			res = inner
			typename, _ = res["__typename"].(string)
		}
	}
	if typename == "TweetUnavailable" {
		reason, _ := res["reason"].(string)
		switch reason {
		case "NsfwLoggedOut", "NsfwViewerHasNoStatedAge":
			if !hasCookie {
				td.GatedMsg = "该 X 推文受年龄/敏感内容限制；请在面板「设置 → X (Twitter) Cookie」填入含 auth_token 与 ct0 的 Cookie 后重试"
			} else {
				td.GatedMsg = "该 X 推文受年龄/敏感内容限制，当前 Cookie 权限不足或已过期"
			}
		case "Protected":
			td.GatedMsg = "该 X 推文来自受保护的私密账号，需关注该账号的登录 Cookie"
		default:
			td.GatedMsg = "该 X 推文不可用 (" + reason + ")"
		}
		return td
	}
	if typename == "TweetTombstone" {
		if txt := strAt(res, "tombstone", "text", "text"); txt != "" {
			if strings.Contains(strings.ToLower(txt), "age-restricted") && !hasCookie {
				td.GatedMsg = "该 X 推文受年龄限制；请在面板「设置 → X (Twitter) Cookie」填入 auth_token 与 ct0 后重试"
			} else {
				td.GatedMsg = "X 推文不可用: " + txt
			}
		}
		return td
	}

	// Author metadata (X moved name/screen_name from legacy -> core in newer payloads; check both).
	userRes := mapAt(res, "core", "user_results", "result")
	td.Author = firstNonEmpty(strAt(userRes, "legacy", "name"), strAt(userRes, "core", "name"))
	td.Handle = firstNonEmpty(strAt(userRes, "legacy", "screen_name"), strAt(userRes, "core", "screen_name"))

	legacy := mapAt(res, "legacy")
	td.Text = firstNonEmpty(
		strAt(res, "note_tweet", "note_tweet_results", "result", "text"),
		strAt(legacy, "full_text"),
	)

	// 1. Direct media on this tweet.
	if arr := sliceAt(legacy, "extended_entities", "media"); len(arr) > 0 {
		td.Media = append(td.Media, parseXMediaEntities(arr)...)
	}
	// 2. Unified card video/image (e.g. amplify/website video cards).
	if len(td.Media) == 0 {
		if card := mapAt(res, "card"); card != nil {
			td.Media = append(td.Media, parseXCardMedia(card)...)
		}
	}
	// 3. Retweeted status media.
	if len(td.Media) == 0 {
		if rt := mapAt(legacy, "retweeted_status_result", "result"); rt != nil {
			sub := extractXTweetResult(twid, rt, hasCookie)
			td.Media = append(td.Media, sub.Media...)
			if td.Text == "" {
				td.Text = sub.Text
			}
		}
	}
	// 4. Quoted tweet media.
	if len(td.Media) == 0 {
		if qt := mapAt(res, "quoted_status_result", "result"); qt != nil {
			sub := extractXTweetResult(twid, qt, hasCookie)
			td.Media = append(td.Media, sub.Media...)
		}
	}
	return td
}

func parseXMediaEntities(arr []any) []xParsedMedia {
	var out []xParsedMedia
	for _, raw := range arr {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		mtype, _ := m["type"].(string)
		thumb := strAt(m, "media_url_https")
		w := int(numAt(m, "original_info", "width"))
		h := int(numAt(m, "original_info", "height"))

		switch mtype {
		case "photo":
			if thumb != "" {
				out = append(out, xParsedMedia{
					Kind:     "photo",
					Thumb:    thumb,
					PhotoURL: xOrigPhotoURL(thumb),
					Width:    w,
					Height:   h,
				})
			}
		case "video", "animated_gif":
			vi := mapAt(m, "video_info")
			durMs := int64(numAt(vi, "duration_millis"))
			variants := parseXVariants(sliceAt(vi, "variants"))
			if len(variants) > 0 {
				kind := "video"
				if mtype == "animated_gif" {
					kind = "gif"
				}
				out = append(out, xParsedMedia{
					Kind:       kind,
					Thumb:      thumb,
					Width:      w,
					Height:     h,
					DurationMs: durMs,
					Variants:   variants,
				})
			}
		}
	}
	return out
}

func parseXVariants(arr []any) []xVideoVariant {
	var out []xVideoVariant
	seen := map[string]bool{}
	for _, raw := range arr {
		v, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		u := strings.TrimSpace(strAt(v, "url"))
		ct := strings.ToLower(strings.TrimSpace(strAt(v, "content_type")))
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		br := int64(numAt(v, "bitrate"))
		w, h := parseXURLRes(u)
		out = append(out, xVideoVariant{
			URL:         u,
			ContentType: ct,
			Bitrate:     br,
			Width:       w,
			Height:      h,
		})
	}
	return out
}

func parseXCardMedia(card map[string]any) []xParsedMedia {
	var unifiedStr string
	// GraphQL shape: card.legacy.binding_values is []{key, value:{string_value}}
	if bvs := sliceAt(card, "legacy", "binding_values"); len(bvs) > 0 {
		for _, item := range bvs {
			bm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if strAt(bm, "key") == "unified_card" {
				unifiedStr = strAt(bm, "value", "string_value")
				break
			}
		}
	}
	// Syndication shape: card.binding_values.unified_card.string_value
	if unifiedStr == "" {
		unifiedStr = strAt(card, "binding_values", "unified_card", "string_value")
	}
	if unifiedStr == "" {
		return nil
	}
	var uc map[string]any
	if err := json.Unmarshal([]byte(unifiedStr), &uc); err != nil {
		return nil
	}
	me := mapAt(uc, "media_entities")
	if len(me) == 0 {
		return nil
	}
	var arr []any
	for _, v := range me {
		arr = append(arr, v)
	}
	return parseXMediaEntities(arr)
}

func xSyndicationToken(twid string) string {
	n, _ := strconv.ParseFloat(twid, 64)
	v := (n / 1e15) * math.Pi
	intPart := int64(math.Floor(v))
	frac := v - float64(intPart)
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	var sb strings.Builder
	if intPart > 0 {
		sb.WriteString(strconv.FormatInt(intPart, 36))
	}
	for i := 0; i < 12 && frac > 1e-12; i++ {
		frac *= 36
		d := int(math.Floor(frac))
		frac -= float64(d)
		if d >= 0 && d < 36 {
			sb.WriteByte(digits[d])
		}
	}
	return strings.ReplaceAll(sb.String(), "0", "")
}

func (s *Service) fetchTwitterSyndication(ctx context.Context, client *http.Client, twid string) (*xTweetData, error) {
	base := "https://cdn.syndication.twimg.com"
	if ab := strings.TrimRight(s.cfg().APIBase, "/"); ab != "" {
		base = ab
	}
	u := fmt.Sprintf("%s/tweet-result?id=%s&token=%s", base, url.QueryEscape(twid), url.QueryEscape(xSyndicationToken(twid)))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Googlebot")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK || len(body) == 0 {
		return nil, fmt.Errorf("X syndication HTTP %d", resp.StatusCode)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	td := &xTweetData{
		ID:     twid,
		Text:   strAt(m, "text"),
		Author: strAt(m, "user", "name"),
		Handle: strAt(m, "user", "screen_name"),
	}
	if arr := sliceAt(m, "mediaDetails"); len(arr) > 0 {
		td.Media = append(td.Media, parseXMediaEntities(arr)...)
	}
	if len(td.Media) == 0 {
		if card := mapAt(m, "card"); card != nil {
			td.Media = append(td.Media, parseXCardMedia(card)...)
		}
	}
	if len(td.Media) == 0 {
		if arr := sliceAt(m, "quoted_tweet", "mediaDetails"); len(arr) > 0 {
			td.Media = append(td.Media, parseXMediaEntities(arr)...)
		}
	}
	return td, nil
}

func (s *Service) fetchTwitterFx(ctx context.Context, client *http.Client, twid string) (*xTweetData, error) {
	u := "https://api.fxtwitter.com/status/" + url.PathEscape(twid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "NanoOS/1.0")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fxtwitter HTTP %d", resp.StatusCode)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	tw := mapAt(m, "tweet")
	if tw == nil {
		return nil, errors.New("fxtwitter empty tweet")
	}
	td := &xTweetData{
		ID:     twid,
		Text:   strAt(tw, "text"),
		Author: strAt(tw, "author", "name"),
		Handle: strAt(tw, "author", "screen_name"),
	}
	td.Media = parseFxMedia(sliceAt(tw, "media", "all"))
	if len(td.Media) == 0 {
		td.Media = parseFxMedia(sliceAt(tw, "quote", "media", "all"))
	}
	return td, nil
}

func parseFxMedia(arr []any) []xParsedMedia {
	var out []xParsedMedia
	for _, raw := range arr {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ := strAt(m, "type")
		w := int(numAt(m, "width"))
		h := int(numAt(m, "height"))
		switch typ {
		case "photo":
			u := strAt(m, "url")
			if u != "" {
				out = append(out, xParsedMedia{
					Kind:     "photo",
					Thumb:    u,
					PhotoURL: xOrigPhotoURL(u),
					Width:    w,
					Height:   h,
				})
			}
		case "video", "gif":
			durSec := numAt(m, "duration")
			thumb := strAt(m, "thumbnail_url")
			var variants []xVideoVariant
			seen := map[string]bool{}
			for _, fr := range sliceAt(m, "formats") {
				fm, ok := fr.(map[string]any)
				if !ok {
					continue
				}
				fu := strings.TrimSpace(strAt(fm, "url"))
				if fu == "" || seen[fu] {
					continue
				}
				seen[fu] = true
				container := strings.ToLower(strAt(fm, "container"))
				ct := "video/mp4"
				if container == "m3u8" || strings.Contains(fu, ".m3u8") {
					ct = "application/x-mpegurl"
				}
				vw, vh := parseXURLRes(fu)
				variants = append(variants, xVideoVariant{
					URL:         fu,
					ContentType: ct,
					Bitrate:     int64(numAt(fm, "bitrate")),
					Width:       vw,
					Height:      vh,
				})
			}
			if len(variants) == 0 {
				if direct := strAt(m, "url"); direct != "" {
					variants = append(variants, xVideoVariant{URL: direct, ContentType: "video/mp4", Width: w, Height: h})
				}
			}
			if len(variants) > 0 {
				out = append(out, xParsedMedia{
					Kind:       typ,
					Thumb:      thumb,
					Width:      w,
					Height:     h,
					DurationMs: int64(durSec * 1000),
					Variants:   variants,
				})
			}
		}
	}
	return out
}

func buildTwitterMediaInfo(twid, rawURL string, data *xTweetData) *MediaInfo {
	cleanText := strings.TrimSpace(xTrailingTco.ReplaceAllString(strings.ReplaceAll(data.Text, "\n", " "), ""))
	title := cleanText
	if title == "" {
		if data.Author != "" {
			title = data.Author + " 的推文"
		} else {
			title = "X 推文 " + twid
		}
	} else {
		r := []rune(title)
		if len(r) > 72 {
			title = string(r[:72]) + "…"
		}
	}
	uploader := data.Author
	if data.Handle != "" {
		if uploader != "" {
			uploader += " (@" + data.Handle + ")"
		} else {
			uploader = "@" + data.Handle
		}
	}

	pageURL := rawURL
	if data.Handle != "" {
		pageURL = fmt.Sprintf("https://x.com/%s/status/%s", data.Handle, twid)
	} else {
		pageURL = fmt.Sprintf("https://x.com/i/status/%s", twid)
	}

	hdr := http.Header{
		"User-Agent": {browserUA},
		"Referer":    {"https://x.com/"},
		"Accept":     {"*/*"},
	}

	info := &MediaInfo{
		Site:     "twitter",
		ID:       twid,
		PageURL:  pageURL,
		Title:    title,
		Uploader: uploader,
		plans:    map[string]optionPlan{},
	}

	multi := len(data.Media) > 1
	videoIdx := 0
	photoIdx := 0

	// Put video/gif options first, then photo options, so default download picks video when mixed.
	for _, m := range data.Media {
		if info.Cover == "" && m.Thumb != "" {
			info.Cover = m.Thumb
		}
		if m.Kind == "photo" {
			continue
		}
		videoIdx++
		durSec := m.DurationMs / 1000
		if durSec > info.DurationSec {
			info.DurationSec = durSec
		}

		var mp4s []xVideoVariant
		var hlsURL string
		for _, v := range m.Variants {
			if strings.Contains(v.ContentType, "mp4") || strings.Contains(strings.ToLower(v.URL), ".mp4") {
				mp4s = append(mp4s, v)
			} else if hlsURL == "" && (strings.Contains(v.ContentType, "mpegurl") || strings.Contains(strings.ToLower(v.URL), ".m3u8")) {
				hlsURL = v.URL
			}
		}
		sort.Slice(mp4s, func(i, j int) bool {
			ai, aj := mp4s[i].Width*mp4s[i].Height, mp4s[j].Width*mp4s[j].Height
			if mp4s[i].Bitrate != mp4s[j].Bitrate {
				return mp4s[i].Bitrate > mp4s[j].Bitrate
			}
			return ai > aj
		})

		prefix := ""
		fileSuffix := ""
		if multi {
			prefix = fmt.Sprintf("[视频 %d] ", videoIdx)
			fileSuffix = fmt.Sprintf(" [视频%d]", videoIdx)
		}

		for j, v := range mp4s {
			resLabel := formatResLabel(v.Width, v.Height, m.Width, m.Height)
			if m.Kind == "gif" {
				resLabel = "动图 " + resLabel
			}
			note := "MP4 直链 (自带声音)"
			if m.Kind == "gif" {
				note = "X 动图 MP4"
			}
			if v.Bitrate > 0 {
				note = fmt.Sprintf("%s · %d kbps", note, v.Bitrate/1000)
			}
			var estSize int64
			if v.Bitrate > 0 && m.DurationMs > 0 {
				estSize = (v.Bitrate * m.DurationMs) / 8000
			}
			optID := fmt.Sprintf("v%d:%d", videoIdx, j)
			q := v.Height
			if q == 0 {
				q = int(v.Bitrate / 1000)
			}
			urls := []string{v.URL}
			if stripped := stripQueryParam(v.URL, "tag"); stripped != "" && stripped != v.URL {
				urls = append(urls, stripped)
			}
			info.Options = append(info.Options, Option{
				ID:        optID,
				Label:     prefix + resLabel + " · MP4",
				Kind:      "prog",
				Ext:       "mp4",
				Quality:   q,
				Codec:     "H.264+AAC",
				SizeBytes: estSize,
				Note:      note,
			})
			info.plans[optID] = optionPlan{
				directURLs:  urls,
				headers:     hdr,
				filename:    sanitizeTitleExt(title+fileSuffix+" ["+resLabel+"]", "mp4"),
				ext:         "mp4",
				contentType: "video/mp4",
				sizeHint:    estSize,
			}
		}

		if len(mp4s) == 0 && hlsURL != "" {
			optID := fmt.Sprintf("hls:%d", videoIdx)
			info.Options = append(info.Options, Option{
				ID:    optID,
				Label: prefix + "HLS 流式视频 (.ts)",
				Kind:  "hls",
				Ext:   "ts",
				Note:  "m3u8 实时拉流",
			})
			info.plans[optID] = optionPlan{
				hlsURL:      hlsURL,
				headers:     hdr,
				filename:    sanitizeTitleExt(title+fileSuffix, "ts"),
				ext:         "ts",
				contentType: "video/mp2t",
			}
		}
	}

	for _, m := range data.Media {
		if m.Kind != "photo" || m.PhotoURL == "" {
			continue
		}
		photoIdx++
		ext := "jpg"
		ctype := "image/jpeg"
		if u, err := url.Parse(m.PhotoURL); err == nil {
			switch strings.ToLower(strings.TrimPrefix(path.Ext(u.Path), ".")) {
			case "png":
				ext, ctype = "png", "image/png"
			case "webp":
				ext, ctype = "webp", "image/webp"
			}
		}
		dim := ""
		if m.Width > 0 && m.Height > 0 {
			dim = fmt.Sprintf(" (%dx%d)", m.Width, m.Height)
		}
		label := "高清原图" + dim
		fileSuffix := ""
		if multi || photoIdx > 1 {
			label = fmt.Sprintf("[图片 %d] 高清原图%s", photoIdx, dim)
			fileSuffix = fmt.Sprintf(" [图%d]", photoIdx)
		}
		optID := fmt.Sprintf("img:%d", photoIdx)
		info.Options = append(info.Options, Option{
			ID:      optID,
			Label:   label,
			Kind:    "image",
			Ext:     ext,
			Quality: m.Height,
			Note:    "X 原图直链",
		})
		info.plans[optID] = optionPlan{
			directURLs:  []string{m.PhotoURL, m.Thumb},
			headers:     hdr,
			filename:    sanitizeTitleExt(title+fileSuffix, ext),
			ext:         ext,
			contentType: ctype,
		}
	}
	return info
}

func parseXURLRes(raw string) (int, int) {
	if m := xVidResRe.FindStringSubmatch(raw); len(m) == 3 {
		w, _ := strconv.Atoi(m[1])
		h, _ := strconv.Atoi(m[2])
		return w, h
	}
	return 0, 0
}

func formatResLabel(w, h, fallbackW, fallbackH int) string {
	if w <= 0 || h <= 0 {
		w, h = fallbackW, fallbackH
	}
	if w <= 0 || h <= 0 {
		return "原画"
	}
	short := h
	if w < h {
		short = w
	}
	switch {
	case short >= 2100:
		return fmt.Sprintf("4K (%dx%d)", w, h)
	case short >= 1400:
		return fmt.Sprintf("1440P (%dx%d)", w, h)
	case short >= 1000:
		return fmt.Sprintf("1080P (%dx%d)", w, h)
	case short >= 680:
		return fmt.Sprintf("720P (%dx%d)", w, h)
	case short >= 440:
		return fmt.Sprintf("480P (%dx%d)", w, h)
	default:
		return fmt.Sprintf("%dx%d", w, h)
	}
}

func xOrigPhotoURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	q.Set("name", "orig")
	u.RawQuery = q.Encode()
	return u.String()
}

func stripQueryParam(raw, key string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	if !q.Has(key) {
		return raw
	}
	q.Del(key)
	u.RawQuery = q.Encode()
	return u.String()
}

// Shared JSON traversal helpers used by Twitter, Instagram, and Douyin extractors.
func mapAt(m map[string]any, keys ...string) map[string]any {
	cur := m
	for _, k := range keys {
		if cur == nil {
			return nil
		}
		nxt, ok := cur[k].(map[string]any)
		if !ok {
			return nil
		}
		cur = nxt
	}
	return cur
}

func sliceAt(m map[string]any, keys ...string) []any {
	if len(keys) == 0 || m == nil {
		return nil
	}
	cur := m
	for _, k := range keys[:len(keys)-1] {
		nxt, ok := cur[k].(map[string]any)
		if !ok {
			return nil
		}
		cur = nxt
	}
	arr, _ := cur[keys[len(keys)-1]].([]any)
	return arr
}

func strAt(m map[string]any, keys ...string) string {
	if len(keys) == 0 || m == nil {
		return ""
	}
	cur := m
	for _, k := range keys[:len(keys)-1] {
		nxt, ok := cur[k].(map[string]any)
		if !ok {
			return ""
		}
		cur = nxt
	}
	v, ok := cur[keys[len(keys)-1]]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatInt(int64(t), 10)
	}
	return ""
}

func numAt(m map[string]any, keys ...string) float64 {
	if len(keys) == 0 || m == nil {
		return 0
	}
	cur := m
	for _, k := range keys[:len(keys)-1] {
		nxt, ok := cur[k].(map[string]any)
		if !ok {
			return 0
		}
		cur = nxt
	}
	switch t := cur[keys[len(keys)-1]].(type) {
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case string:
		f, _ := strconv.ParseFloat(t, 64)
		return f
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func extractCookieVal(cookieHeader, key string) string {
	for _, part := range strings.Split(cookieHeader, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), key) {
			return strings.TrimSpace(kv[1])
		}
	}
	return ""
}

func (s *Service) resolveRedirectURL(ctx context.Context, client *http.Client, rawURL, ua string, maxHops int) (string, error) {
	c2 := *client
	c2.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cur := rawURL
	for i := 0; i < maxHops; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cur, nil)
		if err != nil {
			return cur, err
		}
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		resp, err := c2.Do(req)
		if err != nil {
			return cur, err
		}
		io.CopyN(io.Discard, resp.Body, 4096)
		resp.Body.Close()
		if resp.StatusCode < 300 || resp.StatusCode >= 400 {
			return cur, nil
		}
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if loc == "" {
			return cur, nil
		}
		baseU, err1 := url.Parse(cur)
		locU, err2 := url.Parse(loc)
		if err1 != nil || err2 != nil {
			return loc, nil
		}
		nxt := baseU.ResolveReference(locU).String()
		if nxt == cur {
			return cur, nil
		}
		cur = nxt
	}
	return cur, nil
}
