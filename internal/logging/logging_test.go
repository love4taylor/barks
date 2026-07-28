package logging

import (
	"bytes"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestNewFormatsHumanReadableLog(t *testing.T) {
	var output bytes.Buffer
	logger := New(&output).With(componentKey, "rss")
	logger.Info("feed fetched", "items", 2, "elapsed", 3*time.Second)

	pattern := regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} INFO  \[rss\] feed fetched \| items: 2, elapsed: 3s\n$`)
	if !pattern.MatchString(output.String()) {
		t.Fatalf("log output = %q", output.String())
	}
}

func TestNewKeepsEachRecordOnOneLine(t *testing.T) {
	var output bytes.Buffer
	logger := New(&output).With(componentKey, "rss")
	logger.Error("feed\nfailed",
		"error", errors.New("request\nfailed"),
		slog.Group("http", "status", 502),
	)

	if lines := strings.Count(output.String(), "\n"); lines != 1 {
		t.Fatalf("newline count = %d, log output = %q", lines, output.String())
	}
	if !strings.Contains(output.String(), `[rss] feed\nfailed | error: request\nfailed, http.status: 502`) {
		t.Fatalf("log output = %q", output.String())
	}
}

func TestNewSuppressesDebugLogs(t *testing.T) {
	var output bytes.Buffer
	logger := New(&output)
	logger.Debug("hidden")

	if output.Len() != 0 {
		t.Fatalf("log output = %q, want empty", output.String())
	}
}
