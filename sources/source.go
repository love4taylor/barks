package sources

import (
	"context"
	"time"
)

// Notification represents a single notification to be pushed via Bark.
type Notification struct {
	Title    string
	Subtitle string
	Body     string
	URL      string
	Icon     string
	Group    string

	deliveryID string
	sortUnix   int64
	feedOrder  int64
	itemOrder  int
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
	// that haven't been processed yet.
	Fetch(context.Context) ([]Notification, error)
}

// DeliveryAcknowledger persists successful notification delivery. Sources that
// implement it must return notifications in acknowledgement order.
type DeliveryAcknowledger interface {
	Acknowledge(Notification) error
}

// IntervalWaiter lets a source wake before its polling interval elapses.
// RSS uses this to react to subscription changes committed by another process.
type IntervalWaiter interface {
	WaitForNextFetch(context.Context, time.Duration) error
}
