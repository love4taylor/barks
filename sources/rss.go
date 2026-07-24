package sources

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mmcdole/gofeed"
	"golang.org/x/net/html"

	"barks/internal/config"
	"barks/internal/logging"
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
	defaultRSSInterval      = 5 * time.Minute
	defaultRSSMaxInterval   = 6 * time.Hour
	defaultRSSPendingRetry  = 30 * time.Second
	maximumRSSServerDelay   = 7 * 24 * time.Hour
	rssUserAgent            = "barks/1.0 (+https://github.com/love4taylor/barks)"
	rssAcceptHeader         = "application/atom+xml, application/rss+xml, application/xml, text/xml, */*;q=0.1"
)

type RSSSource struct {
	cfg                  config.RSSConfig
	store                *store.Store
	http                 *http.Client
	minInterval          time.Duration
	maxInterval          time.Duration
	interval             time.Duration
	maxConcurrency       int
	maxResponseBytes     int64
	revisionPollInterval time.Duration
	subscriptionRevision int64
	now                  func() time.Time
	scheduleMu           sync.RWMutex
}

type rssFeedState struct {
	Initialized         bool             `json:"initialized"`
	ETag                string           `json:"etag,omitempty"`
	LastModified        string           `json:"last_modified,omitempty"`
	Seen                []string         `json:"seen,omitempty"`
	Pending             []rssPendingItem `json:"pending,omitempty"`
	PollIntervalSeconds int64            `json:"poll_interval_seconds,omitempty"`
	NextFetchUnix       int64            `json:"next_fetch_unix,omitempty"`
	ConsecutiveFailures int              `json:"consecutive_failures,omitempty"`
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
	serverDelay  time.Duration
	retryAfter   time.Duration
	err          error
}

func NewRSSSource(cfg config.RSSConfig, stateStore *store.Store) *RSSSource {
	minInterval := time.Duration(cfg.Interval) * time.Second
	if minInterval <= 0 {
		minInterval = defaultRSSInterval
	}
	maxInterval := time.Duration(cfg.MaxInterval) * time.Second
	if maxInterval <= 0 {
		maxInterval = max(defaultRSSMaxInterval, minInterval)
	}

	var transport http.RoundTripper
	if cfg.Proxy != nil && cfg.Proxy.Enabled {
		var err error
		transport, err = proxypkg.NewTransport(*cfg.Proxy)
		if err != nil {
			logging.Warn("rss", "proxy configuration failed; using direct connection", "error", err)
		}
	}

	return &RSSSource{
		cfg:                  cfg,
		store:                stateStore,
		minInterval:          minInterval,
		maxInterval:          maxInterval,
		interval:             minInterval,
		maxConcurrency:       defaultRSSConcurrency,
		maxResponseBytes:     defaultRSSMaxResponse,
		revisionPollInterval: defaultRSSRevisionPoll,
		now:                  time.Now,
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: transport,
		},
	}
}

func (s *RSSSource) Name() string { return "rss" }

func (s *RSSSource) Interval() time.Duration {
	s.scheduleMu.RLock()
	defer s.scheduleMu.RUnlock()
	return s.interval
}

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
		s.setInterval(s.minInterval)
		return nil, nil
	}

	now := s.nowTime()
	jobs := make([]rssFeedJob, 0, len(subscriptions))
	states := make([]rssFeedState, 0, len(subscriptions))
	var notifications []Notification
	for _, subscription := range subscriptions {
		stateKey := rssFeedStateKey(subscription.FeedURL)
		var state rssFeedState
		if err := s.store.GetJSON(rssStateService, stateKey, &state); err != nil {
			return nil, fmt.Errorf("load RSS state for %s: %w", feedDisplayName(subscription), err)
		}
		job := rssFeedJob{
			subscription: subscription,
			stateKey:     stateKey,
			state:        state,
		}
		if state.NextFetchUnix > now.Unix() {
			states = append(states, state)
			notifications = append(notifications, pendingNotifications(stateKey, state.Pending)...)
			continue
		}
		jobs = append(jobs, job)
	}

	results := s.fetchAll(ctx, jobs)
	fetchedAt := s.nowTime()
	var fetchErrors []error
	successfulFeeds := 0
	for _, result := range results {
		feedNotifications, state, success, err := s.processFetchResult(result, fetchedAt)
		states = append(states, state)
		if err != nil {
			fetchErrors = append(fetchErrors, err)
			logging.Error("rss", "feed fetch failed",
				"feed", feedDisplayName(result.job.subscription),
				"consecutive_failures", state.ConsecutiveFailures,
				"retry_at", time.Unix(state.NextFetchUnix, 0),
				"error", err)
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
	s.updateInterval(fetchedAt, states)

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
				logging.Error("rss", "subscription revision check failed", "error", err)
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
	responseTime := s.nowTime()
	result.serverDelay = rssCacheDelay(response.Header, responseTime)
	result.retryAfter = rssRetryAfterDelay(response.Header.Get("Retry-After"), responseTime)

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

func (s *RSSSource) processFetchResult(result rssFetchResult, fetchedAt time.Time) ([]Notification, rssFeedState, bool, error) {
	state := result.job.state
	if result.err != nil {
		err := s.persistRSSFetchFailure(result.job.stateKey, &state, fetchedAt, result.retryAfter, result.err)
		return pendingNotifications(result.job.stateKey, state.Pending), state, false, err
	}
	if result.notModified {
		if !state.Initialized {
			err := s.persistRSSFetchFailure(result.job.stateKey, &state, fetchedAt, result.retryAfter, errors.New("feed returned 304 before initialization"))
			return nil, state, false, err
		}
		s.scheduleRSSSuccess(&state, fetchedAt, false, false, result.serverDelay)
		if err := s.store.SetJSON(rssStateService, result.job.stateKey, state); err != nil {
			return pendingNotifications(result.job.stateKey, state.Pending), state, false, fmt.Errorf("persist RSS schedule: %w", err)
		}
		return pendingNotifications(result.job.stateKey, state.Pending), state, true, nil
	}
	if err := s.updateSubscriptionMetadata(&result.job.subscription, result.feed); err != nil {
		err = s.persistRSSFetchFailure(result.job.stateKey, &state, fetchedAt, result.retryAfter, err)
		return pendingNotifications(result.job.stateKey, state.Pending), state, false, err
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
		s.scheduleRSSSuccess(&state, fetchedAt, false, true, result.serverDelay)
		if err := s.store.SetJSON(rssStateService, result.job.stateKey, state); err != nil {
			return nil, state, false, fmt.Errorf("persist RSS cold-start state: %w", err)
		}
		logging.Info("rss", "cold start initialized",
			"feed", feedDisplayName(result.job.subscription),
			"historical_items_skipped", len(seen),
			"poll_interval", time.Duration(state.PollIntervalSeconds)*time.Second,
			"next_fetch", time.Unix(state.NextFetchUnix, 0))
		return nil, state, true, nil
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
	s.scheduleRSSSuccess(&state, fetchedAt, newItems > 0, false, result.serverDelay)
	if err := s.store.SetJSON(rssStateService, result.job.stateKey, state); err != nil {
		return nil, state, false, fmt.Errorf("persist RSS pending state: %w", err)
	}
	if newItems > 0 {
		logging.Info("rss", "new feed items discovered",
			"feed", feedDisplayName(result.job.subscription),
			"items", newItems)
	}
	return pendingNotifications(result.job.stateKey, state.Pending), state, true, nil
}

func (s *RSSSource) persistRSSFetchFailure(stateKey string, state *rssFeedState, fetchedAt time.Time, retryAfter time.Duration, fetchErr error) error {
	s.scheduleRSSFailure(state, fetchedAt, retryAfter)
	if err := s.store.SetJSON(rssStateService, stateKey, *state); err != nil {
		return errors.Join(fetchErr, fmt.Errorf("persist RSS failure schedule: %w", err))
	}
	return fetchErr
}

func (s *RSSSource) scheduleRSSSuccess(state *rssFeedState, fetchedAt time.Time, changed, initial bool, serverDelay time.Duration) {
	pollInterval := s.minInterval
	if !changed && !initial {
		pollInterval = s.nextRSSPollInterval(*state)
	}
	state.ConsecutiveFailures = 0
	s.setRSSSchedule(state, fetchedAt, pollInterval, serverDelay)
}

func (s *RSSSource) scheduleRSSFailure(state *rssFeedState, fetchedAt time.Time, retryAfter time.Duration) {
	state.ConsecutiveFailures++
	s.setRSSSchedule(state, fetchedAt, s.nextRSSPollInterval(*state), retryAfter)
}

func (s *RSSSource) nextRSSPollInterval(state rssFeedState) time.Duration {
	current := time.Duration(state.PollIntervalSeconds) * time.Second
	if current < s.minInterval {
		current = s.minInterval
	}
	if current <= 0 || s.maxInterval <= 0 {
		return current
	}
	if current >= s.maxInterval || current > s.maxInterval/2 {
		return s.maxInterval
	}
	return current * 2
}

func (s *RSSSource) setRSSSchedule(state *rssFeedState, fetchedAt time.Time, pollInterval, serverDelay time.Duration) {
	if serverDelay > maximumRSSServerDelay {
		serverDelay = maximumRSSServerDelay
	}
	if serverDelay < 0 {
		serverDelay = 0
	}
	effectiveDelay := max(pollInterval, serverDelay)
	state.PollIntervalSeconds = durationSeconds(pollInterval)
	state.NextFetchUnix = fetchedAt.Add(effectiveDelay).Unix()
}

func (s *RSSSource) updateInterval(now time.Time, states []rssFeedState) {
	nextInterval := s.minInterval
	hasSchedule := false
	hasPending := false
	for _, state := range states {
		if len(state.Pending) > 0 {
			hasPending = true
		}
		remaining := time.Duration(0)
		if state.NextFetchUnix > 0 {
			remaining = time.Unix(state.NextFetchUnix, 0).Sub(now)
			if remaining < 0 {
				remaining = 0
			}
		}
		if !hasSchedule || remaining < nextInterval {
			nextInterval = remaining
			hasSchedule = true
		}
	}
	if !hasSchedule {
		nextInterval = s.minInterval
	}
	if hasPending && defaultRSSPendingRetry < nextInterval {
		nextInterval = defaultRSSPendingRetry
	}
	s.setInterval(nextInterval)
}

func (s *RSSSource) setInterval(interval time.Duration) {
	s.scheduleMu.Lock()
	s.interval = interval
	s.scheduleMu.Unlock()
}

func (s *RSSSource) nowTime() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

func durationSeconds(duration time.Duration) int64 {
	if duration <= 0 {
		return 0
	}
	return int64((duration-1)/time.Second) + 1
}

func rssCacheDelay(header http.Header, now time.Time) time.Duration {
	age, _ := parseRSSHeaderSeconds(header.Get("Age"))
	cacheControlValues := header.Values("Cache-Control")
	for _, value := range cacheControlValues {
		for _, directive := range strings.Split(value, ",") {
			name, _, _ := strings.Cut(strings.TrimSpace(directive), "=")
			if strings.EqualFold(name, "no-cache") || strings.EqualFold(name, "no-store") {
				return 0
			}
		}
	}
	for _, value := range cacheControlValues {
		for _, directive := range strings.Split(value, ",") {
			name, rawValue, found := strings.Cut(strings.TrimSpace(directive), "=")
			if !found || !strings.EqualFold(name, "max-age") {
				continue
			}
			maxAge, valid := parseRSSHeaderSeconds(strings.Trim(rawValue, "\""))
			if !valid {
				continue
			}
			return boundedRSSServerDelay(maxAge - age)
		}
	}

	expires, err := http.ParseTime(header.Get("Expires"))
	if err != nil {
		return 0
	}
	reference := now
	if serverDate, err := http.ParseTime(header.Get("Date")); err == nil {
		reference = serverDate
	}
	return boundedRSSServerDelay(int64(expires.Sub(reference)/time.Second) - age)
}

func rssRetryAfterDelay(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		return boundedRSSServerDelay(seconds)
	}
	retryAt, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	return boundedRSSServerDelay(int64(retryAt.Sub(now) / time.Second))
}

func parseRSSHeaderSeconds(value string) (int64, bool) {
	seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || seconds < 0 {
		return 0, false
	}
	return seconds, true
}

func boundedRSSServerDelay(seconds int64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	maximumSeconds := int64(maximumRSSServerDelay / time.Second)
	if seconds > maximumSeconds {
		seconds = maximumSeconds
	}
	return time.Duration(seconds) * time.Second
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
		logging.Info("rss", "automatic feed metadata refreshed", "feed", feedDisplayName(*subscription))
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
