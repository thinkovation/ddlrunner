package main

import (
	"regexp"
	"strings"
)

// Dialect controls how a script is split into individual statements.
type Dialect int

const (
	// DialectPostgres splits on ';' and understands $tag$ dollar quoting and E'' strings.
	DialectPostgres Dialect = iota
	// DialectMySQL splits on ';' (or a custom DELIMITER), understands backticks and '#' comments.
	DialectMySQL
	// DialectSQLServer splits only on GO batch separators, like sqlcmd/SSMS.
	DialectSQLServer
)

var goLine = regexp.MustCompile(`(?i)^go\s*;?$`)

// SplitStatements breaks a script into statements, ignoring delimiters that
// appear inside string literals, quoted identifiers, comments or dollar-quoted
// bodies. Fragments that contain only comments/whitespace are dropped.
func SplitStatements(script string, d Dialect) []string {
	var (
		stmts     []string
		buf       strings.Builder
		hasCode   bool
		delim     = ";"
		lineStart = true
		n         = len(script)
	)
	flush := func() {
		if s := strings.TrimSpace(buf.String()); hasCode && s != "" {
			stmts = append(stmts, s)
		}
		buf.Reset()
		hasCode = false
	}
	emit := func(s string, code bool) {
		buf.WriteString(s)
		hasCode = hasCode || code
	}

	for i := 0; i < n; {
		// Client-side directives that must occupy a whole line.
		if lineStart {
			lineStart = false
			end := strings.IndexByte(script[i:], '\n')
			if end < 0 {
				end = n
			} else {
				end += i
			}
			line := strings.TrimSpace(script[i:end])
			if d == DialectSQLServer && goLine.MatchString(line) {
				flush()
				i = end
				continue
			}
			if d == DialectMySQL && len(line) > 10 && strings.EqualFold(line[:10], "DELIMITER ") {
				if nd := strings.TrimSpace(line[10:]); nd != "" {
					delim = nd
				}
				i = end
				continue
			}
		}

		c := script[i]
		rest := script[i:]
		switch {
		case c == '\n':
			buf.WriteByte(c)
			lineStart = true
			i++

		case strings.HasPrefix(rest, "--") || (d == DialectMySQL && c == '#'):
			j := strings.IndexByte(rest, '\n')
			if j < 0 {
				j = len(rest)
			}
			emit(rest[:j], false)
			i += j

		case strings.HasPrefix(rest, "/*"):
			j := strings.Index(rest[2:], "*/")
			if j < 0 {
				j = len(rest)
			} else {
				j += 4
			}
			// MySQL executable comments (/*! ... */) are real code.
			emit(rest[:j], d == DialectMySQL && strings.HasPrefix(rest, "/*!"))
			i += j

		case c == '\'':
			bs := d == DialectMySQL ||
				(d == DialectPostgres && i > 0 && (script[i-1] == 'E' || script[i-1] == 'e') &&
					(i < 2 || !isIdentByte(script[i-2])))
			j := scanQuoted(rest, '\'', bs)
			emit(rest[:j], true)
			i += j

		case c == '"':
			j := scanQuoted(rest, '"', d == DialectMySQL)
			emit(rest[:j], true)
			i += j

		case c == '`' && d == DialectMySQL:
			j := scanQuoted(rest, '`', false)
			emit(rest[:j], true)
			i += j

		case c == '[' && d == DialectSQLServer:
			j := scanQuoted(rest, ']', false)
			emit(rest[:j], true)
			i += j

		case c == '$' && d == DialectPostgres && (i == 0 || !isIdentByte(script[i-1])) && dollarTag(rest) != "":
			tag := dollarTag(rest)
			j := strings.Index(rest[len(tag):], tag)
			if j < 0 {
				j = len(rest)
			} else {
				j += 2 * len(tag)
			}
			emit(rest[:j], true)
			i += j

		case d != DialectSQLServer && strings.HasPrefix(rest, delim):
			flush()
			i += len(delim)

		default:
			if c != ' ' && c != '\t' && c != '\r' {
				hasCode = true
			}
			buf.WriteByte(c)
			i++
		}
	}
	flush()
	return stmts
}

// scanQuoted returns the length of the quoted token at the start of s
// (s[0] is the opening quote). A doubled closing char is an escape.
func scanQuoted(s string, closing byte, backslash bool) int {
	for j := 1; j < len(s); j++ {
		switch {
		case backslash && s[j] == '\\':
			j++
		case s[j] == closing:
			if j+1 < len(s) && s[j+1] == closing {
				j++
				continue
			}
			return j + 1
		}
	}
	return len(s)
}

// dollarTag returns the opening dollar-quote tag ($$ or $name$) at the start of s.
func dollarTag(s string) string {
	if len(s) < 2 || s[0] != '$' {
		return ""
	}
	if s[1] >= '0' && s[1] <= '9' { // $1 is a positional parameter
		return ""
	}
	j := 1
	for j < len(s) && isIdentByte(s[j]) {
		j++
	}
	if j < len(s) && s[j] == '$' {
		return s[:j+1]
	}
	return ""
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= 0x80 ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// TransactionControl reports the transaction-control command in a statement
// (e.g. "COMMIT", "ROLLBACK", "BEGIN TRANSACTION"), or "" if there is none.
// Such commands would end DDL Runner's own transaction early, so they are
// rejected in transaction and dry-run modes.
//
// Postgres/MySQL: only the statement's leading keyword matters; COMMIT inside a
// function body is quoted ($$…$$) or belongs to a CREATE statement.
// SQL Server: a batch may hold several statements, so the whole batch is
// scanned, except CREATE/ALTER PROCEDURE/FUNCTION/TRIGGER batches, which only
// define code.
func TransactionControl(stmt string, d Dialect) string {
	words := sqlWords(stmt, d)
	if len(words) == 0 {
		return ""
	}
	at := func(i int) string {
		if i < len(words) {
			return words[i]
		}
		return ""
	}
	if d != DialectSQLServer {
		switch w := words[0]; w {
		case "COMMIT", "END", "ABORT":
			return w
		case "ROLLBACK":
			if at(1) == "TO" { // ROLLBACK TO SAVEPOINT keeps the transaction open
				return ""
			}
			return w
		case "BEGIN":
			if d == DialectMySQL || at(1) == "" || at(1) == "TRANSACTION" || at(1) == "WORK" || at(1) == "ISOLATION" || at(1) == "READ" {
				return w
			}
		case "START":
			if at(1) == "TRANSACTION" {
				return "START TRANSACTION"
			}
		case "PREPARE":
			if at(1) == "TRANSACTION" {
				return "PREPARE TRANSACTION"
			}
		}
		return ""
	}
	// SQL Server
	first := 0
	if words[0] == "CREATE" || words[0] == "ALTER" {
		first = 1
		if at(1) == "OR" && at(2) == "ALTER" {
			first = 3
		}
		switch at(first) {
		case "PROC", "PROCEDURE", "FUNCTION", "TRIGGER":
			return ""
		}
	}
	for i, w := range words {
		switch w {
		case "COMMIT", "ROLLBACK":
			return w
		case "BEGIN":
			if n := at(i + 1); n == "TRAN" || n == "TRANSACTION" || n == "DISTRIBUTED" {
				return "BEGIN " + n
			}
		}
	}
	return ""
}

// sqlWords returns the upper-cased words of a statement, skipping comments,
// string literals and quoted identifiers.
func sqlWords(s string, d Dialect) []string {
	var words []string
	for i := 0; i < len(s); {
		c := s[i]
		rest := s[i:]
		switch {
		case strings.HasPrefix(rest, "--") || (d == DialectMySQL && c == '#'):
			if j := strings.IndexByte(rest, '\n'); j >= 0 {
				i += j
			} else {
				i = len(s)
			}
		case strings.HasPrefix(rest, "/*"):
			if j := strings.Index(rest[2:], "*/"); j >= 0 {
				i += j + 4
			} else {
				i = len(s)
			}
		case c == '\'' || c == '"' || (c == '`' && d == DialectMySQL):
			i += scanQuoted(rest, c, d == DialectMySQL && c != '`')
		case c == '[' && d == DialectSQLServer:
			i += scanQuoted(rest, ']', false)
		case c == '$' && d == DialectPostgres && dollarTag(rest) != "":
			tag := dollarTag(rest)
			if j := strings.Index(rest[len(tag):], tag); j >= 0 {
				i += j + 2*len(tag)
			} else {
				i = len(s)
			}
		case isIdentByte(c) && !(c >= '0' && c <= '9'):
			j := i
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			words = append(words, strings.ToUpper(s[i:j]))
			i = j
		default:
			i++
		}
	}
	return words
}
