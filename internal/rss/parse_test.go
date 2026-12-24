package rss

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const sampleRSS = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
<channel>
  <title>示例博客 &amp; 技术周刊</title>
  <link>https://example.com/</link>
  <item>
    <title>第一篇 &lt;b&gt;文章&lt;/b&gt;</title>
    <link>https://example.com/post/1</link>
    <guid isPermaLink="false">post-1</guid>
    <pubDate>Thu, 24 Dec 2026 12:30:00 +0800</pubDate>
    <description><![CDATA[<p>Hello <b>world</b> &amp; friends &#x4e2d;&#25991;</p><script>evil()</script>]]></description>
  </item>
  <item>
    <title>第二篇</title>
    <link>https://example.com/post/2</link>
    <pubDate>2026-12-23T08:00:00Z</pubDate>
    <content:encoded><![CDATA[<div>正文内容<br/>换行</div>]]></content:encoded>
  </item>
</channel>
</rss>`

func TestParseRSS2(t *testing.T) {
	f, err := Parse(strings.NewReader(sampleRSS))
	if err != nil {
		t.Fatal(err)
	}
	if f.Format != "rss2" {
		t.Fatalf("format = %q", f.Format)
	}
	if f.Title != "示例博客 & 技术周刊" {
		t.Fatalf("feed title = %q", f.Title)
	}
	if f.SiteURL != "https://example.com/" {
		t.Fatalf("site url = %q", f.SiteURL)
	}
	if len(f.Items) != 2 {
		t.Fatalf("items = %d", len(f.Items))
	}
	a := f.Items[0]
	if a.Title != "第一篇 文章" {
		t.Fatalf("title = %q", a.Title)
	}
	if a.GUID != "post-1" || a.Link != "https://example.com/post/1" {
		t.Fatalf("guid/link = %q/%q", a.GUID, a.Link)
	}
	if !a.PublishedAt.Equal(time.Date(2026, 12, 24, 4, 30, 0, 0, time.UTC)) {
		t.Fatalf("pub = %v", a.PublishedAt)
	}
	if !strings.Contains(a.Summary, "Hello world & friends 中文") {
		t.Fatalf("summary = %q", a.Summary)
	}
	if strings.Contains(a.Summary, "<") || strings.Contains(a.Summary, ">") {
		t.Fatalf("summary still has tags: %q", a.Summary)
	}
	b := f.Items[1]
	if b.Title != "第二篇" || !strings.Contains(b.Summary, "正文内容") {
		t.Fatalf("item2 = %+v", b)
	}
	if !b.PublishedAt.Equal(time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("item2 pub = %v", b.PublishedAt)
	}
}

const sampleAtom = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title type="text">Atom 测试源</title>
  <link rel="self" href="https://atom.example.com/feed.xml"/>
  <link rel="alternate" type="text/html" href="https://atom.example.com/"/>
  <entry>
    <id>urn:uuid:1111</id>
    <title>Entry One</title>
    <link rel="alternate" href="https://atom.example.com/e1"/>
    <link rel="enclosure" href="https://atom.example.com/e1.mp3"/>
    <published>2026-12-22T10:00:00Z</published>
    <updated>2026-12-24T10:00:00Z</updated>
    <summary type="html">&lt;p&gt;摘要 &amp;amp; 内容&lt;/p&gt;</summary>
  </entry>
  <entry>
    <id>urn:uuid:2222</id>
    <title>Entry Two</title>
    <link href="https://atom.example.com/e2"/>
    <updated>2026-12-21T10:00:00Z</updated>
    <content type="xhtml"><div xmlns="http://www.w3.org/1999/xhtml">XHTML <b>正文</b></div></content>
  </entry>
</feed>`

func TestParseAtom(t *testing.T) {
	f, err := Parse(strings.NewReader(sampleAtom))
	if err != nil {
		t.Fatal(err)
	}
	if f.Format != "atom" {
		t.Fatalf("format = %q", f.Format)
	}
	if f.Title != "Atom 测试源" {
		t.Fatalf("title = %q", f.Title)
	}
	if f.SiteURL != "https://atom.example.com/" {
		t.Fatalf("site url = %q (must prefer rel=alternate over rel=self)", f.SiteURL)
	}
	if len(f.Items) != 2 {
		t.Fatalf("items = %d", len(f.Items))
	}
	a := f.Items[0]
	if a.GUID != "urn:uuid:1111" || a.Link != "https://atom.example.com/e1" {
		t.Fatalf("a = %+v", a)
	}
	if a.Summary != "摘要 & 内容" {
		t.Fatalf("summary = %q", a.Summary)
	}
	// published wins over updated
	if !a.PublishedAt.Equal(time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("pub = %v", a.PublishedAt)
	}
	b := f.Items[1]
	if b.Link != "https://atom.example.com/e2" {
		t.Fatalf("b link = %q", b.Link)
	}
	if !strings.Contains(b.Summary, "XHTML") || !strings.Contains(b.Summary, "正文") {
		t.Fatalf("b summary = %q", b.Summary)
	}
	// no published → falls back to updated
	if !b.PublishedAt.Equal(time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("b pub = %v", b.PublishedAt)
	}
}

func TestParseRDF(t *testing.T) {
	const rdf = `<?xml version="1.0"?>
<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/">
  <channel><title>RDF 源</title><link>https://rdf.example.com/</link></channel>
  <item><title>RDF Item</title><link>https://rdf.example.com/1</link><dc:date xmlns:dc="http://purl.org/dc/elements/1.1/">2026-12-20T00:00:00Z</dc:date></item>
</rdf:RDF>`
	f, err := Parse(strings.NewReader(rdf))
	if err != nil {
		t.Fatal(err)
	}
	if f.Format != "rdf" || f.Title != "RDF 源" || len(f.Items) != 1 {
		t.Fatalf("rdf = %+v", f)
	}
	if f.Items[0].Title != "RDF Item" || f.Items[0].Link != "https://rdf.example.com/1" {
		t.Fatalf("item = %+v", f.Items[0])
	}
}

func TestParseErrors(t *testing.T) {
	if _, err := Parse(strings.NewReader("<html><body>not a feed</body></html>")); err == nil {
		t.Fatal("expected error for non-feed root")
	}
	if _, err := Parse(strings.NewReader("<rss><channel><item><title>oops")); err == nil {
		t.Fatal("expected error for malformed XML")
	}
	if _, err := Parse(strings.NewReader("")); err == nil {
		t.Fatal("expected error for empty document")
	}
	// GBK is rejected with a clear message (no third-party decoder).
	gbk := `<?xml version="1.0" encoding="gb2312"?><rss><channel><title>x</title></channel></rss>`
	if _, err := Parse(strings.NewReader(gbk)); err == nil || !strings.Contains(err.Error(), "字符集") {
		t.Fatalf("gbk err = %v", err)
	}
}

func TestParseLatin1(t *testing.T) {
	// "café" in ISO-8859-1 (0xE9).
	doc := "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><rss><channel><title>caf\xe9</title><item><title>na\xefve</title><link>https://x.test/a</link></item></channel></rss>"
	f, err := Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	if f.Title != "café" || f.Items[0].Title != "naïve" {
		t.Fatalf("latin1 = %q / %q", f.Title, f.Items[0].Title)
	}
}

func TestParseEntryLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<rss version="2.0"><channel><title>many</title>`)
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&b, `<item><title>Item %d</title><link>https://x.test/%d</link></item>`, i, i)
	}
	b.WriteString(`</channel></rss>`)
	f, err := parseLimit(strings.NewReader(b.String()), 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Items) != 50 {
		t.Fatalf("items = %d, want 50", len(f.Items))
	}
	if f.Items[0].Title != "Item 0" || f.Items[49].Title != "Item 49" {
		t.Fatalf("order broken: %q .. %q", f.Items[0].Title, f.Items[49].Title)
	}
	// Default limit caps at 200.
	f2, err := Parse(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(f2.Items) != defaultMaxEntries {
		t.Fatalf("default cap = %d", len(f2.Items))
	}
}

func TestParseFieldBounds(t *testing.T) {
	longTitle := strings.Repeat("标题", 400)
	longDesc := strings.Repeat("<p>段落 &amp; 内容</p>", 500)
	doc := `<rss version="2.0"><channel><title>t</title><item><title>` + longTitle + `</title><link>https://x.test/1</link><description>` + longDesc + `</description></item></channel></rss>`
	f, err := Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	it := f.Items[0]
	if n := len([]rune(it.Title)); n > maxTitleRunes+1 {
		t.Fatalf("title runes = %d", n)
	}
	if n := len([]rune(it.Summary)); n > maxSummaryRunes+1 {
		t.Fatalf("summary runes = %d", n)
	}
	if !strings.HasSuffix(it.Title, "…") || !strings.HasSuffix(it.Summary, "…") {
		t.Fatalf("expected ellipsis: %q / %q", shortForTest(it.Title), shortForTest(it.Summary))
	}
}

func TestParseDropsUnsafeLink(t *testing.T) {
	doc := `<rss version="2.0"><channel><title>t</title><item><title>bad</title><link>javascript:alert(1)</link></item></channel></rss>`
	f, err := Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	if f.Items[0].Link != "" {
		t.Fatalf("unsafe link kept: %q", f.Items[0].Link)
	}
}

func TestParseNestedFieldNotConfused(t *testing.T) {
	// A <title> nested inside <media:group> must not overwrite the entry title,
	// and <source><title> must be ignored.
	doc := `<rss version="2.0" xmlns:media="http://search.yahoo.com/mrss/"><channel><title>feed</title>
	<item><title>Real Title</title><link>https://x.test/1</link>
	<source url="https://other.test/rss">Other Source</source>
	<media:group><media:title>Media Title</media:title></media:group>
	</item></channel></rss>`
	f, err := Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Items) != 1 || f.Items[0].Title != "Real Title" {
		t.Fatalf("items = %+v", f.Items)
	}
}

func TestStripHTML(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"<p>Hello <b>world</b></p>", 100, "Hello world"},
		{"a &amp; b &lt; c &gt; d &quot;e&quot; &#39;f&#39;", 100, `a & b < c > d "e" 'f'`},
		{"中文&#x4e2d;&#25991;&nbsp;结束", 100, "中文中文 结束"},
		{"  multiple \n\t spaces  ", 100, "multiple spaces"},
		{"<a href=\"https://x\" title=\"a>b\">link</a> text", 100, "link text"},
		{"one two three four", 7, "one two…"},
		{"&unknown; stays", 100, "&unknown; stays"},
		{"<script>alert(1)</script>after", 100, "alert(1) after"},
		{"", 100, ""},
		{"<p></p>", 100, ""},
	}
	for _, c := range cases {
		got := StripHTML(c.in, c.max)
		if got != c.want {
			t.Errorf("StripHTML(%q,%d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

func TestParseFeedTime(t *testing.T) {
	cases := map[string]time.Time{
		"Thu, 24 Dec 2026 12:30:00 +0800": time.Date(2026, 12, 24, 4, 30, 0, 0, time.UTC),
		"Thu, 24 Dec 2026 12:30:00 GMT":   time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC),
		"2026-12-24T12:30:00Z":            time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC),
		"2026-12-24T12:30:00+08:00":       time.Date(2026, 12, 24, 4, 30, 0, 0, time.UTC),
		"2026-12-24 12:30:00":             time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC),
		"2026-12-24":                      time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC),
	}
	for in, want := range cases {
		got := parseFeedTime(in)
		if !got.Equal(want) {
			t.Errorf("parseFeedTime(%q) = %v, want %v", in, got, want)
		}
	}
	if !parseFeedTime("not a date").IsZero() {
		t.Error("garbage date should be zero")
	}
}

func TestParseEntityNoPanic(t *testing.T) {
	// Feed hostile entity strings through StripHTML to make sure nothing panics.
	inputs := []string{"&", "&#", "&#x", "&#xZZ;", "&#99999999999;", "&amp", "a<b", "<<<>>>", "\x00\xff", "&#0;"}
	for _, in := range inputs {
		_ = StripHTML(in, 10)
	}
	// XML decoder must not blow up on DOCTYPE with entities.
	doc := `<?xml version="1.0"?><!DOCTYPE rss [<!ENTITY x "boom">]><rss><channel><title>&x;</title></channel></rss>`
	if _, err := Parse(strings.NewReader(doc)); err == nil {
		t.Log("entity accepted (decoder expanded or ignored)")
	}
}

func shortForTest(s string) string {
	if len(s) > 40 {
		return s[:40]
	}
	return s
}
