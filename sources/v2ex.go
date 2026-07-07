package sources

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"barks/internal/config"
	"barks/internal/store"
)

const (
	v2exBaseURL       = "https://www.v2ex.com"
	v2exAPIBase       = "https://www.v2ex.com/api/v2"
	v2exIconURL       = "https://www.v2ex.com/static/icon-192.png"
	minTokenRemaining = 7 * 24 * time.Hour // renew if less than 7 days remain
)

// V2EXSource polls the V2EX notifications API and produces Bark notifications.
type V2EXSource struct {
	cfg   config.V2EXConfig
	store *store.Store
	http  *http.Client

	mu             sync.Mutex
	interval       time.Duration
	warnedRegular  bool
	tokenChecked   bool
	token          string
	tokenCreated   int64
	tokenExpiresIn int64
	tokenScope     string
}

// NewV2EXSource creates a new V2EX notification source.
func NewV2EXSource(cfg config.V2EXConfig, st *store.Store) *V2EXSource {
	return &V2EXSource{
		cfg:      cfg,
		store:    st,
		interval: time.Duration(cfg.Interval) * time.Second,
		http: &http.Client{
			Timeout: 30 * time.Second,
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
func (s *V2EXSource) Fetch() ([]Notification, error) {
	token := s.getToken()

	// Ensure token state is initialized on first run
	if !s.tokenChecked {
		if err := s.checkToken(token); err != nil {
			log.Printf("[v2ex] Initial token check failed: %v", err)
		}
		s.tokenChecked = true
	}

	// Check if token needs renewal
	if err := s.renewTokenIfNeeded(token); err != nil {
		log.Printf("[v2ex] Token renewal check failed: %v", err)
	}

	// Use potentially updated token
	token = s.getToken()

	// Fetch notifications
	notifs, rateLimitInfo, err := s.fetchNotifications(token)
	if err != nil {
		return nil, err
	}

	// Adjust interval based on rate limits
	s.adjustInterval(rateLimitInfo)

	// Load state for dedup
	lastIDStr, _ := s.store.Get("v2ex", "last_id")
	lastID := 0
	if lastIDStr != "" {
		fmt.Sscanf(lastIDStr, "%d", &lastID)
	}

	// Filter: only return notifications newer than lastID, track the max new ID
	var result []Notification
	maxID := lastID

	// Cold start: no lastID yet — don't flood the user, just record the high-water mark
	if lastID == 0 && len(notifs) > 0 {
		for _, n := range notifs {
			if n.ID > maxID {
				maxID = n.ID
			}
		}
		log.Printf("[v2ex] Cold start: skipping %d historical notifications, high-water mark set to %d",
			len(notifs), maxID)
	} else {
		for _, n := range notifs {
			if n.ID <= lastID {
				continue
			}
			if n.ID > maxID {
				maxID = n.ID
			}
			result = append(result, Notification{
				Title:    "V2EX",
				Subtitle: fmt.Sprintf("%s 在回复中提到了你", n.Member.Username),
				Body:     n.Payload,
				URL:      extractTopicURL(n.Text),
				Icon:     v2exIconURL,
				Group:    "V2EX",
			})
		}
		// Reverse: API returns newest-first; push oldest-first so the newest
		// arrives last and appears at the top of Notification Center.
		for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
			result[i], result[j] = result[j], result[i]
		}
	}

	// Persist updated last ID
	if maxID > lastID {
		_ = s.store.Set("v2ex", "last_id", fmt.Sprintf("%d", maxID))
	}

	return result, nil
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

// rateLimitInfo holds parsed rate-limit headers.
type rateLimitInfo struct {
	Limit     int
	Remaining int
	Reset     int64 // unix timestamp
}

// ---------------------------------------------------------------------------
// Token management
// ---------------------------------------------------------------------------

// checkToken fetches token info from V2EX and stores the state.
func (s *V2EXSource) checkToken(token string) error {
	info, err := s.fetchTokenInfo(token)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.tokenScope = info.Scope
	s.tokenCreated = info.Created
	s.tokenExpiresIn = info.Expiration
	s.mu.Unlock()

	// Persist to SQLite store
	tokenData := map[string]interface{}{
		"token":      token,
		"created":    info.Created,
		"expires_in": info.Expiration,
		"scope":      info.Scope,
	}
	_ = s.store.SetJSON("v2ex", "token", tokenData)

	log.Printf("[v2ex] Token scope=%s, created=%d, expires_in=%ds, good_for=%d days",
		info.Scope, info.Created, info.Expiration, info.GoodForDays)

	if info.Scope == "regular" {
		log.Printf("[v2ex] WARNING: Token scope is 'regular', not 'everything'. " +
			"Automatic token renewal is disabled. Please replace with an 'everything' token.")
	}
	return nil
}

// renewTokenIfNeeded checks whether the current token is about to expire
// and creates a new one if necessary.
func (s *V2EXSource) renewTokenIfNeeded(token string) error {
	s.mu.Lock()
	scope := s.tokenScope
	created := s.tokenCreated
	expiresIn := s.tokenExpiresIn
	warned := s.warnedRegular
	s.mu.Unlock()

	// If we haven't checked the token yet or scope is not everything, skip
	if scope == "" {
		return nil
	}
	if scope == "regular" {
		if !warned {
			log.Printf("[v2ex] Token is 'regular' scope — cannot auto-renew. " +
				"Please generate an 'everything' token manually.")
			s.mu.Lock()
			s.warnedRegular = true
			s.mu.Unlock()
		}
		return nil
	}

	// Calculate remaining time
	expiryTime := time.Unix(created+expiresIn, 0)
	remaining := time.Until(expiryTime)

	if remaining > minTokenRemaining {
		return nil // plenty of time left
	}

	log.Printf("[v2ex] Token expires in %v (at %s), renewing...",
		remaining.Round(time.Hour), expiryTime.Format(time.RFC3339))

	// Create new token
	newToken, err := s.createToken(token, "everything", expiresIn)
	if err != nil {
		return fmt.Errorf("create new token: %w", err)
	}

	log.Printf("[v2ex] New token created: %s...%s", newToken[:8], newToken[len(newToken)-4:])

	// Update in-memory token
	s.setToken(newToken)

	// Update stored state — fetch info of the new token
	if err := s.checkToken(newToken); err != nil {
		log.Printf("[v2ex] Failed to fetch new token info: %v", err)
	}

	return nil
}

// fetchTokenInfo calls GET /token.
func (s *V2EXSource) fetchTokenInfo(token string) (*tokenInfo, error) {
	body, _, err := s.doRequest(http.MethodGet, "/token", nil, token)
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

// createToken calls POST /tokens to create a new token.
func (s *V2EXSource) createToken(authToken, scope string, expiration int64) (string, error) {
	payload := map[string]interface{}{
		"scope":      scope,
		"expiration": expiration,
	}
	payloadBytes, _ := json.Marshal(payload)

	body, _, err := s.doRequest(http.MethodPost, "/tokens", payloadBytes, authToken)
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
	return result.Token, nil
}

// ---------------------------------------------------------------------------
// Notification fetching
// ---------------------------------------------------------------------------

// fetchNotifications calls GET /notifications and returns parsed items plus rate-limit info.
func (s *V2EXSource) fetchNotifications(token string) ([]notificationItem, rateLimitInfo, error) {
	body, rl, err := s.doRequest(http.MethodGet, "/notifications?p=1", nil, token)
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

// ---------------------------------------------------------------------------
// Rate limit handling
// ---------------------------------------------------------------------------

// adjustInterval dynamically adjusts the polling interval based on rate-limit headers.
func (s *V2EXSource) adjustInterval(rl rateLimitInfo) {
	if rl.Limit == 0 {
		return // no rate limit info available
	}

	now := time.Now().Unix()
	resetIn := time.Duration(rl.Reset-now) * time.Second
	if resetIn <= 0 {
		resetIn = 1 * time.Hour // assume 1 hour if we can't determine
	}

	defaultInterval := time.Duration(s.cfg.Interval) * time.Second

	switch {
	case rl.Remaining <= 5:
		// Critical: wait until reset
		newInterval := resetIn
		log.Printf("[v2ex] Rate limit critical (remaining=%d/%d), waiting %v until reset",
			rl.Remaining, rl.Limit, newInterval.Round(time.Second))
		s.setInterval(newInterval)

	case float64(rl.Remaining) <= float64(rl.Limit)*0.3:
		// Low: spread remaining requests evenly until reset
		newInterval := resetIn / time.Duration(rl.Remaining)
		if newInterval < defaultInterval {
			newInterval = defaultInterval
		}
		log.Printf("[v2ex] Rate limit low (remaining=%d/%d), adjusted interval to %v",
			rl.Remaining, rl.Limit, newInterval.Round(time.Second))
		s.setInterval(newInterval)

	default:
		// Plenty: use default interval
		s.setInterval(defaultInterval)
	}
}

// ---------------------------------------------------------------------------
// HTTP helper
// ---------------------------------------------------------------------------

// doRequest performs an HTTP request to the V2EX API and returns the body and rate-limit info.
func (s *V2EXSource) doRequest(method, path string, reqBody []byte, token string) ([]byte, rateLimitInfo, error) {
	url := v2exAPIBase + path

	var reqBodyReader io.Reader
	if reqBody != nil {
		reqBodyReader = strings.NewReader(string(reqBody))
	}

	req, err := http.NewRequest(method, url, reqBodyReader)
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

	// Read response body (limited to prevent OOM)
	respBody := make([]byte, 0, 4096)
	buf := make([]byte, 1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			respBody = append(respBody, buf[:n]...)
			if len(respBody) > 1<<20 { // 1MB limit
				break
			}
		}
		if err != nil {
			break
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return respBody, rateLimitInfo{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	// Parse rate limit headers
	rl := rateLimitInfo{}
	if v := resp.Header.Get("X-Rate-Limit-Limit"); v != "" {
		rl.Limit, _ = strconv.Atoi(v)
	}
	if v := resp.Header.Get("X-Rate-Limit-Remaining"); v != "" {
		rl.Remaining, _ = strconv.Atoi(v)
	}
	if v := resp.Header.Get("X-Rate-Limit-Reset"); v != "" {
		rl.Reset, _ = strconv.ParseInt(v, 10, 64)
	}

	return respBody, rl, nil
}

// ---------------------------------------------------------------------------
// URL extraction
// ---------------------------------------------------------------------------

// topicLinkRE matches href attributes in V2EX notification text,
// looking for topic links like /t/1224199#reply134
var topicLinkRE = regexp.MustCompile(`href="(/t/\d+(?:#reply\d+)?)"`)

// extractTopicURL extracts a topic URL from V2EX notification HTML text
// and converts it to a full https://www.v2ex.com URL.
func extractTopicURL(text string) string {
	matches := topicLinkRE.FindStringSubmatch(text)
	if len(matches) >= 2 {
		return v2exBaseURL + matches[1]
	}
	return ""
}
