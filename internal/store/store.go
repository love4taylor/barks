package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"unicode"

	_ "github.com/mattn/go-sqlite3"
)

// Store provides SQLite-backed persistence with per-service tables.
// Each service gets its own key-value table for storing state.
type Store struct {
	db   *sql.DB
	path string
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

	if _, err := db.Exec("PRAGMA busy_timeout=5000;"); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlite pragma: %w", err)
	}

	// Set restrictive permissions on the DB file
	if err := os.Chmod(dbPath, 0600); err != nil {
		db.Close()
		return nil, fmt.Errorf("chmod sqlite database: %w", err)
	}

	s := &Store{db: db, path: dbPath}
	if err := s.ensureRSSSchema(); err != nil {
		db.Close()
		return nil, err
	}

	return s, nil
}

// ensureTable creates the key-value table for the given service if it doesn't exist.
func (s *Store) ensureTable(service string) error {
	ident, err := sanitizeIdent(service)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s ("key" TEXT PRIMARY KEY NOT NULL, "value" TEXT NOT NULL)`,
		ident,
	)
	_, err = s.db.Exec(query)
	return err
}

// Get retrieves a string value for a key in the given service's table.
func (s *Store) Get(service, key string) (string, error) {
	if err := s.ensureTable(service); err != nil {
		return "", err
	}
	ident, _ := sanitizeIdent(service)
	query := fmt.Sprintf(`SELECT "value" FROM %s WHERE "key" = ?`, ident)
	var value string
	err := s.db.QueryRow(query, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

// Set stores a string value for a key in the given service's table.
func (s *Store) Set(service, key, value string) error {
	if err := s.ensureTable(service); err != nil {
		return err
	}
	ident, _ := sanitizeIdent(service)
	query := fmt.Sprintf(
		`INSERT INTO %s ("key", "value") VALUES (?, ?) ON CONFLICT("key") DO UPDATE SET "value" = excluded."value"`,
		ident,
	)
	_, err := s.db.Exec(query, key, value)
	return err
}

// GetJSON unmarshals a JSON value from the store into v.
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
// Returns an error if the name contains no valid identifier characters.
func sanitizeIdent(s string) (string, error) {
	result := make([]byte, 0, len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			result = append(result, byte(r))
		}
	}
	if len(result) == 0 {
		return "", fmt.Errorf("invalid service name %q: no valid identifier characters", s)
	}
	return `"` + string(result) + `"`, nil
}
