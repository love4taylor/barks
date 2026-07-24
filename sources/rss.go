package sources

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mmcdole/gofeed"
	"golang.org/x/net/html"

	"barks/internal/config"
	proxypkg "barks/internal/proxy"
	"barks/internal/store"
)

const (
	rssStateService         = "rss_state"
	defaultRSSConcurrency   = 4
	defaultRSSMaxResponse   = 4 << 20
	defaultRSSSeenLimit     = 2048
	defaultRSSBodyRunes     = 1000
	defaultRSSTitleRunes    = 200
	defaultRSSSubtitleRunes = 300
	defaultRSSRevisionPoll  = time.Second
	rssUserAgent            = "barks/1.0 (+https://github.com/love4taylor/barks)"
	rssAcceptHeader         = "application/atom+xml, application/rss+xml, application/xml, text/xml, */*;q=0.1"
)

type RSSSource struct {
	cfg                  config.RSSConfig
	store                *store.Store
	http                 *http.Client
	interval             time.Duration
	maxConcurrency       int
	maxResponseBytes     int64
	revisionPollInterval time.Duration
	subscriptionRevision int64
}

type rssFeedState struct {
	Initialized  bool             `json:"initialized"`
	ETag         string           `json:"etag,omitempty"`
	LastModified string           `json:"last_modified,omitempty"`
	Seen         []string         `json:"seen,omitempty"`
	Pending      []rssPendingItem `json:"pending,omitempty"`
}

type rssPendingItem struct {
	ID           string `json:"id"`
	FeedTitle    string `json:"feed_title"`
	EntryTitle   string `json:"entry_title"`
	Body         string `json:"body,omitempty"`
	URL          string `json:"url,omitempty"`
	SortUnix     int64  `json:"sort_unix"`
	FeedPosition int64  `json:"feed_position"`
	ItemPosition int    `json:"item_position"`
}

type rssFeedJob struct {
	subscription store.RSSSubscription
	stateKey     string
	state        rssFeedState
}

type rssFetchResult struct {
	job          rssFeedJob
	feed         *gofeed.Feed
	etag         string
	lastModified string
	notModified  bool
	err          error
}

func NewRSSSource(cfg config.RSSConfig, stateStore *store.Store) *RSSSource {
	var transport http.RoundTripper
	if cfg.Proxy != nil && cfg.Proxy.Enabled {
		var err error
		transport, err = proxypkg.NewTransport(*cfg.Proxy)
		if err != nil {
			log.Printf("[rss] Failed to configure proxy, using direct connection: %v", err)
		}
	}

	return &RSSSource{
		cfg:                  cfg,
		store:                stateStore,
		interval:             time.Duration(cfg.Interval) * time.Second,
		maxConcurrency:       defaultRSSConcurrency,
		maxResponseBytes:     defaultRSSMaxResponse,
		revisionPollInterval: defaultRSSRevisionPoll,
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: transport,
		},
	}
}

func (s *RSSSource) Name() string { return "rss" }

func (s *RSSSource) Interval() time.Duration { return s.interval }

func (s *RSSSource) Fetch(ctx context.Context) ([]Notification, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	subscriptions, revision, err := s.loadSubscriptionSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	s.subscriptionRevision = revision
	if len(subscriptions) == 0 {
		return nil, nil
	}

	jobs := make([]rssFeedJob, 0, len(subscriptions))
	for _, subscription := range subscriptions {
		stateKey := rssFeedStateKey(subscription.FeedURL)
		var state rssFeedState
		if err := s.store.GetJSON(rssStateService, stateKey, &state); err != nil {
			return nil, fmt.Errorf("load RSS state for %s: %w", feedDisplayName(subscription), err)
		}
		jobs = append(jobs, rssFeedJob{
			subscription: subscription,
			stateKey:     stateKey,
			state:        state,
		})
	}

	results := s.fetchAll(ctx, jobs)
	fetchedAt := time.Now()
	var notifications []Notification
	var fetchErrors []error
	successfulFeeds := 0
	for _, result := range results {
		feedNotifications, success, err := s.processFetchResult(result, fetchedAt)
		if err != nil {
			fetchErrors = append(fetchErrors, err)
			log.Printf("[rss] %s: %v", feedDisplayName(result.job.subscription), err)
		}
		if success {
			successfulFeeds++
		}
		notifications = append(notifications, feedNotifications...)
	}

	sort.SliceStable(notifications, func(left, right int) bool {
		if notifications[left].sortUnix != notifications[right].sortUnix {
			return notifications[left].sortUnix < notifications[right].sortUnix
		}
		if notifications[left].feedOrder != notifications[right].feedOrder {
			return notifications[left].feedOrder < notifications[right].feedOrder
		}
		return notifications[left].itemOrder > notifications[right].itemOrder
	})

	if successfulFeeds == 0 && len(notifications) == 0 && len(fetchErrors) > 0 {
		return nil, errors.Join(fetchErrors...)
	}
	return notifications, nil
}

func (s *RSSSource) Acknowledge(notification Notification) error {
	separator := strings.LastIndexByte(notification.deliveryID, ':')
	if separator <= 0 || separator == len(notification.deliveryID)-1 {
		return nil
	}
	stateKey := notification.deliveryID[:separator]
	itemID := notification.deliveryID[separator+1:]

	var state rssFeedState
	if err := s.store.GetJSON(rssStateService, stateKey, &state); err != nil {
		return fmt.Errorf("load RSS delivery state: %w", err)
	}
	pending := state.Pending[:0]
	found := false
	for _, item := range state.Pending {
		if item.ID == itemID {
			found = true
			continue
		}
		pending = append(pending, item)
	}
	if !found {
		return nil
	}
	state.Pending = pending
	if !containsString(state.Seen, itemID) {
		state.Seen = append(state.Seen, itemID)
	}
	if len(state.Seen) > defaultRSSSeenLimit {
		state.Seen = append([]string(nil), state.Seen[len(state.Seen)-defaultRSSSeenLimit:]...)
	}
	if err := s.store.SetJSON(rssStateService, stateKey, state); err != nil {
		return fmt.Errorf("persist RSS delivery acknowledgement: %w", err)
	}
	return nil
}

func (s *RSSSource) WaitForNextFetch(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	ticker := time.NewTicker(s.revisionPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		case <-ticker.C:
			revision, err := s.store.RSSSubscriptionRevision()
			if err != nil {
				log.Printf("[rss] Failed to check subscription revision: %v", err)
				continue
			}
			if revision != s.subscriptionRevision {
				return nil
			}
		}
	}
}

func (s *RSSSource) loadSubscriptionSnapshot(ctx context.Context) ([]store.RSSSubscription, int64, error) {
	for attempt := 0; attempt < 5; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		before, err := s.store.RSSSubscriptionRevision()
		if err != nil {
			return nil, 0, err
		}
		subscriptions, err := s.store.ListRSSSubscriptions()
		if err != nil {
			return nil, 0, err
		}
		after, err := s.store.RSSSubscriptionRevision()
		if err != nil {
			return nil, 0, err
		}
		if before == after {
			return subscriptions, after, nil
		}
	}
	return nil, 0, fmt.Errorf("RSS subscriptions changed repeatedly while loading")
}

func (s *RSSSource) fetchAll(ctx context.Context, jobs []rssFeedJob) []rssFetchResult {
	results := make(chan rssFetchResult, len(jobs))
	concurrency := s.maxConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	semaphore := make(chan struct{}, min(concurrency, len(jobs)))
	for _, job := range jobs {
		job := job
		go func() {
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				results <- rssFetchResult{job: job, err: ctx.Err()}
				return
			}
			results <- s.fetchFeed(ctx, job)
		}()
	}

	collected := make([]rssFetchResult, 0, len(jobs))
	for range jobs {
		collected = append(collected, <-results)
	}
	return collected
}

func (s *RSSSource) fetchFeed(ctx context.Context, job rssFeedJob) rssFetchResult {
	result := rssFetchResult{job: job}
	feedURL, err := url.Parse(job.subscription.FeedURL)
	if err != nil || (feedURL.Scheme != "http" && feedURL.Scheme != "https") || feedURL.Host == "" {
		result.err = fmt.Errorf("invalid feed URL")
		return result
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL.String(), nil)
	if err != nil {
		result.err = fmt.Errorf("create feed request: %w", err)
		return result
	}
	request.Header.Set("User-Agent", rssUserAgent)
	request.Header.Set("Accept", rssAcceptHeader)
	if job.state.Initialized {
		if job.state.ETag != "" {
			request.Header.Set("If-None-Match", job.state.ETag)
		}
		if job.state.LastModified != "" {
			request.Header.Set("If-Modified-Since", job.state.LastModified)
		}
	}

	response, err := s.http.Do(request)
	if err != nil {
		result.err = fmt.Errorf("fetch feed: %w", sanitizeHTTPRequestError(err))
		return result
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusNotModified {
		result.notModified = true
		return result
	}
	if response.StatusCode != http.StatusOK {
		result.err = fmt.Errorf("fetch feed: HTTP %d", response.StatusCode)
		return result
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, s.maxResponseBytes+1))
	if err != nil {
		result.err = fmt.Errorf("read feed: %w", err)
		return result
	}
	if int64(len(body)) > s.maxResponseBytes {
		result.err = fmt.Errorf("feed exceeds %d-byte response limit", s.maxResponseBytes)
		return result
	}
	parser := gofeed.NewParser()
	feed, err := parser.Parse(bytes.NewReader(body))
	if err != nil {
		result.err = fmt.Errorf("parse feed: %w", err)
		return result
	}
	result.feed = feed
	result.etag = response.Header.Get("ETag")
	result.lastModified = response.Header.Get("Last-Modified")
	return result
}

func (s *RSSSource) processFetchResult(result rssFetchResult, fetchedAt time.Time) ([]Notification, bool, error) {
	state := result.job.state
	if result.err != nil {
		return pendingNotifications(result.job.stateKey, state.Pending), false, result.err
	}
	if result.notModified {
		if !state.Initialized {
			return nil, false, fmt.Errorf("feed returned 304 before initialization")
		}
		return pendingNotifications(result.job.stateKey, state.Pending), true, nil
	}
	if err := s.updateSubscriptionMetadata(&result.job.subscription, result.feed); err != nil {
		return pendingNotifications(result.job.stateKey, state.Pending), false, err
	}

	if !state.Initialized {
		seen := make([]string, 0, len(result.feed.Items))
		for _, item := range result.feed.Items {
			itemID := rssItemID(item)
			if itemID != "" && !containsString(seen, itemID) {
				seen = append(seen, itemID)
			}
		}
		state.Initialized = true
		state.ETag = result.etag
		state.LastModified = result.lastModified
		state.Seen = seen
		if err := s.store.SetJSON(rssStateService, result.job.stateKey, state); err != nil {
			return nil, false, fmt.Errorf("persist RSS cold-start state: %w", err)
		}
		log.Printf("[rss] %s: cold start skipped %d historical item(s)", feedDisplayName(result.job.subscription), len(seen))
		return nil, true, nil
	}

	seen := make(map[string]struct{}, len(state.Seen))
	for _, itemID := range state.Seen {
		seen[itemID] = struct{}{}
	}
	pending := make(map[string]struct{}, len(state.Pending))
	for _, item := range state.Pending {
		pending[item.ID] = struct{}{}
	}
	feedTitle := firstNonEmptyText(result.job.subscription.Title, result.feed.Title, feedDisplayName(result.job.subscription))
	newItems := 0
	for index, item := range result.feed.Items {
		itemID := rssItemID(item)
		if itemID == "" {
			continue
		}
		if _, exists := seen[itemID]; exists {
			continue
		}
		if _, exists := pending[itemID]; exists {
			continue
		}
		state.Pending = append(state.Pending, newRSSPendingItem(item, itemID, feedTitle, result.job.subscription.FeedURL, result.job.subscription.Position, index, fetchedAt))
		pending[itemID] = struct{}{}
		newItems++
	}
	state.ETag = result.etag
	state.LastModified = result.lastModified
	if err := s.store.SetJSON(rssStateService, result.job.stateKey, state); err != nil {
		return nil, false, fmt.Errorf("persist RSS pending state: %w", err)
	}
	if newItems > 0 {
		log.Printf("[rss] %s: discovered %d new item(s)", feedDisplayName(result.job.subscription), newItems)
	}
	return pendingNotifications(result.job.stateKey, state.Pending), true, nil
}

func (s *RSSSource) updateSubscriptionMetadata(subscription *store.RSSSubscription, feed *gofeed.Feed) error {
	title := truncateRunes(htmlText(feed.Title), defaultRSSTitleRunes)
	siteURL := resolveHTTPURL(feed.Link, subscription.FeedURL)
	updated, err := s.store.UpdateRSSSubscriptionMetadata(subscription.ID, title, siteURL)
	if err != nil {
		return fmt.Errorf("persist RSS subscription metadata: %w", err)
	}
	if !subscription.TitleCustom && title != "" {
		subscription.Title = title
	}
	if subscription.SiteURL == "" && siteURL != "" {
		subscription.SiteURL = siteURL
	}
	if updated {
		log.Printf("[rss] %s: refreshed automatic metadata", feedDisplayName(*subscription))
	}
	return nil
}

func newRSSPendingItem(item *gofeed.Item, itemID, feedTitle, feedURL string, feedPosition int64, itemPosition int, fetchedAt time.Time) rssPendingItem {
	sortTime := fetchedAt.UnixNano() - int64(itemPosition)
	if item.PublishedParsed != nil {
		sortTime = item.PublishedParsed.UnixNano()
	} else if item.UpdatedParsed != nil {
		sortTime = item.UpdatedParsed.UnixNano()
	}

	entryTitle := truncateRunes(htmlText(item.Title), defaultRSSSubtitleRunes)
	if entryTitle == "" {
		entryTitle = "Untitled"
	}
	body := truncateRunes(htmlText(firstNonEmptyText(item.Description, item.Content)), defaultRSSBodyRunes)
	itemURL := resolveHTTPURL(item.Link, feedURL)

	return rssPendingItem{
		ID:           itemID,
		FeedTitle:    truncateRunes(htmlText(feedTitle), defaultRSSTitleRunes),
		EntryTitle:   entryTitle,
		Body:         body,
		URL:          itemURL,
		SortUnix:     sortTime,
		FeedPosition: feedPosition,
		ItemPosition: itemPosition,
	}
}

func pendingNotifications(stateKey string, pending []rssPendingItem) []Notification {
	notifications := make([]Notification, 0, len(pending))
	for _, item := range pending {
		notifications = append(notifications, Notification{
			Title:      item.FeedTitle,
			Subtitle:   item.EntryTitle,
			Body:       item.Body,
			URL:        item.URL,
			Group:      "RSS",
			deliveryID: stateKey + ":" + item.ID,
			sortUnix:   item.SortUnix,
			feedOrder:  item.FeedPosition,
			itemOrder:  item.ItemPosition,
		})
	}
	return notifications
}

func rssItemID(item *gofeed.Item) string {
	if item == nil {
		return ""
	}
	identity := strings.TrimSpace(item.GUID)
	if identity == "" {
		identity = strings.TrimSpace(item.Link)
	}
	if identity == "" {
		identity = strings.Join([]string{
			item.Title,
			item.Published,
			item.Updated,
			item.Description,
			item.Content,
		}, "\x00")
	}
	if strings.Trim(identity, "\x00 \t\r\n") == "" {
		return ""
	}
	return hashString(identity)
}

func rssFeedStateKey(feedURL string) string {
	return "feed:" + hashString(feedURL)
}

func hashString(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func feedDisplayName(subscription store.RSSSubscription) string {
	name := strings.Join(strings.Fields(subscription.Title), " ")
	if name != "" {
		return name
	}
	parsedURL, err := url.Parse(subscription.FeedURL)
	if err == nil && parsedURL.Hostname() != "" {
		return parsedURL.Hostname()
	}
	return "subscription"
}

func validHTTPURL(rawURL string) string {
	parsedURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return ""
	}
	return parsedURL.String()
}

func resolveHTTPURL(rawURL, baseURL string) string {
	parsedURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	if !parsedURL.IsAbs() {
		base, err := url.Parse(baseURL)
		if err != nil {
			return ""
		}
		parsedURL = base.ResolveReference(parsedURL)
	}
	return validHTTPURL(parsedURL.String())
}

func sanitizeHTTPRequestError(err error) error {
	var urlError *url.Error
	if errors.As(err, &urlError) {
		return urlError.Err
	}
	return err
}

func htmlText(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	document, err := html.Parse(strings.NewReader(value))
	if err != nil {
		return strings.Join(strings.Fields(value), " ")
	}
	var builder strings.Builder
	appendHTMLText(&builder, document, false)

	lines := strings.Split(strings.ReplaceAll(builder.String(), "\r", ""), "\n")
	normalized := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			normalized = append(normalized, line)
		}
	}
	return strings.Join(normalized, "\n")
}

func appendHTMLText(builder *strings.Builder, node *html.Node, skipped bool) {
	if node.Type == html.ElementNode {
		switch node.Data {
		case "script", "style", "noscript", "svg":
			skipped = true
		}
		if !skipped && isHTMLBlock(node.Data) {
			builder.WriteByte('\n')
		}
	}
	if node.Type == html.TextNode && !skipped {
		builder.WriteString(node.Data)
		builder.WriteByte(' ')
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		appendHTMLText(builder, child, skipped)
	}
	if node.Type == html.ElementNode && !skipped && isHTMLBlock(node.Data) {
		builder.WriteByte('\n')
	}
}

func isHTMLBlock(name string) bool {
	switch name {
	case "address", "article", "aside", "blockquote", "br", "dd", "div", "dl", "dt", "figcaption", "figure", "footer", "h1", "h2", "h3", "h4", "h5", "h6", "header", "hr", "li", "main", "nav", "ol", "p", "pre", "section", "table", "tr", "ul":
		return true
	default:
		return false
	}
}

func truncateRunes(value string, limit int) string {
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:limit])) + "…"
}

func firstNonEmptyText(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
