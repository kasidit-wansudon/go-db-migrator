package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/kasidit-wansudon/go-db-migrator/migrator"
)

// Only at the start; a password may contain anything.
var scheme = regexp.MustCompile(`^[A-Za-z0-9+.-]+://`)

// dialectOf tells the database from the form of the DSN.
func dialectOf(dsn string) (*migrator.Dialect, error) {
	switch {
	case dsn == "":
		return nil, errors.New("no database: use --dsn, dsn in .migrator.yaml, or DATABASE_URL")
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		return migrator.Postgres, nil
	case strings.HasPrefix(dsn, "sqlite:"):
		return migrator.SQLite, nil
	case scheme.MatchString(dsn) && !strings.HasPrefix(dsn, "mysql://"):
		return nil, errors.New("unknown kind of database: want postgres://..., sqlite:file.db, or user:password@tcp(host:3306)/dbname for MySQL")
	}
	return migrator.MySQL, nil
}

// open does not repeat the DSN in errors, since it contains a password.
func open(dsn string, d *migrator.Dialect, lockTimeout time.Duration) (*sql.DB, error) {
	switch d {
	case migrator.Postgres:
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			return nil, errors.New("cannot parse the PostgreSQL URL")
		}
		return stdlib.OpenDB(*cfg), nil
	case migrator.SQLite:
		file := sqliteFile(dsn)
		if file == "" || strings.Contains(file, ":memory:") {
			return nil, errors.New("sqlite: needs a file")
		}
		return sql.Open("sqlite", "file:"+(&url.URL{Path: file}).EscapedPath()+
			fmt.Sprintf("?_txlock=immediate&_pragma=busy_timeout(%d)", lockTimeout.Milliseconds()))
	}
	cfg, err := mysql.ParseDSN(strings.TrimPrefix(dsn, "mysql://"))
	if err != nil || cfg.DBName == "" {
		return nil, errors.New("cannot parse the MySQL DSN: want user:password@tcp(host:3306)/dbname")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

func sqliteFile(dsn string) string {
	return strings.TrimPrefix(strings.TrimPrefix(dsn, "sqlite:"), "//")
}

// mustExist prevents SQLite from creating an empty file for a question like
// "migrator status", which is nearly always a wrong path.
func mustExist(dsn string) error {
	if _, err := os.Stat(sqliteFile(dsn)); err != nil {
		return fmt.Errorf("sqlite: %w", err)
	}
	return nil
}
