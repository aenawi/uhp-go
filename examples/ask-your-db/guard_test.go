package main

import (
	"strings"
	"testing"
)

func TestCheckSQLAllows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, sql string }{
		{"a select", "SELECT 1"},
		{"lower case", "select region, sum(total) from orders group by region"},
		{"one trailing semicolon", "SELECT 1;"},
		{"semicolons and comments after it", "SELECT 1; ; -- done\n/* really */"},
		{"a ; inside a string", "SELECT 'a;b' AS s"},
		{"a DELETE inside a string", "SELECT 'DELETE FROM orders' AS s"},
		{"a doubled quote inside a string", "SELECT 'it''s; fine' AS s"},
		{"a ; inside a quoted name", `SELECT 1 AS "a;b"`},
		{"a doubled quote inside a quoted name", `SELECT 1 AS "say ""hi"";"`},
		{"a backquoted name", "SELECT 1 AS `x;y`"},
		{"a bracketed name", "SELECT 1 AS [x;y]"},
		{"a ; inside a line comment", "SELECT 1 -- ; DELETE FROM orders\n"},
		{"a ; inside a block comment", "SELECT 1 /* ; DELETE FROM orders */"},
		{"a leading comment", "-- revenue by region\nSELECT 1"},
		{"a leading block comment", "/* the headline */ SELECT 1"},
		{"a block comment never closed", "SELECT 1 /* trailing"},
		{"a line comment with no newline", "SELECT 1 -- trailing"},
		{"a with", "WITH q AS (SELECT 1 AS n) SELECT n FROM q"},
		{"a recursive with", "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 10) SELECT i FROM c"},
		{"two ctes and nested parentheses", "WITH a AS (SELECT (1 + (2)) AS n), b(m) AS (SELECT n FROM a WHERE n IN (SELECT 3)) SELECT m FROM b"},
		{"a materialized cte", "WITH a AS MATERIALIZED (SELECT 1) SELECT * FROM a"},
		{"a not materialized cte", "WITH a AS NOT MATERIALIZED (SELECT 1) SELECT * FROM a"},
		{"a quoted cte name", `WITH "my cte" AS (SELECT 1) SELECT * FROM "my cte"`},
		{"replace as a function", "SELECT replace(name, 'a', 'b') FROM customers"},
		{"a word that merely contains pragma", "SELECT 1 AS pragmatic"},
		{"pragma inside a string", "SELECT 'PRAGMA query_only = 0; ATTACH' AS s"},
		{"a blob literal", "SELECT x'00ff' AS b"},
		{"a name in another script", "SELECT 1 AS ventes_€, 2 AS 売上"},
		{"numbers of every shape", "SELECT 1, 2.5, .5, 1e3, 0x1F, 1_000"},
		{"a date function", "SELECT strftime('%Y-%m', ordered_at) AS month FROM orders"},
		{"parameters, which the guard has no reason to refuse", "SELECT ?, ?1, :name, @name, $name, #name"},
		{"a byte order mark first, which SQLite skips", "\xEF\xBB\xBFSELECT 1"},
		{"a byte order mark inside a name, where it is part of the name", "SELECT 1 AS a\xEF\xBB\xBFb"},
		{"a cte named with a string, as SQLite allows", "WITH 'x' AS (SELECT 1 AS n) SELECT n FROM x"},
		{"a Tcl parameter", "SELECT $a::b(c)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkSQL(tc.sql); err != nil {
				t.Errorf("checkSQL(%q) = %v, want it allowed", tc.sql, err)
			}
		})
	}
}

func TestCheckSQLRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, sql, want string }{
		{"nothing", "", "empty"},
		{"only a comment", "-- nothing here", "empty"},
		{"only semicolons", " ; ; ", "empty"},
		{"a delete", "DELETE FROM orders", "starts with DELETE"},
		{"an update", "update orders set total = 0", "starts with UPDATE"},
		{"an insert", "INSERT INTO orders DEFAULT VALUES", "starts with INSERT"},
		{"a replace", "REPLACE INTO orders (id) VALUES (1)", "starts with REPLACE"},
		{"a drop", "DROP TABLE orders", "starts with DROP"},
		{"a create", "CREATE TABLE x (a)", "starts with CREATE"},
		{"a vacuum into", "VACUUM INTO '/tmp/copy.db'", "starts with VACUUM"},
		{"values", "VALUES (1), (2)", "starts with VALUES"},
		{"explain", "EXPLAIN SELECT 1", "starts with EXPLAIN"},
		{"a delete after a comment", "-- harmless\nDELETE FROM orders", "starts with DELETE"},
		{"a delete after a block comment", "/* SELECT */ DELETE FROM orders", "starts with DELETE"},
		{"a second statement", "SELECT 1; DELETE FROM orders", "this is 2"},
		{"a second select", "SELECT 1; SELECT 2", "this is 2"},
		{"a second statement after a string with a ;", "SELECT 'a;b'; DROP TABLE orders", "this is 2"},
		{"a second statement after a closed comment", "SELECT 1 /* ; */; DELETE FROM orders", "this is 2"},
		{"a second statement after a line comment", "SELECT 1 -- x\n; DELETE FROM orders", "this is 2"},
		{"a with that ends in delete", "WITH old AS (SELECT id FROM orders) DELETE FROM orders WHERE id IN old", "leads to DELETE"},
		{"a with that ends in update", "WITH x AS (SELECT 1) UPDATE orders SET total = 0", "leads to UPDATE"},
		{"a with that ends in insert", "WITH x AS (SELECT 1) INSERT INTO orders SELECT * FROM x", "leads to INSERT"},
		{"a recursive with that ends in delete", "WITH RECURSIVE x(n) AS (SELECT 1) DELETE FROM orders", "leads to DELETE"},
		{"a with whose body hides a select", "WITH x AS (SELECT 1), y AS (SELECT 2) REPLACE INTO orders (id) VALUES (1)", "leads to REPLACE"},
		{"a with that ends in values", "WITH x AS (SELECT 1) VALUES (1)", "leads to VALUES"},
		{"a with that never closes", "WITH x AS (SELECT 1 SELECT 2", "never closed"},
		{"a with without as", "WITH x (SELECT 1) SELECT 2", "expected AS"},
		{"a with with nothing after it", "WITH x AS (SELECT 1)", "nothing follows"},
		{"pragma", "PRAGMA query_only = 0", "PRAGMA is not allowed"},
		{"pragma in lower case", "pragma table_info(orders)", "PRAGMA is not allowed"},
		{"a pragma function", "SELECT file FROM pragma_database_list", "pragma_database_list is not allowed"},
		{"a pragma function in capitals", "SELECT * FROM PRAGMA_TABLE_INFO('orders')", "not allowed"},
		{"a quoted pragma function", `SELECT * FROM "pragma_table_info"('orders')`, "pragma_table_info is not allowed"},
		{"attach", "ATTACH DATABASE '/tmp/x.db' AS x", "ATTACH is not allowed"},
		{"attach in a select", "SELECT 1 FROM attach", "ATTACH is not allowed"},
		{"detach", "DETACH x", "DETACH is not allowed"},
		{"a string never closed", "SELECT 'oops", "string is never closed"},
		{"a quoted name never closed", `SELECT "oops`, "quoted name is never closed"},
		{"a bracket never closed", "SELECT [oops", "a ] is missing"},
		{"a parenthesis first", "(SELECT 1)", `starts with "("`},
		// SQLite reads $a(…) as one parameter, whatever is inside, so the
		// comment, the string and the quoted names here are not what they
		// look like, and each hides a second statement only from a check that
		// reads them as SQLite does not.
		{"a line comment inside a Tcl parameter", "SELECT $a(--) ; DELETE FROM orders", "this is 2"},
		{"a block comment inside a Tcl parameter", "SELECT $a(/*) ; DELETE FROM orders", "this is 2"},
		// Read as a string or a quoted name, the quote in the parameter would
		// pair with the last one and swallow the DELETE.
		{"a string inside a Tcl parameter", "SELECT @a(') ; DELETE FROM orders ; SELECT 1 AS '", "string is never closed"},
		{"a quoted name inside a Tcl parameter", "SELECT :a(\") ; DELETE FROM orders ; SELECT 1 AS \"", "quoted name is never closed"},
		{"a bracket inside a Tcl parameter", "SELECT #a([) ; DELETE FROM orders ; SELECT ]", "this is 3"},
		{"a Tcl parameter never closed", "SELECT $a(oops", "SQLite cannot read"},
		{"a parameter with no name", "SELECT @", "SQLite cannot read"},
		{"a NUL", "SELECT 1\x00; DELETE FROM orders", "NUL"},
		// SQLite takes a string for a name where a name is expected.
		{"a pragma function named with a string", "SELECT file FROM 'pragma_database_list'", "pragma_database_list is not allowed"},
		{"a pragma function named with a string and called", "SELECT name FROM 'pragma_table_info'('orders')", "not allowed"},
		{"a pragma function named with a string after a schema", "SELECT file FROM main . 'pragma_database_list'", "not allowed"},
		// SQLite skips a byte order mark at the start of a token, and every
		// byte of one is otherwise a name byte.
		{"a pragma function behind a byte order mark", "SELECT file FROM \xEF\xBB\xBFpragma_database_list", "not allowed"},
		{"a second statement behind a byte order mark", "SELECT \xEF\xBB\xBF$a(--) ; DELETE FROM orders", "this is 2"},
		{"pragma behind a byte order mark", "\xEF\xBB\xBFPRAGMA query_only = 0", "PRAGMA is not allowed"},
		// SQLite matches keywords in ASCII: this is a name to it, not SELECT.
		{"a keyword spelled with a letter that folds to ASCII", "\u017fELECT 1", "starts with \u017fELECT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSQL(tc.sql)
			if err == nil {
				t.Fatalf("checkSQL(%q) = nil, want a refusal", tc.sql)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("checkSQL(%q) = %q, want it to say %q", tc.sql, err, tc.want)
			}
		})
	}
}

func TestLexSQLKeepsWhatQuotesHold(t *testing.T) {
	t.Parallel()
	toks, err := lexSQL(`SELECT 'it''s', "a ""b""", [c d], x -- gone` + "\n" + `/* gone */ ;`)
	if err != nil {
		t.Fatal(err)
	}
	want := []token{
		{tokWord, "SELECT"}, {tokString, "it's"}, {tokPunct, ","},
		{tokQuotedName, `a "b"`}, {tokPunct, ","}, {tokQuotedName, "c d"}, {tokPunct, ","},
		{tokWord, "x"}, {tokPunct, ";"},
	}
	if len(toks) != len(want) {
		t.Fatalf("got %d tokens %v, want %v", len(toks), toks, want)
	}
	for i := range want {
		if toks[i] != want[i] {
			t.Errorf("token %d = %v, want %v", i, toks[i], want[i])
		}
	}
}
