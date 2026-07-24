package opml

import (
	"bytes"
	"strings"
	"testing"

	"barks/internal/store"
)

func TestParseFlatNestedAndDuplicateSubscriptions(t *testing.T) {
	input := `<?xml version="1.0"?>
<opml version="2.0">
  <head><ownerName>private owner</ownerName></head>
  <body>
    <outline text="Flat" type="rss" xmlUrl="https://example.com/flat.xml"/>
    <outline title="Folder">
      <outline title="Nested" type="rss" xmlUrl="https://example.com/nested.atom" htmlUrl="https://example.com/"/>
      <outline title="Duplicate" type="rss" xmlUrl="https://example.com/flat.xml"/>
    </outline>
  </body>
</opml>`

	subscriptions, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(subscriptions) != 2 {
		t.Fatalf("len(subscriptions) = %d, want 2", len(subscriptions))
	}
	if subscriptions[0].Title != "Flat" || len(subscriptions[0].FolderPath) != 0 {
		t.Fatalf("flat subscription = %#v", subscriptions[0])
	}
	if !subscriptions[0].TitleCustom || !subscriptions[1].TitleCustom {
		t.Fatalf("OPML titles were not marked custom: %#v", subscriptions)
	}
	if subscriptions[1].Title != "Nested" || strings.Join(subscriptions[1].FolderPath, "/") != "Folder" {
		t.Fatalf("nested subscription = %#v", subscriptions[1])
	}
}

func TestParseMissingTitleUsesAutomaticMode(t *testing.T) {
	input := `<opml version="2.0"><body><outline type="rss" xmlUrl="https://example.com/feed.xml"/></body></opml>`
	subscriptions, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(subscriptions) != 1 || subscriptions[0].Title != "" || subscriptions[0].TitleCustom {
		t.Fatalf("subscription = %#v", subscriptions)
	}
}

func TestParseRejectsUnsupportedURL(t *testing.T) {
	input := `<opml version="2.0"><body><outline text="Bad" xmlUrl="file:///tmp/feed.xml"/></body></opml>`
	if _, err := Parse(strings.NewReader(input)); err == nil {
		t.Fatal("Parse returned nil error")
	}
}

func TestWriteParseRoundTrip(t *testing.T) {
	want := []store.RSSSubscription{
		{Title: "Flat", FeedURL: "https://example.com/flat.xml"},
		{Title: "Nested", FeedURL: "https://example.com/nested.atom", SiteURL: "https://example.com/", FolderPath: []string{"Tech", "News"}},
	}

	var output bytes.Buffer
	if err := Write(&output, want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := Parse(bytes.NewReader(output.Bytes()))
	if err != nil {
		t.Fatalf("Parse exported OPML: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(want))
	}
	for index := range want {
		if got[index].Title != want[index].Title || got[index].FeedURL != want[index].FeedURL || got[index].SiteURL != want[index].SiteURL || strings.Join(got[index].FolderPath, "/") != strings.Join(want[index].FolderPath, "/") {
			t.Fatalf("subscription %d = %#v, want %#v", index, got[index], want[index])
		}
	}
}
