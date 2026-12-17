// Package store keeps everything the tool loads in one DuckDB file.
//
// Costs arrive as large CSV files whose columns differ between EA, MCA and FOCUS
// exports. Each period is kept as Parquet under the data directory, exactly as Azure
// sent it, and the costs table is rebuilt from all of them with one common set of
// columns. Inventory and metrics are written as newline-delimited JSON and bulk loaded.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
)

//go:embed schema.sql
var schemaSQL string

//go:embed views.sql
var viewsSQL string

type Store struct {
	db      *sql.DB
	dataDir string
}

// Open opens or creates the database at dbPath, keeping raw downloads under dataDir.
func Open(ctx context.Context, dbPath, dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	if dir := filepath.Dir(dbPath); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("duckdb", dbPath)
	if err != nil {
		return nil, err
	}
	// One connection: DuckDB is in-process, and it keeps temporary tables and
	// transactions on the connection that made them.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dataDir: dataDir}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// migrate creates any tables that do not exist yet, then the views. Existing data is kept.
func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("create tables: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS costs ("+costColumnsDDL()+")"); err != nil {
		return fmt.Errorf("create costs: %w", err)
	}
	return s.createViews(ctx)
}

// createViews creates the views: saved queries, such as rightsizing_candidates, that the
// reports read like tables.
func (s *Store) createViews(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, viewsSQL); err != nil {
		return fmt.Errorf("create views: %w", err)
	}
	return nil
}

// Close closes the database file, so another program can open it.
func (s *Store) Close() error { return s.db.Close() }

// DB is the database, for queries.
func (s *Store) DB() *sql.DB { return s.db }

// DataDir is where raw downloads are kept.
func (s *Store) DataDir() string { return s.dataDir }

// LogLoad records what a command loaded.
func (s *Store) LogLoad(ctx context.Context, command string, started time.Time, detail string) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO load_log VALUES (?, ?, ?, ?)",
		command, started.UTC(), time.Now().UTC(), detail)
	return err
}

// tx runs fn in a transaction.
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// lit quotes a string as a SQL literal, for file paths in table functions, which
// cannot take parameters.
func lit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// ident quotes a column name.
func ident(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
