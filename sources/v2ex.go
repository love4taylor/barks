package sources

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"barks/internal/config"
	"barks/internal/logging"
	proxypkg "barks/internal/proxy"
	"barks/internal/store"
)

const (
	v2exBaseURL = "https://www.v2ex.com"
	v2exAPIBase = "https://www.v2ex.com/api/v2"
	v2exIconURL = "https://www.v2ex.com/static/icon-192.png"
)

// tokenMaxLifetime is the maximum V2EX token lifetime in seconds (180 days).
const tokenMaxLifetime = 15552000

const defaultMaxNotificationPages = 100

// V2EXSource polls the V2EX notifications API and produces Bark notifications.
type V2EXSource struct {
	cfg        config.V2EXConfig
	store      *store.Store
	http       *http.Client
	apiBaseURL string
	maxPages   int

	mu                sync.Mutex
	interval          time.Duration
	warnedRegular     bool
	tokenStateLoaded  bool
	tokenChecked      bool
	token             string
	tokenCreated      int64
	tokenExpiresIn    int64
	tokenScope        string
	minTokenRemaining time.Duration
}

// NewV2EXSource creates a new V2EX notification source.
func NewV2EXSource(cfg config.V2EXConfig, st *store.Store) *V2EXSource {
	renewDays := cfg.TokenRenewBefore
	if renewDays <= 0 {
		renewDays = 7
	}

	var transport http.RoundTripper
	if cfg.Proxy != nil && cfg.Proxy.Enabled {
		var err error
		transport, err = proxypkg.NewTransport(*cfg.Proxy)
		if err != nil {
			logging.Warn("v2ex", "proxy configuration failed; using direct connection", "error", err)
		}
	}

	return &V2EXSource{
		cfg:               cfg,
		store:             st,
		apiBaseURL:        v2exAPIBase,
		maxPages:          defaultMaxNotificationPages,
		interval:          time.Duration(cfg.Interval) * time.Second,
		minTokenRemaining: time.Duration(renewDays) * 24 * time.Hour,
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: transport,
		},
	}
}

// Name returns the source name.
func (s *V2EXSource) Name() string { return "v2ex" }

// Interval returns the current polling interval.
func (s *V2EXSource) Interval() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interval
}

// setInterval updates the polling interval (thread-safe).
func (s *V2EXSource) setInterval(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d < 30*time.Second {
		d = 30 * time.Second
	}
	s.interval = d
}

// Fetch retrieves new V2EX notifications (with deduplication).
func (s *V2EXSource) Fetch(ctx context.Context) ([]Notification, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Ensure token state is initialized on first run
	s.mu.Lock()
	checked := s.tokenChecked
	loaded := s.tokenStateLoaded
	s.mu.Unlock()

	if !checked {
		// Try loading stored token state first to skip an API call
		if !loaded {
			s.loadStoredToken()
		}
		s.mu.Lock()
		checked = s.tokenChecked
		s.mu.Unlock()
		if !checked {
			if err := s.checkToken(ctx, s.getToken()); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				logging.Warn("v2ex", "initial token check failed; will retry", "error", err)
			}
		}
	}

	// Check if token needs renewal
	token := s.getToken()
	if err := s.renewTokenIfNeeded(ctx, token); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		logging.Warn("v2ex", "token renewal check failed", "error", err)
	}

	token = s.getToken()

	// Load dedup state
	lastIDStr, err := s.store.Get("v2ex", "last_id")
	if err != nil {
		return nil, fmt.Errorf("load last_id: %w", err)
	}
	coldStart := lastIDStr == ""
	lastID := 0
	if !coldStart {
		lastID, err = strconv.Atoi(lastIDStr)
		if err != nil {
			return nil, fmt.Errorf("parse last_id %q: %w", lastIDStr, err)
		}
		if lastID < 0 {
			return nil, fmt.Errorf("parse last_id %q: value must not be negative", lastIDStr)
		}
	}

	// Fetch notifications
	notifs, rateLimitInfo, err := s.fetchNotifications(ctx, token, lastID, coldStart)
	s.adjustInterval(rateLimitInfo)
	if err != nil {
		return nil, err
	}

	var result []Notification
	maxID := lastID

	if coldStart {
		// Cold start: record high-water mark, don't flood
		for _, n := range notifs {
			if n.ID > maxID {
				maxID = n.ID
			}
		}
		if len(notifs) > 0 {
			logging.Info("v2ex", "cold start initialized",
				"historical_notifications_skipped", len(notifs),
				"last_id", maxID)
		}
	} else {
		for _, n := range notifs {
			if n.ID <= lastID {
				continue
			}
			if n.ID > maxID {
				maxID = n.ID
			}
			result = append(result, Notification{
				Title:      "V2EX",
				Subtitle:   fmt.Sprintf("%s 在回复中提到了你", n.Member.Username),
				Body:       n.Payload,
				URL:        extractTopicURL(n.Text),
				Icon:       v2exIconURL,
				Group:      "V2EX",
				deliveryID: strconv.Itoa(n.ID),
			})
		}
		// Reverse: push oldest-first so newest arrives last (top of Notification Center)
		for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
			result[i], result[j] = result[j], result[i]
		}
	}

	if coldStart {
		if err := s.store.Set("v2ex", "last_id", fmt.Sprintf("%d", maxID)); err != nil {
			return nil, fmt.Errorf("persist cold-start last_id: %w", err)
		}
	}

	return result, nil
}

// Acknowledge advances the V2EX high-water mark after Bark accepts a push.
func (s *V2EXSource) Acknowledge(notification Notification) error {
	if notification.deliveryID == "" {
		return nil
	}
	sourceID, err := strconv.Atoi(notification.deliveryID)
	if err != nil || sourceID <= 0 {
		return fmt.Errorf("invalid V2EX delivery ID %q", notification.deliveryID)
	}
	return s.store.Set("v2ex", "last_id", notification.deliveryID)
}

// getToken returns the current token (thread-safe).
func (s *V2EXSource) getToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" {
		return s.token
	}
	return s.cfg.Token
}

// setToken updates the current token (thread-safe).
func (s *V2EXSource) setToken(t string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = t
	s.tokenScope = ""
	s.tokenCreated = 0
	s.tokenExpiresIn = 0
	s.tokenChecked = false
	s.warnedRegular = false
}

// ---------------------------------------------------------------------------
// V2EX API DTOs
// ---------------------------------------------------------------------------

type apiResponse struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Result  json.RawMessage `json:"result"`
}

type tokenInfo struct {
	Token       string `json:"token"`
	Scope       string `json:"scope"`
	Expiration  int64  `json:"expiration"`
	GoodForDays int    `json:"good_for_days"`
	TotalUsed   int    `json:"total_used"`
	LastUsed    int64  `json:"last_used"`
	Created     int64  `json:"created"`
}

type tokenCreateResult struct {
	Token string `json:"token"`
}

type notificationItem struct {
	ID          int    `json:"id"`
	MemberID    int    `json:"member_id"`
	ForMemberID int    `json:"for_member_id"`
	Text        string `json:"text"`
	Payload     string `json:"payload"`
	Created     int64  `json:"created"`
	Member      struct {
		Username string `json:"username"`
	} `json:"member"`
}

type rateLimitInfo struct {
	Limit     int
	Remaining int
	Reset     int64
}

// ---------------------------------------------------------------------------
// Stored token state
// ---------------------------------------------------------------------------

// storedTokenState is the JSON blob persisted for token info.
type storedTokenState struct {
	Token               string `json:"token"`
	ConfiguredTokenHash string `json:"configured_token_hash,omitempty"`
	Created             int64  `json:"created"`
	ExpiresIn           int64  `json:"expires_in"`
	Scope               string `json:"scope"`
}

func tokenFingerprint(token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
}

// loadStoredToken attempts to restore token state from the store on startup.
func (s *V2EXSource) loadStoredToken() {
	var st storedTokenState
	if err := s.store.GetJSON("v2ex", "token", &st); err != nil {
		logging.Warn("v2ex", "stored token state could not be loaded", "error", err)
		return
	}
	s.mu.Lock()
	s.tokenStateLoaded = true
	s.mu.Unlock()
	if st.Token == "" {
		return
	}
	if st.ConfiguredTokenHash != "" && st.ConfiguredTokenHash != tokenFingerprint(s.cfg.Token) {
		logging.Info("v2ex", "configured token changed; ignoring stored renewed token")
		return
	}

	s.mu.Lock()
	s.token = st.Token
	s.tokenScope = st.Scope
	s.tokenCreated = st.Created
	s.tokenExpiresIn = st.ExpiresIn
	s.tokenChecked = st.Scope != "" && st.Created > 0 && st.ExpiresIn > 0
	s.mu.Unlock()

	logging.Info("v2ex", "stored token loaded",
		"scope", st.Scope,
		"created", time.Unix(st.Created, 0),
		"expires_in", time.Duration(st.ExpiresIn)*time.Second)

	// Warn if stored token is regular
	if st.Scope == "regular" {
		logging.Warn("v2ex", "stored token cannot be renewed automatically", "scope", st.Scope)
		s.mu.Lock()
		s.warnedRegular = true
		s.mu.Unlock()
	}
}

// ---------------------------------------------------------------------------
// Token management
// ---------------------------------------------------------------------------

func (s *V2EXSource) checkToken(ctx context.Context, token string) error {
	info, err := s.fetchTokenInfo(ctx, token)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.token = token
	s.tokenScope = info.Scope
	s.tokenCreated = info.Created
	s.tokenExpiresIn = info.Expiration
	s.tokenChecked = true
	s.warnedRegular = info.Scope == "regular"
	s.mu.Unlock()

	tokenData := storedTokenState{
		Token:               token,
		ConfiguredTokenHash: tokenFingerprint(s.cfg.Token),
		Created:             info.Created,
		ExpiresIn:           info.Expiration,
		Scope:               info.Scope,
	}
	if err := s.store.SetJSON("v2ex", "token", tokenData); err != nil {
		logging.Warn("v2ex", "token state could not be persisted", "error", err)
	}

	logging.Info("v2ex", "token checked",
		"scope", info.Scope,
		"created", time.Unix(info.Created, 0),
		"expires_in", time.Duration(info.Expiration)*time.Second,
		"good_for_days", info.GoodForDays)

	if info.Scope == "regular" {
		logging.Warn("v2ex", "automatic token renewal is disabled; replace with an everything-scope token",
			"scope", info.Scope)
	}
	return nil
}

func (s *V2EXSource) renewTokenIfNeeded(ctx context.Context, token string) error {
	s.mu.Lock()
	scope := s.tokenScope
	created := s.tokenCreated
	expiresIn := s.tokenExpiresIn
	warned := s.warnedRegular
	minRemaining := s.minTokenRemaining
	s.mu.Unlock()

	if scope == "" {
		return nil
	}
	if scope == "regular" {
		if !warned {
			logging.Warn("v2ex", "token cannot be renewed automatically", "scope", scope)
			s.mu.Lock()
			s.warnedRegular = true
			s.mu.Unlock()
		}
		return nil
	}

	expiryTime := time.Unix(created+expiresIn, 0)
	remaining := time.Until(expiryTime)

	if remaining > minRemaining {
		return nil
	}

	logging.Info("v2ex", "token renewal started",
		"remaining", remaining.Round(time.Hour),
		"expires_at", expiryTime)

	// Create new token with the maximum lifetime (180 days), not the old token's remaining time
	newToken, err := s.createToken(ctx, token, "everything", tokenMaxLifetime)
	if err != nil {
		return fmt.Errorf("create new token: %w", err)
	}

	logging.Info("v2ex", "new token created")

	s.setToken(newToken)
	pendingToken := storedTokenState{
		Token:               newToken,
		ConfiguredTokenHash: tokenFingerprint(s.cfg.Token),
	}
	if err := s.store.SetJSON("v2ex", "token", pendingToken); err != nil {
		logging.Warn("v2ex", "new token could not be persisted", "error", err)
	}

	if err := s.checkToken(ctx, newToken); err != nil {
		return fmt.Errorf("fetch new token info: %w", err)
	}

	return nil
}

func (s *V2EXSource) fetchTokenInfo(ctx context.Context, token string) (*tokenInfo, error) {
	body, _, err := s.doRequest(ctx, http.MethodGet, "/token", nil, token)
	if err != nil {
		return nil, err
	}

	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse token response: %w", err)
	}
	if !resp.Success {
		return nil, fmt.Errorf("token API: %s", resp.Message)
	}

	var info tokenInfo
	if err := json.Unmarshal(resp.Result, &info); err != nil {
		return nil, fmt.Errorf("parse token info: %w", err)
	}
	return &info, nil
}

func (s *V2EXSource) createToken(ctx context.Context, authToken, scope string, expiration int64) (string, error) {
	payload := map[string]interface{}{
		"scope":      scope,
		"expiration": expiration,
	}
	payloadBytes, _ := json.Marshal(payload)

	body, _, err := s.doRequest(ctx, http.MethodPost, "/tokens", payloadBytes, authToken)
	if err != nil {
		return "", err
	}

	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("parse tokens response: %w", err)
	}
	if !resp.Success {
		return "", fmt.Errorf("create token API: %s", resp.Message)
	}

	var result tokenCreateResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return "", fmt.Errorf("parse token result: %w", err)
	}
	if result.Token == "" {
		return "", fmt.Errorf("create token API returned an empty token")
	}
	return result.Token, nil
}

// ---------------------------------------------------------------------------
// Notification fetching
// ---------------------------------------------------------------------------

func (s *V2EXSource) fetchNotifications(ctx context.Context, token string, lastID int, coldStart bool) ([]notificationItem, rateLimitInfo, error) {
	var notifications []notificationItem
	var latestRateLimit rateLimitInfo
	seenIDs := make(map[int]struct{})
	maxPages := s.maxPages
	if maxPages <= 0 {
		maxPages = defaultMaxNotificationPages
	}

	for page := 1; page <= maxPages; page++ {
		items, rateLimit, err := s.fetchNotificationPage(ctx, token, page)
		if rateLimit.Limit != 0 {
			latestRateLimit = rateLimit
		}
		if err != nil {
			return nil, latestRateLimit, err
		}

		for _, item := range items {
			if _, seen := seenIDs[item.ID]; seen {
				continue
			}
			seenIDs[item.ID] = struct{}{}
			notifications = append(notifications, item)
		}
		if coldStart || len(items) == 0 || pageReachedLastID(items, lastID) {
			return notifications, latestRateLimit, nil
		}
	}

	return nil, latestRateLimit, fmt.Errorf(
		"notification backlog exceeds %d pages before reaching last_id=%d; refusing partial batch",
		maxPages, lastID,
	)
}

func (s *V2EXSource) fetchNotificationPage(ctx context.Context, token string, page int) ([]notificationItem, rateLimitInfo, error) {
	body, rl, err := s.doRequest(ctx, http.MethodGet, fmt.Sprintf("/notifications?p=%d", page), nil, token)
	if err != nil {
		return nil, rl, err
	}

	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, rl, fmt.Errorf("parse notifications response: %w", err)
	}
	if !resp.Success {
		return nil, rl, fmt.Errorf("notifications API: %s", resp.Message)
	}

	var items []notificationItem
	if err := json.Unmarshal(resp.Result, &items); err != nil {
		return nil, rl, fmt.Errorf("parse notifications array: %w", err)
	}

	return items, rl, nil
}

func pageReachedLastID(items []notificationItem, lastID int) bool {
	for _, item := range items {
		if item.ID <= lastID {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Rate limit handling
// ---------------------------------------------------------------------------

func (s *V2EXSource) adjustInterval(rl rateLimitInfo) {
	if rl.Limit == 0 {
		return
	}

	now := time.Now().Unix()
	resetIn := time.Duration(rl.Reset-now) * time.Second
	if resetIn <= 0 {
		resetIn = 1 * time.Hour
	}

	defaultInterval := time.Duration(s.cfg.Interval) * time.Second

	switch {
	case rl.Remaining <= 5:
		newInterval := resetIn
		logging.Warn("v2ex", "rate limit critical",
			"remaining", rl.Remaining,
			"limit", rl.Limit,
			"next_poll", newInterval.Round(time.Second))
		s.setInterval(newInterval)

	case float64(rl.Remaining) <= float64(rl.Limit)*0.3:
		newInterval := resetIn / time.Duration(rl.Remaining)
		if newInterval < defaultInterval {
			newInterval = defaultInterval
		}
		logging.Warn("v2ex", "rate limit low",
			"remaining", rl.Remaining,
			"limit", rl.Limit,
			"next_poll", newInterval.Round(time.Second))
		s.setInterval(newInterval)

	default:
		s.setInterval(defaultInterval)
	}
}

// ---------------------------------------------------------------------------
// HTTP helper
// ---------------------------------------------------------------------------

func (s *V2EXSource) doRequest(ctx context.Context, method, path string, reqBody []byte, token string) ([]byte, rateLimitInfo, error) {
	apiBaseURL := s.apiBaseURL
	if apiBaseURL == "" {
		apiBaseURL = v2exAPIBase
	}
	reqURL := apiBaseURL + path

	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
	if err != nil {
		return nil, rateLimitInfo{}, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := s.http.Do(req)
	if err != nil {
		return nil, rateLimitInfo{}, fmt.Errorf("http do: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, rateLimitInfo{}, fmt.Errorf("read response: %w", err)
	}

	rl := parseRateLimit(resp.Header)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return respBody, rl, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	return respBody, rl, nil
}

func parseRateLimit(header http.Header) rateLimitInfo {
	rl := rateLimitInfo{}
	if v := header.Get("X-Rate-Limit-Limit"); v != "" {
		rl.Limit, _ = strconv.Atoi(v)
	}
	if v := header.Get("X-Rate-Limit-Remaining"); v != "" {
		rl.Remaining, _ = strconv.Atoi(v)
	}
	if v := header.Get("X-Rate-Limit-Reset"); v != "" {
		rl.Reset, _ = strconv.ParseInt(v, 10, 64)
	}
	return rl
}

// ---------------------------------------------------------------------------
// URL extraction
// ---------------------------------------------------------------------------

var topicLinkRE = regexp.MustCompile(`href="(/t/\d+(?:#reply\d+)?)"`)

func extractTopicURL(text string) string {
	matches := topicLinkRE.FindStringSubmatch(text)
	if len(matches) >= 2 {
		return v2exBaseURL + matches[1]
	}
	return ""
}
