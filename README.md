# go-db-migrator

Schema migration CLI for MySQL. Version tracking, rollback, dry-run, and CI-friendly output.

[![Go Version](https://img.shields.io/badge/Go-1.21+-blue)](https://golang.org)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

## Features

- Up/down migration with version tracking
- Dry-run mode: print SQL without executing
- Rollback N steps
- Auto-create migration files
- CI-friendly: non-zero exit on pending migrations
- Checksum verification: detect modified migration files

## Installation

```bash
go install github.com/kasidit-wansudon/go-db-migrator/cmd/migrator@latest
```

## CLI Commands

```bash
# Run all pending migrations
migrator up --dsn "user:pass@tcp(host:3306)/dbname"

# Rollback last N migrations
migrator down --steps 2

# Show migration status
migrator status

# Create new migration file
migrator create add_users_index

# Dry-run: show SQL without executing
migrator up --dry-run

# Validate checksums only
migrator verify
```

## Migration File Format

```
migrations/
├── 001_create_users.up.sql
├── 001_create_users.down.sql
├── 002_add_orders.up.sql
└── 002_add_orders.down.sql
```

```sql
-- 001_create_users.up.sql
CREATE TABLE users (
    id         INT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    email      VARCHAR(255) NOT NULL UNIQUE,
    name       VARCHAR(100) NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
) ENGINE=InnoDB;

-- 001_create_users.down.sql
DROP TABLE IF EXISTS users;
```

## Tracking Table

```sql
-- Auto-created by migrator
CREATE TABLE schema_migrations (
    version     VARCHAR(20)  NOT NULL PRIMARY KEY,
    name        VARCHAR(200) NOT NULL,
    checksum    VARCHAR(64)  NOT NULL,
    applied_at  DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP
) ENGINE=InnoDB;
```

## Configuration File

```yaml
# .migrator.yaml
dsn: "${DATABASE_URL}"
migrations_dir: "./migrations"
table: "schema_migrations"
```

## Project Structure

```
go-db-migrator/
├── cmd/migrator/main.go    # CLI entry point (Cobra)
├── migrator/
│   ├── migrator.go         # Core migration runner
│   ├── parser.go           # SQL file parser
│   └── tracker.go          # schema_migrations management
├── driver/mysql.go         # MySQL driver adapter
└── migrations/             # Example migration files
```

## Related Projects

- [mysql-schema-diff](https://github.com/kasidit-wansudon/mysql-schema-diff) — compare schemas
- [oak-cli](https://github.com/kasidit-wansudon/oak-cli) — `oak db migrate`

## License

MIT
