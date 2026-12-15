// SPDX-License-Identifier: MPL-2.0

package db

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		url, dialect, dsn string
		wantErr           bool
	}{
		{url: "sqlite://data/whatsapp.db", dialect: SQLite, dsn: "data/whatsapp.db"},
		{url: "sqlite:///var/lib/wa.db", dialect: SQLite, dsn: "/var/lib/wa.db"},
		{url: "postgres://u:p@localhost/wa", dialect: Postgres, dsn: "postgres://u:p@localhost/wa"},
		{url: "postgresql://localhost/wa?sslmode=disable", dialect: Postgres, dsn: "postgresql://localhost/wa?sslmode=disable"},
		{url: "sqlite://50%off/wa.db", dialect: SQLite, dsn: "50%off/wa.db"},
		{url: "sqlite://", wantErr: true},
		{url: "mysql://localhost/wa", wantErr: true},
		{url: "data/whatsapp.db", wantErr: true},
		{url: "sqlite:/var/lib/wa.db", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			dialect, dsn, err := parse(tt.url)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parse(%q): want error, got %q %q", tt.url, dialect, dsn)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse(%q): %v", tt.url, err)
			}
			if dialect != tt.dialect || dsn != tt.dsn {
				t.Errorf("parse(%q) = %q, %q; want %q, %q", tt.url, dialect, dsn, tt.dialect, tt.dsn)
			}
		})
	}
}

func TestOpenSQLiteSettings(t *testing.T) {
	d, err := Open("sqlite://" + filepath.Join(t.TempDir(), "nested", "wa.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var fk int
	if err := d.SQL.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1 (whatsmeow requires it)", fk)
	}
	var mode string
	if err := d.SQL.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	var busy int
	if err := d.SQL.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil {
		t.Fatal(err)
	}
	if busy != 10000 {
		t.Errorf("busy_timeout = %d, want 10000", busy)
	}

	// A transaction takes the write lock when it begins, so a second writer
	// is refused at once instead of failing later in the middle of its work.
	ctx := context.Background()
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	other, err := d.SQL.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(ctx, "BEGIN IMMEDIATE"); err == nil {
		other.ExecContext(ctx, "ROLLBACK")
		t.Error("a second writer began while a transaction was open; want the first BEGIN to hold the write lock")
	}
}

// A directory or file name may hold characters that mean something in a URI.
func TestOpenSQLitePathNames(t *testing.T) {
	for _, name := range []string{"plain", "my dir", "a#b", "a?b", "a%20b", "50%off"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name, "wa.db")
			d, err := Open("sqlite://" + path)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if _, err := d.SQL.Exec("CREATE TABLE t(x)"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Errorf("no database at the path asked for: %v", err)
			}
			var fk, busy int
			var mode string
			if err := d.SQL.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
				t.Fatal(err)
			}
			if err := d.SQL.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
				t.Fatal(err)
			}
			if err := d.SQL.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil {
				t.Fatal(err)
			}
			if fk != 1 || mode != "wal" || busy != 10000 {
				t.Errorf("foreign_keys=%d journal_mode=%s busy_timeout=%d, want 1 wal 10000", fk, mode, busy)
			}
		})
	}
}

func TestOpenErrors(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, url, want string
	}{
		{"no scheme", "data/whatsapp.db", "want sqlite://<path>"},
		{"sqlite without slashes", "sqlite:/var/lib/wa.db", "want sqlite://<path>"},
		{"keyword postgres DSN", "host=db user=wa password=s3cret", "want sqlite://<path>"},
		{"keyword postgres DSN with a URL value", "host=db password=s3cret sslrootcert=file:///ca.pem", "want sqlite://<path>"},
		{"unknown scheme", "mysql://u:s3cret@localhost/wa", `unsupported scheme "mysql"`},
		{"sqlite directory cannot be created", "sqlite://" + filepath.Join(notADir, "wa.db"), "create database directory"},
		// Port 1 on loopback refuses at once, so this fails fast without a server.
		{"postgres unreachable", "postgres://u:p@127.0.0.1:1/wa?sslmode=disable&connect_timeout=5", "open postgres database"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := Open(tt.url)
			if err == nil {
				d.Close()
				t.Fatalf("Open(%q): want error", tt.url)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Open(%q) = %v; want error containing %q", tt.url, err, tt.want)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("Open(%q) = %v; the error repeats the password", tt.url, err)
			}
		})
	}
}

func TestOpenUnwritableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to any directory")
	}
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	d, err := Open("sqlite://" + filepath.Join(dir, "wa.db"))
	if err == nil {
		d.Close()
		t.Fatal("Open in a read-only directory: want error")
	}
	if !strings.Contains(err.Error(), "not writable") || !strings.Contains(err.Error(), dir) {
		t.Errorf("error %q does not say that %s is not writable", err, dir)
	}
}
