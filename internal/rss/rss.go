package rss

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// StateVersion is the on-disk schema version of <data>/rss.json.
	StateVersion = 1
	// MaxFeeds caps the number of subscribed feeds.
	MaxFeeds = 64
	// MaxItemsPerFeed caps retained entries per feed (newest kept).
	MaxItemsPerFeed = 100
	// MaxItemsTotal caps all retained entries across feeds (newest kept).
	MaxItemsTotal = 800
	// stateFileName is the persisted state inside the data directory (0600).
	stateFileName = "rss.json"
)

// Feed is one subscription.
type Feed struct {
	ID           string    `json:"id"`
	URL          string    `json:"url"`
	Name         string    `json:"name"`
	Named        bool      `json:"named,omitempty"`
	AddedAt      time.Time `json:"added_at"`
	FetchedAt    time.Time `json:"fetched_at,omitempty"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	FailCount    int       `json:"fail_count,omitempty"`
}

// Item is one retained entry.
type Item struct {
	ID          string    `json:"id"`
	FeedID      string    `json:"feed_id"`
	Title       string    `json:"title"`
	Link        string    `json:"link,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	PublishedAt time.Time `json:"published_at,omitempty"`
	FetchedAt   time.Time `json:"fetched_at"`
	Read        bool      `json:"read,omitempty"`
}

// State is the persisted layout of <data>/rss.json.
type State struct {
	Version int       `json:"version"`
	Updated time.Time `json:"updated,omitempty"`
	Feeds   []Feed    `json:"feeds"`
	Items   []Item    `json:"items"`
}

// Path returns the state file path inside dataDir.
func Path(dataDir string) string { return filepath.Join(dataDir, stateFileName) }

// Load reads <dataDir>/rss.json. A missing file yields an empty state.
func Load(dataDir string) (*State, error) {
	b, err := os.ReadFile(Path(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return &State{Version: StateVersion}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 rss.json 失败: %w", err)
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("rss.json 损坏: %w", err)
	}
	if s.Version > StateVersion {
		return nil, fmt.Errorf("rss.json 版本 %d 高于当前支持的 %d", s.Version, StateVersion)
	}
	s.Version = StateVersion
	s.Normalize()
	return &s, nil
}

// Save atomically writes <dataDir>/rss.json with mode 0600 (tmp + rename).
func (s *State) Save(dataDir string) error {
	s.Version = StateVersion
	s.Updated = time.Now().UTC()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("创建数据目录失败: %w", err)
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	path := Path(dataDir)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("写入 rss.json 失败: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换 rss.json 失败: %w", err)
	}
	return nil
}

// Normalize dedupes, drops orphans, sorts newest-first and enforces item caps.
func (s *State) Normalize() {
	// Feeds: drop invalid/duplicates, keep insertion order.
	seenFeed := make(map[string]bool, len(s.Feeds))
	feeds := s.Feeds[:0]
	for _, f := range s.Feeds {
		if f.ID == "" || f.URL == "" || seenFeed[f.ID] {
			continue
		}
		seenFeed[f.ID] = true
		if f.Name == "" {
			f.Name = hostOf(f.URL)
		}
		feeds = append(feeds, f)
	}
	s.Feeds = feeds

	// Items: drop unknown feeds/duplicates, merge read flag.
	seenItem := make(map[string]int, len(s.Items))
	items := s.Items[:0]
	for _, it := range s.Items {
		if it.ID == "" || !seenFeed[it.FeedID] {
			continue
		}
		if idx, ok := seenItem[it.ID]; ok {
			if it.Read {
				items[idx].Read = true
			}
			continue
		}
		if it.PublishedAt.IsZero() {
			it.PublishedAt = it.FetchedAt
		}
		seenItem[it.ID] = len(items)
		items = append(items, it)
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if !a.PublishedAt.Equal(b.PublishedAt) {
			return a.PublishedAt.After(b.PublishedAt)
		}
		return a.FetchedAt.After(b.FetchedAt)
	})

	// Per-feed cap.
	if len(items) > 0 {
		perFeed := make(map[string]int, len(s.Feeds))
		kept := make([]Item, 0, len(items))
		for _, it := range items {
			if perFeed[it.FeedID] >= MaxItemsPerFeed {
				continue
			}
			perFeed[it.FeedID]++
			kept = append(kept, it)
		}
		items = kept
	}
	// Global cap.
	if len(items) > MaxItemsTotal {
		items = items[:MaxItemsTotal]
	}
	if len(items) == 0 {
		items = nil
	}
	s.Items = items
}

// normalizeFeedURL validates and canonicalizes a feed URL (adds https:// if missing).
func normalizeFeedURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("订阅源 URL 为空")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("URL 无效: %w", err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("仅支持 http/https 订阅源")
	}
	if u.Host == "" {
		return "", errors.New("URL 缺少主机名")
	}
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	return u.String(), nil
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return rawURL
	}
	return u.Hostname()
}

func feedID(normalizedURL string) string {
	h := sha256.Sum256([]byte(normalizedURL))
	return hex.EncodeToString(h[:4])
}

func itemID(feedID, guid, link, title string) string {
	key := guid
	if key == "" {
		key = link
	}
	if key == "" {
		key = title
	}
	h := sha256.Sum256([]byte(feedID + "\x00" + key))
	return hex.EncodeToString(h[:8])
}

// AddFeed registers a feed. Returns (feed, added, error); a duplicate URL returns
// the existing feed with added=false.
func AddFeed(s *State, rawURL, name string, now time.Time) (Feed, bool, error) {
	u, err := normalizeFeedURL(rawURL)
	if err != nil {
		return Feed{}, false, err
	}
	id := feedID(u)
	for _, f := range s.Feeds {
		if f.ID == id || f.URL == u {
			return f, false, nil
		}
	}
	if len(s.Feeds) >= MaxFeeds {
		return Feed{}, false, fmt.Errorf("订阅源数量已达上限 %d", MaxFeeds)
	}
	name = strings.TrimSpace(name)
	f := Feed{ID: id, URL: u, AddedAt: now}
	if name != "" {
		f.Name = truncateRunes(cleanInline(name), 80)
		f.Named = true
	} else {
		f.Name = hostOf(u)
	}
	if f.Name == "" {
		f.Name = u
	}
	s.Feeds = append(s.Feeds, f)
	return f, true, nil
}

// FindFeed resolves a reference by exact ID, exact URL, or unique ID prefix.
func (s *State) FindFeed(ref string) (int, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return -1, errors.New("缺少订阅源 ID")
	}
	for i, f := range s.Feeds {
		if f.ID == ref || f.URL == ref {
			return i, nil
		}
	}
	var matches []int
	for i, f := range s.Feeds {
		if strings.HasPrefix(f.ID, ref) {
			matches = append(matches, i)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return -1, fmt.Errorf("匹配到 %d 个订阅源，请使用更长的 ID 前缀", len(matches))
	}
	return -1, fmt.Errorf("未找到订阅源 %q", ref)
}

// RemoveFeed deletes a feed and all of its items.
func (s *State) RemoveFeed(ref string) (Feed, bool, error) {
	idx, err := s.FindFeed(ref)
	if err != nil {
		return Feed{}, false, err
	}
	f := s.Feeds[idx]
	s.Feeds = append(s.Feeds[:idx], s.Feeds[idx+1:]...)
	kept := s.Items[:0]
	for _, it := range s.Items {
		if it.FeedID != f.ID {
			kept = append(kept, it)
		}
	}
	if len(kept) == 0 {
		kept = nil
	}
	s.Items = kept
	return f, true, nil
}

// FeedResult reports the outcome of refreshing one feed.
type FeedResult struct {
	FeedID string `json:"feed_id"`
	Name   string `json:"name"`
	Status string `json:"status"` // updated | not_modified | error
	Added  int    `json:"added"`
	Total  int    `json:"total"`
	Error  string `json:"error,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	MS     int64  `json:"ms"`
}

// RefreshReport aggregates one Refresh run.
type RefreshReport struct {
	At      time.Time    `json:"at"`
	Results []FeedResult `json:"results"`
	Added   int          `json:"added"`
	Failed  int          `json:"failed"`
}

// RefreshOptions tunes Refresh.
type RefreshOptions struct {
	OnlyID         string        // refresh only this feed ID ("" = all)
	Now            time.Time     // defaults to time.Now()
	PerFeedTimeout time.Duration // defaults to 20s
	OnResult       func(FeedResult)
}

// Refresh fetches feeds sequentially (1 vCPU friendly), merges new entries with
// dedup by stable item ID, preserves read flags, and enforces caps.
func Refresh(ctx context.Context, s *State, c *Client, opt RefreshOptions) RefreshReport {
	now := opt.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	timeout := opt.PerFeedTimeout
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	rep := RefreshReport{At: now}
	for i := range s.Feeds {
		f := &s.Feeds[i]
		if opt.OnlyID != "" && f.ID != opt.OnlyID {
			continue
		}
		start := time.Now()
		feedCtx, cancel := context.WithTimeout(ctx, timeout)
		out, err := c.Fetch(feedCtx, *f)
		cancel()
		res := FeedResult{FeedID: f.ID, Name: f.Name}
		if err != nil {
			f.FailCount++
			f.LastError = truncateRunes(err.Error(), 200)
			res.Status = "error"
			res.Error = f.LastError
			res.MS = time.Since(start).Milliseconds()
			rep.Failed++
			rep.Results = append(rep.Results, res)
			if opt.OnResult != nil {
				opt.OnResult(res)
			}
			continue
		}
		f.FetchedAt = now
		f.LastError = ""
		f.FailCount = 0
		if out.NotModified {
			f.ETag = out.ETag
			f.LastModified = out.LastModified
			res.Status = "not_modified"
			res.Total = s.countFeed(f.ID)
			res.MS = time.Since(start).Milliseconds()
			rep.Results = append(rep.Results, res)
			if opt.OnResult != nil {
				opt.OnResult(res)
			}
			continue
		}
		f.ETag = out.ETag
		f.LastModified = out.LastModified
		if !f.Named && out.Feed.Title != "" {
			if t := truncateRunes(cleanInline(out.Feed.Title), 80); t != "" {
				f.Name = t
			}
		}
		added := s.mergeFeedItems(f.ID, out.Feed.Items, now)
		s.Normalize()
		res.Status = "updated"
		res.Added = added
		res.Total = s.countFeed(f.ID)
		res.Bytes = out.Bytes
		res.MS = time.Since(start).Milliseconds()
		res.Name = f.Name
		rep.Added += added
		rep.Results = append(rep.Results, res)
		if opt.OnResult != nil {
			opt.OnResult(res)
		}
	}
	return rep
}

func (s *State) countFeed(feedID string) int {
	n := 0
	for _, it := range s.Items {
		if it.FeedID == feedID {
			n++
		}
	}
	return n
}

// mergeFeedItems inserts unseen parsed entries, returning how many were added.
func (s *State) mergeFeedItems(feedID string, parsed []ParsedItem, now time.Time) int {
	if len(parsed) == 0 {
		return 0
	}
	existing := make(map[string]struct{}, 64)
	for _, it := range s.Items {
		if it.FeedID == feedID {
			existing[it.ID] = struct{}{}
		}
	}
	added := 0
	fresh := make([]Item, 0, len(parsed))
	for _, pi := range parsed {
		if pi.Title == "" && pi.Link == "" {
			continue
		}
		id := itemID(feedID, pi.GUID, pi.Link, pi.Title)
		if _, ok := existing[id]; ok {
			continue
		}
		existing[id] = struct{}{}
		pub := pi.PublishedAt
		if pub.IsZero() {
			pub = now
		}
		fresh = append(fresh, Item{
			ID:          id,
			FeedID:      feedID,
			Title:       pi.Title,
			Link:        pi.Link,
			Summary:     pi.Summary,
			PublishedAt: pub.UTC(),
			FetchedAt:   now,
		})
		added++
	}
	if added > 0 {
		s.Items = append(fresh, s.Items...)
	}
	return added
}

// ListFilter selects items for listing.
type ListFilter struct {
	FeedID     string
	UnreadOnly bool
	Limit      int
}

// ListItems returns matching items newest-first (limit <= 0 means default 20).
func (s *State) ListItems(f ListFilter) []Item {
	limit := f.Limit
	if limit <= 0 {
		limit = 20
	}
	out := make([]Item, 0, limit)
	for _, it := range s.Items {
		if f.FeedID != "" && it.FeedID != f.FeedID {
			continue
		}
		if f.UnreadOnly && it.Read {
			continue
		}
		out = append(out, it)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// UnreadCount returns unread items (optionally for one feed).
func (s *State) UnreadCount(feedID string) int {
	n := 0
	for _, it := range s.Items {
		if (feedID == "" || it.FeedID == feedID) && !it.Read {
			n++
		}
	}
	return n
}

// MarkRead marks one item (exact ID or unique prefix) as read. When ref is
// "all", every item (optionally limited to feedID) is marked read.
func (s *State) MarkRead(ref, feedID string) (int, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return 0, errors.New("缺少条目 ID")
	}
	if strings.EqualFold(ref, "all") {
		n := 0
		for i := range s.Items {
			if feedID != "" && s.Items[i].FeedID != feedID {
				continue
			}
			if !s.Items[i].Read {
				s.Items[i].Read = true
				n++
			}
		}
		return n, nil
	}
	var matches []int
	for i := range s.Items {
		if s.Items[i].ID == ref {
			matches = []int{i}
			break
		}
		if strings.HasPrefix(s.Items[i].ID, ref) {
			matches = append(matches, i)
		}
	}
	if len(matches) == 0 {
		return 0, fmt.Errorf("未找到条目 %q", ref)
	}
	if len(matches) > 1 {
		return 0, fmt.Errorf("匹配到 %d 条，请使用更长的 ID 前缀", len(matches))
	}
	it := &s.Items[matches[0]]
	if it.Read {
		return 0, nil
	}
	it.Read = true
	return 1, nil
}

// Digest renders a plain-text summary of entries newer than since (zero = all),
// newest first, capped at limit (default 20). Suitable for Telegram / cron mail.
func (s *State) Digest(since time.Time, limit int) string {
	if limit <= 0 {
		limit = 20
	}
	names := make(map[string]string, len(s.Feeds))
	for _, f := range s.Feeds {
		names[f.ID] = f.Name
	}
	var b strings.Builder
	matched := 0
	shown := 0
	for _, it := range s.Items {
		ts := it.PublishedAt
		if ts.IsZero() {
			ts = it.FetchedAt
		}
		if !since.IsZero() && ts.Before(since) {
			continue
		}
		matched++
		if shown >= limit {
			continue
		}
		shown++
		name := names[it.FeedID]
		if name == "" {
			name = it.FeedID
		}
		fmt.Fprintf(&b, "%d. [%s] %s\n", shown, name, truncateRunes(it.Title, 100))
		if !ts.IsZero() {
			fmt.Fprintf(&b, "   %s\n", ts.Local().Format("2006-01-02 15:04"))
		}
		if it.Link != "" {
			fmt.Fprintf(&b, "   %s\n", it.Link)
		}
		if it.Summary != "" {
			fmt.Fprintf(&b, "   %s\n", truncateRunes(it.Summary, 140))
		}
	}
	if matched == 0 {
		return "NanoEngine 订阅摘要：暂无更新\n"
	}
	header := fmt.Sprintf("NanoEngine 订阅摘要（共 %d 条", matched)
	if since.IsZero() {
		header += "）\n"
	} else {
		header += fmt.Sprintf("，自 %s 起）\n", since.Local().Format("2006-01-02 15:04"))
	}
	if matched > shown {
		header += fmt.Sprintf("（仅显示最新 %d 条）\n", shown)
	}
	return header + b.String()
}
