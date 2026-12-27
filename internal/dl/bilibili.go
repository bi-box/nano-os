package dl

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

var wbiMixinTab = [64]int{46, 47, 18, 2, 53, 8, 23, 32, 15, 50, 10, 31, 58, 3, 45, 35, 27, 43, 5, 49, 33, 9, 42, 19, 29, 28, 14, 39, 12, 38, 41, 13, 37, 48, 7, 16, 24, 55, 40, 61, 26, 17, 44, 1, 52, 30, 51, 11, 25, 22, 63, 21, 59, 36, 4, 62, 34, 6, 54}

func normalizeBiliCookie(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "=") {
		return "SESSDATA=" + raw
	}
	return raw
}

func (s *Service) biliBase() string {
	if b := s.cfg().APIBase; b != "" {
		return strings.TrimRight(b, "/")
	}
	return ""
}

func (s *Service) ensureBuvid(ctx context.Context, client *http.Client) {
	webRoot := "https://www.bilibili.com/"
	if s.cfg().APIBase != "" {
		webRoot = strings.TrimRight(s.cfg().APIBase, "/") + "/"
	}
	u, _ := url.Parse(webRoot)
	hasBuvid := false
	if s.biliJar != nil {
		for _, c := range s.biliJar.Cookies(u) {
			if c.Name == "buvid3" {
				hasBuvid = true
			}
		}
	}
	if hasBuvid {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, webRoot, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", browserUA)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	io.CopyN(io.Discard, resp.Body, 64*1024)
	resp.Body.Close()
}

// setCommonBiliHeaders attaches UA, Referer, jar cookies and optional user cookie.
func (s *Service) setCommonBiliHeaders(req *http.Request, referer string, withUserCookie bool) {
	req.Header.Set("User-Agent", browserUA)
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if withUserCookie {
		if ck := normalizeBiliCookie(s.cfg().BilibiliCookie); ck != "" {
			existing := req.Header.Get("Cookie")
			if existing != "" {
				req.Header.Set("Cookie", existing+"; "+ck)
			} else {
				req.Header.Set("Cookie", ck)
			}
		}
	}
}

func (s *Service) biliGetJSON(ctx context.Context, client *http.Client, rawURL, referer string, wbi bool, params url.Values, out any) error {
	if wbi {
		mixin, err := s.getWBIMixin(ctx, client)
		if err != nil {
			return fmt.Errorf("get WBI key: %w", err)
		}
		rawURL = signWBI(rawURL, params, mixin)
	} else if params != nil {
		rawURL += "?" + params.Encode()
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			return err
		}
		s.setCommonBiliHeaders(req, referer, true)
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
		io.CopyN(io.Discard, resp.Body, 1024)
		resp.Body.Close()
		cancel()
		if err != nil {
			return fmt.Errorf("decode Bilibili response: %w", err)
		}
		return nil
	}
	return lastErr
}

func (s *Service) getWBIMixin(ctx context.Context, client *http.Client) (string, error) {
	s.mu.Lock()
	if s.wbiMixin != "" && time.Now().Before(s.wbiExp) {
		m := s.wbiMixin
		s.mu.Unlock()
		return m, nil
	}
	s.mu.Unlock()

	base := s.biliBase()
	if base == "" {
		base = "https://api.bilibili.com"
	}
	// Use a client with cookie jar for API; api.bilibili.com gets buvid cookie via domain .bilibili.com.
	var nav biliNavResp
	err := s.biliGetJSON(ctx, client, base+"/x/web-interface/nav", "https://www.bilibili.com/", false, nil, &nav)
	if err != nil {
		return "", err
	}
	if nav.Data.WbiImg.ImgURL == "" || nav.Data.WbiImg.SubURL == "" {
		return "", fmt.Errorf("Bilibili nav did not return wbi_img (code=%d)", nav.Code)
	}
	imgKey := keyFromImgURL(nav.Data.WbiImg.ImgURL)
	subKey := keyFromImgURL(nav.Data.WbiImg.SubURL)
	raw := imgKey + subKey
	var b strings.Builder
	for _, idx := range wbiMixinTab {
		if idx < len(raw) {
			b.WriteByte(raw[idx])
		}
	}
	mixin := b.String()
	if len(mixin) > 32 {
		mixin = mixin[:32]
	}
	s.mu.Lock()
	s.wbiMixin = mixin
	s.wbiExp = time.Now().Add(6 * time.Hour)
	s.mu.Unlock()
	return mixin, nil
}

func keyFromImgURL(u string) string {
	u = strings.TrimPrefix(u, "//")
	if i := strings.LastIndexByte(u, '/'); i >= 0 {
		u = u[i+1:]
	}
	if i := strings.LastIndexByte(u, '.'); i >= 0 {
		u = u[:i]
	}
	return u
}

func signWBI(base string, params url.Values, mixin string) string {
	p := url.Values{}
	for k, vs := range params {
		for _, v := range vs {
			p.Add(k, sanitizeWBIValue(v))
		}
	}
	p.Set("wts", strconv.FormatInt(time.Now().Unix(), 10))
	q := p.Encode() // url.Values.Encode sorts keys alphabetically
	sum := md5.Sum([]byte(q + mixin))
	return base + "?" + q + "&w_rid=" + hex.EncodeToString(sum[:])
}

func sanitizeWBIValue(v string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '!', '\'', '(', ')', '*':
			return -1
		}
		return r
	}, v)
}

type biliNavResp struct {
	Code int `json:"code"`
	Data struct {
		IsLogin bool `json:"isLogin"`
		WbiImg  struct {
			ImgURL string `json:"img_url"`
			SubURL string `json:"sub_url"`
		} `json:"wbi_img"`
	} `json:"data"`
}

type biliViewResp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Bvid     string `json:"bvid"`
		Aid      int64  `json:"aid"`
		Cid      int64  `json:"cid"`
		Title    string `json:"title"`
		Desc     string `json:"desc"`
		Pic      string `json:"pic"`
		Duration int64  `json:"duration"`
		Owner    struct {
			Name string `json:"name"`
		} `json:"owner"`
		Pages []struct {
			Cid      int64  `json:"cid"`
			Page     int    `json:"page"`
			Part     string `json:"part"`
			Duration int64  `json:"duration"`
		} `json:"pages"`
	} `json:"data"`
}

type biliDashItem struct {
	ID         int      `json:"id"`
	BaseURL    string   `json:"baseUrl"`
	BaseURLAlt string   `json:"base_url"`
	BackupURL  []string `json:"backupUrl"`
	BackupAlt  []string `json:"backup_url"`
	Bandwidth  int64    `json:"bandwidth"`
	Codecs     string   `json:"codecs"`
	MimeType   string   `json:"mimeType"`
}

func (b biliDashItem) url() string {
	if b.BaseURL != "" {
		return b.BaseURL
	}
	return b.BaseURLAlt
}

func (b biliDashItem) allURLs() []string {
	out := []string{b.url()}
	bk := b.BackupURL
	if len(bk) == 0 {
		bk = b.BackupAlt
	}
	out = append(out, bk...)
	return out
}

type biliPlayResp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Quality           int      `json:"quality"`
		AcceptQuality     []int    `json:"accept_quality"`
		AcceptDescription []string `json:"accept_description"`
		Dash              *struct {
			Video []biliDashItem `json:"video"`
			Audio []biliDashItem `json:"audio"`
		} `json:"dash"`
		Durl []struct {
			URL    string `json:"url"`
			Size   int64  `json:"size"`
			Length int    `json:"length"`
		} `json:"durl"`
	} `json:"data"`
}

func (s *Service) expandShortURL(ctx context.Context, client *http.Client, raw string) (string, error) {
	cur := raw
	for i := 0; i < 5; i++ {
		u, err := url.Parse(cur)
		if err != nil {
			return "", err
		}
		host := strings.ToLower(u.Hostname())
		if host != "b23.tv" && !strings.HasSuffix(host, ".b23.tv") && host != "bili2233.cn" {
			return cur, nil
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, cur, nil)
		if err != nil {
			cancel()
			return "", err
		}
		req.Header.Set("User-Agent", browserUA)
		noRedir := *client
		noRedir.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
		resp, err := noRedir.Do(req)
		cancel()
		if err != nil {
			return "", err
		}
		loc := resp.Header.Get("Location")
		io.CopyN(io.Discard, resp.Body, 2048)
		resp.Body.Close()
		if loc == "" {
			return cur, nil
		}
		next, err := u.Parse(loc)
		if err != nil {
			return cur, nil
		}
		cur = next.String()
	}
	return cur, nil
}

func (s *Service) parseBilibili(ctx context.Context, rawURL string) (*MediaInfo, error) {
	client, err := s.client(true)
	if err != nil {
		return nil, err
	}
	s.ensureBuvid(ctx, client)

	resolvedURL, err := s.expandShortURL(ctx, client, rawURL)
	if err != nil {
		resolvedURL = rawURL
	}

	bvid := ""
	aid := int64(0)
	if m := bvRe.FindString(resolvedURL); m != "" {
		bvid = m
	} else if m := bvRe.FindString(rawURL); m != "" {
		bvid = m
	} else if m := avRe.FindStringSubmatch(resolvedURL); len(m) > 1 {
		aid, _ = strconv.ParseInt(m[1], 10, 64)
	}

	pageNum := 1
	if u, err := url.Parse(resolvedURL); err == nil {
		if p := u.Query().Get("p"); p != "" {
			if n, err := strconv.Atoi(p); err == nil && n > 0 {
				pageNum = n
			}
		}
	}

	base := s.biliBase()
	if base == "" {
		base = "https://api.bilibili.com"
	}
	viewParams := url.Values{}
	if bvid != "" {
		viewParams.Set("bvid", bvid)
	} else if aid > 0 {
		viewParams.Set("aid", strconv.FormatInt(aid, 10))
	} else {
		return nil, fmt.Errorf("could not find BV/av id in Bilibili URL: %s", rawURL)
	}
	ref := "https://www.bilibili.com/"
	if bvid != "" {
		ref = "https://www.bilibili.com/video/" + bvid
	}

	var view biliViewResp
	if err := s.biliGetJSON(ctx, client, base+"/x/web-interface/view", ref, true, viewParams, &view); err != nil {
		return nil, err
	}
	if view.Code != 0 {
		return nil, fmt.Errorf("Bilibili view API code=%d message=%s (可能视频已删除、地区限制或风控)", view.Code, view.Message)
	}
	if bvid == "" {
		bvid = view.Data.Bvid
		ref = "https://www.bilibili.com/video/" + bvid
	}

	cid := view.Data.Cid
	duration := view.Data.Duration
	title := view.Data.Title
	if len(view.Data.Pages) > 1 {
		chosen := view.Data.Pages[0]
		for _, pg := range view.Data.Pages {
			if pg.Page == pageNum {
				chosen = pg
				break
			}
		}
		cid = chosen.Cid
		duration = chosen.Duration
		if chosen.Part != "" {
			title = title + " - " + chosen.Part
		}
	}

	playParams := func(fnval string) url.Values {
		v := url.Values{}
		if bvid != "" {
			v.Set("bvid", bvid)
		} else {
			v.Set("aid", strconv.FormatInt(view.Data.Aid, 10))
		}
		v.Set("cid", strconv.FormatInt(cid, 10))
		v.Set("qn", "127")
		v.Set("fnval", fnval)
		v.Set("fnver", "0")
		v.Set("fourk", "1")
		// try_look=1 unlocks full 1080P/720P DASH streams on Bilibili even without SESSDATA.
		v.Set("try_look", "1")
		return v
	}

	var playDASH, playDurl biliPlayResp
	// fnval=4048 requests DASH + HDR + 4K + Dolby + 8K + AV1 so logged-in VIP users also get 4K/8K.
	if err := s.biliGetJSON(ctx, client, base+"/x/player/playurl", ref, true, playParams("4048"), &playDASH); err != nil {
		return nil, err
	}
	_ = s.biliGetJSON(ctx, client, base+"/x/player/playurl", ref, true, playParams("1"), &playDurl)

	if playDASH.Code != 0 && playDurl.Code != 0 {
		return nil, fmt.Errorf("Bilibili playurl failed: code=%d message=%s", playDASH.Code, playDASH.Message)
	}

	headers := http.Header{}
	headers.Set("User-Agent", browserUA)
	headers.Set("Referer", ref)
	headers.Set("Accept", "*/*")
	headers.Set("Accept-Encoding", "identity")
	if ck := normalizeBiliCookie(s.cfg().BilibiliCookie); ck != "" {
		headers.Set("Cookie", ck)
	}

	info := &MediaInfo{
		Site:        "bilibili",
		ID:          bvid,
		PageURL:     ref,
		Title:       title,
		Uploader:    view.Data.Owner.Name,
		DurationSec: duration,
		Cover:       view.Data.Pic,
		plans:       map[string]optionPlan{},
	}
	if info.Cover != "" && strings.HasPrefix(info.Cover, "//") {
		info.Cover = "https:" + info.Cover
	}

	qlabel := map[int]string{}
	for i, q := range playDASH.Data.AcceptQuality {
		if i < len(playDASH.Data.AcceptDescription) {
			qlabel[q] = playDASH.Data.AcceptDescription[i]
		}
	}

	var options []Option

	// 1) DASH merged MP4 options FIRST (highest quality descending, H.264 universal first,
	// with HEVC/AV1 fallback only for 4K/1080P60+ tiers that lack an avc1 stream).
	var dashAudios []biliDashItem
	if playDASH.Data.Dash != nil {
		dash := playDASH.Data.Dash
		// Pick best AAC (mp4a) audio for MP4 mux: highest bandwidth among mp4a codecs.
		var bestAAC *biliDashItem
		for i := range dash.Audio {
			a := dash.Audio[i]
			dashAudios = append(dashAudios, a)
			if strings.Contains(a.Codecs, "mp4a") {
				if bestAAC == nil || a.Bandwidth > bestAAC.Bandwidth {
					bestAAC = &dash.Audio[i]
				}
			}
		}

		// Sort video streams by quality (id) descending, avc1 preferred within same quality.
		vids := append([]biliDashItem(nil), dash.Video...)
		sort.Slice(vids, func(i, j int) bool {
			if vids[i].ID != vids[j].ID {
				return vids[i].ID > vids[j].ID
			}
			iAvc := strings.Contains(vids[i].Codecs, "avc1")
			jAvc := strings.Contains(vids[j].Codecs, "avc1")
			if iAvc != jAvc {
				return iAvc
			}
			return vids[i].Bandwidth > vids[j].Bandwidth
		})

		seenMux := map[int]bool{}
		for _, v := range vids {
			if bestAAC == nil || seenMux[v.ID] {
				continue
			}
			isAvc := strings.Contains(v.Codecs, "avc1")
			// Keep universal H.264 (avc1) for <=1080P tiers; allow AV1/HEVC only for >1080P (4K/8K/HDR)
			// when no avc1 stream exists for that quality ID.
			if !isAvc && v.ID < 120 {
				continue
			}
			seenMux[v.ID] = true
			codecTag := shortBiliCodec(v.Codecs)
			id := fmt.Sprintf("mux:%d:avc1", v.ID)
			note := fmt.Sprintf("全平台兼容 · 视频流+%s音轨(%d) 无转码合并", shortBiliCodec(bestAAC.Codecs), bestAAC.ID)
			if !isAvc {
				id = fmt.Sprintf("mux:%d:%s", v.ID, strings.ToLower(codecTag))
				note = fmt.Sprintf("高阶编码 %s（浏览器预览可看；Windows 自带播放器可能需 VLC/扩展）", codecTag)
			}
			qtext := qlabel[v.ID]
			if qtext == "" {
				qtext = qnLabel(v.ID)
			}
			var estSize int64
			if duration > 0 && v.Bandwidth > 0 {
				estSize = (v.Bandwidth + bestAAC.Bandwidth) * duration / 8
			}
			plan := optionPlan{
				videoURLs: v.allURLs(),
				audioURLs: bestAAC.allURLs(),
				headers:   headers,
				filename:  sanitizeTitleExt(fmt.Sprintf("%s [%s]", title, qtext), "mp4"),
				ext:       "mp4",
			}
			opt := Option{
				ID:        id,
				Label:     fmt.Sprintf("%s · %s+AAC MP4 实时合并", qtext, codecTag),
				Kind:      "mux",
				Ext:       "mp4",
				Quality:   v.ID,
				Codec:     codecTag + "+AAC",
				SizeBytes: estSize,
				Note:      note,
			}
			options = append(options, opt)
			info.plans[id] = plan
		}
	}

	// 2) Progressive single-file durl (fnval=1 -> MP4 container).
	if len(playDurl.Data.Durl) == 1 {
		d := playDurl.Data.Durl[0]
		ext := "mp4"
		if u, err := url.Parse(d.URL); err == nil {
			p := strings.ToLower(u.Path)
			if strings.HasSuffix(p, ".flv") {
				ext = "flv"
			}
		}
		id := "prog"
		options = append(options, Option{
			ID:        id,
			Label:     qnLabel(dQuality(playDurl)) + " · 单文件 " + strings.ToUpper(ext) + " (自带声音)",
			Kind:      "prog",
			Ext:       ext,
			Quality:   dQuality(playDurl),
			Codec:     "avc1",
			SizeBytes: d.Size,
			Note:      "免合并直拉单文件",
		})
		plan := optionPlan{
			directURLs:  []string{d.URL},
			headers:     headers,
			filename:    sanitizeTitleExt(title, ext),
			ext:         ext,
			contentType: "video/mp4",
			sizeHint:    d.Size,
		}
		if ext == "flv" {
			plan.contentType = "video/x-flv"
		}
		info.plans[id] = plan
	}

	// 3) Audio-only options (m4a).
	if len(dashAudios) > 0 {
		sort.Slice(dashAudios, func(i, j int) bool { return dashAudios[i].Bandwidth > dashAudios[j].Bandwidth })
		for _, a := range dashAudios {
			if !strings.Contains(a.Codecs, "mp4a") {
				continue
			}
			id := fmt.Sprintf("aonly:%d", a.ID)
			var estSize int64
			if duration > 0 && a.Bandwidth > 0 {
				estSize = a.Bandwidth * duration / 8
			}
			info.plans[id] = optionPlan{
				directURLs:  a.allURLs(),
				headers:     headers,
				filename:    sanitizeTitleExt(title, "m4a"),
				ext:         "m4a",
				contentType: "audio/mp4",
			}
			options = append(options, Option{
				ID:        id,
				Label:     fmt.Sprintf("纯音频 · AAC %d kbps (m4a)", a.Bandwidth/1000),
				Kind:      "aonly",
				Ext:       "m4a",
				Codec:     "AAC",
				SizeBytes: estSize,
			})
		}
	}

	info.Options = options
	if len(options) == 0 {
		return nil, errors.New("Bilibili 未返回任何可下载流（可能需要大会员/登录 Cookie，或视频受地区版权限制）")
	}

	// Check unavailable higher qualities -> actionable SESSDATA hint.
	has1080 := false
	for _, o := range options {
		if o.Kind == "mux" && o.Quality >= 80 {
			has1080 = true
			break
		}
	}
	if !has1080 && normalizeBiliCookie(s.cfg().BilibiliCookie) == "" {
		info.Warning = "当前未配置 SESSDATA：B站未登录时 DASH 合并流最高 480P、单文件最高 720P。可在面板「设置」的「B 站 Cookie」里填写 SESSDATA 值或整段 Cookie 解锁 1080P+（4K/大会员清晰度另需对应权限）。"
	}
	return info, nil
}

func dQuality(p biliPlayResp) int {
	if p.Data.Quality > 0 {
		return p.Data.Quality
	}
	return 64
}

func shortBiliCodec(c string) string {
	c = strings.ToLower(c)
	switch {
	case strings.HasPrefix(c, "avc1"):
		return "H.264"
	case strings.HasPrefix(c, "hev1") || strings.HasPrefix(c, "hvc1"):
		return "HEVC"
	case strings.HasPrefix(c, "av01"):
		return "AV1"
	case strings.HasPrefix(c, "mp4a"):
		return "AAC"
	case strings.Contains(c, "opus"):
		return "Opus"
	default:
		return "codec"
	}
}
