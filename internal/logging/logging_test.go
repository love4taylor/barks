package logging

import (
	"bytes"
	"regexp"
	"testing"
)

func TestNewFormatsStructuredLog(t *testing.T) {
	var output bytes.Buffer
	logger := New(&output)
	logger.Info("feed fetched", "source", "rss", "items", 2)

	pattern := regexp.MustCompile(`^time=\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:Z|[+-]\d{2}:\d{2}) level=INFO msg="feed fetched" source=rss items=2\n$`)
	if !pattern.MatchString(output.String()) {
		t.Fatalf("log output = %q", output.String())
	}
}
