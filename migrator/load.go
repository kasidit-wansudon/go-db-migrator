package migrator

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Migration is a pair of files: 002_add_orders.up.sql and, unless it cannot be
// undone, 002_add_orders.down.sql.
type Migration struct {
	Version string // as written in the file name
	Name    string
	Up      *Script
	Down    *Script

	number uint64
}

func (m Migration) String() string { return m.Version + "_" + m.Name }

// Script is one file.
type Script struct {
	File     string
	SQL      string
	Checksum string
	// InTransaction says that a failure leaves nothing behind.
	InTransaction bool

	statements []statement
}

var (
	fileName  = regexp.MustCompile(`^([0-9]{1,19})_([A-Za-z0-9_-]{1,150})\.(up|down)\.sql$`)
	directive = regexp.MustCompile(`(?m)^--[ \t]*migrator:[ \t]*(.*?)[ \t]*$`)

	errOwnTransaction = errors.New("the file already runs in a transaction; " +
		`remove BEGIN and COMMIT, or start the file with "-- migrator:no-transaction"`)
)

// Load reads the migrations in the top directory of fsys, ordered by version.
// Every file is checked, so that a mistake in the last one is found before the
// first one has run.
func Load(fsys fs.FS, d *Dialect) ([]Migration, error) {
	files, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	found := make(map[uint64]*Migration)
	var problems []error
	for _, f := range files {
		if f.IsDir() || path.Ext(f.Name()) != ".sql" {
			continue
		}
		parts := fileName.FindStringSubmatch(f.Name())
		if parts == nil {
			problems = append(problems, fmt.Errorf("%s: want a name like 001_create_users.up.sql", f.Name()))
			continue
		}
		number, err := strconv.ParseUint(parts[1], 10, 64)
		if err != nil {
			return nil, err
		}
		m := found[number]
		if m == nil {
			m = &Migration{Version: parts[1], Name: parts[2], number: number}
			found[number] = m
		}
		if m.Version != parts[1] || m.Name != parts[2] {
			problems = append(problems, fmt.Errorf("%s: version %d is already used by %s", f.Name(), number, m))
			continue
		}
		data, err := fs.ReadFile(fsys, f.Name())
		if err != nil {
			return nil, err
		}
		script, err := parse(f.Name(), string(data), d)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", f.Name(), err))
			continue
		}
		if parts[3] == "up" {
			m.Up = script
		} else {
			m.Down = script
		}
	}
	list := make([]Migration, 0, len(found))
	for _, m := range found {
		if m.Up == nil && len(problems) == 0 {
			problems = append(problems, fmt.Errorf("%s.down.sql has no .up.sql", m))
		}
		list = append(list, *m)
	}
	slices.SortFunc(list, func(a, b Migration) int { return cmp.Compare(a.number, b.number) })
	return list, errors.Join(problems...)
}

func parse(file, text string, d *Dialect) (*Script, error) {
	// Git may check out other line ends; that must not look like a change.
	text = strings.ReplaceAll(strings.TrimPrefix(text, "\ufeff"), "\r\n", "\n")
	sum := sha256.Sum256([]byte(text))
	s := &Script{File: file, SQL: text, Checksum: hex.EncodeToString(sum[:]), InTransaction: d.transactional}
	for _, m := range directive.FindAllStringSubmatch(text, -1) {
		if m[1] != "no-transaction" {
			return nil, fmt.Errorf("unknown directive %q", m[1])
		}
		s.InTransaction = false
	}
	var err error
	s.statements, err = split(text, d, s.InTransaction)
	if err == nil && len(s.statements) == 0 {
		err = errors.New("contains no SQL") // created and forgotten, most likely
	}
	return s, err
}

// NextName returns the name for a new migration, without .up.sql: the next
// number, or the current time if useTime is set or the latest version is a time.
func NextName(fsys fs.FS, title string, useTime bool, now time.Time) (string, error) {
	files, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return "", err
	}
	version, last := "001", uint64(0)
	for _, f := range files {
		parts := fileName.FindStringSubmatch(f.Name())
		if parts == nil {
			continue
		}
		if n, err := strconv.ParseUint(parts[1], 10, 64); err == nil && n >= last {
			version, last = fmt.Sprintf("%0*d", len(parts[1]), n+1), n
		}
	}
	const layout = "20060102150405"
	if useTime || len(version) == len(layout) {
		version = now.UTC().Format(layout)
	}
	name := version + "_" + strings.ReplaceAll(strings.TrimSpace(title), " ", "_")
	if !fileName.MatchString(name + ".up.sql") {
		return "", fmt.Errorf("name %q: want letters, digits, - and _", title)
	}
	return name, nil
}
