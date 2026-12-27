package dl

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClassifySocialURLs(t *testing.T) {
	cases := []struct {
		in   string
		site string
		id   string
	}{
		{"https://x.com/SpaceX/status/2077785645645209727", "twitter", "2077785645645209727"},
		{"https://twitter.com/oshtru/status/1577855540407197696/video/1", "twitter", "1577855540407197696"},
		{"https://mobile.x.com/i/web/status/1349794411333394432?s=20", "twitter", "1349794411333394432"},
		{"https://fxtwitter.com/foo/status/9999999999", "twitter", "9999999999"},
		{"https://t.co/abcDEF123", "twitter", ""},
		{"https://www.instagram.com/reel/Chunk8-jurw/", "instagram", "Chunk8-jurw"},
		{"https://instagram.com/p/BQ0eAlwhDrw/?igsh=xyz", "instagram", "BQ0eAlwhDrw"},
		{"https://www.instagram.com/reels/Cop84x6u7CP/", "instagram", "Cop84x6u7CP"},
		{"https://www.instagram.com/user123/reel/CWqAgUZgCku/", "instagram", "CWqAgUZgCku"},
		{"https://www.instagram.com/share/reel/BAc123456/", "instagram", ""},
		{"https://www.instagram.com/stories/testuser/3570766765028588805/", "instagram", ""},
		{"https://www.douyin.com/video/6961737553342991651", "douyin", "6961737553342991651"},
		{"https://www.douyin.com/note/7123456789012345678", "douyin", "7123456789012345678"},
		{"https://www.douyin.com/jingxuan?modal_id=7234567890123456789", "douyin", "7234567890123456789"},
		{"https://www.iesdouyin.com/share/video/6982497745948921092/", "douyin", "6982497745948921092"},
		{"https://v.douyin.com/iRNBho6u/", "douyin", ""},
	}
	for _, tc := range cases {
		site, id := ClassifyURL(tc.in)
		if site != tc.site || id != tc.id {
			t.Errorf("ClassifyURL(%q) = (%q, %q), want (%q, %q)", tc.in, site, id, tc.site, tc.id)
		}
	}

	// Share-text extraction with Chinese brackets (Douyin copy-paste style).
	got := ExtractURL("4.82 复制打开抖音，看看【测试作品】https://v.douyin.com/iRNBho6u/】 06/28")
	if got != "https://v.douyin.com/iRNBho6u/" {
		t.Fatalf("ExtractURL share text = %q", got)
	}
}

func TestIGShortcodeToPKAndMPD(t *testing.T) {
	if pk := igShortcodeToPK("Chunk8-jurw"); pk != "2913440072144448240" {
		t.Fatalf("Chunk8-jurw pk = %s", pk)
	}
	if pk := igShortcodeToPK("BQ0eAlwhDrw"); pk != "1455920561485265648" {
		t.Fatalf("BQ0eAlwhDrw pk = %s", pk)
	}
	mpd := `<?xml version="1.0"?><MPD mediaPresentationDuration="PT0H0M12.400S">
		<AdaptationSet><Representation mimeType="video/mp4" codecs="avc1.640028" width="1080" height="1920" bandwidth="2400000"><BaseURL>https://cdn.example/v1080.mp4?a=1&amp;b=2</BaseURL></Representation></AdaptationSet>
		<AdaptationSet><Representation mimeType="audio/mp4" codecs="mp4a.40.2" bandwidth="128000"><BaseURL>https://cdn.example/a.m4a?x=1&amp;y=2</BaseURL></Representation></AdaptationSet>
	</MPD>`
	dur, vids, auds := parseIGDashMPD(mpd)
	if dur != 12 || len(vids) != 1 || len(auds) != 1 {
		t.Fatalf("parseIGDashMPD = dur=%d vids=%d auds=%d", dur, len(vids), len(auds))
	}
	if vids[0].URL != "https://cdn.example/v1080.mp4?a=1&b=2" || auds[0].URL != "https://cdn.example/a.m4a?x=1&y=2" {
		t.Fatalf("unescape failed: v=%q a=%q", vids[0].URL, auds[0].URL)
	}
}

func TestParseTwitterGraphQLAndStream(t *testing.T) {
	fakeMP4 := []byte("FAKE_TWITTER_MP4_DATA_1234567890")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/1.1/guest/activate.json":
			w.Write([]byte(`{"guest_token":"gt_test_123"}`))
		case strings.Contains(r.URL.Path, "TweetResultByRestId"):
			if r.Header.Get("X-Guest-Token") != "gt_test_123" && r.Header.Get("X-CSRF-Token") != "csrf_ok" {
				http.Error(w, "unauthorized", http.StatusForbidden)
				return
			}
			fmt.Fprintf(w, `{
				"data":{"tweetResult":{"result":{
					"__typename":"Tweet",
					"core":{"user_results":{"result":{"legacy":{"name":"SpaceX","screen_name":"SpaceX"}}}},
					"legacy":{
						"full_text":"Starship flight test! https://t.co/xyz123",
						"extended_entities":{"media":[
							{"type":"photo","media_url_https":"%s/photo1.jpg","original_info":{"width":1600,"height":900}},
							{"type":"video","media_url_https":"%s/thumb.jpg","original_info":{"width":1920,"height":1080},
							 "video_info":{"duration_millis":15000,"variants":[
								{"bitrate":832000,"content_type":"video/mp4","url":"%s/vid/640x360/low.mp4?tag=12"},
								{"bitrate":2176000,"content_type":"video/mp4","url":"%s/vid/1280x720/hd.mp4?tag=12"},
								{"content_type":"application/x-mpegURL","url":"%s/pl/master.m3u8"}
							 ]}}
						]}
					}
				}}}
			}`, srv.URL, srv.URL, srv.URL, srv.URL, srv.URL)
		case strings.HasSuffix(r.URL.Path, "/hd.mp4"):
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(fakeMP4)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc := NewService(func() Config { return Config{APIBase: srv.URL} })
	info, err := svc.Parse(context.Background(), "https://x.com/SpaceX/status/1888888888888")
	if err != nil {
		t.Fatalf("Parse twitter: %v", err)
	}
	if info.Site != "twitter" || info.ID != "1888888888888" || info.DurationSec != 15 {
		t.Fatalf("unexpected info: %+v", info)
	}
	if strings.Contains(info.Title, "t.co") {
		t.Fatalf("expected t.co stripped from title: %q", info.Title)
	}
	// Expect 2 MP4 video variants (720P first, then 360P) + 1 photo = 3 options.
	if len(info.Options) != 3 {
		t.Fatalf("expected 3 options, got %d: %+v", len(info.Options), info.Options)
	}
	if info.Options[0].Kind != "prog" || !strings.Contains(info.Options[0].Label, "720P") {
		t.Fatalf("expected top option 720P prog, got %+v", info.Options[0])
	}
	if info.Options[2].Kind != "image" {
		t.Fatalf("expected 3rd option image, got %+v", info.Options[2])
	}

	sp, err := svc.OpenStream(context.Background(), "https://x.com/SpaceX/status/1888888888888", info.Options[0].ID, "")
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer sp.Close()
	var buf bytes.Buffer
	if _, err := sp.Stream(context.Background(), &buf); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), fakeMP4) {
		t.Fatalf("downloaded bytes mismatch: %q", buf.String())
	}
}

func TestParseInstagramLoggedOutAndCarousel(t *testing.T) {
	fakeMP4 := []byte("FAKE_IG_REEL_MP4_BYTES")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Write([]byte(`<script id="__eqmc">{"l":"TEST_LSD_TOKEN"}</script>`))
		case "/api/v1/web/get_ruling_for_content/":
			http.SetCookie(w, &http.Cookie{Name: "csrftoken", Value: "ig_csrf_123", Path: "/"})
			w.Write([]byte(`{"status":"ok","title":"","description":""}`))
		case "/api/graphql":
			if r.Header.Get("X-FB-LSD") != "TEST_LSD_TOKEN" || r.Header.Get("X-CSRFToken") != "ig_csrf_123" {
				http.Error(w, "missing headers", http.StatusForbidden)
				return
			}
			_ = r.ParseForm()
			if strings.Contains(r.FormValue("variables"), "2913440072144448240") {
				fmt.Fprintf(w, `{"data":{"xig_polaris_media":{"if_not_gated_logged_out":{
					"user":{"username":"instagram","full_name":"Instagram"},
					"caption":{"text":"Cute cat reel"},
					"original_width":720,"original_height":1280,
					"image_versions2":{"candidates":[{"url":"%s/cover.jpg","width":720,"height":1280}]},
					"video_versions":[
						{"type":101,"url":"%s/reel.mp4"},
						{"type":102,"url":"%s/reel.mp4"}
					],
					"video_dash_manifest":"<MPD mediaPresentationDuration=\"PT0H0M8.2S\"><Representation mimeType=\"video/mp4\" codecs=\"avc1.640028\" width=\"1080\" height=\"1920\" bandwidth=\"2000000\"><BaseURL>%s/dash_v.mp4</BaseURL></Representation><Representation mimeType=\"audio/mp4\" codecs=\"mp4a.40.2\" bandwidth=\"128000\"><BaseURL>%s/dash_a.m4a</BaseURL></Representation></MPD>"
				}}}}`, srv.URL, srv.URL, srv.URL, srv.URL, srv.URL)
				return
			}
			// Carousel test (BQ0eAlwhDrw -> 1455920561485265648)
			fmt.Fprintf(w, `{"data":{"xig_polaris_media":{"if_not_gated_logged_out":{
				"user":{"username":"demo"},
				"caption":{"text":"Carousel test"},
				"carousel_media":[
					{"original_width":1080,"original_height":1080,"video_versions":[{"url":"%s/reel.mp4"}]},
					{"image_versions2":{"candidates":[{"url":"%s/photo.jpg","width":1080,"height":1080}]}}
				]
			}}}}`, srv.URL, srv.URL)
		case "/reel.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(fakeMP4)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc := NewService(func() Config { return Config{APIBase: srv.URL} })
	info, err := svc.Parse(context.Background(), "https://www.instagram.com/reel/Chunk8-jurw/")
	if err != nil {
		t.Fatalf("Parse IG reel: %v", err)
	}
	if info.Site != "instagram" || info.DurationSec != 8 || info.Title != "Cute cat reel" {
		t.Fatalf("unexpected IG info: %+v", info)
	}
	// Expect 1 HD DASH mux (top) + 1 deduplicated progressive + 1 aonly = 3 options.
	if len(info.Options) != 3 || info.Options[0].Kind != "mux" || info.Options[1].Kind != "prog" || info.Options[2].Kind != "aonly" {
		t.Fatalf("expected [mux, prog, aonly], got %d: %+v", len(info.Options), info.Options)
	}
	sp, err := svc.OpenStream(context.Background(), "https://www.instagram.com/reel/Chunk8-jurw/", info.Options[1].ID, "")
	if err != nil {
		t.Fatalf("OpenStream IG: %v", err)
	}
	defer sp.Close()
	var buf bytes.Buffer
	if _, err := sp.Stream(context.Background(), &buf); err != nil {
		t.Fatalf("Stream IG: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), fakeMP4) {
		t.Fatalf("IG stream mismatch")
	}

	// Carousel test
	cInfo, err := svc.Parse(context.Background(), "https://www.instagram.com/p/BQ0eAlwhDrw/")
	if err != nil {
		t.Fatalf("Parse IG carousel: %v", err)
	}
	if len(cInfo.Options) != 2 || cInfo.Options[0].Kind != "prog" || cInfo.Options[1].Kind != "image" {
		t.Fatalf("unexpected carousel options: %+v", cInfo.Options)
	}
}

func TestParseDouyinRouterDataAndNote(t *testing.T) {
	fakeMP4 := []byte("FAKE_DOUYIN_1080P_NOWM_MP4_PAYLOAD")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/share/video/6961737553342991651/":
			html := fmt.Sprintf(`<html><script>window._ROUTER_DATA = {"loaderData":{"video_(id)/page":{"videoInfoRes":{"item_list":[{
				"desc":"#杨超越 测试视频",
				"duration":19000,
				"author":{"nickname":"杨超越"},
				"video":{
					"width":1080,"height":1920,
					"cover":{"url_list":["%s/cover.jpg"]},
					"play_addr":{"uri":"v0300test123","url_list":["%s/aweme/v1/playwm/?video_id=v0300test123&ratio=720p"]}
				},
				"music":{"title":"原声音乐","play_url":{"url_list":["%s/music.mp3"]}}
			}]}}}};</script></html>`, srv.URL, srv.URL, srv.URL)
			w.Write([]byte(html))
		case r.URL.Path == "/share/note/7123456789012345678/":
			html := fmt.Sprintf(`<html><script>window._ROUTER_DATA = {"loaderData":{"note_(id)/page":{"videoInfoRes":{"item_list":[{
				"desc":"抖音图文测试",
				"author":{"nickname":"摄影师"},
				"images":[
					{"width":1080,"height":1440,"url_list":["%s/p1.webp","%s/p1.jpeg"]},
					{"width":1080,"height":1440,"url_list":["%s/p2.jpeg"]}
				]
			}]}}}};</script></html>`, srv.URL, srv.URL, srv.URL)
			w.Write([]byte(html))
		case r.URL.Path == "/aweme/v1/play/":
			if r.Header.Get("Range") == "bytes=0-0" {
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(fakeMP4)))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(fakeMP4[:1])
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(fakeMP4)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc := NewService(func() Config { return Config{APIBase: srv.URL} })
	info, err := svc.Parse(context.Background(), "https://www.douyin.com/video/6961737553342991651")
	if err != nil {
		t.Fatalf("Parse douyin video: %v", err)
	}
	if info.Site != "douyin" || info.DurationSec != 19 || info.Uploader != "杨超越" {
		t.Fatalf("unexpected douyin info: %+v", info)
	}
	if len(info.Options) < 2 || info.Options[0].ID != "play:1080p" || info.Options[0].SizeBytes != int64(len(fakeMP4)) {
		t.Fatalf("unexpected douyin options: %+v", info.Options)
	}
	// Verify playwm was rewritten to play on fallback URL.
	sp, err := svc.OpenStream(context.Background(), "https://www.douyin.com/video/6961737553342991651", "play:1080p", "")
	if err != nil {
		t.Fatalf("OpenStream douyin: %v", err)
	}
	defer sp.Close()
	var buf bytes.Buffer
	if _, err := sp.Stream(context.Background(), &buf); err != nil {
		t.Fatalf("Stream douyin: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), fakeMP4) {
		t.Fatalf("douyin stream mismatch")
	}

	// Note (图文) test
	nInfo, err := svc.Parse(context.Background(), "https://www.douyin.com/note/7123456789012345678")
	if err != nil {
		t.Fatalf("Parse douyin note: %v", err)
	}
	if len(nInfo.Options) != 2 || nInfo.Options[0].Kind != "image" || nInfo.Options[0].Ext != "jpg" {
		t.Fatalf("unexpected douyin note options (should prefer jpeg over webp): %+v", nInfo.Options)
	}
}
