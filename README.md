# go-db-migrator

A command that brings a database schema up to date from numbered SQL files, for
MySQL, PostgreSQL and SQLite. It records what it has applied, notices when an
applied file was edited later, and lets only one deployment at a time do the work.

```bash
go install github.com/kasidit-wansudon/go-db-migrator/cmd/migrator@latest   # Go 1.26 or newer
```

## Try it

The example needs no database server, it uses SQLite:

```console
$ git clone https://github.com/kasidit-wansudon/go-db-migrator
$ cd go-db-migrator/examples/shop
$ migrator up
001_create_products.up.sql  1ms
002_create_orders.up.sql  1ms
003_index_orders.up.sql  0s
$ migrator down --steps 2 --dry-run
-- 003_index_orders.down.sql (in a transaction)
DROP INDEX orders_by_product;

-- 002_create_orders.down.sql (in a transaction)
DROP TABLE orders; -- takes its trigger along

$ migrator down
003_index_orders.down.sql  1ms
$ migrator status
001_create_products  applied  2026-12-25 07:30:12
002_create_orders    applied  2026-12-25 07:30:12
003_index_orders     pending  
```

## Commands

| | |
|---|---|
| `up` | Apply everything pending. `--dry-run` prints the SQL instead. |
| `down` | Undo the last migration, or `--steps N`. Also with `--dry-run`. |
| `status` | List all migrations, with `--json` for programs. Times are those of the database. |
| `verify` | Check that what was applied is complete and unchanged. |
| `create <name>` | Create the next pair of files. `--timestamp` uses the time instead of a number. |
| `resolve <version>` | Say how a failed migration ended, see [below](#when-a-migration-fails). |

Exit codes are made for pipelines:

| | |
|---|---|
| 0 | Done. For `status`: nothing is pending. |
| 1 | An error: no connection, wrong SQL, wrong flags. |
| 2 | `status` only: migrations are pending. |
| 3 | A person has to look: an applied migration was changed, its file is missing, or it did not finish. For `up` also: a pending one is [older than the newest applied one](#several-at-once). |

## Configuration

`.migrator.yaml` in the current directory, all of it optional:

```yaml
dsn: "${DATABASE_URL}"
migrations_dir: "./migrations"
table: "schema_migrations"
```

Flags (`--dsn`, `--dir`, `--table`, `--config`) come before the file. Without a `dsn`
in either, `DATABASE_URL` is used. Avoid `--dsn` with a password: other users of the
machine can see arguments.

| Database | DSN |
|---|---|
| MySQL | `user:password@tcp(host:3306)/dbname` |
| PostgreSQL | `postgres://user:password@host:5432/dbname` |
| SQLite | `sqlite:path/to/file.db` |

## Files

```
migrations/
├── 001_create_users.up.sql
├── 001_create_users.down.sql     optional; without it, there is no way back
└── 002_add_orders.up.sql
```

Versions are numbers, so `10` comes after `9`. All files are read before the
first one runs: a duplicate number, an unclosed quote or an empty file stops
everything while nothing has happened yet.

A file can hold many statements. Semicolons inside strings, comments, `$$` bodies and
SQLite triggers are understood. MySQL routines with a `BEGIN` body need `DELIMITER`, as
in the `mysql` client:

```sql
DELIMITER $$
CREATE TRIGGER orders_stock AFTER INSERT ON orders FOR EACH ROW
BEGIN
    UPDATE products SET stock = stock - NEW.quantity WHERE id = NEW.product_id;
END$$
DELIMITER ;
```

## When a migration fails

**PostgreSQL and SQLite** run each file in a transaction together with its entry in the
history. After a failure the file has left no trace; correct it and run `up` again.

Some statements refuse that, such as `CREATE INDEX CONCURRENTLY`. Begin such a file with

```sql
-- migrator:no-transaction
```

It may contain its own `BEGIN` and `COMMIT`; a transaction it leaves open is committed.

**MySQL** commits at every `CREATE` and `ALTER`, whatever one does. A file that fails at
its third statement has done the first two. The same is true for files marked as above.
The migrator therefore writes a mark before it starts, and after a failure or a crash
refuses to continue:

```
migrator: 002_add_orders.up.sql:9: Error 1146 (42S02): Table 'shop.product' doesn't exist
statement 2 of 3; the ones before it took effect and cannot be rolled back. Repair the
database by hand, then tell the result: migrator resolve 002 --applied or --reverted
```

One statement per file makes this easy to repair.

`resolve` is also the way to accept an applied file that was edited on purpose. It
corrects the history and never runs SQL of yours.

## Several at once

If ten replicas run `migrator up` while starting, one works and the others wait
(`--lock-timeout`, 30 seconds by default), then find nothing left to do. The lock is
`GET_LOCK` in MySQL and an advisory lock in PostgreSQL. Both vanish with the connection, so a
killed process leaves none behind. SQLite relies on its own write lock, one file at a
time; a file marked `no-transaction` that another process is just running stops the
second one with exit code 3.

A migration older than the newest applied one, typical after merging branches, is
refused until you say `--allow-late`.

## As a library

```go
//go:embed migrations/*.sql
var files embed.FS

func migrate(ctx context.Context, db *sql.DB) error {
	dir, err := fs.Sub(files, "migrations")
	if err != nil {
		return err
	}
	list, err := migrator.Load(dir, migrator.Postgres)
	if err != nil {
		return err
	}
	m, err := migrator.New(db, migrator.Postgres, list, "schema_migrations")
	if err != nil {
		return err
	}
	_, err = m.Up(ctx)
	return err
}
```

With MySQL and PostgreSQL the pool must allow two connections: one holds the lock. With SQLite, open the database with `_txlock=immediate` and a `busy_timeout`, as
[database.go](cmd/migrator/database.go) does.

## Limits

- SQL files only: no migrations in Go, no commands of `psql` such as `\connect`, no
  `COPY ... FROM STDIN`.
- It does not compare schemas and does not write the down file for you.
- Through PgBouncer in transaction mode advisory locks do not work. Connect to
  PostgreSQL directly.
- A dry run prints the files. It does not check them against the database.

## Tests

```bash
go test -race ./...
```

This runs against SQLite and checks how files are split for all three databases. The same
tests for failures, locks and interrupts run against real servers if you name
databases for it. **Everything in them is dropped.** Last run with MySQL 9.6 and
PostgreSQL 14:

```bash
MIGRATOR_TEST_MYSQL_DSN='root@tcp(127.0.0.1:3306)/migrator_test' \
MIGRATOR_TEST_POSTGRES_DSN='postgres://postgres@127.0.0.1:5432/migrator_test' \
go test -race ./migrator
```

MIT, see [LICENSE](LICENSE).
