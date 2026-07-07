package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	_ "github.com/mattn/go-sqlite3"
)

// Store provides SQLite-backed persistence with per-service tables.
// Each service gets its own key-value table for storing state.
type Store struct {
	db *sql.DB
}

// New opens (or creates) the SQLite database at the given path.
func New(dbPath string) (*Store, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	if _, err := db.Exec("PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA busy_timeout=5000;"); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlite pragma: %w", err)
	}

	return &Store{db: db}, nil
}

// ensureTable creates the key-value table for the given service if it doesn't exist.
func (s *Store) ensureTable(service string) error {
	query := fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s ("key" TEXT PRIMARY KEY NOT NULL, "value" TEXT NOT NULL)`,
		sanitizeIdent(service),
	)
	_, err := s.db.Exec(query)
	return err
}

// Get retrieves a string value for a key in the given service's table.
// Returns empty string if the key doesn't exist.
func (s *Store) Get(service, key string) (string, error) {
	if err := s.ensureTable(service); err != nil {
		return "", err
	}
	query := fmt.Sprintf(`SELECT "value" FROM %s WHERE "key" = ?`, sanitizeIdent(service))
	var value string
	err := s.db.QueryRow(query, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

// Set stores a string value for a key in the given service's table.
// Uses UPSERT to insert or update.
func (s *Store) Set(service, key, value string) error {
	if err := s.ensureTable(service); err != nil {
		return err
	}
	query := fmt.Sprintf(
		`INSERT INTO %s ("key", "value") VALUES (?, ?) ON CONFLICT("key") DO UPDATE SET "value" = excluded."value"`,
		sanitizeIdent(service),
	)
	_, err := s.db.Exec(query, key, value)
	return err
}

// GetJSON unmarshals a JSON value from the store into v.
// v remains unchanged if the key doesn't exist.
func (s *Store) GetJSON(service, key string, v interface{}) error {
	raw, err := s.Get(service, key)
	if err != nil {
		return err
	}
	if raw == "" {
		return nil
	}
	return json.Unmarshal([]byte(raw), v)
}

// SetJSON marshals v to JSON and stores it.
func (s *Store) SetJSON(service, key string, v interface{}) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.Set(service, key, string(data))
}

// Close closes the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// sanitizeIdent returns a safe double-quoted SQL identifier.
func sanitizeIdent(s string) string {
	result := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			result = append(result, c)
		}
	}
	return `"` + string(result) + `"`
}
