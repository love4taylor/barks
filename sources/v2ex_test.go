package sources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"barks/internal/config"
	"barks/internal/store"
)

func newTestV2EXSource(t *testing.T, handler http.Handler) *V2EXSource {
	t.Helper()

	stateStore, err := store.New(filepath.Join(t.TempDir(), "barks.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { stateStore.Close() })

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	source := NewV2EXSource(config.V2EXConfig{
		Token:            "configured-token",
		Interval:         120,
		TokenRenewBefore: 7,
	}, stateStore)
	source.apiBaseURL = server.URL
	return source
}

func markTokenReady(source *V2EXSource) {
	source.tokenStateLoaded = true
	source.tokenChecked = true
	source.token = source.cfg.Token
	source.tokenScope = "everything"
	source.tokenCreated = time.Now().Unix()
	source.tokenExpiresIn = tokenMaxLifetime
}

func TestExtractTopicURL(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{
			"reply link",
			`<a href="/member/dushixiang"><strong>dushixiang</strong></a> 在回复 <a href="/t/1224199#reply134" class="topic-link">[抽 3 个永久授权]</a> 时提到了你`,
			"https://www.v2ex.com/t/1224199#reply134",
		},
		{
			"topic link without reply",
			`<a href="/member/test"><strong>test</strong></a> 在 <a href="/t/1234567" class="topic-link">title</a> 中提到了你`,
			"https://www.v2ex.com/t/1234567",
		},
		{
			"no topic link",
			`<a href="/member/test">test</a> 提到了你`,
			"",
		},
		{
			"multiple links picks first topic",
			`<a href="/member/a">a</a> <a href="/t/111#reply1">topic1</a> <a href="/t/222">topic2</a>`,
			"https://www.v2ex.com/t/111#reply1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractTopicURL(tt.text)
			if got != tt.want {
				t.Errorf("extractTopicURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAdjustInterval(t *testing.T) {
	baseInterval := 120 * time.Second

	tests := []struct {
		name      string
		limit     int
		remaining int
		resetIn   time.Duration // seconds from now
		wantMin   time.Duration // interval should be >= this
		wantMax   time.Duration // interval should be <= this
	}{
		{
			name:      "plenty remaining → default",
			limit:     600,
			remaining: 500,
			resetIn:   3600 * time.Second,
			wantMin:   baseInterval,
			wantMax:   baseInterval,
		},
		{
			name:      "30% threshold → clamped to default",
			limit:     600,
			remaining: 180, // spread = 3600/180 = 20s < default 120s → clamped
			resetIn:   3600 * time.Second,
			wantMin:   baseInterval,
			wantMax:   baseInterval,
		},
		{
			name:      "low remaining → spread above default",
			limit:     600,
			remaining: 10, // spread = 3600/10 = 360s > default 120s → use 360s
			resetIn:   3600 * time.Second,
			wantMin:   300 * time.Second,
			wantMax:   400 * time.Second,
		},
		{
			name:      "critical → wait for reset",
			limit:     600,
			remaining: 3,
			resetIn:   3600 * time.Second,
			wantMin:   3600 * time.Second,
			wantMax:   3600 * time.Second,
		},
		{
			name:      "no limit info → no change",
			limit:     0,
			remaining: 0,
			resetIn:   0,
			wantMin:   baseInterval,
			wantMax:   baseInterval,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &V2EXSource{
				interval: baseInterval,
			}
			// Inject cfg for default interval
			s.cfg.Interval = 120

			now := time.Now().Unix()
			rl := rateLimitInfo{
				Limit:     tt.limit,
				Remaining: tt.remaining,
				Reset:     now + int64(tt.resetIn.Seconds()),
			}

			oldInterval := s.Interval()
			s.adjustInterval(rl)
			newInterval := s.Interval()

			if tt.limit == 0 {
				// No rate limit info → interval should not change
				if newInterval != oldInterval {
					t.Errorf("interval changed from %v to %v with no limit info", oldInterval, newInterval)
				}
				return
			}

			if newInterval < tt.wantMin || newInterval > tt.wantMax {
				t.Errorf("interval = %v, want in [%v, %v]", newInterval, tt.wantMin, tt.wantMax)
			}
		})
	}
}

func TestIntervalFloor(t *testing.T) {
	s := &V2EXSource{
		interval: 5 * time.Second,
	}
	s.cfg.Interval = 120

	now := time.Now().Unix()
	rl := rateLimitInfo{
		Limit:     600,
		Remaining: 500,
		Reset:     now + 3600,
	}

	// Even with plenty remaining, if current interval is below 30s floor,
	// it should be raised to the default (120s)
	s.adjustInterval(rl)
	if s.Interval() < 30*time.Second {
		t.Errorf("interval %v below 30s floor", s.Interval())
	}
}

func TestFetchAcknowledgesAfterDelivery(t *testing.T) {
	source := newTestV2EXSource(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/notifications" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("p") != "1" {
			fmt.Fprint(w, `{"success":true,"result":[]}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"result":[`+
			`{"id":3,"text":"<a href=\"/t/3\">topic</a>","payload":"third","member":{"username":"three"}},`+
			`{"id":2,"text":"<a href=\"/t/2\">topic</a>","payload":"second","member":{"username":"two"}}]}`)
	}))
	markTokenReady(source)
	if err := source.store.Set("v2ex", "last_id", "1"); err != nil {
		t.Fatalf("seed last_id: %v", err)
	}

	notifications, err := source.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(notifications) != 2 {
		t.Fatalf("len(notifications) = %d, want 2", len(notifications))
	}
	if notifications[0].deliveryID != "2" || notifications[1].deliveryID != "3" {
		t.Fatalf("delivery IDs = [%q %q], want [2 3]", notifications[0].deliveryID, notifications[1].deliveryID)
	}

	lastID, err := source.store.Get("v2ex", "last_id")
	if err != nil {
		t.Fatalf("Get before acknowledge: %v", err)
	}
	if lastID != "1" {
		t.Fatalf("last_id advanced before delivery: got %q, want 1", lastID)
	}

	if err := source.Acknowledge(notifications[0]); err != nil {
		t.Fatalf("Acknowledge first: %v", err)
	}
	lastID, _ = source.store.Get("v2ex", "last_id")
	if lastID != "2" {
		t.Fatalf("last_id after first acknowledge = %q, want 2", lastID)
	}

	if err := source.Acknowledge(notifications[1]); err != nil {
		t.Fatalf("Acknowledge second: %v", err)
	}
	lastID, _ = source.store.Get("v2ex", "last_id")
	if lastID != "3" {
		t.Fatalf("last_id after second acknowledge = %q, want 3", lastID)
	}
}

func TestEmptyColdStartDoesNotSkipFirstNotification(t *testing.T) {
	fetches := 0
	source := newTestV2EXSource(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		if fetches == 1 {
			fmt.Fprint(w, `{"success":true,"result":[]}`)
			return
		}
		if r.URL.Query().Get("p") != "1" {
			fmt.Fprint(w, `{"success":true,"result":[]}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"result":[`+
			`{"id":1,"text":"<a href=\"/t/1\">topic</a>","payload":"first","member":{"username":"one"}}]}`)
	}))
	markTokenReady(source)

	notifications, err := source.Fetch(context.Background())
	if err != nil {
		t.Fatalf("cold-start Fetch: %v", err)
	}
	if len(notifications) != 0 {
		t.Fatalf("cold-start notifications = %d, want 0", len(notifications))
	}
	lastID, err := source.store.Get("v2ex", "last_id")
	if err != nil {
		t.Fatalf("Get cold-start last_id: %v", err)
	}
	if lastID != "0" {
		t.Fatalf("cold-start last_id = %q, want 0", lastID)
	}

	notifications, err = source.Fetch(context.Background())
	if err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if len(notifications) != 1 || notifications[0].deliveryID != "1" {
		t.Fatalf("second notifications = %+v, want source ID 1", notifications)
	}
}

func TestFetchPaginatesUntilLastID(t *testing.T) {
	requestedPages := make([]string, 0, 3)
	source := newTestV2EXSource(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("p")
		requestedPages = append(requestedPages, page)
		switch page {
		case "1":
			fmt.Fprint(w, `{"success":true,"result":[`+
				`{"id":5,"payload":"five","member":{"username":"five"}},`+
				`{"id":4,"payload":"four","member":{"username":"four"}}]}`)
		case "2":
			fmt.Fprint(w, `{"success":true,"result":[`+
				`{"id":4,"payload":"duplicate page boundary","member":{"username":"four"}},`+
				`{"id":3,"payload":"three","member":{"username":"three"}},`+
				`{"id":2,"payload":"two","member":{"username":"two"}}]}`)
		case "3":
			fmt.Fprint(w, `{"success":true,"result":[`+
				`{"id":1,"payload":"already seen","member":{"username":"one"}}]}`)
		default:
			t.Fatalf("unexpected page: %s", page)
		}
	}))
	markTokenReady(source)
	if err := source.store.Set("v2ex", "last_id", "1"); err != nil {
		t.Fatalf("seed last_id: %v", err)
	}

	notifications, err := source.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if fmt.Sprint(requestedPages) != "[1 2 3]" {
		t.Fatalf("requested pages = %v, want [1 2 3]", requestedPages)
	}
	if len(notifications) != 4 {
		t.Fatalf("len(notifications) = %d, want 4", len(notifications))
	}
	for index, notification := range notifications {
		wantID := index + 2
		if notification.deliveryID != strconv.Itoa(wantID) {
			t.Fatalf("notification %d deliveryID = %q, want %d", index, notification.deliveryID, wantID)
		}
	}
}

func TestFetchRefusesPartialBatchAtPageLimit(t *testing.T) {
	requestedPages := 0
	source := newTestV2EXSource(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedPages++
		page := r.URL.Query().Get("p")
		fmt.Fprintf(w, `{"success":true,"result":[{"id":%s,"payload":"new","member":{"username":"new"}}]}`, page)
	}))
	markTokenReady(source)
	source.maxPages = 2
	if err := source.store.Set("v2ex", "last_id", "0"); err != nil {
		t.Fatalf("seed last_id: %v", err)
	}

	notifications, err := source.Fetch(context.Background())
	if err == nil {
		t.Fatal("Fetch returned nil error after reaching page limit")
	}
	if notifications != nil {
		t.Fatalf("notifications = %+v, want nil partial batch", notifications)
	}
	if requestedPages != 2 {
		t.Fatalf("requested pages = %d, want 2", requestedPages)
	}
	lastID, getErr := source.store.Get("v2ex", "last_id")
	if getErr != nil {
		t.Fatalf("Get last_id: %v", getErr)
	}
	if lastID != "0" {
		t.Fatalf("last_id = %q, want 0", lastID)
	}
}

func TestFetchAdjustsIntervalOnHTTPError(t *testing.T) {
	reset := time.Now().Add(10 * time.Minute).Unix()
	source := newTestV2EXSource(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Rate-Limit-Limit", "600")
		w.Header().Set("X-Rate-Limit-Remaining", "0")
		w.Header().Set("X-Rate-Limit-Reset", fmt.Sprintf("%d", reset))
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	markTokenReady(source)

	if _, err := source.Fetch(context.Background()); err == nil {
		t.Fatal("Fetch returned nil error for HTTP 429")
	}
	if got := source.Interval(); got < 9*time.Minute || got > 10*time.Minute {
		t.Fatalf("interval after HTTP 429 = %v, want approximately 10m", got)
	}
}

func TestTokenCheckRetriesAfterFailure(t *testing.T) {
	tokenChecks := 0
	source := newTestV2EXSource(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokenChecks++
			if tokenChecks == 1 {
				http.Error(w, "temporary failure", http.StatusBadGateway)
				return
			}
			fmt.Fprintf(w, `{"success":true,"result":{"scope":"everything","expiration":%d,"created":%d,"good_for_days":180}}`,
				tokenMaxLifetime, time.Now().Unix())
		case "/notifications":
			fmt.Fprint(w, `{"success":true,"result":[]}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))

	if _, err := source.Fetch(context.Background()); err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	if source.tokenChecked {
		t.Fatal("token marked checked after failed token request")
	}

	if _, err := source.Fetch(context.Background()); err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if !source.tokenChecked {
		t.Fatal("token not marked checked after successful retry")
	}
	if tokenChecks != 2 {
		t.Fatalf("token checks = %d, want 2", tokenChecks)
	}
}

func TestLoadStoredTokenHonorsConfiguredTokenChange(t *testing.T) {
	source := newTestV2EXSource(t, http.NotFoundHandler())
	state := storedTokenState{
		Token:               "renewed-token",
		ConfiguredTokenHash: tokenFingerprint("old-configured-token"),
		Created:             time.Now().Unix(),
		ExpiresIn:           tokenMaxLifetime,
		Scope:               "everything",
	}
	if err := source.store.SetJSON("v2ex", "token", state); err != nil {
		t.Fatalf("seed token state: %v", err)
	}

	source.loadStoredToken()
	if got := source.getToken(); got != "configured-token" {
		t.Fatalf("getToken() = %q, want configured-token", got)
	}
	if source.tokenChecked {
		t.Fatal("stored token from old configuration marked checked")
	}
}

func TestCreateTokenRejectsEmptyToken(t *testing.T) {
	source := newTestV2EXSource(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"success":true,"result":{"token":""}}`)
	}))

	if _, err := source.createToken(context.Background(), "auth-token", "everything", tokenMaxLifetime); err == nil {
		t.Fatal("createToken returned nil error for empty token")
	}
}

func TestFetchHonorsContextCancellation(t *testing.T) {
	requestStarted := make(chan struct{})
	source := newTestV2EXSource(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		<-r.Context().Done()
	}))
	markTokenReady(source)
	if err := source.store.Set("v2ex", "last_id", "0"); err != nil {
		t.Fatalf("seed last_id: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := source.Fetch(ctx)
		result <- err
	}()

	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("V2EX request did not start")
	}
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Fetch error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Fetch did not stop after cancellation")
	}
}
