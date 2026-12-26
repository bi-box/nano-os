// Package site is a zero-dependency Markdown static site generator.
// Markdown posts live in <data>/site_src/*.md; Build() compiles clean dark/light
// HTML pages + an RSS feed into <data>/site/, which Nano Core C then serves 24x7
// via Linux sendfile() zero-copy at ~1.1 MiB whole-cgroup RAM.
package site

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type Config struct {
	Title    string `json:"title"`
	Subtitle string `json:"subtitle"`
	Author   string `json:"author"`
	BaseURL  string `json:"base_url,omitempty"`
}

type Post struct {
	Slug      string `json:"slug"`
	Title     string `json:"title"`
	Summary   string `json:"summary"`
	Body      string `json:"body,omitempty"`
	UpdatedAt int64  `json:"updated_at"`
	Size      int    `json:"size"`
}

type BuildStats struct {
	Posts      int   `json:"posts"`
	TotalBytes int64 `json:"total_bytes"`
	BuiltAt    int64 `json:"built_at"`
}

func srcDir(dataDir string) string { return filepath.Join(dataDir, "site_src") }
func outDir(dataDir string) string { return filepath.Join(dataDir, "site") }
func cfgPath(dataDir string) string { return filepath.Join(srcDir(dataDir), "config.json") }

var slugRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func ValidSlug(slug string) bool { return slugRe.MatchString(slug) }

func LoadConfig(dataDir string) Config {
	cfg := Config{
		Title:    "NanoEngine Blog",
		Subtitle: "运行在 64 MiB 极限机器上的零拷贝静态站点",
		Author:   "NanoEngine",
	}
	b, err := os.ReadFile(cfgPath(dataDir))
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(b, &cfg)
	if cfg.Title == "" {
		cfg.Title = "NanoEngine Blog"
	}
	return cfg
}

func SaveConfig(dataDir string, cfg Config) error {
	if err := os.MkdirAll(srcDir(dataDir), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := cfgPath(dataDir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, cfgPath(dataDir))
}

func SavePost(dataDir, slug, markdown string) error {
	if !ValidSlug(slug) {
		return errors.New("文章 slug 仅允许字母、数字、-、_（最长 64 字符）")
	}
	if len(markdown) > 512<<10 {
		return errors.New("单篇文章上限 512 KiB")
	}
	if err := os.MkdirAll(srcDir(dataDir), 0o700); err != nil {
		return err
	}
	p := filepath.Join(srcDir(dataDir), slug+".md")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(markdown), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func DeletePost(dataDir, slug string) error {
	if !ValidSlug(slug) {
		return errors.New("非法 slug")
	}
	return os.Remove(filepath.Join(srcDir(dataDir), slug+".md"))
}

func ReadPost(dataDir, slug string) (*Post, error) {
	if !ValidSlug(slug) {
		return nil, errors.New("非法 slug")
	}
	p := filepath.Join(srcDir(dataDir), slug+".md")
	fi, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	title, summary := extractTitleAndSummary(slug, string(b))
	return &Post{
		Slug:      slug,
		Title:     title,
		Summary:   summary,
		Body:      string(b),
		UpdatedAt: fi.ModTime().Unix(),
		Size:      len(b),
	}, nil
}

func ListPosts(dataDir string) []Post {
	entries, err := os.ReadDir(srcDir(dataDir))
	if err != nil {
		return []Post{}
	}
	out := []Post{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		slug := strings.TrimSuffix(e.Name(), ".md")
		if !ValidSlug(slug) {
			continue
		}
		p, err := ReadPost(dataDir, slug)
		if err != nil {
			continue
		}
		p.Body = ""
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt > out[j].UpdatedAt })
	return out
}

func extractTitleAndSummary(slug, md string) (string, string) {
	title := slug
	var summary string
	for _, raw := range strings.Split(md, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# ") && title == slug {
			title = strings.TrimSpace(strings.TrimPrefix(line, "# "))
			continue
		}
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "```") {
			continue
		}
		if summary == "" {
			r := []rune(line)
			if len(r) > 120 {
				summary = string(r[:120]) + "…"
			} else {
				summary = line
			}
			break
		}
	}
	return title, summary
}

// Build renders all Markdown posts in <data>/site_src/ into static HTML + rss.xml under <data>/site/.
func Build(dataDir string) (*BuildStats, error) {
	cfg := LoadConfig(dataDir)
	posts := ListPosts(dataDir)
	out := outDir(dataDir)
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, err
	}

	// Clean stale html files in site/ while keeping custom assets intact.
	if old, err := os.ReadDir(out); err == nil {
		for _, e := range old {
			if !e.IsDir() && (strings.HasSuffix(e.Name(), ".html") || e.Name() == "rss.xml") {
				_ = os.Remove(filepath.Join(out, e.Name()))
			}
		}
	}

	var totalBytes int64
	writePage := func(name, content string) error {
		p := filepath.Join(out, name)
		tmp := p + ".tmp"
		if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
			return err
		}
		totalBytes += int64(len(content))
		return os.Rename(tmp, p)
	}

	// Render each post.
	for _, meta := range posts {
		full, err := ReadPost(dataDir, meta.Slug)
		if err != nil {
			continue
		}
		bodyHTML := RenderMarkdown(full.Body)
		page := renderPageHTML(cfg, full.Title, fmt.Sprintf(
			`<div class="nav"><a href="/site/">← 返回文章列表</a><span>%s</span></div><article class="post">%s</article>`,
			time.Unix(full.UpdatedAt, 0).Format("2006-01-02 15:04"), bodyHTML))
		if err := writePage(full.Slug+".html", page); err != nil {
			return nil, err
		}
	}

	// Render index.html.
	var listHTML strings.Builder
	if len(posts) == 0 {
		listHTML.WriteString(`<div class="empty">还没有文章。在 NanoEngine 面板「静态博客」新建 Markdown 文章并点击构建发布。</div>`)
	} else {
		for _, p := range posts {
			fmt.Fprintf(&listHTML,
				`<a class="card" href="/site/%s.html"><h2>%s</h2><p>%s</p><div class="meta">%s</div></a>`,
				html.EscapeString(p.Slug), html.EscapeString(p.Title), html.EscapeString(p.Summary),
				time.Unix(p.UpdatedAt, 0).Format("2006-01-02"))
		}
	}
	index := renderPageHTML(cfg, cfg.Title, listHTML.String())
	if err := writePage("index.html", index); err != nil {
		return nil, err
	}

	// Render rss.xml.
	var rss strings.Builder
	rss.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel>`)
	fmt.Fprintf(&rss, `<title>%s</title><description>%s</description>`,
		html.EscapeString(cfg.Title), html.EscapeString(cfg.Subtitle))
	base := strings.TrimRight(cfg.BaseURL, "/")
	for _, p := range posts {
		link := base + "/site/" + p.Slug + ".html"
		fmt.Fprintf(&rss, `<item><title>%s</title><link>%s</link><description>%s</description><pubDate>%s</pubDate></item>`,
			html.EscapeString(p.Title), html.EscapeString(link), html.EscapeString(p.Summary),
			time.Unix(p.UpdatedAt, 0).UTC().Format(time.RFC1123Z))
	}
	rss.WriteString(`</channel></rss>`)
	if err := writePage("rss.xml", rss.String()); err != nil {
		return nil, err
	}

	return &BuildStats{Posts: len(posts), TotalBytes: totalBytes, BuiltAt: time.Now().Unix()}, nil
}

const siteCSS = `:root{--bg:#0b0f17;--card:#111827;--bd:#1f2a3d;--tx:#e7edf7;--mu:#8a97ad;--ac:#5b8cff;--ac2:#22d3a6}@media(prefers-color-scheme:light){:root{--bg:#f4f6fb;--card:#fff;--bd:#e2e8f2;--tx:#0f172a;--mu:#64748b;--ac:#3b6ef6;--ac2:#0ea97a}}*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--tx);font:15px/1.75 -apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC",sans-serif}.wrap{max-width:780px;margin:0 auto;padding:34px 18px 64px}header{margin-bottom:28px;padding-bottom:18px;border-bottom:1px solid var(--bd)}header h1{margin:0 0 4px;font-size:24px}header p{margin:0;color:var(--mu);font-size:13.5px}.card{display:block;text-decoration:none;color:inherit;background:var(--card);border:1px solid var(--bd);border-radius:14px;padding:18px 20px;margin-bottom:12px;transition:transform .15s,border-color .15s}.card:hover{transform:translateY(-2px);border-color:var(--ac)}.card h2{margin:0 0 6px;font-size:17px}.card p{margin:0 0 8px;color:var(--mu);font-size:13.5px}.meta{font-size:12px;color:var(--mu)}.nav{display:flex;justify-content:space-between;align-items:center;margin-bottom:18px;font-size:13px;color:var(--mu)}.nav a{color:var(--ac);text-decoration:none}.post h1,.post h2,.post h3{margin-top:1.4em;line-height:1.35}.post pre{background:var(--card);border:1px solid var(--bd);border-radius:10px;padding:14px;overflow-x:auto;font:13px/1.55 ui-monospace,SFMono-Regular,Consolas,monospace}.post code{background:var(--card);padding:2px 6px;border-radius:5px;font:13px ui-monospace,Consolas,monospace}.post pre code{background:none;padding:0}.post blockquote{margin:14px 0;padding:8px 16px;border-left:3px solid var(--ac);color:var(--mu);background:var(--card);border-radius:0 8px 8px 0}.post a{color:var(--ac)}.post hr{border:0;border-top:1px solid var(--bd);margin:24px 0}.empty{text-align:center;color:var(--mu);padding:42px;border:1px dashed var(--bd);border-radius:14px}footer{margin-top:40px;font-size:12px;color:var(--mu);text-align:center}`

func renderPageHTML(cfg Config, pageTitle, inner string) string {
	return fmt.Sprintf(`<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s</title><style>%s</style></head><body><div class="wrap"><header><h1>%s</h1><p>%s</p></header>%s<footer>Powered by NanoEngine · 24×7 Zero-Copy C Static Host · <a href="/site/rss.xml" style="color:var(--ac)">RSS</a></footer></div></body></html>`,
		html.EscapeString(pageTitle), siteCSS, html.EscapeString(cfg.Title), html.EscapeString(cfg.Subtitle), inner)
}

var (
	reInlineCode = regexp.MustCompile("`([^`]+)`")
	reBold       = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	reItalic     = regexp.MustCompile(`\*([^*]+)\*`)
	reLink       = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s]+|/[^)\s]*)\)`)
)

func renderInline(s string) string {
	esc := html.EscapeString(s)
	esc = reInlineCode.ReplaceAllString(esc, "<code>$1</code>")
	esc = reBold.ReplaceAllString(esc, "<strong>$1</strong>")
	esc = reItalic.ReplaceAllString(esc, "<em>$1</em>")
	esc = reLink.ReplaceAllString(esc, `<a href="$2" rel="noopener">$1</a>`)
	return esc
}

// RenderMarkdown converts a practical Markdown subset into XSS-safe HTML.
func RenderMarkdown(md string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var sb strings.Builder
	inCode := false
	inList := false

	closeList := func() {
		if inList {
			sb.WriteString("</ul>\n")
			inList = false
		}
	}

	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "```") {
			closeList()
			if !inCode {
				inCode = true
				sb.WriteString("<pre><code>")
			} else {
				inCode = false
				sb.WriteString("</code></pre>\n")
			}
			continue
		}
		if inCode {
			sb.WriteString(html.EscapeString(line))
			sb.WriteByte('\n')
			continue
		}
		if trim == "" {
			closeList()
			continue
		}
		if trim == "---" || trim == "***" {
			closeList()
			sb.WriteString("<hr>\n")
			continue
		}
		if strings.HasPrefix(trim, "#") {
			closeList()
			lvl := 0
			for lvl < len(trim) && lvl < 6 && trim[lvl] == '#' {
				lvl++
			}
			if lvl < len(trim) && trim[lvl] == ' ' {
				fmt.Fprintf(&sb, "<h%d>%s</h%d>\n", lvl, renderInline(strings.TrimSpace(trim[lvl+1:])), lvl)
				continue
			}
		}
		if strings.HasPrefix(trim, "> ") {
			closeList()
			fmt.Fprintf(&sb, "<blockquote>%s</blockquote>\n", renderInline(strings.TrimPrefix(trim, "> ")))
			continue
		}
		if strings.HasPrefix(trim, "- ") || strings.HasPrefix(trim, "* ") {
			if !inList {
				sb.WriteString("<ul>\n")
				inList = true
			}
			fmt.Fprintf(&sb, "<li>%s</li>\n", renderInline(trim[2:]))
			continue
		}
		closeList()
		fmt.Fprintf(&sb, "<p>%s</p>\n", renderInline(trim))
	}
	closeList()
	if inCode {
		sb.WriteString("</code></pre>\n")
	}
	return sb.String()
}
