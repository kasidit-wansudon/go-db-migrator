// Package migrator changes a database schema step by step, from pairs of SQL
// files, and remembers in the database what it has done.
package migrator

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrLocked means that another migrator was at work all the time.
	ErrLocked = errors.New("another migrator holds the lock")
	// ErrNeedsAttention is wrapped by all errors about a history that a person has
	// to look at before anything else can be done.
	ErrNeedsAttention = errors.New("needs attention")
)

// State is the result of comparing a file with the database.
type State string

const (
	Applied State = "applied"
	Pending State = "pending"
	Late    State = "late"    // pending, but a later one is already applied
	Dirty   State = "dirty"   // started, and not known to be finished
	Changed State = "changed" // the up file is different from what was applied
	Missing State = "missing" // applied, but there is no file
)

type Status struct {
	Version   string `json:"version"`
	Name      string `json:"name"`
	State     State  `json:"state"`
	AppliedAt string `json:"applied_at,omitempty"` // in the time zone of the database

	migration *Migration
	number    uint64
}

func (s Status) String() string { return s.Version + "_" + s.Name }

// Migrator applies migrations to one database. It is not meant for concurrent
// use; several Migrators on one database are.
type Migrator struct {
	// LockTimeout is how long to wait for another migrator. Default 30s.
	LockTimeout time.Duration
	// AllowLate also applies migrations that are older than the newest applied
	// one, as they appear when branches are merged.
	AllowLate bool
	// Progress, if set, is called after each migration that was applied or undone.
	Progress func(file string, took time.Duration)

	db         *sql.DB
	dialect    *Dialect
	migrations []Migration
	table      string
	schema     string // where table is; found at the first use
	sql        queries
}

var tableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

// New returns a Migrator that keeps its history in table. db needs room for two
// connections; each is closed after use, so that a SET in one migration does
// not affect the next one or the program.
func New(db *sql.DB, d *Dialect, migrations []Migration, table string) (*Migrator, error) {
	if !tableName.MatchString(table) {
		return nil, fmt.Errorf("table name %q: want letters, digits and _", table)
	}
	return &Migrator{
		LockTimeout: 30 * time.Second,
		db:          db, dialect: d, migrations: migrations, table: table,
	}, nil
}

func (m *Migrator) findSchema(ctx context.Context) (err error) {
	if m.schema == "" {
		if m.schema, err = m.dialect.currentSchema(ctx, m.db); err == nil {
			m.sql = m.dialect.queries(m.schema, m.table)
		}
	}
	return err
}

// Status compares files and database. It changes nothing.
func (m *Migrator) Status(ctx context.Context) ([]Status, error) {
	if err := m.findSchema(ctx); err != nil {
		return nil, err
	}
	records := make(map[uint64]record)
	exists, err := m.dialect.tableExists(ctx, m.db, m.schema, m.table)
	if err != nil {
		return nil, err
	}
	var newest uint64
	if exists {
		rows, err := m.db.QueryContext(ctx, m.sql.list)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var r record
			if err := rows.Scan(&r.version, &r.name, &r.checksum, &r.dirty, &r.appliedAt); err != nil {
				return nil, err
			}
			n, err := strconv.ParseUint(r.version, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("table %s has version %q, which is not a number", m.table, r.version)
			}
			records[n] = r
			newest = max(newest, n)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	var list []Status
	for i := range m.migrations {
		f := &m.migrations[i]
		s := Status{Version: f.Version, Name: f.Name, State: Pending, migration: f, number: f.number}
		if r, ok := records[f.number]; ok {
			delete(records, f.number)
			s.Version, s.AppliedAt, s.State = r.version, r.appliedAt, Applied
			if r.dirty {
				s.State = Dirty
			} else if r.checksum != f.Up.Checksum {
				s.State = Changed
			}
		} else if f.number < newest {
			s.State = Late
		}
		list = append(list, s)
	}
	for n, r := range records {
		s := Status{Version: r.version, Name: r.name, State: Missing, AppliedAt: r.appliedAt, number: n}
		if r.dirty {
			s.State = Dirty
		}
		list = append(list, s)
	}
	slices.SortFunc(list, func(a, b Status) int { return cmp.Compare(a.number, b.number) })
	return list, nil
}

// Check returns an error if applied migrations are unfinished, changed or missing.
func Check(list []Status) error {
	var errs []error
	for _, s := range list {
		var what string
		switch s.State {
		case Dirty:
			what = "was started and not finished"
		case Changed:
			what = "was changed after it had been applied"
		case Missing:
			what = "has been applied, but its file is missing"
		default:
			continue
		}
		errs = append(errs, fmt.Errorf("%s %s", s, what))
	}
	if errs == nil {
		return nil
	}
	return fmt.Errorf("history %w:\n%w", ErrNeedsAttention, errors.Join(errs...))
}

// PlanUp returns the files that Up would run.
func (m *Migrator) PlanUp(ctx context.Context) ([]*Script, error) {
	plan, err := m.pending(ctx)
	scripts := make([]*Script, len(plan))
	for i, s := range plan {
		scripts[i] = s.migration.Up
	}
	return scripts, err
}

func (m *Migrator) pending(ctx context.Context) ([]Status, error) {
	list, err := m.Status(ctx)
	if err != nil {
		return nil, err
	}
	if err := Check(list); err != nil {
		return nil, err
	}
	var plan []Status
	for _, s := range list {
		switch s.State {
		case Late:
			if !m.AllowLate {
				return nil, fmt.Errorf("%w: %s is older than what is already applied", ErrNeedsAttention, s)
			}
			fallthrough
		case Pending:
			plan = append(plan, s)
		}
	}
	return plan, nil
}

// PlanDown returns the files that Down would run for the last steps migrations.
func (m *Migrator) PlanDown(ctx context.Context, steps int) ([]*Script, error) {
	plan, err := m.applied(ctx, steps)
	scripts := make([]*Script, len(plan))
	for i, s := range plan {
		scripts[i] = s.migration.Down
	}
	return scripts, err
}

func (m *Migrator) applied(ctx context.Context, steps int) ([]Status, error) {
	if steps < 1 {
		return nil, fmt.Errorf("cannot undo %d migrations", steps)
	}
	list, err := m.Status(ctx)
	if err != nil {
		return nil, err
	}
	var plan, blocking []Status
	for _, s := range slices.Backward(list) {
		planned := s.State != Pending && s.State != Late && len(plan) < steps
		if planned {
			plan = append(plan, s)
		}
		// A changed up file is no obstacle: undoing it and applying it again is
		// how one works on a migration.
		if s.State == Dirty || s.State == Missing && planned {
			blocking = append(blocking, s)
		}
	}
	if err := Check(blocking); err != nil {
		return nil, err
	}
	for _, s := range plan {
		if s.migration.Down == nil {
			return nil, fmt.Errorf("%s has no down file; nothing was undone", s)
		}
	}
	return plan, nil
}

// Up applies all pending migrations and returns how many. It stops at the
// first that fails.
func (m *Migrator) Up(ctx context.Context) (int, error) {
	return m.run(ctx, m.pending, func(ctx context.Context, s Status) error {
		return m.apply(ctx, s, s.migration.Up, true)
	})
}

// Down undoes the last steps migrations, newest first.
func (m *Migrator) Down(ctx context.Context, steps int) (int, error) {
	return m.run(ctx, func(ctx context.Context) ([]Status, error) { return m.applied(ctx, steps) },
		func(ctx context.Context, s Status) error { return m.apply(ctx, s, s.migration.Down, false) })
}

func (m *Migrator) lock(ctx context.Context) (*sql.Conn, func(), error) {
	if m.dialect.tryLock != nil && m.db.Stats().MaxOpenConnections == 1 {
		return nil, nil, errors.New("the lock and the work need two connections, but the pool allows one (SetMaxOpenConns)")
	}
	if err := m.findSchema(ctx); err != nil {
		return nil, nil, err
	}
	return m.dialect.lock(ctx, m.db, m.schema+"."+m.table, m.LockTimeout)
}

func (m *Migrator) run(ctx context.Context, plan func(context.Context) ([]Status, error), each func(context.Context, Status) error) (int, error) {
	held, release, err := m.lock(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	if _, err := m.db.ExecContext(ctx, m.sql.create); err != nil {
		return 0, fmt.Errorf("create table %s: %w", m.table, err)
	}
	todo, err := plan(ctx) // only now, the one who had the lock may have done it all
	if err != nil {
		return 0, err
	}
	done := 0
	for _, s := range todo {
		if held != nil {
			if err := held.PingContext(ctx); err != nil {
				return done, fmt.Errorf("lost the connection that holds the lock: %w", err)
			}
		}
		switch err := each(ctx, s); {
		case errors.Is(err, errOvertaken):
			continue
		case err != nil:
			return done, err
		}
		done++
	}
	return done, nil
}

// errOvertaken can only happen without a lock, on SQLite.
var errOvertaken = errors.New("another migrator was faster")

// executor is a connection or a transaction.
type executor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (m *Migrator) apply(ctx context.Context, s Status, script *Script, up bool) error {
	start := time.Now()
	c, err := m.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer discard(c)
	if script.InTransaction {
		err = m.applyInTransaction(ctx, c, s, script, up)
	} else {
		err = m.applyMarked(ctx, c, s, script, up)
	}
	if err == nil && m.Progress != nil {
		m.Progress(script.File, time.Since(start))
	}
	return err
}

// applyInTransaction commits the statements and the row about them together.
func (m *Migrator) applyInTransaction(ctx context.Context, c *sql.Conn, s Status, script *Script, up bool) error {
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // no effect after Commit
	if err := m.expect(ctx, tx, s, !up); err != nil {
		return err
	}
	if n, err := execute(ctx, tx, script); err != nil {
		return fmt.Errorf("%w\nstatement %d of %d; everything in this file was rolled back", err, n+1, len(script.statements))
	}
	if up {
		_, err = tx.ExecContext(ctx, m.sql.insert, s.Version, s.Name, script.Checksum, 0)
	} else {
		_, err = tx.ExecContext(ctx, m.sql.remove, s.Version)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil { // deferred constraints are checked here
		return fmt.Errorf("%s: commit: %w\neverything in this file was rolled back", script.File, err)
	}
	return nil
}

// applyMarked is for statements that cannot be rolled back. It leaves a mark
// before the first one, so that after a failure or a crash nobody goes on as
// if nothing had happened.
func (m *Migrator) applyMarked(ctx context.Context, c *sql.Conn, s Status, script *Script, up bool) error {
	if err := m.expect(ctx, c, s, !up); err != nil {
		return err
	}
	var err error
	if up {
		_, err = c.ExecContext(ctx, m.sql.insert, s.Version, s.Name, script.Checksum, 1)
	} else {
		_, err = c.ExecContext(ctx, m.sql.reopen, s.Version)
	}
	if err != nil {
		return fmt.Errorf("mark %s: %w", s, err)
	}
	if n, err := execute(ctx, c, script); err != nil {
		return fmt.Errorf("%w\nstatement %d of %d; the ones before it took effect and cannot be rolled back. "+
			"Repair the database by hand, then tell the result: migrator resolve %s --applied or --reverted",
			err, n+1, len(script.statements), s.Version)
	}
	// The work is done. An interrupt at this point must not make it look unfinished.
	ctx = context.WithoutCancel(ctx)
	if up {
		_, err = c.ExecContext(ctx, m.sql.finish, script.Checksum, s.Version)
	} else {
		_, err = c.ExecContext(ctx, m.sql.remove, s.Version)
	}
	if err != nil {
		return err
	}
	// The file may have left a transaction open, or autocommit switched off. Then
	// its work and our entry would vanish with the connection.
	if _, err = c.ExecContext(ctx, "COMMIT"); err != nil && !strings.Contains(err.Error(), "no transaction is active") {
		return fmt.Errorf("%s: commit: %w", script.File, err)
	}
	return nil
}

// expect looks again, on the connection that is about to do the work.
func (m *Migrator) expect(ctx context.Context, e executor, s Status, applied bool) error {
	var dirty bool
	err := e.QueryRowContext(ctx, m.sql.state, s.Version).Scan(&dirty)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if applied {
			return errOvertaken
		}
		return nil
	case err != nil:
		return err
	case dirty:
		return fmt.Errorf("%w: %s is being changed by another migrator, or was left unfinished", ErrNeedsAttention, s)
	case !applied:
		return errOvertaken
	}
	return nil
}

// execute returns how many statements succeeded.
func execute(ctx context.Context, e executor, script *Script) (int, error) {
	for i, s := range script.statements {
		if _, err := e.ExecContext(ctx, s.sql); err != nil {
			return i, fmt.Errorf("%s:%d: %w", script.File, s.line, err)
		}
	}
	return len(script.statements), nil
}

// Resolve ends a dirty state after somebody has repaired the database, and
// accepts a file that was changed on purpose. With applied, the migration
// counts as applied in its present form, otherwise as never applied.
func (m *Migrator) Resolve(ctx context.Context, version string, applied bool) error {
	number, err := strconv.ParseUint(version, 10, 64)
	if err != nil {
		return fmt.Errorf("version %q is not a number", version)
	}
	_, release, err := m.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	list, err := m.Status(ctx)
	if err != nil {
		return err
	}
	for _, s := range list {
		if s.number != number {
			continue
		}
		switch {
		case s.State != Dirty && s.State != Changed && s.State != Missing:
			return fmt.Errorf("%s is %s, there is nothing to resolve", s, s.State)
		case !applied:
			_, err = m.db.ExecContext(ctx, m.sql.remove, s.Version)
		case s.migration == nil:
			return fmt.Errorf("%s has no file, it can only be resolved as reverted", s)
		default:
			_, err = m.db.ExecContext(ctx, m.sql.finish, s.migration.Up.Checksum, s.Version)
		}
		return err
	}
	return fmt.Errorf("there is no migration %s", version)
}

// discard closes a connection instead of returning it to the pool. That drops
// its locks and settings.
func discard(c *sql.Conn) {
	c.Raw(func(any) error { return driver.ErrBadConn })
	c.Close()
}
