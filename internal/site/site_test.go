package site

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSiteBuildAndXSSDefense(t *testing.T) {
	dir := t.TempDir()
	_ = SaveConfig(dir, Config{Title: "My Nano Site", Subtitle: "64MB Blog", Author: "me"})
	md := "# Hello Nano\n\nWelcome to **NanoEngine** with `sendfile` and [link](https://example.com) and <script>alert(1)</script>.\n\n- item 1\n- item 2\n\n```go\nfmt.Println(1)\n```\n"
	if err := SavePost(dir, "hello-world", md); err != nil {
		t.Fatal(err)
	}
	stats, err := Build(dir)
	if err != nil || stats.Posts != 1 {
		t.Fatalf("build failed: %+v err=%v", stats, err)
	}
	idx, err := os.ReadFile(filepath.Join(dir, "site", "index.html"))
	if err != nil || !strings.Contains(string(idx), "Hello Nano") {
		t.Fatalf("index.html invalid: %v", err)
	}
	post, err := os.ReadFile(filepath.Join(dir, "site", "hello-world.html"))
	if err != nil {
		t.Fatal(err)
	}
	ps := string(post)
	if strings.Contains(ps, "<script>") {
		t.Fatalf("XSS not escaped in rendered post: %s", ps)
	}
	if !strings.Contains(ps, "<strong>NanoEngine</strong>") || !strings.Contains(ps, "<pre><code>") {
		t.Fatalf("markdown rendering missing elements: %s", ps)
	}
	if _, err := os.Stat(filepath.Join(dir, "site", "rss.xml")); err != nil {
		t.Fatalf("rss.xml missing: %v", err)
	}
}
