package main

import (
	"errors"
	"fmt"
	"strings"
)

// checkSQL says why a query from dashboard.json may not run, or returns nil
// when it may.
//
// The agent wrote the query, and the agent read whatever it was shown, so the
// query is untrusted text. The rule is short: one statement, a SELECT,
// optionally with WITH in front of it, and no PRAGMA, ATTACH or DETACH
// anywhere. Everything is decided on tokens, never on the raw text, so a ";"
// or a "DELETE" inside a string, a quoted name or a comment is just text.
//
// This is the first of two locks. The second is the connection itself, opened
// read-only with query_only set and ATTACH limited to zero databases (see
// openReadOnly), so a statement that got past this check would still be
// refused by SQLite. The check is still needed: the driver runs every
// statement in the text it is given, so "SELECT 1; DELETE FROM orders" would
// reach the DELETE, and only the read-only connection would stop it. A reason
// written here also goes back to the agent, which can fix a query it can
// understand the refusal of.
func checkSQL(query string) error {
	if strings.IndexByte(query, 0) >= 0 {
		// SQLite stops reading at one, and a check that reads past it is
		// checking text the database will not see.
		return errors.New("a query cannot contain a NUL character")
	}
	toks, err := lexSQL(query)
	if err != nil {
		return err
	}

	var stmts [][]token
	var cur []token
	for _, t := range toks {
		if t.kind == tokPunct && t.text == ";" {
			if len(cur) > 0 {
				stmts = append(stmts, cur)
			}
			cur = nil
			continue
		}
		cur = append(cur, t)
	}
	if len(cur) > 0 {
		stmts = append(stmts, cur)
	}
	switch len(stmts) {
	case 0:
		return errors.New("the query is empty")
	case 1:
	default:
		return fmt.Errorf("a query must be one statement, and this is %d: "+
			"remove every ; that is not inside a string", len(stmts))
	}
	stmt := stmts[0]

	for _, t := range stmt {
		if err := forbidden(t); err != nil {
			return err
		}
	}

	switch first := stmt[0]; {
	case first.is("SELECT"):
		return nil
	case first.is("WITH"):
		main, err := afterWith(stmt)
		if err != nil {
			return err
		}
		if !main.is("SELECT") {
			return fmt.Errorf("a WITH must lead to a SELECT, and this one leads to %s, which is not allowed: "+
				"the database is read-only", tokenName(main))
		}
		return nil
	default:
		return fmt.Errorf("a query must be a SELECT, optionally starting with WITH, and this one starts with %s",
			tokenName(first))
	}
}

// forbidden refuses the words that have no place in a dashboard query even
// where SQLite would accept them.
//
// PRAGMA and the pragma_ table-valued functions read the connection's
// settings and the database's surroundings: pragma_database_list returns the
// file's full path, which the agent is never told. ATTACH and DETACH would
// open other database files. Checking every name, not just the first word,
// is what catches "SELECT * FROM pragma_database_list". The prefix is checked
// in quoted names and in strings as well, because SQLite takes either for a
// name where a name is expected: "SELECT file FROM 'pragma_database_list'"
// returns the path just as the bare word does.
func forbidden(t token) error {
	switch t.kind {
	case tokWord:
		for _, w := range []string{"PRAGMA", "ATTACH", "DETACH"} {
			if t.is(w) {
				return fmt.Errorf("%s is not allowed in a dashboard query", w)
			}
		}
	case tokQuotedName, tokString:
	default:
		return nil
	}
	if strings.HasPrefix(asciiLower(t.text), "pragma_") {
		return fmt.Errorf("%s is not allowed: no pragma functions in a dashboard query", t.text)
	}
	return nil
}

// afterWith reads the common table expressions of a statement that starts
// with WITH, and returns the first token of the statement they lead to.
//
//	WITH [RECURSIVE] name [(columns)] AS [[NOT] MATERIALIZED] (select) [, …] <statement>
//
// It is read by its grammar rather than by searching for the first SELECT,
// because a SELECT is exactly what every CTE body contains: "WITH x AS
// (SELECT 1) DELETE FROM orders" has a SELECT in it, and leads to a DELETE.
// Anything that does not fit the grammar is refused, since SQLite would refuse
// it too.
func afterWith(stmt []token) (token, error) {
	i := 1
	if i < len(stmt) && stmt[i].is("RECURSIVE") {
		i++
	}
	for {
		if i >= len(stmt) || (stmt[i].kind != tokWord && stmt[i].kind != tokQuotedName && stmt[i].kind != tokString) {
			return token{}, errors.New("cannot read the WITH clause: expected the name of a common table expression")
		}
		name := stmt[i].text
		i++
		if i < len(stmt) && stmt[i].isPunct("(") {
			end, err := closing(stmt, i)
			if err != nil {
				return token{}, err
			}
			i = end + 1
		}
		if i >= len(stmt) || !stmt[i].is("AS") {
			return token{}, fmt.Errorf("cannot read the WITH clause: expected AS after %s", name)
		}
		i++
		if i < len(stmt) && stmt[i].is("NOT") {
			i++
			if i >= len(stmt) || !stmt[i].is("MATERIALIZED") {
				return token{}, fmt.Errorf("cannot read the WITH clause: expected MATERIALIZED after NOT in %s", name)
			}
			i++
		} else if i < len(stmt) && stmt[i].is("MATERIALIZED") {
			i++
		}
		if i >= len(stmt) || !stmt[i].isPunct("(") {
			return token{}, fmt.Errorf("cannot read the WITH clause: expected ( after AS in %s", name)
		}
		end, err := closing(stmt, i)
		if err != nil {
			return token{}, err
		}
		i = end + 1
		if i < len(stmt) && stmt[i].isPunct(",") {
			i++
			continue
		}
		break
	}
	if i >= len(stmt) {
		return token{}, errors.New("cannot read the WITH clause: nothing follows it")
	}
	return stmt[i], nil
}

// closing finds the parenthesis that closes the one at open.
func closing(stmt []token, open int) (int, error) {
	depth := 0
	for i := open; i < len(stmt); i++ {
		switch {
		case stmt[i].isPunct("("):
			depth++
		case stmt[i].isPunct(")"):
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return 0, errors.New("a parenthesis is never closed")
}

// tokenName names a token for a refusal: the word itself, or what kind of
// thing it is.
func tokenName(t token) string {
	switch t.kind {
	case tokWord:
		return asciiUpper(t.text)
	case tokString:
		return "a string"
	case tokQuotedName:
		return "a quoted name"
	case tokNumber:
		return "a number"
	default:
		return fmt.Sprintf("%q", t.text)
	}
}

type tokKind int

const (
	tokWord       tokKind = iota // a bare name or keyword: SELECT, orders, count
	tokQuotedName                // "name", `name` or [name]; text is the name inside
	tokString                    // 'text'; text is the literal's content
	tokNumber                    // 42, 3.5, 0x1F
	tokParam                     // a parameter: ?1, :name, @name, $name, $name(anything)
	tokPunct                     // one character: ( ) , ; . and the operators
)

type token struct {
	kind tokKind
	text string
}

// is reports whether t is the keyword word. SQLite compares keywords in ASCII
// only, so this does too: "ſELECT", with a long s, is a name to SQLite, and
// to strings.EqualFold it would be SELECT.
func (t token) is(word string) bool {
	return t.kind == tokWord && asciiLower(t.text) == asciiLower(word)
}

// asciiLower lowers A to Z and leaves every other byte alone, which is how
// SQLite matches keywords and the names of functions.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// asciiUpper is asciiLower the other way, for naming a keyword in a refusal.
func asciiUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

func (t token) isPunct(p string) bool { return t.kind == tokPunct && t.text == p }

// lexSQL splits SQLite text into tokens, leaving out whitespace and comments.
//
// It follows SQLite's own tokenizer wherever text could hide from one and not
// the other: a check that took something for a comment or a string where
// SQLite reads code would pass whatever came after it. Inside a string, a
// quote written twice stands for one quote, and the same goes for the double
// quote and the backquote inside a quoted name. A [name] has no escape at all.
// Two dashes run to the end of the line, and /* runs to */ or to the end of
// the text, which SQLite allows. A parameter is read the way SQLite reads one,
// which matters for the one form that can hold anything (see paramEnd). A
// string, a quoted name or a parameter that SQLite could not read is an error,
// because guessing where it ends is how a check and a database come to
// disagree.
func lexSQL(s string) ([]token, error) {
	var toks []token
	for i := 0; i < len(s); {
		if next, skipped := skipSpace(s, i); skipped {
			i = next
			continue
		}
		t, next, err := lexToken(s, i)
		if err != nil {
			return nil, err
		}
		toks = append(toks, t)
		i = next
	}
	return toks, nil
}

// skipSpace steps over the whitespace or the comment at s[i], if there is
// one there.
//
// Whitespace is SQLite's own set at the start of a token: space, tab,
// newline, form feed and carriage return, and the UTF-8 byte order mark,
// which SQLite skips there as well. Every byte of a BOM is also a name byte,
// so without it here "\xEF\xBB\xBFpragma_database_list" would be one name
// to this check and a pragma function to SQLite. A vertical tab is not
// whitespace to SQLite, which refuses it.
func skipSpace(s string, i int) (int, bool) {
	switch rest := s[i:]; {
	case strings.IndexByte(" \t\n\f\r", s[i]) >= 0:
		return i + 1, true
	case strings.HasPrefix(rest, "\xEF\xBB\xBF"):
		return i + 3, true
	case strings.HasPrefix(rest, "--"):
		if end := strings.IndexByte(rest, '\n'); end >= 0 {
			return i + end + 1, true
		}
		return len(s), true
	case strings.HasPrefix(rest, "/*"):
		if end := strings.Index(rest[2:], "*/"); end >= 0 {
			return i + 2 + end + 2, true
		}
		return len(s), true
	}
	return i, false
}

// lexToken reads the token that starts at s[i], and returns where it ends.
func lexToken(s string, i int) (token, int, error) {
	c := s[i]
	switch {
	case c == '\'':
		text, next, ok := quoted(s, i, c)
		if !ok {
			return token{}, 0, errors.New("a string is never closed: a ' is missing")
		}
		return token{tokString, text}, next, nil
	case c == '"' || c == '`':
		text, next, ok := quoted(s, i, c)
		if !ok {
			return token{}, 0, fmt.Errorf("a quoted name is never closed: a %c is missing", c)
		}
		return token{tokQuotedName, text}, next, nil
	case c == '[':
		end := strings.IndexByte(s[i+1:], ']')
		if end < 0 {
			return token{}, 0, errors.New("a quoted name is never closed: a ] is missing")
		}
		return token{tokQuotedName, s[i+1 : i+1+end]}, i + end + 2, nil
	case c == '$' || c == '@' || c == ':' || c == '#':
		end, ok := paramEnd(s, i)
		if !ok {
			return token{}, 0, fmt.Errorf("SQLite cannot read %q", clip(s[i:end], 30))
		}
		return token{tokParam, s[i:end]}, end, nil
	case isDigit(c) || (c == '.' && i+1 < len(s) && isDigit(s[i+1])):
		j := scan(s, i+1, func(b byte) bool { return isWordByte(b) || b == '.' })
		return token{tokNumber, s[i:j]}, j, nil
	case isWordStart(c):
		j := scan(s, i+1, isWordByte)
		return token{tokWord, s[i:j]}, j, nil
	}
	return token{tokPunct, s[i : i+1]}, i + 1, nil
}

// paramEnd finds where a parameter that starts at s[i] ends: $name, @name,
// :name or #name, by SQLite's own rule, and reports whether SQLite could read
// it.
//
// The rule is why parameters are not left to the word and punctuation cases.
// Tcl's form, $name(anything), takes every character up to a space or a ")"
// into the one token, so "$a(--)" is a parameter to SQLite. Read as a "$", an
// "a", a "(" and then a comment, it would hide whatever followed from the
// check, and not from the database: "SELECT $a(--) ; DELETE FROM orders" is
// two statements.
func paramEnd(s string, i int) (int, bool) {
	n := 0 // name characters seen
	j := i + 1
	for j < len(s) {
		c := s[j]
		switch {
		case isWordByte(c):
			n++
			j++
		case c == '(' && n > 0:
			j++
			for j < len(s) && strings.IndexByte(" \t\n\r\f\v", s[j]) < 0 && s[j] != ')' {
				j++
			}
			if j < len(s) && s[j] == ')' {
				return j + 1, true
			}
			return j, false
		case c == ':' && j+1 < len(s) && s[j+1] == ':':
			j += 2
		default:
			return j, n > 0
		}
	}
	return j, n > 0
}

// scan returns where the run of bytes from s[i] that match ends.
func scan(s string, i int, match func(byte) bool) int {
	for i < len(s) && match(s[i]) {
		i++
	}
	return i
}

// quoted reads a quoted run starting at s[start], where a doubled quote stands
// for one, and returns what it holds and where it ends.
func quoted(s string, start int, q byte) (string, int, bool) {
	var b strings.Builder
	for i := start + 1; i < len(s); i++ {
		if s[i] != q {
			b.WriteByte(s[i])
			continue
		}
		if i+1 < len(s) && s[i+1] == q {
			b.WriteByte(q)
			i++
			continue
		}
		return b.String(), i + 1, true
	}
	return "", 0, false
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// isWordStart and isWordByte follow SQLite: letters, digits after the first,
// _ and $, and every byte of a UTF-8 sequence, so a name in any script is one
// word.
func isWordStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

func isWordByte(c byte) bool { return isWordStart(c) || isDigit(c) || c == '$' }
