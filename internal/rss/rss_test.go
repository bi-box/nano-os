package rss

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchConditionalGet(t *testing.T) {
	var hits int32
	var gotINM, gotIMS string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		gotINM = r.Header.Get("If-None-Match")
		gotIMS = r.Header.Get("If-Modified-Since")
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if r.Header.Get("User-Agent") == "" {
			t.Errorf("missing User-Agent on hit %d", n)
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Last-Modified", "Thu, 24 Dec 2026 12:00:00 GMT")
		_, _ = w.Write([]byte(sampleRSS))
	}))
	defer srv.Close()

	c := NewClient()
	ctx := context.Background()
	out, err := c.Fetch(ctx, Feed{URL: srv.URL + "/feed.xml"})
	if err != nil {
		t.Fatal(err)
	}
	if out.NotModified || out.Feed == nil || len(out.Feed.Items) != 2 {
		t.Fatalf("out = %+v", out)
	}
	if out.ETag != `"v1"` || out.LastModified != "Thu, 24 Dec 2026 12:00:00 GMT" {
		t.Fatalf("validators = %q / %q", out.ETag, out.LastModified)
	}
	if out.Bytes <= 0 {
		t.Fatalf("bytes = %d", out.Bytes)
	}

	// Second fetch carries validators and gets 304.
	out2, err := c.Fetch(ctx, Feed{URL: srv.URL + "/feed.xml", ETag: out.ETag, LastModified: out.LastModified})
	if err != nil {
		t.Fatal(err)
	}
	if !out2.NotModified {
		t.Fatalf("expected 304, got %+v", out2)
	}
	if gotINM != `"v1"` || gotIMS != "Thu, 24 Dec 2026 12:00:00 GMT" {
		t.Fatalf("conditional headers = %q / %q", gotINM, gotIMS)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("hits = %d", hits)
	}
}

func TestFetchErrorsAndLimits(t *testing.T) {
	ctx := context.Background()
	t.Run("http500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			_, _ = w.Write([]byte("boom"))
		}))
		defer srv.Close()
		if _, err := NewClient().Fetch(ctx, Feed{URL: srv.URL}); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("redirect", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/new", http.StatusMovedPermanently)
		})
		mux.HandleFunc("/new", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(sampleRSS))
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		out, err := NewClient().Fetch(ctx, Feed{URL: srv.URL + "/old"})
		if err != nil || out.Feed == nil || len(out.Feed.Items) != 2 {
			t.Fatalf("out=%+v err=%v", out, err)
		}
	})
	t.Run("redirectLoop", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, srv.URL+"/again", http.StatusFound)
		}))
		defer srv.Close()
		if _, err := NewClient().Fetch(ctx, Feed{URL: srv.URL}); err == nil || !strings.Contains(err.Error(), "重定向") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("tooLarge", func(t *testing.T) {
		big := `<rss version="2.0"><channel><title>big</title><item><title>` + strings.Repeat("x", 4096) + `</title></item></channel></rss>`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(big))
		}))
		defer srv.Close()
		c := NewClient()
		c.MaxBytes = 1024
		if _, err := c.Fetch(ctx, Feed{URL: srv.URL}); err == nil || !strings.Contains(err.Error(), "2 MiB") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("gzipAutoDecode", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(sampleRSS))
			_ = gz.Close()
		}))
		defer srv.Close()
		out, err := NewClient().Fetch(ctx, Feed{URL: srv.URL})
		if err != nil || out.Feed == nil || len(out.Feed.Items) != 2 {
			t.Fatalf("out=%+v err=%v", out, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)
		cctx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := NewClient().Fetch(cctx, Feed{URL: srv.URL}); err == nil {
			t.Fatal("expected timeout error")
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("timeout took too long: %v", time.Since(start))
		}
	})
	t.Run("notAFeed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("<html><body>login page</body></html>"))
		}))
		defer srv.Close()
		if _, err := NewClient().Fetch(ctx, Feed{URL: srv.URL}); err == nil || !strings.Contains(err.Error(), "不是有效") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestAddFeedValidation(t *testing.T) {
	st := &State{Version: StateVersion}
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)

	if _, _, err := AddFeed(st, "ftp://example.com/feed", "", now); err == nil {
		t.Fatal("ftp scheme must be rejected")
	}
	if _, _, err := AddFeed(st, "   ", "", now); err == nil {
		t.Fatal("empty url must be rejected")
	}
	f, added, err := AddFeed(st, "  Example.COM/Feed.xml#frag ", "", now)
	if err != nil || !added {
		t.Fatalf("add: %v added=%v", err, added)
	}
	if f.URL != "https://example.com/Feed.xml" {
		t.Fatalf("normalized url = %q", f.URL)
	}
	if f.Name != "example.com" || f.Named {
		t.Fatalf("auto name = %q named=%v", f.Name, f.Named)
	}
	if len(f.ID) != 8 {
		t.Fatalf("id = %q", f.ID)
	}
	// Duplicate (with different case in host) returns existing.
	f2, added2, err := AddFeed(st, "https://EXAMPLE.com/Feed.xml", "alias", now)
	if err != nil || added2 {
		t.Fatalf("dup: err=%v added=%v", err, added2)
	}
	if f2.ID != f.ID || f2.Name != f.Name {
		t.Fatalf("dup mutated feed: %+v", f2)
	}
	// Named feed keeps custom name.
	f3, _, err := AddFeed(st, "https://named.example.com/rss", "我的订阅", now)
	if err != nil || !f3.Named || f3.Name != "我的订阅" {
		t.Fatalf("named feed = %+v err=%v", f3, err)
	}
	// Cap.
	for i := len(st.Feeds); i < MaxFeeds; i++ {
		if _, _, err := AddFeed(st, fmt.Sprintf("https://f%d.example.com/rss", i), "", now); err != nil {
			t.Fatalf("fill feed %d: %v", i, err)
		}
	}
	if _, _, err := AddFeed(st, "https://overflow.example.com/rss", "", now); err == nil {
		t.Fatal("expected cap error")
	}
}

func TestSaveLoadRoundtripAndValidation(t *testing.T) {
	dir := t.TempDir()
	st := &State{Version: StateVersion}
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	f, _, _ := AddFeed(st, "https://example.com/rss", "示例", now)
	st.mergeFeedItems(f.ID, []ParsedItem{
		{GUID: "g1", Title: "One", Link: "https://example.com/1", Summary: "s1", PublishedAt: now},
		{GUID: "g2", Title: "Two", Link: "https://example.com/2", PublishedAt: now.Add(-time.Hour)},
	}, now)
	st.Normalize()
	if err := st.Save(dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("rss.json perm = %o, want 0600", perm)
		}
	}
	// Temp file must not linger.
	if _, err := os.Stat(Path(dir) + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("tmp file left behind: %v", err)
	}
	// Valid JSON on disk.
	raw, _ := os.ReadFile(Path(dir))
	var disk map[string]any
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if _, ok := disk["feeds"]; !ok {
		t.Fatalf("missing feeds key: %s", raw)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Feeds) != 1 || got.Feeds[0].Name != "示例" || len(got.Items) != 2 {
		t.Fatalf("loaded = %+v", got)
	}
	if got.Items[0].Title != "One" || got.Items[1].Title != "Two" {
		t.Fatalf("order = %+v", got.Items)
	}

	// Missing file → empty state.
	empty, err := Load(t.TempDir())
	if err != nil || len(empty.Feeds) != 0 || len(empty.Items) != 0 {
		t.Fatalf("empty load = %+v err=%v", empty, err)
	}
	// Corrupt file → error.
	bad := t.TempDir()
	_ = os.WriteFile(Path(bad), []byte("{not json"), 0o600)
	if _, err := Load(bad); err == nil {
		t.Fatal("expected corrupt error")
	}
	// Future version → error.
	future := t.TempDir()
	_ = os.WriteFile(Path(future), []byte(`{"version":99,"feeds":[],"items":[]}`), 0o600)
	if _, err := Load(future); err == nil || !strings.Contains(err.Error(), "版本") {
		t.Fatalf("future version err = %v", err)
	}
}

func TestRefreshDedupReadFlagsAndErrors(t *testing.T) {
	var mode int32 = 0 // 0 = feed v1, 1 = feed v2 (+1 item), 2 = 500, 3 = 304
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch atomic.LoadInt32(&mode) {
		case 0:
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte(sampleRSS))
		case 1:
			w.Header().Set("ETag", `"v2"`)
			_, _ = w.Write([]byte(strings.Replace(sampleRSS, "</channel>",
				`<item><title>第三篇</title><link>https://example.com/post/3</link><guid>post-3</guid><pubDate>Fri, 25 Dec 2026 01:00:00 +0800</pubDate></item></channel>`, 1)))
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		case 3:
			if r.Header.Get("If-None-Match") == `"v2"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	st := &State{Version: StateVersion}
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	_, _, err := AddFeed(st, srv.URL+"/feed", "", now)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient()

	// Round 1: 2 new items, auto name from feed title.
	rep := Refresh(context.Background(), st, c, RefreshOptions{Now: now})
	if rep.Added != 2 || rep.Failed != 0 || len(rep.Results) != 1 {
		t.Fatalf("rep1 = %+v", rep)
	}
	r := rep.Results[0]
	if r.Status != "updated" || r.Added != 2 || r.Total != 2 {
		t.Fatalf("res1 = %+v", r)
	}
	if st.Feeds[0].Name != "示例博客 & 技术周刊" {
		t.Fatalf("auto name = %q", st.Feeds[0].Name)
	}
	if st.Feeds[0].ETag != `"v1"` || st.Feeds[0].FetchedAt.IsZero() {
		t.Fatalf("feed meta = %+v", st.Feeds[0])
	}
	// Newest first: item 1 (Dec 24) before item 2 (Dec 23).
	if st.Items[0].Title != "第一篇 文章" || st.Items[1].Title != "第二篇" {
		t.Fatalf("order = %+v", st.Items)
	}

	// Mark one read.
	firstID := st.Items[0].ID
	if n, err := st.MarkRead(firstID[:6], ""); err != nil || n != 1 {
		t.Fatalf("mark read: n=%d err=%v", n, err)
	}

	// Round 2: +1 new item, no duplicates, read flag preserved.
	atomic.StoreInt32(&mode, 1)
	rep = Refresh(context.Background(), st, c, RefreshOptions{Now: now.Add(time.Minute)})
	if rep.Added != 1 || rep.Results[0].Total != 3 || len(st.Items) != 3 {
		t.Fatalf("rep2 = %+v items=%d", rep, len(st.Items))
	}
	if st.Feeds[0].ETag != `"v2"` {
		t.Fatalf("etag = %q", st.Feeds[0].ETag)
	}
	readFound := false
	for _, it := range st.Items {
		if it.ID == firstID {
			readFound = it.Read
		}
	}
	if !readFound {
		t.Fatal("read flag lost after refresh")
	}

	// Round 3: 304 not modified.
	atomic.StoreInt32(&mode, 3)
	rep = Refresh(context.Background(), st, c, RefreshOptions{Now: now.Add(2 * time.Minute)})
	if rep.Results[0].Status != "not_modified" || rep.Results[0].Total != 3 || rep.Failed != 0 {
		t.Fatalf("rep3 = %+v", rep)
	}
	if len(st.Items) != 3 {
		t.Fatalf("items changed on 304: %d", len(st.Items))
	}

	// Round 4: error records FailCount/LastError and keeps items.
	atomic.StoreInt32(&mode, 2)
	rep = Refresh(context.Background(), st, c, RefreshOptions{Now: now.Add(3 * time.Minute)})
	if rep.Failed != 1 || rep.Results[0].Status != "error" || !strings.Contains(rep.Results[0].Error, "502") {
		t.Fatalf("rep4 = %+v", rep)
	}
	if st.Feeds[0].FailCount != 1 || st.Feeds[0].LastError == "" {
		t.Fatalf("feed err state = %+v", st.Feeds[0])
	}
	if len(st.Items) != 3 {
		t.Fatalf("items lost on error: %d", len(st.Items))
	}

	// Round 5: recovery clears error state.
	atomic.StoreInt32(&mode, 0)
	rep = Refresh(context.Background(), st, c, RefreshOptions{Now: now.Add(4 * time.Minute)})
	if rep.Failed != 0 || st.Feeds[0].FailCount != 0 || st.Feeds[0].LastError != "" {
		t.Fatalf("rep5 = %+v feed=%+v", rep, st.Feeds[0])
	}

	// Named feed keeps its custom name even when feed title differs.
	st.Feeds[0].Named = true
	st.Feeds[0].Name = "自定义名"
	atomic.StoreInt32(&mode, 1)
	Refresh(context.Background(), st, c, RefreshOptions{Now: now.Add(5 * time.Minute)})
	if st.Feeds[0].Name != "自定义名" {
		t.Fatalf("named feed renamed to %q", st.Feeds[0].Name)
	}
}

func TestRefreshOnlyIDAndCallbacks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/b") {
			_, _ = w.Write([]byte(`<rss version="2.0"><channel><title>B</title><item><title>B1</title><link>https://b.test/1</link></item></channel></rss>`))
			return
		}
		_, _ = w.Write([]byte(`<rss version="2.0"><channel><title>A</title><item><title>A1</title><link>https://a.test/1</link></item></channel></rss>`))
	}))
	defer srv.Close()
	st := &State{Version: StateVersion}
	now := time.Now().UTC()
	fa, _, _ := AddFeed(st, srv.URL+"/a", "", now)
	fb, _, _ := AddFeed(st, srv.URL+"/b", "", now)
	calls := 0
	c := NewClient()
	rep := Refresh(context.Background(), st, c, RefreshOptions{OnlyID: fb.ID, OnResult: func(FeedResult) { calls++ }})
	if len(rep.Results) != 1 || rep.Results[0].FeedID != fb.ID || calls != 1 {
		t.Fatalf("rep = %+v calls=%d", rep, calls)
	}
	if len(st.Items) != 1 || st.Items[0].FeedID != fb.ID {
		t.Fatalf("items = %+v", st.Items)
	}
	if st.countFeed(fa.ID) != 0 {
		t.Fatal("feed A should not be fetched")
	}
}

func TestMergeItemIDFallbacks(t *testing.T) {
	st := &State{Version: StateVersion}
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	f, _, _ := AddFeed(st, "https://example.com/rss", "", now)

	// No guid, only link → dedupe by link.
	n := st.mergeFeedItems(f.ID, []ParsedItem{{Title: "A", Link: "https://example.com/a"}}, now)
	if n != 1 {
		t.Fatalf("n=%d", n)
	}
	n = st.mergeFeedItems(f.ID, []ParsedItem{{Title: "A changed title", Link: "https://example.com/a"}}, now)
	if n != 0 {
		t.Fatalf("link dedupe failed: n=%d", n)
	}
	// No guid, no link → dedupe by title.
	n = st.mergeFeedItems(f.ID, []ParsedItem{{Title: "OnlyTitle"}}, now)
	if n != 1 {
		t.Fatalf("n=%d", n)
	}
	n = st.mergeFeedItems(f.ID, []ParsedItem{{Title: "OnlyTitle"}}, now)
	if n != 0 {
		t.Fatalf("title dedupe failed: n=%d", n)
	}
	// Empty entry ignored.
	n = st.mergeFeedItems(f.ID, []ParsedItem{{Title: "", Link: ""}}, now)
	if n != 0 {
		t.Fatalf("empty entry added: n=%d", n)
	}
	// Zero published time falls back to fetch time.
	n = st.mergeFeedItems(f.ID, []ParsedItem{{GUID: "g", Title: "NoDate"}}, now)
	if n != 1 {
		t.Fatalf("n=%d", n)
	}
	for _, it := range st.Items {
		if it.Title == "NoDate" && !it.PublishedAt.Equal(now) {
			t.Fatalf("pub fallback = %v", it.PublishedAt)
		}
	}
	// Same guid with different title/link still dedupes.
	n = st.mergeFeedItems(f.ID, []ParsedItem{{GUID: "g", Title: "Renamed", Link: "https://x.test/other"}}, now)
	if n != 0 {
		t.Fatalf("guid dedupe failed: n=%d", n)
	}
}

func TestNormalizeCapsAndOrphans(t *testing.T) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	st := &State{Version: StateVersion}
	f1, _, _ := AddFeed(st, "https://one.example.com/rss", "", now)
	// 150 items, oldest first → cap keeps newest 100.
	items := make([]ParsedItem, 0, 150)
	for i := 0; i < 150; i++ {
		items = append(items, ParsedItem{GUID: fmt.Sprintf("g%d", i), Title: fmt.Sprintf("T%d", i), PublishedAt: now.Add(time.Duration(i) * time.Minute)})
	}
	st.mergeFeedItems(f1.ID, items, now)
	st.Normalize()
	if len(st.Items) != MaxItemsPerFeed {
		t.Fatalf("per-feed cap = %d, want %d", len(st.Items), MaxItemsPerFeed)
	}
	if st.Items[0].Title != "T149" || st.Items[len(st.Items)-1].Title != "T50" {
		t.Fatalf("cap kept wrong range: first=%q last=%q", st.Items[0].Title, st.Items[len(st.Items)-1].Title)
	}

	// Global cap: 9 feeds × 100 = 900 → 800 newest kept.
	st2 := &State{Version: StateVersion}
	var feeds []Feed
	for i := 0; i < 9; i++ {
		f, _, err := AddFeed(st2, fmt.Sprintf("https://f%d.example.com/rss", i), "", now)
		if err != nil {
			t.Fatal(err)
		}
		feeds = append(feeds, f)
		its := make([]ParsedItem, 0, 100)
		for j := 0; j < 100; j++ {
			its = append(its, ParsedItem{GUID: fmt.Sprintf("f%d-%d", i, j), Title: fmt.Sprintf("f%d-%d", i, j),
				PublishedAt: now.Add(time.Duration(i*100+j) * time.Minute)})
		}
		st2.mergeFeedItems(f.ID, its, now)
	}
	st2.Normalize()
	if len(st2.Items) != MaxItemsTotal {
		t.Fatalf("global cap = %d, want %d", len(st2.Items), MaxItemsTotal)
	}
	if st2.Items[0].Title != "f8-99" {
		t.Fatalf("newest not first: %q", st2.Items[0].Title)
	}

	// Orphan items dropped; duplicate IDs merged with read flag OR.
	st3 := &State{Version: StateVersion}
	f, _, _ := AddFeed(st3, "https://x.example.com/rss", "", now)
	st3.Items = []Item{
		{ID: "dup1", FeedID: f.ID, Title: "first", PublishedAt: now, FetchedAt: now},
		{ID: "dup1", FeedID: f.ID, Title: "second", PublishedAt: now, FetchedAt: now, Read: true},
		{ID: "orphan", FeedID: "deadbeef", Title: "orphan", PublishedAt: now, FetchedAt: now},
	}
	st3.Normalize()
	if len(st3.Items) != 1 || !st3.Items[0].Read || st3.Items[0].Title != "first" {
		t.Fatalf("normalize = %+v", st3.Items)
	}
}

func TestMarkReadAndRemoveAndFind(t *testing.T) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	st := &State{Version: StateVersion}
	fa, _, _ := AddFeed(st, "https://a.example.com/rss", "A", now)
	fb, _, _ := AddFeed(st, "https://b.example.com/rss", "B", now)
	st.mergeFeedItems(fa.ID, []ParsedItem{
		{GUID: "a1", Title: "A1", PublishedAt: now},
		{GUID: "a2", Title: "A2", PublishedAt: now.Add(-time.Minute)},
	}, now)
	st.mergeFeedItems(fb.ID, []ParsedItem{{GUID: "b1", Title: "B1", PublishedAt: now}}, now)
	st.Normalize()

	// FindFeed: ID, URL, unique prefix, ambiguous prefix, missing.
	if idx, err := st.FindFeed(fa.ID); err != nil || st.Feeds[idx].ID != fa.ID {
		t.Fatalf("find by id: %d %v", idx, err)
	}
	if idx, err := st.FindFeed(fa.URL); err != nil || st.Feeds[idx].ID != fa.ID {
		t.Fatalf("find by url: %d %v", idx, err)
	}
	if _, err := st.FindFeed("zzzz"); err == nil {
		t.Fatal("expected not found")
	}
	if _, err := st.FindFeed(""); err == nil {
		t.Fatal("expected error for empty ref")
	}

	// MarkRead all for feed A only.
	if n, err := st.MarkRead("all", fa.ID); err != nil || n != 2 {
		t.Fatalf("read all A: n=%d err=%v", n, err)
	}
	if st.UnreadCount("") != 1 || st.UnreadCount(fa.ID) != 0 || st.UnreadCount(fb.ID) != 1 {
		t.Fatalf("unread = %d/%d/%d", st.UnreadCount(""), st.UnreadCount(fa.ID), st.UnreadCount(fb.ID))
	}
	// Already read → 0.
	if n, err := st.MarkRead("all", fa.ID); err != nil || n != 0 {
		t.Fatalf("re-read: n=%d err=%v", n, err)
	}
	// Unknown item.
	if _, err := st.MarkRead("ffffffffffffffff", ""); err == nil {
		t.Fatal("expected unknown item error")
	}
	// Prefix match: make two items sharing first char to test ambiguity.
	st.Items = append(st.Items, Item{ID: "abcd000000000001", FeedID: fa.ID, Title: "p1", PublishedAt: now, FetchedAt: now})
	st.Items = append(st.Items, Item{ID: "abcd000000000002", FeedID: fa.ID, Title: "p2", PublishedAt: now, FetchedAt: now})
	if _, err := st.MarkRead("abcd", ""); err == nil || !strings.Contains(err.Error(), "匹配到") {
		t.Fatalf("ambiguous prefix err = %v", err)
	}
	if n, err := st.MarkRead("abcd000000000002", ""); err != nil || n != 1 {
		t.Fatalf("exact read: n=%d err=%v", n, err)
	}

	// ListItems filter.
	st.Normalize()
	if got := st.ListItems(ListFilter{FeedID: fb.ID}); len(got) != 1 || got[0].Title != "B1" {
		t.Fatalf("list feed B = %+v", got)
	}
	if got := st.ListItems(ListFilter{UnreadOnly: true}); len(got) != 2 {
		t.Fatalf("list unread = %+v", got)
	}
	if got := st.ListItems(ListFilter{Limit: 2}); len(got) != 2 {
		t.Fatalf("list limit = %d", len(got))
	}

	// RemoveFeed by URL removes its items too.
	removed, ok, err := st.RemoveFeed(fb.URL)
	if err != nil || !ok || removed.ID != fb.ID {
		t.Fatalf("remove: %+v ok=%v err=%v", removed, ok, err)
	}
	if st.countFeed(fb.ID) != 0 || len(st.Feeds) != 1 {
		t.Fatalf("after remove: feeds=%d items=%d", len(st.Feeds), len(st.Items))
	}
	if _, _, err := st.RemoveFeed("nope"); err == nil {
		t.Fatal("expected remove error")
	}
}

func TestDigest(t *testing.T) {
	now := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	st := &State{Version: StateVersion}
	f, _, _ := AddFeed(st, "https://a.example.com/rss", "示例源", now)
	st.mergeFeedItems(f.ID, []ParsedItem{
		{GUID: "new", Title: "最新一条", Link: "https://a.example.com/new", Summary: "摘要内容", PublishedAt: now.Add(-time.Hour)},
		{GUID: "mid", Title: "中间一条", Link: "https://a.example.com/mid", PublishedAt: now.Add(-5 * time.Hour)},
		{GUID: "old", Title: "很旧一条", Link: "https://a.example.com/old", PublishedAt: now.Add(-48 * time.Hour)},
	}, now)
	st.Normalize()

	all := st.Digest(time.Time{}, 10)
	if !strings.Contains(all, "共 3 条") || !strings.Contains(all, "最新一条") || !strings.Contains(all, "很旧一条") {
		t.Fatalf("all digest = %q", all)
	}
	if !strings.Contains(all, "[示例源]") || !strings.Contains(all, "https://a.example.com/new") || !strings.Contains(all, "摘要内容") {
		t.Fatalf("digest fields missing = %q", all)
	}
	since := st.Digest(now.Add(-24*time.Hour), 10)
	if !strings.Contains(since, "共 2 条") || strings.Contains(since, "很旧一条") {
		t.Fatalf("since digest = %q", since)
	}
	limited := st.Digest(time.Time{}, 1)
	if !strings.Contains(limited, "共 3 条") || !strings.Contains(limited, "仅显示最新 1 条") || strings.Contains(limited, "中间一条") {
		t.Fatalf("limited digest = %q", limited)
	}
	none := st.Digest(now.Add(time.Hour), 10)
	if !strings.Contains(none, "暂无更新") {
		t.Fatalf("empty digest = %q", none)
	}
	// Ordering: newest first.
	if strings.Index(all, "最新一条") > strings.Index(all, "中间一条") {
		t.Fatalf("digest not newest-first: %q", all)
	}
}

// --- benchmarks ---

func buildSyntheticRSS(n int) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Bench Feed</title><link>https://bench.example.com/</link>`)
	desc := `<p>This is a <b>benchmark</b> summary with &amp; entities and a <a href="https://bench.example.com/x">link</a>.</p>`
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `<item><title>Benchmark Item %d with some longer title text</title><link>https://bench.example.com/post/%d</link><guid>bench-%d</guid><pubDate>Thu, 24 Dec 2026 12:%02d:00 +0800</pubDate><description><![CDATA[%s]]></description></item>`,
			i, i, i, i%60, desc)
	}
	b.WriteString(`</channel></rss>`)
	return []byte(b.String())
}

func BenchmarkParseRSS100(b *testing.B) {
	data := buildSyntheticRSS(100)
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f, err := Parse(bytes.NewReader(data))
		if err != nil {
			b.Fatal(err)
		}
		if len(f.Items) != 100 {
			b.Fatalf("items = %d", len(f.Items))
		}
	}
}

func BenchmarkStripHTML(b *testing.B) {
	in := strings.Repeat(`<p>Hello <b>world</b> &amp; <a href="https://example.com/a?b=1&amp;c=2">friends</a> 中文内容 &#x4e2d;&#25991;</p>`, 32)
	b.ReportAllocs()
	b.SetBytes(int64(len(in)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if s := StripHTML(in, maxSummaryRunes); len(s) == 0 {
			b.Fatal("empty")
		}
	}
}

func benchState(b *testing.B) *State {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	st := &State{Version: StateVersion}
	for i := 0; i < 8; i++ {
		f, _, _ := AddFeed(st, fmt.Sprintf("https://f%d.example.com/rss", i), fmt.Sprintf("源 %d", i), now)
		its := make([]ParsedItem, 0, 100)
		for j := 0; j < 100; j++ {
			its = append(its, ParsedItem{
				GUID:        fmt.Sprintf("f%d-%d", i, j),
				Title:       fmt.Sprintf("条目 %d-%d 标题文本", i, j),
				Link:        fmt.Sprintf("https://f%d.example.com/post/%d", i, j),
				Summary:     "这是一段用于基准测试的摘要文本，包含一些常见的中文字符和标点。",
				PublishedAt: now.Add(-time.Duration(j) * time.Minute),
			})
		}
		st.mergeFeedItems(f.ID, its, now)
	}
	st.Normalize()
	return st
}

func BenchmarkDigest800(b *testing.B) {
	st := benchState(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if s := st.Digest(time.Time{}, 20); len(s) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkLoad800(b *testing.B) {
	dir := b.TempDir()
	st := benchState(b)
	if err := st.Save(dir); err != nil {
		b.Fatal(err)
	}
	raw, _ := os.ReadFile(Path(dir))
	b.ReportMetric(float64(len(raw)), "json_bytes")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Load(dir); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMergeRefresh100(b *testing.B) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	parsed := make([]ParsedItem, 0, 100)
	for j := 0; j < 100; j++ {
		parsed = append(parsed, ParsedItem{
			GUID:        fmt.Sprintf("g-%d", j),
			Title:       fmt.Sprintf("标题 %d", j),
			Link:        fmt.Sprintf("https://x.example.com/%d", j),
			Summary:     "摘要",
			PublishedAt: now.Add(-time.Duration(j) * time.Minute),
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		st := &State{Version: StateVersion}
		f, _, _ := AddFeed(st, "https://x.example.com/rss", "", now)
		// Pre-fill so the benchmark measures steady-state dedupe (0 new items).
		st.mergeFeedItems(f.ID, parsed, now)
		b.StartTimer()
		st.mergeFeedItems(f.ID, parsed, now)
		st.Normalize()
	}
}
