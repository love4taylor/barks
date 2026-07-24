package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var ErrRSSSubscriptionExists = errors.New("rss subscription already exists")

type RSSSubscription struct {
	ID          int64
	Title       string
	TitleCustom bool
	FeedURL     string
	SiteURL     string
	FolderPath  []string
	Position    int64
	CreatedAt   int64
	UpdatedAt   int64
}

type RSSImportResult struct {
	Added   int
	Updated int
	Skipped int
}

func (s *Store) ensureRSSSchema() error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS rss_subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			title TEXT NOT NULL DEFAULT '',
			title_custom INTEGER NOT NULL DEFAULT 0,
			feed_url TEXT NOT NULL UNIQUE,
			site_url TEXT NOT NULL DEFAULT '',
			folder_path TEXT NOT NULL DEFAULT '[]',
			position INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS rss_subscription_meta (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			revision INTEGER NOT NULL
		)`,
		`INSERT OR IGNORE INTO rss_subscription_meta (id, revision) VALUES (1, 0)`,
		`CREATE TRIGGER IF NOT EXISTS rss_subscriptions_revision_insert
		AFTER INSERT ON rss_subscriptions
		BEGIN
			UPDATE rss_subscription_meta SET revision = revision + 1 WHERE id = 1;
		END`,
		`CREATE TRIGGER IF NOT EXISTS rss_subscriptions_revision_update
		AFTER UPDATE ON rss_subscriptions
		BEGIN
			UPDATE rss_subscription_meta SET revision = revision + 1 WHERE id = 1;
		END`,
		`CREATE TRIGGER IF NOT EXISTS rss_subscriptions_revision_delete
		AFTER DELETE ON rss_subscriptions
		BEGIN
			UPDATE rss_subscription_meta SET revision = revision + 1 WHERE id = 1;
		END`,
	}

	for _, statement := range statements {
		if _, err := s.db.Exec(statement); err != nil {
			return fmt.Errorf("initialize RSS subscription schema: %w", err)
		}
	}
	if err := s.ensureRSSSubscriptionTitleCustom(); err != nil {
		return err
	}
	return nil
}

func (s *Store) ensureRSSSubscriptionTitleCustom() error {
	rows, err := s.db.Query(`PRAGMA table_info(rss_subscriptions)`)
	if err != nil {
		return fmt.Errorf("inspect RSS subscription schema: %w", err)
	}
	defer rows.Close()

	found := false
	for rows.Next() {
		var columnID, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&columnID, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return fmt.Errorf("inspect RSS subscription schema: %w", err)
		}
		if name == "title_custom" {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect RSS subscription schema: %w", err)
	}
	if found {
		return nil
	}

	if _, err := s.db.Exec(`ALTER TABLE rss_subscriptions ADD COLUMN title_custom INTEGER NOT NULL DEFAULT 1`); err != nil {
		return fmt.Errorf("migrate RSS subscription title source: %w", err)
	}
	return nil
}

func (s *Store) RSSSubscriptionRevision() (int64, error) {
	var revision int64
	if err := s.db.QueryRow(`SELECT revision FROM rss_subscription_meta WHERE id = 1`).Scan(&revision); err != nil {
		return 0, fmt.Errorf("read RSS subscription revision: %w", err)
	}
	return revision, nil
}

func (s *Store) ListRSSSubscriptions() ([]RSSSubscription, error) {
	rows, err := s.db.Query(`
		SELECT id, title, title_custom, feed_url, site_url, folder_path, position, created_at, updated_at
		FROM rss_subscriptions
		ORDER BY position, id
	`)
	if err != nil {
		return nil, fmt.Errorf("list RSS subscriptions: %w", err)
	}
	defer rows.Close()

	var subscriptions []RSSSubscription
	for rows.Next() {
		subscription, err := scanRSSSubscription(rows)
		if err != nil {
			return nil, err
		}
		subscriptions = append(subscriptions, subscription)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list RSS subscriptions: %w", err)
	}
	return subscriptions, nil
}

func (s *Store) AddRSSSubscription(subscription RSSSubscription) (RSSSubscription, error) {
	if subscription.FeedURL == "" {
		return RSSSubscription{}, fmt.Errorf("feed URL is required")
	}
	folderPath, err := json.Marshal(subscription.FolderPath)
	if err != nil {
		return RSSSubscription{}, fmt.Errorf("encode RSS folder path: %w", err)
	}

	now := time.Now().Unix()
	result, err := s.db.Exec(`
		INSERT OR IGNORE INTO rss_subscriptions
			(title, title_custom, feed_url, site_url, folder_path, position, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, COALESCE((SELECT MAX(position) + 1 FROM rss_subscriptions), 0), ?, ?)
	`, subscription.Title, boolInt(subscription.TitleCustom), subscription.FeedURL, subscription.SiteURL, string(folderPath), now, now)
	if err != nil {
		return RSSSubscription{}, fmt.Errorf("add RSS subscription: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return RSSSubscription{}, fmt.Errorf("add RSS subscription: %w", err)
	}
	if rowsAffected == 0 {
		return RSSSubscription{}, ErrRSSSubscriptionExists
	}
	id, err := result.LastInsertId()
	if err != nil {
		return RSSSubscription{}, fmt.Errorf("add RSS subscription: %w", err)
	}
	return s.getRSSSubscription(id)
}

func (s *Store) DeleteRSSSubscription(id int64) (bool, error) {
	result, err := s.db.Exec(`DELETE FROM rss_subscriptions WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("delete RSS subscription: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete RSS subscription: %w", err)
	}
	return rowsAffected > 0, nil
}

func (s *Store) UpdateRSSSubscriptionMetadata(id int64, title, siteURL string) (bool, error) {
	result, err := s.db.Exec(`
		UPDATE rss_subscriptions
		SET title = CASE
				WHEN title_custom = 0 AND ? <> '' THEN ?
				ELSE title
			END,
			site_url = CASE
				WHEN site_url = '' AND ? <> '' THEN ?
				ELSE site_url
			END,
			updated_at = ?
		WHERE id = ? AND (
			(title_custom = 0 AND ? <> '' AND title <> ?)
			OR (site_url = '' AND ? <> '')
		)
	`, title, title, siteURL, siteURL, time.Now().Unix(), id, title, title, siteURL)
	if err != nil {
		return false, fmt.Errorf("update RSS subscription metadata: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("update RSS subscription metadata: %w", err)
	}
	return rowsAffected > 0, nil
}

func (s *Store) ImportRSSSubscriptions(subscriptions []RSSSubscription) (RSSImportResult, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return RSSImportResult{}, fmt.Errorf("begin RSS import: %w", err)
	}
	defer tx.Rollback()

	var result RSSImportResult
	for _, subscription := range subscriptions {
		if subscription.FeedURL == "" {
			return RSSImportResult{}, fmt.Errorf("import RSS subscription: feed URL is required")
		}
		folderPath, err := json.Marshal(subscription.FolderPath)
		if err != nil {
			return RSSImportResult{}, fmt.Errorf("encode RSS folder path: %w", err)
		}

		var existing RSSSubscription
		var existingTitleCustom int
		var existingFolderPath string
		err = tx.QueryRow(`
			SELECT id, title, title_custom, site_url, folder_path, position
			FROM rss_subscriptions WHERE feed_url = ?
		`, subscription.FeedURL).Scan(
			&existing.ID,
			&existing.Title,
			&existingTitleCustom,
			&existing.SiteURL,
			&existingFolderPath,
			&existing.Position,
		)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			now := time.Now().Unix()
			if _, err := tx.Exec(`
				INSERT INTO rss_subscriptions
					(title, title_custom, feed_url, site_url, folder_path, position, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, COALESCE((SELECT MAX(position) + 1 FROM rss_subscriptions), 0), ?, ?)
			`, subscription.Title, boolInt(subscription.TitleCustom), subscription.FeedURL, subscription.SiteURL, string(folderPath), now, now); err != nil {
				return RSSImportResult{}, fmt.Errorf("import RSS subscription: %w", err)
			}
			result.Added++
		case err != nil:
			return RSSImportResult{}, fmt.Errorf("find imported RSS subscription: %w", err)
		default:
			existing.TitleCustom = existingTitleCustom != 0
			title := existing.Title
			titleCustom := existing.TitleCustom
			if subscription.TitleCustom {
				title = subscription.Title
				titleCustom = true
			}
			siteURL := existing.SiteURL
			if subscription.SiteURL != "" {
				siteURL = subscription.SiteURL
			}
			if existing.Title == title && existing.TitleCustom == titleCustom && existing.SiteURL == siteURL && existingFolderPath == string(folderPath) {
				result.Skipped++
				continue
			}
			if _, err := tx.Exec(`
				UPDATE rss_subscriptions
				SET title = ?, title_custom = ?, site_url = ?, folder_path = ?, updated_at = ?
				WHERE id = ?
			`, title, boolInt(titleCustom), siteURL, string(folderPath), time.Now().Unix(), existing.ID); err != nil {
				return RSSImportResult{}, fmt.Errorf("update imported RSS subscription: %w", err)
			}
			result.Updated++
		}
	}

	if err := tx.Commit(); err != nil {
		return RSSImportResult{}, fmt.Errorf("commit RSS import: %w", err)
	}
	return result, nil
}

func (s *Store) getRSSSubscription(id int64) (RSSSubscription, error) {
	row := s.db.QueryRow(`
		SELECT id, title, title_custom, feed_url, site_url, folder_path, position, created_at, updated_at
		FROM rss_subscriptions WHERE id = ?
	`, id)
	return scanRSSSubscription(row)
}

type rssSubscriptionScanner interface {
	Scan(...interface{}) error
}

func scanRSSSubscription(scanner rssSubscriptionScanner) (RSSSubscription, error) {
	var subscription RSSSubscription
	var titleCustom int
	var folderPath string
	if err := scanner.Scan(
		&subscription.ID,
		&subscription.Title,
		&titleCustom,
		&subscription.FeedURL,
		&subscription.SiteURL,
		&folderPath,
		&subscription.Position,
		&subscription.CreatedAt,
		&subscription.UpdatedAt,
	); err != nil {
		return RSSSubscription{}, fmt.Errorf("scan RSS subscription: %w", err)
	}
	subscription.TitleCustom = titleCustom != 0
	if err := json.Unmarshal([]byte(folderPath), &subscription.FolderPath); err != nil {
		return RSSSubscription{}, fmt.Errorf("decode RSS folder path: %w", err)
	}
	return subscription, nil
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
