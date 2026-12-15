// SPDX-License-Identifier: MPL-2.0

// Package db opens the single database shared by the message archive (via
// GORM) and whatsmeow's device store (via the underlying *sql.DB).
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Dialect names, as understood by whatsmeow's sqlstore.
const (
	SQLite   = "sqlite3"
	Postgres = "postgres"
)

// DB is an open database connection.
type DB struct {
	Gorm    *gorm.DB
	SQL     *sql.DB
	Dialect string
}

// Open connects to the database named by rawURL, which is either
// sqlite://<path> or a postgres:// / postgresql:// URL.
func Open(rawURL string) (*DB, error) {
	dialect, dsn, err := parse(rawURL)
	if err != nil {
		return nil, err
	}

	var dialector gorm.Dialector
	switch dialect {
	case SQLite:
		dir := filepath.Dir(dsn)
		if dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("create database directory: %w", err)
			}
		}
		// SQLite reports an unwritable directory as "out of memory (14)".
		if err := checkWritable(dir); err != nil {
			return nil, err
		}
		dialector = sqlite.Open(sqliteDSN(dsn))
	case Postgres:
		dialector = postgres.Open(dsn)
	}

	g, err := gorm.Open(dialector, &gorm.Config{
		Logger:      logger.Default.LogMode(logger.Silent),
		QueryFields: true,
	})
	if err != nil {
		return nil, fmt.Errorf("open %s database: %w", dialect, err)
	}
	sqlDB, err := g.DB()
	if err != nil {
		return nil, err
	}
	return &DB{Gorm: g, SQL: sqlDB, Dialect: dialect}, nil
}

// checkWritable fails, naming dir and the user, when dir does not accept new
// files, as SQLite needs for the database and its -wal and -shm files.
func checkWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".write-test-*")
	if err != nil {
		return fmt.Errorf("database directory %s is not writable by uid %d: %w", dir, os.Getuid(), err)
	}
	f.Close()
	return os.Remove(f.Name())
}

// Close closes the underlying connection pool.
func (d *DB) Close() error { return d.SQL.Close() }

func parse(rawURL string) (dialect, dsn string, err error) {
	// Not url.Parse: a SQLite path is a file name, where % and # are ordinary characters.
	scheme, path, ok := strings.Cut(rawURL, "://")
	// Never echo the input here: a keyword/value Postgres DSN carries its password.
	if !ok || strings.ContainsAny(scheme, "= ") {
		return "", "", errors.New("database URL: want sqlite://<path> or a postgres:// URL")
	}
	switch scheme {
	case "sqlite", "sqlite3":
		if path == "" {
			return "", "", fmt.Errorf("database URL %q: want sqlite://<path>", rawURL)
		}
		return SQLite, path, nil
	case "postgres", "postgresql":
		return Postgres, rawURL, nil
	default:
		return "", "", fmt.Errorf("database URL: unsupported scheme %q (want sqlite or postgres)", scheme)
	}
}

// sqliteDSN enables what whatsmeow requires (foreign keys) and what concurrent
// use from the event loop and HTTP handlers needs (WAL, busy timeout, and
// write transactions that take the lock up front).
func sqliteDSN(path string) string {
	// The path goes into a URI, where these three would end it or start an escape.
	return "file:" + strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path) +
		"?_pragma=foreign_keys(1)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(10000)" +
		"&_txlock=immediate"
}
