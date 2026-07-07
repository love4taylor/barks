package sources

import "time"

// Notification represents a single notification to be pushed via Bark.
type Notification struct {
	Title    string
	Subtitle string
	Body     string
	URL      string
	Icon     string
	Group    string
}

// Source is the interface that all notification sources must implement.
// Each source polls an external API and returns a list of notifications.
type Source interface {
	// Name returns a human-readable name for this source (e.g., "v2ex").
	Name() string

	// Interval returns the current desired polling interval.
	// This may change dynamically based on rate limits.
	Interval() time.Duration

	// Fetch retrieves new notifications. It should only return notifications
	// that haven't been processed yet (the caller also performs deduplication).
	Fetch() ([]Notification, error)
}
