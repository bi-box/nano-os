package dl

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestYouTubeProfileFallback verifies that when the first client profile is rejected
// (UNPLAYABLE), Parse falls through to the next profile in the matrix and uses that
// profile's version + User-Agent for the resulting media plan headers.
func TestYouTubeProfileFallback(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/youtubei/v1/player" {
			http.NotFound(w, r)
			return
		}
		if ae := r.Header.Get("Accept-Encoding"); ae != "identity" {
			t.Errorf("YouTube player request must send Accept-Encoding: identity, got %q", ae)
		}
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Context struct {
				Client struct {
					ClientVersion string `json:"clientVersion"`
				} `json:"client"`
			} `json:"context"`
		}
		_ = json.Unmarshal(b, &req)
		mu.Lock()
		seen = append(seen, req.Context.Client.ClientVersion)
		mu.Unlock()
		if req.Context.Client.ClientVersion == ytProfiles[0].Version {
			w.Write([]byte(`{"playabilityStatus":{"status":"UNPLAYABLE","reason":"first blocked"},"streamingData":{}}`))
			return
		}
		w.Write([]byte(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"dQw4w9WgXcQ","title":"Fallback OK","author":"Creator","lengthSeconds":"10"},"streamingData":{"formats":[],"adaptiveFormats":[` +
			`{"itag":137,"url":"` + srv.URL + `/v137","mimeType":"video/mp4; codecs=\"avc1.640028\"","qualityLabel":"1080p","height":1080,"fps":30,"bitrate":800000,"contentLength":"1024"},` +
			`{"itag":140,"url":"` + srv.URL + `/a140","mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","bitrate":129000,"contentLength":"512"}]}}}`))
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{APIBase: srv.URL} })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := s.Parse(ctx, "https://www.youtube.com/watch?v=dQw4w9WgXcQ")
	if err != nil {
		t.Fatalf("fallback parse failed: %v", err)
	}
	if info.Title != "Fallback OK" {
		t.Fatalf("unexpected title %q", info.Title)
	}
	mu.Lock()
	gotSeen := append([]string(nil), seen...)
	mu.Unlock()
	if len(gotSeen) != 2 || gotSeen[0] != ytProfiles[0].Version || gotSeen[1] != ytProfiles[1].Version {
		t.Fatalf("expected fallback across first two profiles, saw versions %v", gotSeen)
	}
	plan, ok := info.plans["mux:137"]
	if !ok {
		t.Fatalf("expected mux:137 option, got %+v", info.Options)
	}
	if ua := plan.headers.Get("User-Agent"); ua != ytProfiles[1].UA {
		t.Fatalf("media headers UA = %q, want second profile UA %q", ua, ytProfiles[1].UA)
	}
}

// TestYouTubeProfilesMatrixGuard locks in the verified profile matrix shape: at least
// four distinct client versions across both ANDROID and ANDROID_VR families so a single
// Google-side block cannot break parsing.
func TestYouTubeProfilesMatrixGuard(t *testing.T) {
	versions := map[string]bool{}
	android20 := 0
	ios20 := 0
	vr := 0
	for _, p := range ytProfiles {
		if p.Name == "" || p.Version == "" || p.UA == "" {
			t.Fatalf("incomplete profile: %+v", p)
		}
		if p.IsAndroid && p.SDK == 0 {
			t.Fatalf("android profile missing SDK: %+v", p)
		}
		if p.IsIOS && (p.DeviceMake == "" || p.DeviceModel == "" || p.OSName == "" || p.OSVersion == "") {
			t.Fatalf("ios profile missing device fields: %+v", p)
		}
		if !strings.Contains(p.UA, p.Version) {
			t.Fatalf("UA %q does not match profile version %q", p.UA, p.Version)
		}
		wantPrefix := "com.google.android.apps.youtube.vr.oculus/"
		switch p.Name {
		case "ANDROID":
			wantPrefix = "com.google.android.youtube/"
		case "IOS_PRODUCER":
			wantPrefix = "com.google.ios.youtubeproducer/"
		case "IOS":
			wantPrefix = "com.google.ios.youtube/"
		}
		if !strings.Contains(p.UA, wantPrefix) {
			t.Fatalf("UA %q does not match client name %q", p.UA, p.Name)
		}
		versions[p.Version] = true
		switch p.Name {
		case "ANDROID":
			android20++
		case "IOS", "IOS_PRODUCER":
			ios20++
		case "ANDROID_VR":
			vr++
		}
	}
	if len(versions) < 7 {
		t.Fatalf("expected >=7 distinct client versions in fallback matrix, got %d", len(versions))
	}
	if android20 < 2 || ios20 < 3 || vr < 4 {
		t.Fatalf("expected >=2 ANDROID 20.x, >=3 IOS/IOS_PRODUCER and >=4 ANDROID_VR profiles, got %d / %d / %d", android20, ios20, vr)
	}
	if ytProfiles[0].Name != "ANDROID" || ytProfiles[0].Version == ytProfiles[1].Version {
		t.Fatalf("leading ANDROID 20.x profiles must have distinct versions: %+v", ytProfiles[:2])
	}
}

// TestYouTubeLoginRequiredRetry verifies that transient LOGIN_REQUIRED bot challenges
// are retried on the leading profile before giving up, so a probabilistic challenge
// does not break direct downloads or background save tasks.
func TestYouTubeLoginRequiredRetry(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n <= 2 {
			w.Write([]byte(`{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you're not a bot"}}`))
			return
		}
		w.Write([]byte(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"1u921CXaVI4","title":"Retry OK","author":"Creator","lengthSeconds":"112"},"streamingData":{"formats":[],"adaptiveFormats":[` +
			`{"itag":137,"url":"` + srv.URL + `/v137","mimeType":"video/mp4; codecs=\"avc1.640028\"","qualityLabel":"1080p","height":1080,"fps":30,"bitrate":800000,"contentLength":"1024"},` +
			`{"itag":140,"url":"` + srv.URL + `/a140","mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","bitrate":129000,"contentLength":"512"}]}}}`))
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{APIBase: srv.URL} })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := s.Parse(ctx, "https://www.youtube.com/watch?v=1u921CXaVI4")
	if err != nil {
		t.Fatalf("retry parse failed: %v", err)
	}
	if info.Title != "Retry OK" {
		t.Fatalf("unexpected title %q", info.Title)
	}
	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 3 {
		t.Fatalf("expected 3 player API calls (2 challenged + 1 OK), got %d", got)
	}
}
