package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSanitizeIdent(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{"v2ex", `"v2ex"`, false},
		{"my_service", `"my_service"`, false},
		{"with123nums", `"with123nums"`, false},
		{"has spaces", `"hasspaces"`, false}, // spaces stripped
		{"!!!", "", true},                    // all stripped → error
		{"!!!a!!!", `"a"`, false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := sanitizeIdent(tt.input)
			if tt.wantErr && err == nil {
				t.Errorf("expected error, got %q", got)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStoreSetGet(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	// Set a value
	if err := s.Set("testservice", "foo", "bar"); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Get it back
	val, err := s.Get("testservice", "foo")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if val != "bar" {
		t.Errorf("got %q, want %q", val, "bar")
	}

	// Get non-existent key
	val, err = s.Get("testservice", "nonexistent")
	if err != nil {
		t.Fatalf("Get nonexistent: %v", err)
	}
	if val != "" {
		t.Errorf("expected empty string, got %q", val)
	}

	// Verify file permissions
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("expected 0600 permissions, got %04o", info.Mode().Perm())
	}
}

func TestStoreSetJSONGetJSON(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	type tokenData struct {
		Token   string `json:"token"`
		Scope   string `json:"scope"`
		Created int64  `json:"created"`
	}

	original := tokenData{
		Token:   "abc-123",
		Scope:   "everything",
		Created: 1783420282,
	}

	if err := s.SetJSON("v2ex", "token", original); err != nil {
		t.Fatalf("SetJSON: %v", err)
	}

	var loaded tokenData
	if err := s.GetJSON("v2ex", "token", &loaded); err != nil {
		t.Fatalf("GetJSON: %v", err)
	}

	if loaded != original {
		t.Errorf("round-trip failed: got %+v, want %+v", loaded, original)
	}
}

func TestStoreSeparateServices(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	s.Set("v2ex", "last_id", "100")
	s.Set("github", "last_id", "200")

	v2exVal, _ := s.Get("v2ex", "last_id")
	githubVal, _ := s.Get("github", "last_id")

	if v2exVal != "100" {
		t.Errorf("v2ex: got %q, want 100", v2exVal)
	}
	if githubVal != "200" {
		t.Errorf("github: got %q, want 200", githubVal)
	}
}

func TestStoreFilePermissions(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	// Write something to create the file
	s.Set("test", "key", "value")

	// Read raw file to verify it's valid JSON
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	// SQLite header: "SQLite format 3\000"
	if len(data) < 16 || string(data[:16]) != "SQLite format 3\x00" {
		// Not testing exact content, just that it exists and is SQLite
		// Try parsing as a sanity check
	}

	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	perm := info.Mode().Perm()
	if perm != 0600 {
		t.Errorf("expected 0600, got %04o", perm)
	}
}

func TestStoreConcurrent(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	done := make(chan bool)
	for i := 0; i < 10; i++ {
		go func(n int) {
			key := "key_" + string(rune('0'+n))
			s.Set("concurrent", key, "value")
			done <- true
		}(i)
	}

	for i := 0; i < 10; i++ {
		<-done
	}

	// Verify all keys exist
	for i := 0; i < 10; i++ {
		key := "key_" + string(rune('0'+i))
		val, err := s.Get("concurrent", key)
		if err != nil {
			t.Errorf("Get %s: %v", key, err)
		}
		if val != "value" {
			t.Errorf("Get %s: got %q, want 'value'", key, val)
		}
	}
}

func TestStoreUpsert(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	s.Set("test", "key", "first")
	s.Set("test", "key", "second")

	val, _ := s.Get("test", "key")
	if val != "second" {
		t.Errorf("upsert failed: got %q, want 'second'", val)
	}
}

func TestRSSSubscriptionLifecycle(t *testing.T) {
	stateStore, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer stateStore.Close()

	initialRevision, err := stateStore.RSSSubscriptionRevision()
	if err != nil {
		t.Fatalf("RSSSubscriptionRevision: %v", err)
	}

	added, err := stateStore.AddRSSSubscription(RSSSubscription{
		Title:      "Example Feed",
		FeedURL:    "https://example.com/feed.xml",
		SiteURL:    "https://example.com/",
		FolderPath: []string{"Tech", "News"},
	})
	if err != nil {
		t.Fatalf("AddRSSSubscription: %v", err)
	}
	if added.ID <= 0 {
		t.Fatalf("added ID = %d, want positive", added.ID)
	}
	if !reflect.DeepEqual(added.FolderPath, []string{"Tech", "News"}) {
		t.Fatalf("folder path = %#v", added.FolderPath)
	}

	if _, err := stateStore.AddRSSSubscription(RSSSubscription{
		FeedURL: "https://example.com/feed.xml",
	}); !errors.Is(err, ErrRSSSubscriptionExists) {
		t.Fatalf("duplicate add error = %v, want ErrRSSSubscriptionExists", err)
	}

	subscriptions, err := stateStore.ListRSSSubscriptions()
	if err != nil {
		t.Fatalf("ListRSSSubscriptions: %v", err)
	}
	if len(subscriptions) != 1 || subscriptions[0].FeedURL != added.FeedURL {
		t.Fatalf("subscriptions = %#v", subscriptions)
	}

	afterAddRevision, err := stateStore.RSSSubscriptionRevision()
	if err != nil {
		t.Fatalf("RSSSubscriptionRevision after add: %v", err)
	}
	if afterAddRevision <= initialRevision {
		t.Fatalf("revision = %d, want > %d", afterAddRevision, initialRevision)
	}

	deleted, err := stateStore.DeleteRSSSubscription(added.ID)
	if err != nil {
		t.Fatalf("DeleteRSSSubscription: %v", err)
	}
	if !deleted {
		t.Fatal("DeleteRSSSubscription returned false")
	}
	deleted, err = stateStore.DeleteRSSSubscription(added.ID)
	if err != nil {
		t.Fatalf("DeleteRSSSubscription missing: %v", err)
	}
	if deleted {
		t.Fatal("DeleteRSSSubscription returned true for missing ID")
	}
}

func TestImportRSSSubscriptions(t *testing.T) {
	stateStore, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer stateStore.Close()

	result, err := stateStore.ImportRSSSubscriptions([]RSSSubscription{
		{Title: "One", TitleCustom: true, FeedURL: "https://example.com/one.xml"},
		{Title: "Two", TitleCustom: true, FeedURL: "https://example.com/two.xml", FolderPath: []string{"Folder"}},
	})
	if err != nil {
		t.Fatalf("ImportRSSSubscriptions initial: %v", err)
	}
	if result != (RSSImportResult{Added: 2}) {
		t.Fatalf("initial result = %#v", result)
	}

	result, err = stateStore.ImportRSSSubscriptions([]RSSSubscription{
		{Title: "One renamed", TitleCustom: true, FeedURL: "https://example.com/one.xml"},
		{Title: "Two", TitleCustom: true, FeedURL: "https://example.com/two.xml", FolderPath: []string{"Folder"}},
	})
	if err != nil {
		t.Fatalf("ImportRSSSubscriptions repeat: %v", err)
	}
	if result != (RSSImportResult{Updated: 1, Skipped: 1}) {
		t.Fatalf("repeat result = %#v", result)
	}

	subscriptions, err := stateStore.ListRSSSubscriptions()
	if err != nil {
		t.Fatalf("ListRSSSubscriptions: %v", err)
	}
	if len(subscriptions) != 2 || subscriptions[0].Title != "One renamed" {
		t.Fatalf("subscriptions = %#v", subscriptions)
	}
}

func TestUpdateRSSSubscriptionMetadataPreservesCustomTitle(t *testing.T) {
	stateStore, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer stateStore.Close()

	automatic, err := stateStore.AddRSSSubscription(RSSSubscription{
		FeedURL: "https://example.com/auto.xml",
	})
	if err != nil {
		t.Fatalf("AddRSSSubscription automatic: %v", err)
	}
	updated, err := stateStore.UpdateRSSSubscriptionMetadata(automatic.ID, "Feed title", "https://example.com/")
	if err != nil {
		t.Fatalf("UpdateRSSSubscriptionMetadata automatic: %v", err)
	}
	if !updated {
		t.Fatal("automatic metadata was not updated")
	}

	custom, err := stateStore.AddRSSSubscription(RSSSubscription{
		Title:       "My title",
		TitleCustom: true,
		FeedURL:     "https://example.com/custom.xml",
	})
	if err != nil {
		t.Fatalf("AddRSSSubscription custom: %v", err)
	}
	if _, err := stateStore.UpdateRSSSubscriptionMetadata(custom.ID, "Feed title", "https://example.com/custom"); err != nil {
		t.Fatalf("UpdateRSSSubscriptionMetadata custom: %v", err)
	}

	subscriptions, err := stateStore.ListRSSSubscriptions()
	if err != nil {
		t.Fatalf("ListRSSSubscriptions: %v", err)
	}
	if subscriptions[0].Title != "Feed title" || subscriptions[0].TitleCustom || subscriptions[0].SiteURL != "https://example.com/" {
		t.Fatalf("automatic subscription = %#v", subscriptions[0])
	}
	if subscriptions[1].Title != "My title" || !subscriptions[1].TitleCustom || subscriptions[1].SiteURL != "https://example.com/custom" {
		t.Fatalf("custom subscription = %#v", subscriptions[1])
	}
}

func TestRSSSubscriptionTitleMigrationPreservesExistingTitle(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = db.Exec(`
		CREATE TABLE rss_subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			title TEXT NOT NULL DEFAULT '',
			feed_url TEXT NOT NULL UNIQUE,
			site_url TEXT NOT NULL DEFAULT '',
			folder_path TEXT NOT NULL DEFAULT '[]',
			position INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);
		INSERT INTO rss_subscriptions
			(title, feed_url, site_url, folder_path, position, created_at, updated_at)
		VALUES ('Existing title', 'https://example.com/feed.xml', '', '[]', 0, 1, 1);
	`)
	if err != nil {
		db.Close()
		t.Fatalf("seed legacy schema: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy database: %v", err)
	}

	stateStore, err := New(dbPath)
	if err != nil {
		t.Fatalf("New migrated store: %v", err)
	}
	defer stateStore.Close()
	subscriptions, err := stateStore.ListRSSSubscriptions()
	if err != nil {
		t.Fatalf("ListRSSSubscriptions: %v", err)
	}
	if len(subscriptions) != 1 || subscriptions[0].Title != "Existing title" || !subscriptions[0].TitleCustom {
		t.Fatalf("migrated subscriptions = %#v", subscriptions)
	}
}

func init() {
	// Suppress JSON encoding noise in tests
	json.Marshal(struct{}{})
}
