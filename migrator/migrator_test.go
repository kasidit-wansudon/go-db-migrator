package migrator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// target is an empty database.
type target struct {
	*testing.T
	dialect *Dialect
	open    func() *sql.DB // each is like another process
	db      *sql.DB
}

// eachDatabase runs f with SQLite, and with MySQL and PostgreSQL if
// MIGRATOR_TEST_MYSQL_DSN and MIGRATOR_TEST_POSTGRES_DSN name databases.
// Everything in those databases is dropped.
func eachDatabase(t *testing.T, f func(t target)) {
	run := func(d *Dialect, driver, dsn string, clean func(*sql.DB) error) {
		t.Run(d.String(), func(t *testing.T) {
			open := func() *sql.DB {
				db, err := sql.Open(driver, dsn)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				return db
			}
			db := open()
			if err := clean(db); err != nil {
				t.Fatal(err)
			}
			f(target{t, d, open, db})
		})
	}
	file := filepath.Join(t.TempDir(), "test.db")
	run(SQLite, "sqlite", "file:"+file+"?_txlock=immediate&_pragma=busy_timeout(30000)", func(*sql.DB) error { return nil })
	if dsn := os.Getenv("MIGRATOR_TEST_POSTGRES_DSN"); dsn != "" {
		run(Postgres, "pgx", dsn, func(db *sql.DB) error {
			_, err := db.Exec("DROP SCHEMA public CASCADE; CREATE SCHEMA public")
			return err
		})
	}
	if dsn := os.Getenv("MIGRATOR_TEST_MYSQL_DSN"); dsn != "" {
		run(MySQL, "mysql", dsn, func(db *sql.DB) error {
			for {
				var name string
				err := db.QueryRow("SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() LIMIT 1").Scan(&name)
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				if err == nil {
					_, err = db.Exec("DROP TABLE `" + name + "`")
				}
				if err != nil {
					return err
				}
			}
		})
	}
}

func (t target) migrator(f fstest.MapFS) *Migrator {
	t.Helper()
	list, err := Load(f, t.dialect)
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(t.open(), t.dialect, list, "schema_migrations")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// states returns something like "1 applied, 2 pending".
func (t target) states(m *Migrator) string {
	t.Helper()
	list, err := m.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, s := range list {
		parts = append(parts, s.Version+" "+string(s.State))
	}
	return strings.Join(parts, ", ")
}

func (t target) expect(m *Migrator, want string) {
	t.Helper()
	if got := t.states(m); got != want {
		t.Errorf("status is %q, want %q", got, want)
	}
}

func (t target) count(table string) int {
	var n int
	if err := t.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		return -1 // no such table
	}
	return n
}

func three() fstest.MapFS {
	return files(
		"1_a.up.sql", "CREATE TABLE a (id INT PRIMARY KEY); INSERT INTO a VALUES (1);\nINSERT INTO a VALUES (2);", "1_a.down.sql", "DROP TABLE a",
		"2_b.up.sql", "CREATE TABLE b (id INT PRIMARY KEY)", "2_b.down.sql", "DROP TABLE b",
		"3_c.up.sql", "CREATE TABLE c (id INT PRIMARY KEY)", "3_c.down.sql", "DROP TABLE c",
	)
}

func TestUpAndDown(t *testing.T) {
	eachDatabase(t, func(t target) {
		ctx := t.Context()
		m := t.migrator(three())
		t.expect(m, "1 pending, 2 pending, 3 pending")
		if plan, err := m.PlanUp(ctx); err != nil || len(plan) != 3 || plan[0].File != "1_a.up.sql" {
			t.Errorf("PlanUp: %v, %v", plan, err)
		}
		if t.count("schema_migrations") != -1 {
			t.Error("looking at the plan has created the table")
		}
		if n, err := m.Up(ctx); n != 3 || err != nil {
			t.Fatalf("Up: %d, %v", n, err)
		}
		t.expect(m, "1 applied, 2 applied, 3 applied")
		if t.count("a") != 2 {
			t.Errorf("a has %d rows, want 2", t.count("a"))
		}
		list, _ := m.Status(ctx)
		if _, err := time.Parse(time.DateTime, list[0].AppliedAt); err != nil {
			t.Error(err)
		}
		if n, err := m.Up(ctx); n != 0 || err != nil {
			t.Errorf("second Up: %d, %v", n, err)
		}

		if plan, err := m.PlanDown(ctx, 2); err != nil || len(plan) != 2 || plan[0].File != "3_c.down.sql" {
			t.Errorf("PlanDown: %v, %v", plan, err)
		}
		if n, err := m.Down(ctx, 2); n != 2 || err != nil {
			t.Fatalf("Down: %d, %v", n, err)
		}
		t.expect(m, "1 applied, 2 pending, 3 pending")
		if t.count("c") != -1 || t.count("b") != -1 || t.count("a") != 2 {
			t.Error("the wrong tables were dropped")
		}
		if n, err := m.Down(ctx, 9); n != 1 || err != nil {
			t.Errorf("Down with more steps than there are: %d, %v", n, err)
		}
		if _, err := m.Down(ctx, 0); err == nil {
			t.Error("Down by 0 was accepted")
		}
	})
}

func TestHistoryIsCompared(t *testing.T) {
	eachDatabase(t, func(t target) {
		ctx := t.Context()
		f := three()
		delete(f, "2_b.up.sql")
		delete(f, "2_b.down.sql")
		if _, err := t.migrator(f).Up(ctx); err != nil {
			t.Fatal(err)
		}

		// A branch with an older number was merged.
		m := t.migrator(three())
		t.expect(m, "1 applied, 2 late, 3 applied")
		if _, err := m.Up(ctx); !errors.Is(err, ErrNeedsAttention) || !strings.Contains(err.Error(), "2_b") {
			t.Errorf("late migration: %v", err)
		}
		m.AllowLate = true
		if n, err := m.Up(ctx); n != 1 || err != nil {
			t.Errorf("AllowLate: %d, %v", n, err)
		}

		// Somebody edited an applied file, and the file of another one is gone.
		f = maps.Clone(three())
		f["1_a.up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE a (id BIGINT)")}
		delete(f, "2_b.up.sql")
		delete(f, "2_b.down.sql")
		f["4_d.up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE d (id INT)")}
		m = t.migrator(f)
		t.expect(m, "1 changed, 2 missing, 3 applied, 4 pending")
		_, err := m.Up(ctx)
		if !errors.Is(err, ErrNeedsAttention) || !strings.Contains(err.Error(), "1_a was changed") || !strings.Contains(err.Error(), "2_b has been applied") {
			t.Errorf("Up: %v", err)
		}
		if t.count("d") != -1 {
			t.Error("went on although the history is not clear")
		}
		if n, err := m.Down(ctx, 1); n != 1 || err != nil {
			t.Errorf("3 is all right and can be undone: %d, %v", n, err)
		}
		if _, err := m.Down(ctx, 1); !errors.Is(err, ErrNeedsAttention) {
			t.Errorf("Down without a file: %v", err)
		}

		if err := m.Resolve(ctx, "2", true); err == nil {
			t.Error("a missing file has no checksum to record")
		}
		if err := errors.Join(m.Resolve(ctx, "001", true), m.Resolve(ctx, "2", false)); err != nil {
			t.Error(err)
		}
		t.expect(m, "1 applied, 3 pending, 4 pending")
		if m.Resolve(ctx, "1", false) == nil || m.Resolve(ctx, "77", true) == nil {
			t.Error("resolved what needs no resolving")
		}
	})
}

func TestDownNeedsAllFilesBeforeItStarts(t *testing.T) {
	eachDatabase(t, func(t target) {
		f := three()
		delete(f, "2_b.down.sql")
		m := t.migrator(f)
		m.Up(t.Context())
		if n, err := m.Down(t.Context(), 2); n != 0 || err == nil || !strings.Contains(err.Error(), "2_b has no down file") {
			t.Errorf("Down: %d, %v", n, err)
		}
		t.expect(m, "1 applied, 2 applied, 3 applied")
	})
}

func TestFailure(t *testing.T) {
	eachDatabase(t, func(t target) {
		ctx := t.Context()
		f := three()
		f["2_b.up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE b (id INT);\n\nINSERT INTO nowhere VALUES (1);\nCREATE TABLE never (id INT);")}
		m := t.migrator(f)
		n, err := m.Up(ctx)
		if n != 1 || err == nil || !strings.Contains(err.Error(), "2_b.up.sql:3: ") || !strings.Contains(err.Error(), "statement 2 of 3") {
			t.Fatalf("Up: %d, %v", n, err)
		}
		if t.count("never") != -1 || t.count("c") != -1 {
			t.Error("did not stop at the error")
		}

		if t.dialect.transactional {
			t.expect(m, "1 applied, 2 pending, 3 pending")
			if t.count("b") != -1 {
				t.Error("the first statement was not rolled back")
			}
			return
		}
		t.expect(m, "1 applied, 2 dirty, 3 pending")
		if t.count("b") != 0 {
			t.Error("expected table b to stay, that is why there is a mark")
		}
		for what, f := range map[string]func() (int, error){
			"Up":   func() (int, error) { return m.Up(ctx) },
			"Down": func() (int, error) { return m.Down(ctx, 1) },
		} {
			if n, err := f(); n != 0 || !errors.Is(err, ErrNeedsAttention) {
				t.Errorf("%s on a dirty database: %d, %v", what, n, err)
			}
		}
		t.db.Exec("DROP TABLE b")
		if err := m.Resolve(ctx, "2", false); err != nil {
			t.Fatal(err)
		}
		if n, err := t.migrator(three()).Up(ctx); n != 2 || err != nil {
			t.Errorf("Up after the repair: %d, %v", n, err)
		}
	})
}

func TestNoTransaction(t *testing.T) {
	eachDatabase(t, func(t target) {
		ctx := t.Context()
		// What each database refuses, or ignores, inside a transaction.
		special := map[*Dialect]string{
			Postgres: "CREATE INDEX CONCURRENTLY i ON a (id)",
			SQLite:   "PRAGMA foreign_keys = ON; CREATE TABLE child (id INT REFERENCES a (id)); INSERT INTO child VALUES (1)",
			MySQL:    "CREATE INDEX i ON a (id)",
		}[t.dialect]
		f := files(
			"1_a.up.sql", "CREATE TABLE a (id INT PRIMARY KEY); INSERT INTO a VALUES (1)",
			"2_x.up.sql", "-- migrator:no-transaction\n"+special,
			"3_y.up.sql", "-- migrator:no-transaction\nCREATE TABLE y (id INT); INSERT INTO nowhere VALUES (1)",
			"3_y.down.sql", "-- migrator:no-transaction\nDROP TABLE y",
		)
		m := t.migrator(f)
		if n, err := m.Up(ctx); n != 2 || err == nil {
			t.Fatalf("Up: %d, %v", n, err)
		}
		t.expect(m, "1 applied, 2 applied, 3 dirty")
		if err := m.Resolve(ctx, "3", true); err != nil {
			t.Error(err)
		}
		if n, err := m.Down(ctx, 1); n != 1 || err != nil {
			t.Errorf("Down: %d, %v", n, err)
		}
		t.expect(m, "1 applied, 2 applied, 3 pending")
	})
}

func TestRenumberedFilesAreTheSame(t *testing.T) {
	eachDatabase(t, func(t target) {
		if _, err := t.migrator(files("1_a.up.sql", "CREATE TABLE a (id INT)")).Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		m := t.migrator(files("001_a.up.sql", "CREATE TABLE a (id INT)", "001_a.down.sql", "DROP TABLE a"))
		if n, err := m.Down(t.Context(), 1); n != 1 || err != nil || t.count("a") != -1 {
			t.Errorf("Down: %d, %v", n, err)
		}
	})
}

func TestDownStopsAtAnyUnfinishedMigration(t *testing.T) {
	eachDatabase(t, func(t target) {
		m := t.migrator(three())
		m.Up(t.Context())
		if _, err := t.db.Exec("UPDATE schema_migrations SET dirty = 1 WHERE version = '1'"); err != nil {
			t.Fatal(err)
		}
		if n, err := m.Down(t.Context(), 1); n != 0 || !errors.Is(err, ErrNeedsAttention) || t.count("c") != 0 {
			t.Errorf("Down: %d, %v", n, err)
		}
	})
}

// Without its lock the migrator might not be alone any more.
func TestLostLockEndsTheRun(t *testing.T) {
	eachDatabase(t, func(t target) {
		if t.dialect == SQLite {
			t.Skip("has no lock beyond the transaction")
		}
		m := t.migrator(three())
		m.Progress = func(string, time.Duration) {
			var id int
			find, kill := "SELECT pid FROM pg_locks WHERE locktype = 'advisory'", "SELECT pg_terminate_backend(%d)"
			if t.dialect == MySQL {
				find, kill = "SELECT owner_thread_id FROM performance_schema.metadata_locks WHERE object_type = 'USER LEVEL LOCK'", "KILL %d"
				find = "SELECT processlist_id FROM performance_schema.threads WHERE thread_id = (" + find + ")"
			}
			if err := t.db.QueryRow(find).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if _, err := t.db.Exec(fmt.Sprintf(kill, id)); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := m.Up(t.Context()); n != 1 || err == nil || !strings.Contains(err.Error(), "holds the lock") {
			t.Errorf("Up: %d, %v", n, err)
		}
		t.expect(m, "1 applied, 2 pending, 3 pending")
	})
}

// A file that ends in the middle of its own transaction would be recorded and
// then lost with the connection.
func TestForgottenCommit(t *testing.T) {
	eachDatabase(t, func(t target) {
		scripts := []string{"BEGIN; INSERT INTO a VALUES (1)"}
		if t.dialect == MySQL {
			scripts = append(scripts, "SET autocommit = 0; INSERT INTO a VALUES (2)")
		}
		f := files("1_a.up.sql", "CREATE TABLE a (id INT)")
		for i, sql := range scripts {
			f[fmt.Sprintf("%d_x.up.sql", i+2)] = &fstest.MapFile{Data: []byte("-- migrator:no-transaction\n" + sql)}
		}
		m := t.migrator(f)
		if n, err := m.Up(t.Context()); n != len(f) || err != nil {
			t.Fatalf("Up: %d, %v", n, err)
		}
		if t.count("a") != len(scripts) || strings.Contains(t.states(m), "dirty") {
			t.Errorf("%d of %d rows, status %s", t.count("a"), len(scripts), t.states(m))
		}
	})
}

func TestFailingCommitNamesTheFile(t *testing.T) {
	eachDatabase(t, func(t target) {
		if t.dialect != Postgres {
			t.Skip("MySQL has no transaction around a file, SQLite checks foreign keys only when asked to")
		}
		m := t.migrator(files("1_a.up.sql", `CREATE TABLE a (id INT PRIMARY KEY);
CREATE TABLE b (a INT REFERENCES a (id) DEFERRABLE INITIALLY DEFERRED);
INSERT INTO b VALUES (7);`))
		if n, err := m.Up(t.Context()); n != 0 || err == nil || !strings.Contains(err.Error(), "1_a.up.sql: commit: ") {
			t.Errorf("Up: %d, %v", n, err)
		}
		t.expect(m, "1 pending")
	})
}

func TestOneConnectionIsNotEnough(t *testing.T) {
	eachDatabase(t, func(t target) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		m := t.migrator(three())
		m.db.SetMaxOpenConns(1)
		_, err := m.Up(ctx)
		if t.dialect == SQLite {
			if err != nil {
				t.Errorf("SQLite holds no lock and needs only one: %v", err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "two connections") {
			t.Errorf("want an explanation instead of a deadlock: %v", err)
		}
	})
}

func TestSettingsEndWithTheMigration(t *testing.T) {
	eachDatabase(t, func(t target) {
		set := map[*Dialect][2]string{
			MySQL: {"SET SESSION sql_mode = ''; USE information_schema", "SELECT @@SESSION.sql_mode"},
			// So begins the output of pg_dump. The history has to be found all the same.
			Postgres: {"SELECT pg_catalog.set_config('search_path', '', false)", "SELECT current_setting('search_path')"},
			SQLite:   {"-- migrator:no-transaction\nPRAGMA cache_size = 77", "PRAGMA cache_size"},
		}[t.dialect]
		m := t.migrator(files("1_a.up.sql", "CREATE TABLE a (id INT)", "2_set.up.sql", set[0], "3_b.up.sql", "CREATE TABLE b (id INT)"))
		read := func(db *sql.DB) (s string) {
			if err := db.QueryRow(set[1]).Scan(&s); err != nil {
				t.Fatal(err)
			}
			return s
		}
		m.db.SetMaxOpenConns(2) // so that a leak would be seen
		before := read(m.db)
		if n, err := m.Up(t.Context()); n != 3 || err != nil {
			t.Fatalf("Up: %d, %v", n, err)
		}
		for range 3 {
			if after := read(m.db); after != before {
				t.Fatalf("setting is %q after the migration, was %q", after, before)
			}
		}
	})
}

// Ten deployments start at the same time.
func TestManyAtOnce(t *testing.T) {
	eachDatabase(t, func(t target) {
		f := files("0_log.up.sql", "CREATE TABLE log (id INT)")
		for i := 1; i <= 8; i++ {
			f[fmt.Sprintf("%d_x.up.sql", i)] = &fstest.MapFile{Data: fmt.Appendf(nil, "CREATE TABLE t%d (id INT); INSERT INTO log VALUES (%d)", i, i)}
			f[fmt.Sprintf("%d_x.down.sql", i)] = &fstest.MapFile{Data: fmt.Appendf(nil, "DROP TABLE t%d; INSERT INTO log VALUES (%d)", i, -i)}
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		total := 0
		each := func(work func(m *Migrator) (int, error)) {
			t.Helper()
			total = 0
			for range 10 {
				m := t.migrator(f)
				wg.Go(func() {
					n, err := work(m)
					if err != nil {
						t.Error(err)
					}
					mu.Lock()
					defer mu.Unlock()
					total += n
				})
			}
			wg.Wait()
		}
		each(func(m *Migrator) (int, error) { return m.Up(context.Background()) })
		if total != 9 || t.count("log") != 8 {
			t.Errorf("applied %d migrations and logged %d, want 9 and 8", total, t.count("log"))
		}
		t.expect(t.migrator(f), "0 applied, 1 applied, 2 applied, 3 applied, 4 applied, 5 applied, 6 applied, 7 applied, 8 applied")
	})
}

func TestLockTimeout(t *testing.T) {
	eachDatabase(t, func(t target) {
		if t.dialect == SQLite {
			t.Skip("has no lock beyond the transaction")
		}
		_, release, err := t.migrator(three()).lock(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		m := t.migrator(three())
		m.LockTimeout = 300 * time.Millisecond
		start := time.Now()
		if _, err := m.Up(t.Context()); !errors.Is(err, ErrLocked) || time.Since(start) < m.LockTimeout {
			t.Errorf("err = %v after %v", err, time.Since(start))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		m.LockTimeout = time.Minute
		if _, err := m.Up(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("cancelled while waiting: %v", err)
		}

		other, _ := New(m.db, t.dialect, m.migrations, "other_history")
		other.LockTimeout = 0
		if _, err := other.Up(t.Context()); err != nil {
			t.Errorf("another history needs another lock: %v", err)
		}
		m.Progress = func(string, time.Duration) {}
		release()
		m.LockTimeout = 5 * time.Second
		// The tables exist by now, so this fails, but not because of the lock.
		if _, err := m.Up(t.Context()); errors.Is(err, ErrLocked) {
			t.Errorf("the lock was not released: %v", err)
		}
	})
}

func TestInterrupt(t *testing.T) {
	eachDatabase(t, func(t target) {
		ctx, cancel := context.WithCancel(t.Context())
		slow := map[*Dialect]string{
			MySQL:    "SELECT SLEEP(20)",
			Postgres: "SELECT pg_sleep(20)",
			SQLite:   "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 1000000000) INSERT INTO a SELECT x FROM n",
		}[t.dialect]
		m := t.migrator(files("1_a.up.sql", "CREATE TABLE a (id INT)", "2_slow.up.sql", "CREATE TABLE b (id INT); "+slow))
		m.Progress = func(string, time.Duration) { time.AfterFunc(300*time.Millisecond, cancel) }
		start := time.Now()
		if n, err := m.Up(ctx); n != 1 || err == nil || time.Since(start) > 10*time.Second {
			t.Errorf("Up: %d, %v after %v", n, err, time.Since(start))
		}
		want := "1 applied, 2 pending"
		if !t.dialect.transactional {
			want = "1 applied, 2 dirty"
		}
		t.expect(m, want)
	})
}
