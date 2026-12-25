package migrator

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestSplit(t *testing.T) {
	all := []*Dialect{MySQL, Postgres, SQLite}
	for _, tt := range []struct {
		name     string
		dialects []*Dialect
		src      string
		want     []string // "line: sql"
	}{
		{"plain", all, "a;\n\n  b ; c", []string{"1: a", "3: b", "3: c"}},
		{"empty statements", all, ";; a;;\n;", []string{"1: a"}},
		{"only comments", all, "-- a; b\n/* c;\n d */", nil},
		{"comment before a statement", all, "-- drop; it\nb;", []string{"2: b"}},
		{"comment inside", all, "a -- x; y\n + b; c", []string{"1: a -- x; y\n + b", "2: c"}},
		{"block comment inside", all, "a /* ; ' */ b; c", []string{"1: a /* ; ' */ b", "1: c"}},
		{"string", all, "x 'a;b' ; y", []string{"1: x 'a;b'", "1: y"}},
		{"doubled quote", all, "x 'it''s; ok'; y", []string{"1: x 'it''s; ok'", "1: y"}},
		{"comment signs in a string", all, "x '-- /* ' ; y", []string{"1: x '-- /* '", "1: y"}},
		{"quoted name", all, `x "a;b"; y`, []string{`1: x "a;b"`, "1: y"}},
		{"not ASCII", all, "x 'ชา; กาแฟ'; ü", []string{"1: x 'ชา; กาแฟ'", "1: ü"}},

		{"backslash is ordinary", []*Dialect{Postgres, SQLite}, `x 'c:\'; y`, []string{`1: x 'c:\'`, "1: y"}},
		{"backslash escapes", []*Dialect{MySQL}, `x 'it\'s; "ok'; y "\";"`, []string{`1: x 'it\'s; "ok'`, `1: y "\";"`}},
		{"backslash in E string", []*Dialect{Postgres}, `x E'it\'s; ok'; y type'\'`, []string{`1: x E'it\'s; ok'`, `1: y type'\'`}},
		{"backtick", []*Dialect{MySQL, SQLite}, "x `a;\\`; y", []string{"1: x `a;\\`", "1: y"}},
		{"hash comment", []*Dialect{MySQL}, "x # a; b\n; y", []string{"1: x # a; b", "2: y"}},
		{"hash is an operator", []*Dialect{Postgres}, "x #> 'a'; y", []string{"1: x #> 'a'", "1: y"}},
		{"minus minus without space", []*Dialect{MySQL}, "x 1--1; y", []string{"1: x 1--1", "1: y"}},
		{"nested comment", []*Dialect{Postgres}, "x /* a /* b */ ; */; y", []string{"1: x /* a /* b */ ; */", "1: y"}},
		{"comments do not nest", []*Dialect{MySQL, SQLite}, "x /* a /* b */; y", []string{"1: x /* a /* b */", "1: y"}},
		{"version comment", []*Dialect{MySQL}, "/*!40101 SET NAMES utf8 */; y", []string{"1: /*!40101 SET NAMES utf8 */", "1: y"}},

		{"dollar quotes", []*Dialect{Postgres}, "f AS $$ a; $1; $x$ $$; g AS $b$ $$; $b$; h $1",
			[]string{"1: f AS $$ a; $1; $x$ $$", "1: g AS $b$ $$; $b$", "1: h $1"}},
		{"dollar in a name", []*Dialect{Postgres}, "a$b$; c$b$", []string{"1: a$b$", "1: c$b$"}},
		{"atomic body", []*Dialect{Postgres}, "CREATE FUNCTION f() RETURNS int BEGIN ATOMIC SELECT 1; SELECT CASE WHEN true THEN 2 END; END; y",
			[]string{"1: CREATE FUNCTION f() RETURNS int BEGIN ATOMIC SELECT 1; SELECT CASE WHEN true THEN 2 END; END", "1: y"}},

		{"delimiter", []*Dialect{MySQL}, "a;\nDELIMITER $$\nCREATE PROCEDURE p() BEGIN x; y; END$$\ndelimiter ;\nb;",
			[]string{"1: a", "3: CREATE PROCEDURE p() BEGIN x; y; END", "5: b"}},
		{"slash delimiter", []*Dialect{MySQL}, "DELIMITER //\na; b //\nc//", []string{"2: a; b", "3: c"}},
		{"columns called begin and event", []*Dialect{MySQL}, "CREATE TABLE t (event int, begin int); y", []string{"1: CREATE TABLE t (event int, begin int)", "1: y"}},
		{"routine without a body", []*Dialect{MySQL}, "CREATE TRIGGER t BEFORE INSERT ON a FOR EACH ROW SET x = 1; y",
			[]string{"1: CREATE TRIGGER t BEFORE INSERT ON a FOR EACH ROW SET x = 1", "1: y"}},

		{"trigger", []*Dialect{SQLite}, "create temp trigger t begin a; select case b when c then d end; end; y",
			[]string{"1: create temp trigger t begin a; select case b when c then d end; end", "1: y"}},
		{"trigger at the end of the file", []*Dialect{SQLite}, "CREATE TRIGGER t BEGIN a; END\n", []string{"1: CREATE TRIGGER t BEGIN a; END"}},
		{"drop trigger", []*Dialect{SQLite}, "DROP TRIGGER t; y", []string{"1: DROP TRIGGER t", "1: y"}},
	} {
		for _, d := range tt.dialects {
			list, err := split(tt.src, d, d.transactional)
			var got []string
			for _, s := range list {
				got = append(got, fmt.Sprintf("%d: %s", s.line, s.sql))
			}
			if err != nil || !slices.Equal(got, tt.want) {
				t.Errorf("%s in %s:\n got %q, %v\nwant %q", tt.name, d, got, err, tt.want)
			}
		}
	}
}

func TestSplitErrors(t *testing.T) {
	for _, tt := range []struct {
		dialect   *Dialect
		src, want string
	}{
		{MySQL, "a;\nb 'x;\n", "line 2: ' is not closed"},
		{SQLite, "a;\n\n/* b", "line 3: comment"},
		{Postgres, "f $x$ ; $y$", "line 1: $x$ is not closed"},
		{SQLite, "CREATE TRIGGER t BEGIN a; b;", "line 1: the body"},
		{MySQL, "CREATE PROCEDURE p() BEGIN a; END;", "DELIMITER"},
		{MySQL, "CREATE DEFINER=root@localhost TRIGGER t BEFORE INSERT ON x FOR EACH ROW BEGIN a; END;", "DELIMITER"},
		{MySQL, "DELIMITER\na", "line 1: DELIMITER"},
		{Postgres, "a;\nbegin; b; commit;", "line 2: the file already runs"},
		{SQLite, "COMMIT", "no-transaction"},
		{Postgres, "a; ABORT", "no-transaction"},
	} {
		if list, err := split(tt.src, tt.dialect, tt.dialect.transactional); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s %q: %v, %v; want %q", tt.dialect, tt.src, list, err, tt.want)
		}
	}
	if _, err := split("BEGIN; a; COMMIT", Postgres, false); err != nil {
		t.Errorf("own transaction where none is around: %v", err)
	}
}

func files(kv ...string) fstest.MapFS {
	f := fstest.MapFS{}
	for i := 0; i < len(kv); i += 2 {
		f[kv[i]] = &fstest.MapFile{Data: []byte(kv[i+1])}
	}
	return f
}

func TestLoad(t *testing.T) {
	list, err := Load(files(
		"10_c.up.sql", "c", "2_b.up.sql", "-- migrator:no-transaction\nb", "2_b.down.sql", "b",
		"001_a.up.sql", "a\r\nb\r\n", "README.md", "", "seed/x.sql", "x",
	), Postgres)
	if err != nil || fmt.Sprint(list[0], list[1], list[2]) != "001_a 2_b 10_c" {
		t.Fatalf("%v, %v", list, err)
	}
	if list[1].Up.InTransaction || !list[1].Down.InTransaction {
		t.Error("the directive should apply to its own file")
	}
	unix, _ := Load(files("001_a.up.sql", "a\nb\n"), Postgres)
	if unix[0].Up.Checksum != list[0].Up.Checksum {
		t.Error("line ends change the checksum")
	}
	if bom, err := Load(files("001_a.up.sql", "\ufeffa\nb\n"), Postgres); err != nil || bom[0].Up.Checksum != unix[0].Up.Checksum {
		t.Errorf("a byte order mark changes the file: %v", err)
	}

	for name, bad := range map[string]fstest.MapFS{
		"name like":        files("001_a.sql", "a"),
		"already used":     files("001_a.up.sql", "a", "1_b.up.sql", "b"),
		"no .up.sql":       files("001_a.down.sql", "a"),
		"contains no SQL":  files("001_a.up.sql", "-- TODO\n"),
		"directive":        files("001_a.up.sql", "-- migrator:no-transactoin\na"),
		"002_b.up.sql: li": files("001_a.up.sql", "a", "002_b.up.sql", "'"),
	} {
		if _, err := Load(bad, SQLite); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("want %q: %v", name, err)
		}
	}
}

func TestNextName(t *testing.T) {
	now := time.Date(2026, 12, 25, 23, 0, 0, 0, time.FixedZone("", -6*3600))
	for _, tt := range []struct {
		existing string
		useTime  bool
		want     string
	}{
		{"x.txt", false, "001_add_it"},
		{"009_x.up.sql", false, "010_add_it"},
		{"0999_x.up.sql", false, "1000_add_it"},
		{"20260101000000_x.up.sql", false, "20261226050000_add_it"},
		{"009_x.up.sql", true, "20261226050000_add_it"},
	} {
		if got, err := NextName(files(tt.existing, ""), "add it", tt.useTime, now); got != tt.want || err != nil {
			t.Errorf("after %s: %s, %v; want %s", tt.existing, got, err, tt.want)
		}
	}
	if got, _ := NextName(files("10_x.up.sql", "", "9_y.up.sql", ""), "z", false, now); got != "11_z" {
		t.Errorf("after 9 and 10: %s", got)
	}
	if _, err := NextName(files(), "../x", false, now); err == nil {
		t.Error("a path was accepted as a name")
	}
}

// What is sent to the databases that the tests may not have at hand.
func TestTrackingSQL(t *testing.T) {
	my, pg := MySQL.queries("my`db", "history"), Postgres.queries("public", "history")
	for _, tt := range [][2]string{
		{my.insert, "INSERT INTO `my``db`.`history` (version, name, checksum, dirty) VALUES (?, ?, ?, ?)"},
		{pg.insert, `INSERT INTO "public"."history" (version, name, checksum, dirty) VALUES ($1, $2, $3, $4)`},
		{my.finish, "UPDATE `my``db`.`history` SET dirty = 0, checksum = ?, applied_at = CURRENT_TIMESTAMP WHERE version = ?"},
		{pg.reopen, `UPDATE "public"."history" SET dirty = 1 WHERE version = $1 AND dirty = 0`},
		{pg.remove, `DELETE FROM "public"."history" WHERE version = $1`},
		{my.create, "CREATE TABLE IF NOT EXISTS `my``db`.`history` (\n" +
			"    version    VARCHAR(20)  NOT NULL PRIMARY KEY,\n" +
			"    name       VARCHAR(200) NOT NULL,\n" +
			"    checksum   VARCHAR(64)  NOT NULL,\n" +
			"    dirty      SMALLINT     NOT NULL DEFAULT 0,\n" +
			"    applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP\n) ENGINE=InnoDB"},
	} {
		if tt[0] != tt[1] {
			t.Errorf("got  %s\nwant %s", tt[0], tt[1])
		}
	}
	for _, bad := range []string{"", "a b", "a`b", `a"; DROP TABLE x; --`, "1a", "a.b"} {
		if _, err := New(nil, MySQL, nil, bad); err == nil {
			t.Errorf("table name %q was accepted", bad)
		}
	}
}
