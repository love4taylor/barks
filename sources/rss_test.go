package sources

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"barks/internal/config"
	"barks/internal/store"
)

type mutableFeed struct {
	mu           sync.Mutex
	body         string
	etag         string
	cacheControl string
	retryAfter   string
	status       int
	requests     int
}

func (feed *mutableFeed) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	feed.mu.Lock()
	feed.requests++
	body := feed.body
	etag := feed.etag
	cacheControl := feed.cacheControl
	retryAfter := feed.retryAfter
	status := feed.status
	feed.mu.Unlock()

	if cacheControl != "" {
		writer.Header().Set("Cache-Control", cacheControl)
	}
	if retryAfter != "" {
		writer.Header().Set("Retry-After", retryAfter)
	}
	if status != 0 && status != http.StatusOK {
		writer.WriteHeader(status)
		return
	}
	if request.Header.Get("If-None-Match") == etag {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	writer.Header().Set("Content-Type", "application/atom+xml")
	writer.Header().Set("ETag", etag)
	_, _ = writer.Write([]byte(body))
}

func (feed *mutableFeed) set(body, etag string) {
	feed.mu.Lock()
	defer feed.mu.Unlock()
	feed.body = body
	feed.etag = etag
}

func (feed *mutableFeed) requestCount() int {
	feed.mu.Lock()
	defer feed.mu.Unlock()
	return feed.requests
}

func newRSSStore(t *testing.T) *store.Store {
	t.Helper()
	stateStore, err := store.New(filepath.Join(t.TempDir(), "barks.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { stateStore.Close() })
	return stateStore
}

func newTestRSSSource(stateStore *store.Store) *RSSSource {
	source := NewRSSSource(config.RSSConfig{Enabled: true, Interval: 300}, stateStore)
	source.minInterval = 0
	source.maxInterval = 0
	source.setInterval(0)
	return source
}

func TestRSSFetchPersistsPendingAcrossRestartAnd304(t *testing.T) {
	feed := &mutableFeed{}
	server := httptest.NewServer(feed)
	defer server.Close()
	feed.set(atomDocument(atomEntry("old", "Old", "2026-07-24T10:00:00Z", "/old", "<p>old</p>")), `"v1"`)

	stateStore := newRSSStore(t)
	if _, err := stateStore.AddRSSSubscription(store.RSSSubscription{
		Title:       "Example Atom",
		TitleCustom: true,
		FeedURL:     server.URL,
	}); err != nil {
		t.Fatalf("AddRSSSubscription: %v", err)
	}

	source := newTestRSSSource(stateStore)
	notifications, err := source.Fetch(context.Background())
	if err != nil {
		t.Fatalf("cold Fetch: %v", err)
	}
	if len(notifications) != 0 {
		t.Fatalf("cold Fetch returned %d notifications", len(notifications))
	}

	feed.set(atomDocument(
		atomEntry("new", "New &amp; Improved", "2026-07-24T11:00:00Z", "/new", "<p>Hello <strong>world</strong></p><script>hidden</script>"),
		atomEntry("old", "Old", "2026-07-24T10:00:00Z", "/old", "<p>old</p>"),
	), `"v2"`)

	notifications, err = source.Fetch(context.Background())
	if err != nil {
		t.Fatalf("new item Fetch: %v", err)
	}
	if len(notifications) != 1 {
		t.Fatalf("new item Fetch returned %d notifications", len(notifications))
	}
	if notifications[0].Title != "Example Atom" || notifications[0].Subtitle != "New & Improved" {
		t.Fatalf("notification titles = %q / %q", notifications[0].Title, notifications[0].Subtitle)
	}
	if notifications[0].Body != "Hello world" {
		t.Fatalf("notification body = %q", notifications[0].Body)
	}
	if notifications[0].URL != server.URL+"/new" {
		t.Fatalf("notification URL = %q", notifications[0].URL)
	}

	restarted := newTestRSSSource(stateStore)
	notifications, err = restarted.Fetch(context.Background())
	if err != nil {
		t.Fatalf("restart Fetch: %v", err)
	}
	if len(notifications) != 1 || notifications[0].Subtitle != "New & Improved" {
		t.Fatalf("restart notifications = %#v", notifications)
	}
	if err := restarted.Acknowledge(notifications[0]); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}

	notifications, err = restarted.Fetch(context.Background())
	if err != nil {
		t.Fatalf("post-ack Fetch: %v", err)
	}
	if len(notifications) != 0 {
		t.Fatalf("post-ack Fetch returned %d notifications", len(notifications))
	}
}

func TestRSSFetchParsesRSSAndSortsOldestFirst(t *testing.T) {
	feed := &mutableFeed{
		body: rssDocument(),
		etag: `"v1"`,
	}
	server := httptest.NewServer(feed)
	defer server.Close()

	stateStore := newRSSStore(t)
	if _, err := stateStore.AddRSSSubscription(store.RSSSubscription{
		Title:       "Example RSS",
		TitleCustom: true,
		FeedURL:     server.URL,
	}); err != nil {
		t.Fatalf("AddRSSSubscription: %v", err)
	}
	source := newTestRSSSource(stateStore)
	if notifications, err := source.Fetch(context.Background()); err != nil || len(notifications) != 0 {
		t.Fatalf("cold Fetch = %d notifications, %v", len(notifications), err)
	}

	feed.set(rssDocument(
		rssItem("new", "Newest", "Fri, 24 Jul 2026 12:00:00 +0000"),
		rssItem("old", "Older", "Fri, 24 Jul 2026 11:00:00 +0000"),
	), `"v2"`)
	notifications, err := source.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(notifications) != 2 {
		t.Fatalf("Fetch returned %d notifications", len(notifications))
	}
	if notifications[0].Subtitle != "Older" || notifications[1].Subtitle != "Newest" {
		t.Fatalf("notification order = %q, %q", notifications[0].Subtitle, notifications[1].Subtitle)
	}
}

func TestRSSWaitForNextFetchDetectsSubscriptionChange(t *testing.T) {
	stateStore := newRSSStore(t)
	source := newTestRSSSource(stateStore)
	source.revisionPollInterval = 10 * time.Millisecond
	if _, err := source.Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	result := make(chan error, 1)
	go func() {
		result <- source.WaitForNextFetch(context.Background(), time.Hour)
	}()

	if _, err := stateStore.AddRSSSubscription(store.RSSSubscription{
		Title:   "Added",
		FeedURL: "https://example.com/feed.xml",
	}); err != nil {
		t.Fatalf("AddRSSSubscription: %v", err)
	}

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("WaitForNextFetch: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitForNextFetch did not detect subscription change")
	}
}

func TestRSSFetchRefreshesAutomaticTitleAndSiteURL(t *testing.T) {
	feed := &mutableFeed{}
	server := httptest.NewServer(feed)
	defer server.Close()
	feed.set(atomDocument(atomEntry("old", "Old", "2026-07-24T10:00:00Z", "/old", "old")), `"v1"`)

	stateStore := newRSSStore(t)
	if _, err := stateStore.AddRSSSubscription(store.RSSSubscription{FeedURL: server.URL}); err != nil {
		t.Fatalf("AddRSSSubscription: %v", err)
	}
	source := newTestRSSSource(stateStore)
	if _, err := source.Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	subscriptions, err := stateStore.ListRSSSubscriptions()
	if err != nil {
		t.Fatalf("ListRSSSubscriptions: %v", err)
	}
	if len(subscriptions) != 1 || subscriptions[0].Title != "Example" || subscriptions[0].TitleCustom || subscriptions[0].SiteURL != "https://example.com/" {
		t.Fatalf("automatic subscription = %#v", subscriptions)
	}

	feed.set(strings.Replace(atomDocument(atomEntry("old", "Old", "2026-07-24T10:00:00Z", "/old", "old")), "<title>Example</title>", "<title>Renamed Feed</title>", 1), `"v2"`)
	if _, err := source.Fetch(context.Background()); err != nil {
		t.Fatalf("renamed Fetch: %v", err)
	}
	subscriptions, err = stateStore.ListRSSSubscriptions()
	if err != nil {
		t.Fatalf("ListRSSSubscriptions renamed: %v", err)
	}
	if subscriptions[0].Title != "Renamed Feed" || subscriptions[0].TitleCustom {
		t.Fatalf("renamed automatic subscription = %#v", subscriptions[0])
	}
}

func TestRSSAdaptiveScheduleSkipsUntilDueAndResetsOnNewItems(t *testing.T) {
	feed := &mutableFeed{}
	server := httptest.NewServer(feed)
	defer server.Close()
	feed.set(atomDocument(atomEntry("old", "Old", "2026-07-24T10:00:00Z", "/old", "old")), `"v1"`)

	stateStore := newRSSStore(t)
	if _, err := stateStore.AddRSSSubscription(store.RSSSubscription{FeedURL: server.URL}); err != nil {
		t.Fatalf("AddRSSSubscription: %v", err)
	}
	now := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	source := NewRSSSource(config.RSSConfig{Enabled: true, Interval: 60, MaxInterval: 480}, stateStore)
	source.now = func() time.Time { return now }

	if notifications, err := source.Fetch(context.Background()); err != nil || len(notifications) != 0 {
		t.Fatalf("cold Fetch = %d notifications, %v", len(notifications), err)
	}
	if feed.requestCount() != 1 {
		t.Fatalf("cold request count = %d, want 1", feed.requestCount())
	}
	state := loadRSSFeedState(t, stateStore, server.URL)
	if state.PollIntervalSeconds != 60 || state.NextFetchUnix != now.Add(time.Minute).Unix() {
		t.Fatalf("cold schedule = %#v", state)
	}

	restarted := NewRSSSource(config.RSSConfig{Enabled: true, Interval: 60, MaxInterval: 480}, stateStore)
	restarted.now = func() time.Time { return now }
	if notifications, err := restarted.Fetch(context.Background()); err != nil || len(notifications) != 0 {
		t.Fatalf("early Fetch = %d notifications, %v", len(notifications), err)
	}
	if feed.requestCount() != 1 {
		t.Fatalf("early request count = %d, want 1", feed.requestCount())
	}
	if restarted.Interval() != time.Minute {
		t.Fatalf("early Interval = %v, want 1m", restarted.Interval())
	}

	now = now.Add(time.Minute)
	if notifications, err := restarted.Fetch(context.Background()); err != nil || len(notifications) != 0 {
		t.Fatalf("304 Fetch = %d notifications, %v", len(notifications), err)
	}
	state = loadRSSFeedState(t, stateStore, server.URL)
	if state.PollIntervalSeconds != 120 || state.NextFetchUnix != now.Add(2*time.Minute).Unix() {
		t.Fatalf("304 schedule = %#v", state)
	}

	now = now.Add(2 * time.Minute)
	feed.set(atomDocument(
		atomEntry("new", "New", "2026-07-24T11:00:00Z", "/new", "new"),
		atomEntry("old", "Old", "2026-07-24T10:00:00Z", "/old", "old"),
	), `"v2"`)
	notifications, err := restarted.Fetch(context.Background())
	if err != nil {
		t.Fatalf("new item Fetch: %v", err)
	}
	if len(notifications) != 1 || notifications[0].Subtitle != "New" {
		t.Fatalf("new item notifications = %#v", notifications)
	}
	state = loadRSSFeedState(t, stateStore, server.URL)
	if state.PollIntervalSeconds != 60 || state.NextFetchUnix != now.Add(time.Minute).Unix() {
		t.Fatalf("new item schedule = %#v", state)
	}
	if restarted.Interval() != defaultRSSPendingRetry {
		t.Fatalf("pending Interval = %v, want %v", restarted.Interval(), defaultRSSPendingRetry)
	}

	requests := feed.requestCount()
	if pending, err := restarted.Fetch(context.Background()); err != nil || len(pending) != 1 {
		t.Fatalf("pending Fetch = %d notifications, %v", len(pending), err)
	}
	if feed.requestCount() != requests {
		t.Fatalf("pending Fetch made an early HTTP request: got %d, want %d", feed.requestCount(), requests)
	}
}

func TestRSSScheduleRespectsCacheControl(t *testing.T) {
	feed := &mutableFeed{cacheControl: "public, max-age=900"}
	server := httptest.NewServer(feed)
	defer server.Close()
	feed.set(atomDocument(atomEntry("old", "Old", "2026-07-24T10:00:00Z", "/old", "old")), `"v1"`)

	stateStore := newRSSStore(t)
	if _, err := stateStore.AddRSSSubscription(store.RSSSubscription{FeedURL: server.URL}); err != nil {
		t.Fatalf("AddRSSSubscription: %v", err)
	}
	now := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	source := NewRSSSource(config.RSSConfig{Enabled: true, Interval: 60, MaxInterval: 480}, stateStore)
	source.now = func() time.Time { return now }

	if _, err := source.Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	state := loadRSSFeedState(t, stateStore, server.URL)
	if state.PollIntervalSeconds != 60 || state.NextFetchUnix != now.Add(15*time.Minute).Unix() {
		t.Fatalf("cache schedule = %#v", state)
	}
	if source.Interval() != 15*time.Minute {
		t.Fatalf("Interval = %v, want 15m", source.Interval())
	}
}

func TestRSSScheduleRespectsRetryAfter(t *testing.T) {
	feed := &mutableFeed{status: http.StatusServiceUnavailable, retryAfter: "600"}
	server := httptest.NewServer(feed)
	defer server.Close()

	stateStore := newRSSStore(t)
	if _, err := stateStore.AddRSSSubscription(store.RSSSubscription{FeedURL: server.URL}); err != nil {
		t.Fatalf("AddRSSSubscription: %v", err)
	}
	now := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	source := NewRSSSource(config.RSSConfig{Enabled: true, Interval: 60, MaxInterval: 480}, stateStore)
	source.now = func() time.Time { return now }

	if _, err := source.Fetch(context.Background()); err == nil {
		t.Fatal("Fetch returned nil error")
	}
	state := loadRSSFeedState(t, stateStore, server.URL)
	if state.PollIntervalSeconds != 120 || state.NextFetchUnix != now.Add(10*time.Minute).Unix() || state.ConsecutiveFailures != 1 {
		t.Fatalf("failure schedule = %#v", state)
	}
	if source.Interval() != 10*time.Minute {
		t.Fatalf("Interval = %v, want 10m", source.Interval())
	}
}

func TestRSSHeaderScheduleParsing(t *testing.T) {
	now := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	cacheHeader := http.Header{
		"Cache-Control": {"max-age=900"},
		"Age":           {"60"},
	}
	if delay := rssCacheDelay(cacheHeader, now); delay != 14*time.Minute {
		t.Fatalf("cache delay = %v, want 14m", delay)
	}
	cacheHeader.Set("Cache-Control", "no-cache, max-age=900")
	if delay := rssCacheDelay(cacheHeader, now); delay != 0 {
		t.Fatalf("no-cache delay = %v, want 0", delay)
	}
	expiresHeader := http.Header{
		"Date":    {now.Format(http.TimeFormat)},
		"Expires": {now.Add(time.Hour).Format(http.TimeFormat)},
	}
	if delay := rssCacheDelay(expiresHeader, now); delay != time.Hour {
		t.Fatalf("expires delay = %v, want 1h", delay)
	}
	if delay := rssRetryAfterDelay(now.Add(30*time.Minute).Format(http.TimeFormat), now); delay != 30*time.Minute {
		t.Fatalf("Retry-After delay = %v, want 30m", delay)
	}
}

func loadRSSFeedState(t *testing.T, stateStore *store.Store, feedURL string) rssFeedState {
	t.Helper()
	var state rssFeedState
	if err := stateStore.GetJSON(rssStateService, rssFeedStateKey(feedURL), &state); err != nil {
		t.Fatalf("GetJSON: %v", err)
	}
	return state
}

func atomDocument(entries ...string) string {
	return `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Example</title>
  <id>https://example.com/feed</id>
  <link rel="alternate" href="https://example.com/"/>
  <updated>2026-07-24T12:00:00Z</updated>` + strings.Join(entries, "") + `
</feed>`
}

func atomEntry(id, title, updated, link, content string) string {
	return fmt.Sprintf(`
  <entry>
    <id>%s</id>
    <title>%s</title>
    <updated>%s</updated>
    <link rel="alternate" href="%s"/>
    <content type="html"><![CDATA[%s]]></content>
  </entry>`, id, title, updated, link, content)
}

func rssDocument(items ...string) string {
	return `<?xml version="1.0"?>
<rss version="2.0"><channel>
  <title>Example RSS</title>
  <link>https://example.com/</link>
  <description>Example</description>` + strings.Join(items, "") + `
</channel></rss>`
}

func rssItem(guid, title, published string) string {
	return fmt.Sprintf(`
  <item>
    <guid>%s</guid>
    <title>%s</title>
    <link>https://example.com/%s</link>
    <pubDate>%s</pubDate>
    <description><![CDATA[<p>%s body</p>]]></description>
  </item>`, guid, title, guid, published, title)
}
