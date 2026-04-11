#!/bin/bash
# init.sh — Scaffold go-db-migrator project structure
set -e
PROJECT_NAME="${1:-go-db-migrator}"
MODULE="github.com/kasidit-wansudon/${PROJECT_NAME}"
echo "🚀 Scaffolding ${PROJECT_NAME}..."

mkdir -p cmd/migrator migrator driver migrations

cat > go.mod <<EOF
module ${MODULE}

go 1.21

require (
    github.com/go-sql-driver/mysql v1.8.1
    github.com/spf13/cobra v1.8.0
)
EOF

cat > cmd/migrator/main.go <<'EOF'
package main

import (
    "fmt"
    "os"

    "github.com/spf13/cobra"
)

var dsn string
var migrationsDir string

var rootCmd = &cobra.Command{
    Use:   "migrator",
    Short: "MySQL schema migration CLI",
}

var upCmd = &cobra.Command{
    Use:   "up",
    Short: "Run all pending migrations",
    Run: func(cmd *cobra.Command, args []string) {
        fmt.Println("Running pending migrations...")
        // TODO: implement
    },
}

var downCmd = &cobra.Command{
    Use:   "down",
    Short: "Rollback last N migrations",
    Run: func(cmd *cobra.Command, args []string) {
        fmt.Println("Rolling back migrations...")
    },
}

var statusCmd = &cobra.Command{
    Use:   "status",
    Short: "Show migration status",
    Run: func(cmd *cobra.Command, args []string) {
        fmt.Println("Migration status:")
    },
}

var createCmd = &cobra.Command{
    Use:   "create [name]",
    Short: "Create a new migration file",
    Args:  cobra.ExactArgs(1),
    Run: func(cmd *cobra.Command, args []string) {
        fmt.Printf("Creating migration: %s\n", args[0])
    },
}

func init() {
    rootCmd.PersistentFlags().StringVar(&dsn, "dsn", os.Getenv("DATABASE_URL"), "MySQL DSN")
    rootCmd.PersistentFlags().StringVar(&migrationsDir, "dir", "./migrations", "Migrations directory")
    rootCmd.AddCommand(upCmd, downCmd, statusCmd, createCmd)
}

func main() {
    if err := rootCmd.Execute(); err != nil {
        os.Exit(1)
    }
}
EOF

cat > migrations/001_example.up.sql <<'EOF'
-- Example migration
CREATE TABLE IF NOT EXISTS example (
    id         INT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    name       VARCHAR(100) NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
) ENGINE=InnoDB;
EOF

cat > migrations/001_example.down.sql <<'EOF'
DROP TABLE IF EXISTS example;
EOF

cat > .migrator.yaml <<'EOF'
dsn: "${DATABASE_URL}"
migrations_dir: "./migrations"
table: "schema_migrations"
EOF

cat > .gitignore <<'EOF'
/bin/
migrator
*.exe
vendor/
EOF

echo "✅ Scaffold complete!"
echo "  go mod tidy && go build -o migrator ./cmd/migrator && ./migrator status"
