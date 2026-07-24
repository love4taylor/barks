package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"barks/internal/store"
	"barks/sources"
)

func newCLIStore(t *testing.T) *store.Store {
	t.Helper()
	stateStore, err := store.New(filepath.Join(t.TempDir(), "barks.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { stateStore.Close() })
	return stateStore
}

func TestRSSCLIAddListDelete(t *testing.T) {
	stateStore := newCLIStore(t)
	var output bytes.Buffer

	if err := executeRSSCommand(stateStore, []string{
		"add",
		"--title", "Example",
		"--folder", "Tech/News",
		"https://example.com/feed.xml",
	}, &output); err != nil {
		t.Fatalf("rss add: %v", err)
	}
	if !strings.Contains(output.String(), "Added RSS subscription 1") {
		t.Fatalf("add output = %q", output.String())
	}
	output.Reset()
	if err := executeRSSCommand(stateStore, []string{
		"add",
		"https://example.com/automatic.xml",
	}, &output); err != nil {
		t.Fatalf("rss add automatic: %v", err)
	}
	if !strings.Contains(output.String(), "Added RSS subscription 2: (auto)") {
		t.Fatalf("automatic add output = %q", output.String())
	}

	output.Reset()
	if err := executeRSSCommand(stateStore, []string{"list"}, &output); err != nil {
		t.Fatalf("rss list: %v", err)
	}
	if !strings.Contains(output.String(), "Tech/News/Example") || !strings.Contains(output.String(), "https://example.com/feed.xml") {
		t.Fatalf("list output = %q", output.String())
	}
	if !strings.Contains(output.String(), "(auto)") || !strings.Contains(output.String(), "https://example.com/automatic.xml") {
		t.Fatalf("automatic list output = %q", output.String())
	}

	output.Reset()
	if err := executeRSSCommand(stateStore, []string{"del", "1"}, &output); err != nil {
		t.Fatalf("rss del: %v", err)
	}
	if !strings.Contains(output.String(), "Deleted RSS subscription 1") {
		t.Fatalf("delete output = %q", output.String())
	}
}

func TestRSSCLIImportExport(t *testing.T) {
	stateStore := newCLIStore(t)
	directory := t.TempDir()
	inputPath := filepath.Join(directory, "input.opml")
	input := `<?xml version="1.0"?>
<opml version="2.0"><body>
  <outline title="Folder">
    <outline text="One" title="One" type="rss" xmlUrl="https://example.com/one.xml"/>
    <outline text="Two" title="Two" type="rss" xmlUrl="https://example.com/two.atom"/>
  </outline>
</body></opml>`
	if err := os.WriteFile(inputPath, []byte(input), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var output bytes.Buffer
	if err := executeRSSCommand(stateStore, []string{"import", inputPath}, &output); err != nil {
		t.Fatalf("rss import: %v", err)
	}
	if !strings.Contains(output.String(), "2 added") {
		t.Fatalf("import output = %q", output.String())
	}

	exportPath := filepath.Join(directory, "export.opml")
	output.Reset()
	if err := executeRSSCommand(stateStore, []string{"export", exportPath}, &output); err != nil {
		t.Fatalf("rss export: %v", err)
	}
	exported, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(exported), `title="Folder"`) || !strings.Contains(string(exported), `xmlUrl="https://example.com/one.xml"`) {
		t.Fatalf("exported OPML = %s", exported)
	}
	info, err := os.Stat(exportPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("export permissions = %04o, want 0600", info.Mode().Perm())
	}
}

func TestParseRootArgs(t *testing.T) {
	configPath, args, err := parseRootArgs([]string{"-config", "/tmp/custom.yaml", "rss", "list"})
	if err != nil {
		t.Fatalf("parseRootArgs: %v", err)
	}
	if configPath != "/tmp/custom.yaml" || strings.Join(args, " ") != "rss list" {
		t.Fatalf("parseRootArgs = %q, %#v", configPath, args)
	}
}

type immediateWaitSource struct {
	waited bool
}

func (source *immediateWaitSource) Name() string { return "wait" }

func (source *immediateWaitSource) Interval() time.Duration { return time.Hour }

func (source *immediateWaitSource) Fetch(context.Context) ([]sources.Notification, error) {
	return nil, nil
}

func (source *immediateWaitSource) WaitForNextFetch(context.Context, time.Duration) error {
	source.waited = true
	return nil
}

func TestWaitForSourceUsesIntervalWaiter(t *testing.T) {
	source := &immediateWaitSource{}
	if err := waitForSource(context.Background(), source); err != nil {
		t.Fatalf("waitForSource: %v", err)
	}
	if !source.waited {
		t.Fatal("WaitForNextFetch was not called")
	}
}
