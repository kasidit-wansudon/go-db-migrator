package migrator

import (
	"fmt"
	"slices"
	"strings"
)

// statement is one SQL statement of a file.
type statement struct {
	sql  string
	line int // where it starts
}

// splitter cuts a file into statements, because drivers execute one at a time
// and because an error should name a line. It does not parse SQL. It knows what
// can hide a semicolon: strings, comments, quoted names, dollar quotes, the
// DELIMITER command of the mysql client, and the bodies of SQLite triggers and
// of BEGIN ATOMIC functions in PostgreSQL.
type splitter struct {
	src     string
	dialect *Dialect
	inTx    bool // the runner puts a transaction around the file
	pos     int
	delim   string

	start   int      // of the current statement, -1 before its first token
	words   []string // its bare words, in upper case
	last    [2]string
	body    bool // inside a body that ends with "; END ;"
	results []statement
}

var bodyEnd = [2]string{";", "END"}

func split(src string, d *Dialect, inTx bool) ([]statement, error) {
	s := &splitter{src: src, dialect: d, inTx: inTx, delim: ";", start: -1}
	for s.pos < len(s.src) {
		if err := s.step(); err != nil {
			return nil, err
		}
	}
	err := s.finish(len(s.src))
	return s.results, err
}

func (s *splitter) rest() string { return s.src[s.pos:] }

func (s *splitter) line(pos int) int { return 1 + strings.Count(s.src[:pos], "\n") }

func (s *splitter) errorf(pos int, format string, args ...any) error {
	return fmt.Errorf("line %d: "+format, append([]any{s.line(pos)}, args...)...)
}

func (s *splitter) step() error {
	rest, mysql, postgres := s.rest(), s.dialect == MySQL, s.dialect == Postgres
	c := rest[0]
	switch {
	case strings.HasPrefix(rest, s.delim):
		if s.body && s.last != bodyEnd {
			s.token(";", 1)
			return nil
		}
		err := s.finish(s.pos)
		s.pos += len(s.delim)
		return err
	case c <= ' ':
		s.pos++
	case strings.HasPrefix(rest, "--") && (!mysql || len(rest) == 2 || rest[2] <= ' '), mysql && c == '#':
		s.skipLine()
	case strings.HasPrefix(rest, "/*"):
		return s.comment(postgres)
	case c == '\'', c == '"', c == '`' && !postgres:
		return s.quoted(1, c, mysql && c != '`')
	case postgres && (c == 'e' || c == 'E') && strings.HasPrefix(rest[1:], "'"):
		return s.quoted(2, '\'', true)
	case postgres && c == '$':
		return s.dollar()
	case isWord(c):
		n := 1
		for n < len(rest) && (isWord(rest[n]) || rest[n] == '$') && !strings.HasPrefix(rest[n:], s.delim) {
			n++
		}
		return s.word(strings.ToUpper(rest[:n]), n)
	default:
		s.token(string(c), 1)
	}
	return nil
}

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// token takes n bytes into the current statement.
func (s *splitter) token(t string, n int) {
	if s.start < 0 {
		s.start = s.pos
	}
	s.last = [2]string{s.last[1], t}
	s.pos += n
}

func (s *splitter) word(w string, n int) error {
	if s.dialect == MySQL && s.start < 0 && w == "DELIMITER" {
		begin := s.pos
		s.pos += n
		args := s.pos
		s.skipLine()
		if s.delim = strings.TrimSpace(s.src[args:s.pos]); s.delim == "" {
			return s.errorf(begin, "DELIMITER without a delimiter")
		}
		return nil
	}
	previous := s.last[1]
	s.token(w, n)
	s.words = append(s.words, w)
	switch {
	case s.dialect == SQLite && w == "TRIGGER":
		s.body = s.body || slices.Equal(s.words, []string{"CREATE", "TRIGGER"}) ||
			len(s.words) == 3 && s.words[0] == "CREATE" && (s.words[1] == "TEMP" || s.words[1] == "TEMPORARY")
	case s.dialect == Postgres && w == "ATOMIC" && previous == "BEGIN":
		s.body = true
	}
	return nil
}

func (s *splitter) skipLine() {
	if n := strings.IndexByte(s.rest(), '\n'); n >= 0 {
		s.pos += n + 1
	} else {
		s.pos = len(s.src)
	}
}

func (s *splitter) comment(nested bool) error {
	begin, depth := s.pos, 1
	s.pos += 2
	for depth > 0 {
		switch rest := s.rest(); {
		case rest == "":
			return s.errorf(begin, "comment is not closed")
		case strings.HasPrefix(rest, "*/"):
			depth--
			s.pos += 2
		case nested && strings.HasPrefix(rest, "/*"):
			depth++
			s.pos += 2
		default:
			s.pos++
		}
	}
	// To MySQL, /*!50100 ... */ is not a comment.
	if s.dialect == MySQL && s.src[begin+2] == '!' && s.start < 0 {
		s.start = begin
	}
	return nil
}

// quoted takes a string or name whose text starts after prefix bytes. A doubled
// quote looks like the end and a new string, which comes to the same.
func (s *splitter) quoted(prefix int, quote byte, backslash bool) error {
	begin := s.pos
	s.token("'", prefix)
	for s.pos < len(s.src) {
		c := s.src[s.pos]
		s.pos++
		switch {
		case c == quote:
			return nil
		case c == '\\' && backslash && s.pos < len(s.src):
			s.pos++
		}
	}
	return s.errorf(begin, "%c is not closed", quote)
}

// dollar takes $$ ... $$ or $tag$ ... $tag$, or the $ of a parameter like $1.
func (s *splitter) dollar() error {
	rest := s.rest()
	n := 1
	for n < len(rest) && isWord(rest[n]) {
		n++
	}
	if n == len(rest) || rest[n] != '$' || rest[1] >= '0' && rest[1] <= '9' {
		s.token("$", 1)
		return nil
	}
	tag := rest[:n+1]
	end := strings.Index(rest[len(tag):], tag)
	if end < 0 {
		return s.errorf(s.pos, "%s is not closed", tag)
	}
	s.token("'", len(tag)+end+len(tag))
	return nil
}

// finish ends the current statement before end.
func (s *splitter) finish(end int) error {
	start, words, open := s.start, s.words, s.body && s.last != bodyEnd
	s.start, s.words, s.last, s.body = -1, nil, [2]string{}, false
	if start < 0 {
		return nil // nothing but comments
	}
	if open {
		return s.errorf(start, "the body does not end with END;")
	}
	if s.dialect == MySQL && s.delim == ";" && isRoutine(words) {
		return s.errorf(start, "a body with BEGIN needs DELIMITER, as in the mysql client")
	}
	if s.inTx && len(words) > 0 && slices.Contains([]string{"BEGIN", "START", "COMMIT", "ROLLBACK", "END", "ABORT"}, words[0]) {
		return s.errorf(start, "%w", errOwnTransaction)
	}
	s.results = append(s.results, statement{sql: strings.TrimSpace(s.src[start:end]), line: s.line(start)})
	return nil
}

// isRoutine recognises the first part of a MySQL routine that was cut at a
// semicolon inside its body. A table may well have a column called begin.
func isRoutine(words []string) bool {
	if len(words) == 0 || words[0] != "CREATE" || !slices.Contains(words, "BEGIN") {
		return false
	}
	for _, w := range words {
		switch w {
		case "PROCEDURE", "FUNCTION", "TRIGGER", "EVENT":
			return true
		case "TABLE", "VIEW", "INDEX", "DATABASE", "SCHEMA", "USER":
			return false
		}
	}
	return false
}
