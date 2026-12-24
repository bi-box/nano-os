// Package rss implements a low-memory RSS/Atom/RDF feed aggregator for NanoEngine.
//
// Design goals (1 vCPU / 64 MiB RAM target):
//   - Streaming XML parse with encoding/xml Decoder.Token: never builds a DOM,
//     never holds the whole feed in memory, and caps every captured field
//     (8 KiB) plus entry count (200) plus document size (2 MiB).
//   - Plain-text summaries only: HTML tags and entities are stripped on the fly
//     and truncated to a bounded number of runes.
//   - No third-party dependencies, no background goroutines.
package rss

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// maxFieldBytes caps a single captured XML text node (title/description/...).
	maxFieldBytes = 8 << 10
	// defaultMaxEntries caps how many entries a single feed parse keeps (newest first as delivered).
	defaultMaxEntries = 200
	// maxSummaryRunes is the plain-text summary length stored per item.
	maxSummaryRunes = 400
	// maxTitleRunes is the cleaned title length stored per item.
	maxTitleRunes = 300
)

// ParsedItem is one feed entry produced by Parse (before dedup/persistence).
type ParsedItem struct {
	GUID        string
	Title       string
	Link        string
	Summary     string
	PublishedAt time.Time
}

// ParsedFeed is the result of parsing one RSS 2.0 / Atom 1.0 / RDF (RSS 1.0) document.
type ParsedFeed struct {
	Title   string
	SiteURL string
	Format  string // "rss2" | "atom" | "rdf"
	Items   []ParsedItem
}

// Parse parses an RSS/Atom/RDF stream with the default entry limit.
func Parse(r io.Reader) (*ParsedFeed, error) {
	return parseLimit(r, defaultMaxEntries)
}

type captureKind int

const (
	capNone captureKind = iota
	capTitle
	capLink
	capGUID
	capPubDate
	capUpdated
	capSummary
	capFeedTitle
	capFeedLink
)

type fieldCapture struct {
	depth int
	kind  captureKind
	buf   []byte
}

func (f *fieldCapture) append(b []byte) {
	if len(f.buf) >= maxFieldBytes {
		return
	}
	n := maxFieldBytes - len(f.buf)
	if len(b) < n {
		n = len(b)
	}
	f.buf = append(f.buf, b[:n]...)
}

type parser struct {
	feed      ParsedFeed
	stack     []string
	inItem    bool
	itemDepth int
	item      *itemAcc
	field     *fieldCapture
	entries   int
	skipItem  bool
	skipDepth int
	maxItems  int
}

type itemAcc struct {
	title   string
	link    string
	linkAlt bool
	guid    string
	pub     time.Time
	upd     time.Time
	summary string
	hasSum  bool
}

// parseLimit parses at most maxItems entries. It is deliberately strict:
// malformed XML fails the whole fetch so we never mark a truncated feed as synced.
func parseLimit(r io.Reader, maxItems int) (*ParsedFeed, error) {
	if maxItems <= 0 {
		maxItems = defaultMaxEntries
	}
	dec := xml.NewDecoder(r)
	dec.Strict = true
	dec.CharsetReader = charsetReader
	p := &parser{maxItems: maxItems}
	p.feed.Format = ""
	sawRoot := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, errTooLarge) {
				return nil, err
			}
			return nil, fmt.Errorf("XML 解析失败: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if !sawRoot {
				sawRoot = true
				switch local {
				case "rss":
					p.feed.Format = "rss2"
				case "feed":
					p.feed.Format = "atom"
				case "rdf":
					p.feed.Format = "rdf"
				default:
					return nil, fmt.Errorf("不是有效的 RSS/Atom 订阅源（根元素 <%s>）", t.Name.Local)
				}
			}
			p.stack = append(p.stack, local)
			p.onStart(t, local)
		case xml.EndElement:
			p.onEnd(len(p.stack))
			if len(p.stack) > 0 {
				p.stack = p.stack[:len(p.stack)-1]
			}
		case xml.CharData:
			if p.field != nil {
				p.field.append(t)
			}
		}
	}
	if !sawRoot {
		return nil, errors.New("订阅源内容为空")
	}
	if p.inItem && p.item != nil {
		p.finishItem()
	}
	p.feed.Title = truncateRunes(cleanInline(p.feed.Title), 120)
	p.feed.SiteURL = strings.TrimSpace(p.feed.SiteURL)
	return &p.feed, nil
}

func (p *parser) onStart(t xml.StartElement, local string) {
	depth := len(p.stack)
	// Item boundaries (RSS <item> / Atom <entry>).
	if !p.inItem && (local == "item" || local == "entry") {
		if p.entries >= p.maxItems {
			p.skipItem = true
			p.skipDepth = depth
			return
		}
		p.inItem = true
		p.itemDepth = depth
		p.item = &itemAcc{}
		return
	}
	if p.skipItem {
		return
	}

	if p.inItem && p.item != nil {
		// Only direct children of <item>/<entry> start a capture.
		if depth == p.itemDepth+1 {
			switch local {
			case "link":
				if href := attrVal(t, "href"); href != "" {
					rel := strings.ToLower(attrVal(t, "rel"))
					if (rel == "" || rel == "alternate") && !p.item.linkAlt {
						p.item.link = href
						p.item.linkAlt = rel == "alternate"
					}
					return
				}
				p.startField(capLink, depth)
			case "title":
				p.startField(capTitle, depth)
			case "guid", "id":
				p.startField(capGUID, depth)
			case "pubdate":
				p.startField(capPubDate, depth)
			case "published":
				p.startField(capPubDate, depth)
			case "updated":
				p.startField(capUpdated, depth)
			case "description", "summary", "content", "encoded":
				if !p.item.hasSum {
					p.startField(capSummary, depth)
				}
			}
		}
		return
	}

	// Feed-level title / site link (RSS <channel><title>, Atom <feed><title>).
	if len(p.stack) >= 2 {
		parent := p.stack[len(p.stack)-2]
		if parent == "channel" || parent == "feed" {
			switch local {
			case "title":
				if p.feed.Title == "" {
					p.startField(capFeedTitle, depth)
				}
			case "link":
				if href := attrVal(t, "href"); href != "" {
					rel := strings.ToLower(attrVal(t, "rel"))
					if (rel == "" || rel == "alternate") && p.feed.SiteURL == "" {
						p.feed.SiteURL = href
					}
				} else if p.feed.SiteURL == "" {
					p.startField(capFeedLink, depth)
				}
			}
		}
	}
}

func (p *parser) startField(kind captureKind, depth int) {
	if p.field != nil {
		return
	}
	p.field = &fieldCapture{depth: depth, kind: kind}
}

func (p *parser) onEnd(depth int) {
	if p.field != nil && p.field.depth == depth {
		f := p.field
		p.field = nil
		text := string(f.buf)
		switch f.kind {
		case capFeedTitle:
			if p.feed.Title == "" {
				p.feed.Title = text
			}
		case capFeedLink:
			if p.feed.SiteURL == "" {
				p.feed.SiteURL = strings.TrimSpace(text)
			}
		default:
			if p.item != nil {
				p.applyField(f.kind, text)
			}
		}
	}
	if p.skipItem && depth == p.skipDepth {
		p.skipItem = false
		return
	}
	if p.inItem && depth == p.itemDepth {
		p.finishItem()
	}
}

func (p *parser) applyField(kind captureKind, text string) {
	it := p.item
	switch kind {
	case capTitle:
		if it.title == "" {
			it.title = text
		}
	case capLink:
		if strings.TrimSpace(text) != "" && it.link == "" {
			it.link = text
		}
	case capGUID:
		if it.guid == "" {
			it.guid = text
		}
	case capPubDate:
		if it.pub.IsZero() {
			it.pub = parseFeedTime(text)
		}
	case capUpdated:
		if it.upd.IsZero() {
			it.upd = parseFeedTime(text)
		}
	case capSummary:
		if !it.hasSum {
			it.hasSum = true
			it.summary = text
		}
	}
}

func (p *parser) finishItem() {
	it := p.item
	p.item = nil
	p.inItem = false
	p.itemDepth = 0
	if it == nil {
		return
	}
	p.entries++
	title := truncateRunes(cleanInline(it.title), maxTitleRunes)
	link := strings.TrimSpace(it.link)
	if link != "" && !isHTTPURL(link) {
		// Drop javascript:/data: links from untrusted feeds.
		link = ""
	}
	summary := StripHTML(it.summary, maxSummaryRunes)
	if title == "" && link == "" {
		return // useless entry
	}
	if title == "" {
		title = link
	}
	pub := it.pub
	if pub.IsZero() {
		pub = it.upd
	}
	p.feed.Items = append(p.feed.Items, ParsedItem{
		GUID:        strings.TrimSpace(it.guid),
		Title:       title,
		Link:        link,
		Summary:     summary,
		PublishedAt: pub,
	})
}

func attrVal(t xml.StartElement, local string) string {
	for _, a := range t.Attr {
		if strings.EqualFold(a.Name.Local, local) {
			return a.Value
		}
	}
	return ""
}

func isHTTPURL(s string) bool {
	l := strings.ToLower(s)
	return strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://")
}

// cleanInline strips HTML tags/entities then collapses whitespace (for titles).
func cleanInline(s string) string {
	return StripHTML(s, maxTitleRunes)
}

// parseFeedTime tries the common RSS/Atom date layouts. Returns zero if unknown.
func parseFeedTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range feedTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

var feedTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	time.RFC1123Z,
	time.RFC1123,
	time.RFC822Z,
	time.RFC822,
	time.RFC850,
	time.ANSIC,
	"Mon, 2 Jan 2006 15:04:05 MST",
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05",
	"2006-01-02T15:04:05Z0700",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05 -0700",
	"2006-01-02 15:04:05",
	"2006-01-02",
	"2006/01/02 15:04:05",
}

// charsetReader supports UTF-8/ASCII and Latin-1 without third-party packages.
// Feeds declaring GBK/Big5 are rejected with a clear message (re-encode to UTF-8).
func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	c := strings.ToLower(strings.TrimSpace(charset))
	switch c {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "latin1", "latin-1", "windows-1252", "cp1252":
		raw, err := io.ReadAll(io.LimitReader(input, maxDocumentBytes+1))
		if err != nil {
			return nil, err
		}
		if len(raw) > maxDocumentBytes {
			return nil, errTooLarge
		}
		var b strings.Builder
		b.Grow(len(raw) * 2)
		for _, ch := range raw {
			b.WriteRune(rune(ch))
		}
		return strings.NewReader(b.String()), nil
	default:
		return nil, fmt.Errorf("不支持的 XML 字符集 %q（请使用 UTF-8 订阅源）", charset)
	}
}

// StripHTML converts a fragment of (possibly escaped) HTML into single-line plain
// text: tags are dropped, common named/numeric entities decoded, whitespace
// collapsed, and the result truncated to maxRunes runes (with a trailing "…").
// It is allocation-bounded: output stops growing once maxRunes is reached.
func StripHTML(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	var b strings.Builder
	if len(s) < 512 {
		b.Grow(len(s))
	} else {
		b.Grow(min(len(s), maxRunes*4))
	}
	runes := 0
	pendingSpace := false
	inTag := false
	var quote byte
	flushSpace := func() {
		if pendingSpace && b.Len() > 0 {
			b.WriteByte(' ')
			runes++
		}
		pendingSpace = false
	}
	for i := 0; i < len(s); {
		c := s[i]
		if inTag {
			switch {
			case quote != 0:
				if c == quote {
					quote = 0
				}
			case c == '"' || c == '\'':
				quote = c
			case c == '>':
				inTag = false
			}
			i++
			continue
		}
		if c == '<' {
			inTag = true
			// Treat block-ish tags as a word break.
			pendingSpace = true
			i++
			continue
		}
		if c == '&' {
			if r, n, ok := decodeEntity(s[i:]); ok {
				i += n
				if r == 0 {
					pendingSpace = true
					continue
				}
				if r == ' ' || r == '\n' || r == '\t' || r == '\r' {
					pendingSpace = true
					continue
				}
				if runes >= maxRunes {
					b.WriteString("…")
					return strings.TrimSpace(b.String())
				}
				flushSpace()
				b.WriteRune(r)
				runes++
				continue
			}
			// Unknown entity: keep literally.
			if runes >= maxRunes {
				b.WriteString("…")
				return strings.TrimSpace(b.String())
			}
			flushSpace()
			b.WriteByte('&')
			runes++
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			pendingSpace = true
			i++
			continue
		}
		// Fast path for ASCII printable runs.
		if c < utf8.RuneSelf {
			if c < 0x20 || c == 0x7f {
				i++
				continue
			}
			if runes >= maxRunes {
				b.WriteString("…")
				return strings.TrimSpace(b.String())
			}
			flushSpace()
			b.WriteByte(c)
			runes++
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			continue
		}
		if unicode.IsSpace(r) || r == '\u00a0' {
			pendingSpace = true
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		if runes >= maxRunes {
			b.WriteString("…")
			return strings.TrimSpace(b.String())
		}
		flushSpace()
		b.WriteRune(r)
		runes++
	}
	return strings.TrimSpace(b.String())
}

// decodeEntity decodes &amp; / &#123; / &#x1F600; at the start of s.
// Returns (rune, bytesConsumed, ok). A rune of 0 means "space".
func decodeEntity(s string) (rune, int, bool) {
	if len(s) < 3 || s[0] != '&' {
		return 0, 0, false
	}
	semi := -1
	limit := len(s)
	if limit > 12 {
		limit = 12
	}
	for i := 1; i < limit; i++ {
		if s[i] == ';' {
			semi = i
			break
		}
	}
	if semi < 0 {
		return 0, 0, false
	}
	body := s[1:semi]
	switch body {
	case "amp":
		return '&', semi + 1, true
	case "lt":
		return '<', semi + 1, true
	case "gt":
		return '>', semi + 1, true
	case "quot":
		return '"', semi + 1, true
	case "apos":
		return '\'', semi + 1, true
	case "nbsp":
		return 0, semi + 1, true
	case "ndash", "mdash", "hellip", "ldquo", "rdquo", "lsquo", "rsquo":
		// Typographic entities: map to a safe ASCII stand-in.
		switch body {
		case "ndash":
			return '-', semi + 1, true
		case "mdash":
			return '-', semi + 1, true
		case "hellip":
			return '.', semi + 1, true
		default:
			return '"', semi + 1, true
		}
	}
	if len(body) >= 2 && body[0] == '#' {
		var v int64
		var err error
		if body[1] == 'x' || body[1] == 'X' {
			if len(body) > 2 && len(body) <= 8 {
				v, err = strconv.ParseInt(body[2:], 16, 32)
			} else {
				return 0, 0, false
			}
		} else {
			if len(body) <= 8 {
				v, err = strconv.ParseInt(body[1:], 10, 32)
			} else {
				return 0, 0, false
			}
		}
		if err != nil || v <= 0 || v > utf8.MaxRune {
			return 0, 0, false
		}
		r := rune(v)
		if r == '\u00a0' {
			return 0, semi + 1, true
		}
		if unicode.IsControl(r) {
			return 0, semi + 1, true
		}
		return r, semi + 1, true
	}
	return 0, 0, false
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i] + "…"
		}
		count++
	}
	return s
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
