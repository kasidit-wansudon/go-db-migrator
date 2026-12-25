// Migrator is the command line of package migrator.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/kasidit-wansudon/go-db-migrator/migrator"
)

// Exit codes, so that a pipeline can tell the cases apart.
const (
	exitError     = 1
	exitPending   = 2 // status: there is something to apply
	exitAttention = 3 // unfinished, changed or missing migrations; for up also late ones
)

var errPending = errors.New("pending migrations")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	cmd := command()
	cmd.SetArgs(args)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	err := cmd.ExecuteContext(ctx)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errPending):
		return exitPending
	}
	fmt.Fprintln(stderr, "migrator:", err)
	if errors.Is(err, migrator.ErrNeedsAttention) {
		return exitAttention
	}
	return exitError
}

type options struct {
	config      string
	dsn         string
	dir         string
	table       string
	lockTimeout time.Duration
}

func command() *cobra.Command {
	var o options
	root := &cobra.Command{
		Use:           "migrator",
		Short:         "Apply and undo SQL migrations for MySQL, PostgreSQL and SQLite",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return o.load(cmd)
		},
	}
	f := root.PersistentFlags()
	f.StringVar(&o.config, "config", ".migrator.yaml", "configuration file")
	f.StringVar(&o.dsn, "dsn", "", "database (prefer DATABASE_URL: arguments are visible to other users)")
	f.StringVar(&o.dir, "dir", "./migrations", "directory with the SQL files")
	f.StringVar(&o.table, "table", "schema_migrations", "table that remembers what was applied")
	f.DurationVar(&o.lockTimeout, "lock-timeout", 30*time.Second, "how long to wait for another migrator")
	root.AddCommand(upCommand(&o), downCommand(&o), statusCommand(&o), verifyCommand(&o), resolveCommand(&o), createCommand(&o))
	return root
}

var variable = regexp.MustCompile(`\$\{(\w+)\}`)

// load fills in what was not given as a flag: first from the file, then DATABASE_URL.
func (o *options) load(cmd *cobra.Command) error {
	var file struct {
		DSN   string `yaml:"dsn"`
		Dir   string `yaml:"migrations_dir"`
		Table string `yaml:"table"`
	}
	flags := cmd.Flags()
	data, err := os.Open(o.config)
	switch {
	case err == nil:
		defer data.Close()
		dec := yaml.NewDecoder(data)
		dec.KnownFields(true)
		if err := dec.Decode(&file); err != nil && err != io.EOF {
			return fmt.Errorf("%s: %w", o.config, err)
		}
	case !errors.Is(err, fs.ErrNotExist) || flags.Changed("config"):
		return err
	}
	if !flags.Changed("dsn") {
		o.dsn = variable.ReplaceAllStringFunc(file.DSN, func(v string) string { return os.Getenv(v[2 : len(v)-1]) })
		if file.DSN == "" {
			o.dsn = os.Getenv("DATABASE_URL")
		}
	}
	if !flags.Changed("dir") && file.Dir != "" {
		o.dir = file.Dir
	}
	if !flags.Changed("table") && file.Table != "" {
		o.table = file.Table
	}
	return nil
}

// with opens the database and runs f. If creating is false, a SQLite file has to exist.
func (o *options) with(cmd *cobra.Command, creating bool, f func(context.Context, *migrator.Migrator) error) error {
	d, err := dialectOf(o.dsn)
	if err != nil {
		return err
	}
	if d == migrator.SQLite && !creating {
		if err := mustExist(o.dsn); err != nil {
			return err
		}
	}
	migrations, err := migrator.Load(os.DirFS(o.dir), d)
	if err != nil {
		return err
	}
	if len(migrations) == 0 {
		return fmt.Errorf("no migrations in %s", o.dir) // a wrong path must not look like success
	}
	var db *sql.DB
	if db, err = open(o.dsn, d, o.lockTimeout); err != nil {
		return err
	}
	defer db.Close()
	m, err := migrator.New(db, d, migrations, o.table)
	if err != nil {
		return err
	}
	m.LockTimeout = o.lockTimeout
	m.Progress = func(file string, took time.Duration) {
		fmt.Fprintf(cmd.OutOrStdout(), "%s  %v\n", file, took.Round(time.Millisecond))
	}
	return f(cmd.Context(), m)
}

func upCommand(o *options) *cobra.Command {
	var dryRun, allowLate bool
	cmd := &cobra.Command{
		Use: "up", Short: "Apply all pending migrations", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.with(cmd, !dryRun, func(ctx context.Context, m *migrator.Migrator) error {
				m.AllowLate = allowLate
				if dryRun {
					scripts, err := m.PlanUp(ctx)
					return printSQL(cmd.OutOrStdout(), scripts, err)
				}
				n, err := m.Up(ctx)
				if err == nil && n == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "nothing to apply")
				}
				return err
			})
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the SQL and change nothing")
	cmd.Flags().BoolVar(&allowLate, "allow-late", false, "also apply migrations older than the newest applied one")
	return cmd
}

func downCommand(o *options) *cobra.Command {
	var dryRun bool
	var steps int
	cmd := &cobra.Command{
		Use: "down", Short: "Undo the last migrations, by default one", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.with(cmd, false, func(ctx context.Context, m *migrator.Migrator) error {
				if dryRun {
					scripts, err := m.PlanDown(ctx, steps)
					return printSQL(cmd.OutOrStdout(), scripts, err)
				}
				n, err := m.Down(ctx, steps)
				if err == nil && n == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "nothing to undo")
				}
				return err
			})
		},
	}
	cmd.Flags().IntVar(&steps, "steps", 1, "how many")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the SQL and change nothing")
	return cmd
}

func printSQL(w io.Writer, scripts []*migrator.Script, err error) error {
	if err != nil {
		return err
	}
	for _, s := range scripts {
		note := "cannot be rolled back"
		if s.InTransaction {
			note = "in a transaction"
		}
		fmt.Fprintf(w, "-- %s (%s)\n%s\n\n", s.File, note, strings.TrimSpace(s.SQL))
	}
	return nil
}

func statusCommand(o *options) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "status", Short: "List migrations; exit with 2 if some are pending, 3 if something is wrong", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.with(cmd, false, func(ctx context.Context, m *migrator.Migrator) error {
				list, err := m.Status(ctx)
				if err != nil {
					return err
				}
				if asJSON {
					enc := json.NewEncoder(cmd.OutOrStdout())
					enc.SetIndent("", "  ")
					err = enc.Encode(list)
				} else {
					w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
					for _, s := range list {
						fmt.Fprintf(w, "%s\t%s\t%s\n", s, s.State, s.AppliedAt)
					}
					err = w.Flush()
				}
				if err != nil {
					return err
				}
				if err := migrator.Check(list); err != nil {
					return err
				}
				for _, s := range list {
					if s.State != migrator.Applied {
						return errPending
					}
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func verifyCommand(o *options) *cobra.Command {
	return &cobra.Command{
		Use: "verify", Short: "Check that applied migrations are complete and unchanged", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.with(cmd, false, func(ctx context.Context, m *migrator.Migrator) error {
				list, err := m.Status(ctx)
				if err == nil {
					err = migrator.Check(list)
				}
				if err == nil {
					fmt.Fprintln(cmd.OutOrStdout(), "ok")
				}
				return err
			})
		},
	}
}

func resolveCommand(o *options) *cobra.Command {
	var applied, reverted bool
	cmd := &cobra.Command{
		Use: "resolve <version>", Short: "Say how a failed or changed migration ended after you repaired it", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return o.with(cmd, false, func(ctx context.Context, m *migrator.Migrator) error {
				return m.Resolve(ctx, args[0], applied)
			})
		},
	}
	cmd.Flags().BoolVar(&applied, "applied", false, "the database is as if the up file had run")
	cmd.Flags().BoolVar(&reverted, "reverted", false, "the database is as if it had never run")
	cmd.MarkFlagsOneRequired("applied", "reverted")
	cmd.MarkFlagsMutuallyExclusive("applied", "reverted")
	return cmd
}

func createCommand(o *options) *cobra.Command {
	var useTime bool
	cmd := &cobra.Command{
		Use: "create <name>", Short: "Create an empty pair of files", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := os.MkdirAll(o.dir, 0o755); err != nil {
				return err
			}
			name, err := migrator.NextName(os.DirFS(o.dir), args[0], useTime, time.Now())
			if err != nil {
				return err
			}
			for _, end := range []string{".up.sql", ".down.sql"} {
				path := filepath.Join(o.dir, name+end)
				f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
				if err != nil {
					return err
				}
				if err := f.Close(); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), path)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&useTime, "timestamp", false, "use the time as version, which avoids clashes between branches")
	return cmd
}
