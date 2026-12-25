package migrator

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Dialect is what differs between databases: MySQL, Postgres or SQLite.
type Dialect struct {
	name string
	// transactional databases can roll back CREATE and ALTER. MySQL commits
	// at each of them.
	transactional bool
	quote         string
	timeType      string
	tableOptions  string
	placeholder   func(n int) string
	schema        string // asks where unqualified names lead at the moment
	exists        string // asks whether a table exists in a schema
	// tryLock takes a lock that belongs to the connection, and so disappears
	// with it. Nil if transactions alone keep two runs apart.
	tryLock func(ctx context.Context, c *sql.Conn, name string) (bool, error)
}

func (d *Dialect) String() string { return d.name }

var (
	MySQL = &Dialect{
		name:         "MySQL",
		quote:        "`",
		timeType:     "DATETIME",
		tableOptions: " ENGINE=InnoDB",
		placeholder:  func(int) string { return "?" },
		schema:       "SELECT COALESCE(DATABASE(), '')",
		exists:       "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?",
		tryLock: func(ctx context.Context, c *sql.Conn, name string) (ok bool, err error) {
			// These names are valid for the whole server and at most 64 long.
			sum := sha256.Sum256([]byte(name))
			err = c.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", "migrator:"+hex.EncodeToString(sum[:16])).Scan(&ok)
			return ok, err
		},
	}

	Postgres = &Dialect{
		name:          "PostgreSQL",
		transactional: true,
		quote:         `"`,
		timeType:      "TIMESTAMP",
		placeholder:   func(n int) string { return fmt.Sprintf("$%d", n) },
		schema:        "SELECT COALESCE(current_schema(), '')",
		exists:        "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = $1 AND table_name = $2",
		tryLock: func(ctx context.Context, c *sql.Conn, name string) (ok bool, err error) {
			sum := sha256.Sum256([]byte("migrator:" + name))
			key := int64(binary.BigEndian.Uint64(sum[:]))
			err = c.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&ok)
			return ok, err
		},
	}

	// SQLite has no locks with a name. The transaction around each migration has
	// to start with BEGIN IMMEDIATE, which the driver does with _txlock=immediate.
	SQLite = &Dialect{
		name:          "SQLite",
		transactional: true,
		quote:         `"`,
		timeType:      "TIMESTAMP",
		placeholder:   func(int) string { return "?" },
		schema:        "SELECT 'main'",
		exists:        "SELECT COUNT(*) FROM sqlite_master WHERE ? = 'main' AND type = 'table' AND name = ?",
	}
)

// record is a row of the tracking table.
type record struct {
	version   string
	name      string
	checksum  string
	dirty     bool // was started, and may have stopped half-way
	appliedAt string
}

// queries are the statements on the tracking table. They name its schema, since
// a migration may change where unqualified names lead: every pg_dump starts by
// emptying the search_path, and MySQL has USE.
type queries struct {
	create, list, state, insert, finish, reopen, remove string
}

func (d *Dialect) queries(schema, table string) queries {
	q := d.quote
	t := q + strings.ReplaceAll(schema, q, q+q) + q + "." + q + table + q
	p := d.placeholder
	return queries{
		create: "CREATE TABLE IF NOT EXISTS " + t + ` (
    version    VARCHAR(20)  NOT NULL PRIMARY KEY,
    name       VARCHAR(200) NOT NULL,
    checksum   VARCHAR(64)  NOT NULL,
    dirty      SMALLINT     NOT NULL DEFAULT 0,
    applied_at ` + d.timeType + ` NOT NULL DEFAULT CURRENT_TIMESTAMP
)` + d.tableOptions,
		// As text, because every driver has its own idea of a date.
		list:   "SELECT version, name, checksum, dirty, CAST(applied_at AS CHAR(19)) FROM " + t,
		state:  "SELECT dirty FROM " + t + " WHERE version = " + p(1),
		insert: "INSERT INTO " + t + " (version, name, checksum, dirty) VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ", " + p(4) + ")",
		finish: "UPDATE " + t + " SET dirty = 0, checksum = " + p(1) + ", applied_at = CURRENT_TIMESTAMP WHERE version = " + p(2),
		reopen: "UPDATE " + t + " SET dirty = 1 WHERE version = " + p(1) + " AND dirty = 0",
		remove: "DELETE FROM " + t + " WHERE version = " + p(1),
	}
}

func (d *Dialect) currentSchema(ctx context.Context, db *sql.DB) (schema string, err error) {
	err = db.QueryRowContext(ctx, d.schema).Scan(&schema)
	if err == nil && schema == "" {
		err = errors.New("no schema selected; check the database name or the search_path")
	}
	return schema, err
}

func (d *Dialect) tableExists(ctx context.Context, db *sql.DB, schema, table string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, d.exists, schema, table).Scan(&n)
	return n > 0, err
}

// lock keeps other migrators away until release is called. Everything else runs
// on other connections.
func (d *Dialect) lock(ctx context.Context, db *sql.DB, name string, timeout time.Duration) (c *sql.Conn, release func(), err error) {
	if d.tryLock == nil {
		return nil, func() {}, nil
	}
	if c, err = db.Conn(ctx); err != nil {
		return nil, nil, err
	}
	release = func() { discard(c) }
	for deadline := time.Now().Add(timeout); ; {
		ok, err := d.tryLock(ctx, c, name)
		if err == nil && !ok && !time.Now().Before(deadline) {
			err = ErrLocked
		}
		if err != nil {
			release()
			return nil, nil, err
		}
		if ok {
			return c, release, nil
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
		}
	}
}
