package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kasidit-wansudon/go-db-migrator/migrator"
)

// shop works on a copy of the example, as its README does.
func shop(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../../examples/shop")); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "shop.db")) // left by somebody who tried it
	t.Chdir(dir)
}

func write(t *testing.T, file, content string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// expect runs a command line and compares the exit code and a part of the output.
func expect(t *testing.T, line string, code int, want string) string {
	t.Helper()
	var out bytes.Buffer
	got := run(t.Context(), strings.Fields(line), &out, &out)
	if got != code || !strings.Contains(out.String(), want) {
		t.Errorf("migrator %s: exit code %d, want %d and %q\n%s", line, got, code, want, out.String())
	}
	return out.String()
}

func TestLifeOfASchema(t *testing.T) {
	shop(t)
	expect(t, "status", exitError, "shop.db")
	if _, err := os.Stat("shop.db"); err == nil {
		t.Error("status has created a database")
	}
	expect(t, "up", 0, "003_index_orders.up.sql")
	expect(t, "up", 0, "nothing to apply")
	expect(t, "status", 0, "002_create_orders    applied")
	expect(t, "verify", 0, "ok")

	expect(t, "down --steps 2 --dry-run", 0, "-- 002_create_orders.down.sql (in a transaction)\nDROP TABLE orders;")
	expect(t, "status", 0, "")
	expect(t, "down --steps 2", 0, "003_index_orders.down.sql")
	out := expect(t, "status --json", exitPending, "")
	var list []struct{ Version, State string }
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 3 || list[0].State != "applied" || list[2].State != "pending" {
		t.Errorf("%v, %v", list, err)
	}
	expect(t, "up --dry-run", 0, "CREATE TRIGGER take_from_stock")
	expect(t, "verify", 0, "ok") // pending is not wrong
	expect(t, "status", exitPending, "pending")

	write(t, "migrations/001_create_products.up.sql", "CREATE TABLE products (id INTEGER)")
	for _, line := range []string{"verify", "status", "up", "up --dry-run"} {
		expect(t, line, exitAttention, "001_create_products was changed after it had been applied")
	}
	expect(t, "resolve 1", exitError, "applied reverted")
	expect(t, "resolve 1 --applied", 0, "")
	expect(t, "up", 0, "002_create_orders.up.sql")
}

func TestLockTimeoutOfSQLite(t *testing.T) {
	shop(t)
	db, err := open("sqlite:shop.db", migrator.SQLite, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin() // IMMEDIATE: this program is writing
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	start := time.Now()
	expect(t, "up --lock-timeout 200ms", exitError, "locked")
	if d := time.Since(start); d < 200*time.Millisecond || d > 5*time.Second {
		t.Errorf("waited %v", d)
	}
}

func TestCreate(t *testing.T) {
	shop(t)
	expect(t, "create add_users_index", 0, "migrations/004_add_users_index.up.sql\nmigrations/004_add_users_index.down.sql\n")
	expect(t, "up", exitError, "004_add_users_index.up.sql: contains no SQL")
	if _, err := os.Stat("shop.db"); err == nil {
		t.Error("the first migrations ran although the last one is empty")
	}
	expect(t, "--dir new/place create first", 0, "new/place/001_first.up.sql")
	expect(t, "create ../../evil", exitError, "want letters")
}

func TestConfiguration(t *testing.T) {
	shop(t)
	t.Setenv("SHOP_DB", "sqlite:from_variable.db")
	t.Setenv("DATABASE_URL", "sqlite:from_url.db")
	created := func(line, file string) {
		t.Helper()
		expect(t, line, 0, "001_")
		if _, err := os.Stat(file); err != nil {
			t.Error(err)
		}
	}
	write(t, ".migrator.yaml", `dsn: "${SHOP_DB}"`)
	created("up", "from_variable.db")
	created("--dsn sqlite:from_flag.db up", "from_flag.db")
	write(t, ".migrator.yaml", "table: history")
	created("up", "from_url.db")
	expect(t, "--table schema_migrations status", exitPending, "pending")

	// An unset variable must not lead to another database.
	write(t, ".migrator.yaml", `dsn: "${NOT_SET}"`)
	expect(t, "up", exitError, "no database")
	write(t, ".migrator.yaml", "migration_dir: x")
	expect(t, "up", exitError, "migration_dir")
	expect(t, "--config nowhere.yaml up", exitError, "nowhere.yaml")
	os.Remove(".migrator.yaml")
	expect(t, "--dir "+t.TempDir()+" up", exitError, "no migrations in")
}

func TestDSN(t *testing.T) {
	for dsn, want := range map[string]*migrator.Dialect{
		"user:pw@tcp(host:3306)/shop":         migrator.MySQL,
		"mysql://user:pw@tcp(host:3306)/shop": migrator.MySQL,
		"user:p://w@tcp(host:3306)/shop":      migrator.MySQL,
		"postgres://user:pw@host/shop":        migrator.Postgres,
		"postgresql://user:pw@host/shop":      migrator.Postgres,
		"sqlite:shop.db":                      migrator.SQLite,
	} {
		d, err := dialectOf(dsn)
		if d != want || err != nil {
			t.Errorf("%s: %v, %v", dsn, d, err)
			continue
		}
		db, err := open(dsn, d, time.Second)
		if err != nil {
			t.Errorf("open %s: %v", dsn, err)
			continue
		}
		db.Close()
	}
	for _, dsn := range []string{
		"", "oracle://user:hunter2@host/x", "user:hunter2@tcp(host:3306)/", "user:hunter2@host/x",
		"postgres://user:hunter2@host:port/x", "sqlite:", "sqlite::memory:",
	} {
		d, err := dialectOf(dsn)
		if err == nil {
			_, err = open(dsn, d, time.Second)
		}
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: %v", dsn, err)
		}
	}
}
