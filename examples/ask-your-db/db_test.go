package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testNow is the day every sample database in these tests is made on, so
// that their rows are the same on every run.
var testNow = time.Date(2026, time.November, 28, 15, 4, 5, 0, time.UTC)

// sampleTemplate is the sample shop, made once per test binary: making it
// is the slowest thing these tests do, and under -race it is slow enough to
// matter. Each test gets a copy of its own.
var sampleTemplate = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "ask-your-db-sample-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "shop.db")
	if _, err := writeSample(context.Background(), path, 1, testNow); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

// sampleDB copies the sample shop into a fresh directory and returns its
// path, for a test to read and change as it likes.
func sampleDB(t *testing.T) string {
	t.Helper()
	data, err := sampleTemplate()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "shop.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func openTestDB(t *testing.T, path string) *database {
	t.Helper()
	d, err := openReadOnly(path, 1000, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// change writes to the sample database the way another program on the same
// machine would, while ask-your-db has it open read-only.
func change(t *testing.T, path, statement string) {
	t.Helper()
	w, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

func addOrder(t *testing.T, path string) {
	t.Helper()
	change(t, path, `INSERT INTO orders (customer_id, product_id, quantity, unit_price, ordered_at, status)
		VALUES (1, 1, 1, 24, '2026-11-28 12:00:00', 'paid')`)
}

func dropOrders(t *testing.T, path string) { t.Helper(); change(t, path, "DROP TABLE orders") }

func orderCount(t *testing.T, d *database) int64 {
	t.Helper()
	got, err := d.run(context.Background(), "SELECT count(*) FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	return got.Rows[0][0].(int64)
}

// The guard is the first lock. These statements go around it, straight to
// the connection, to show that the second lock holds on its own.
func TestTheConnectionRefusesWritesWithoutTheGuard(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	before := orderCount(t, d)
	other := filepath.Join(t.TempDir(), "other.db")
	for _, tc := range []struct{ sql, want string }{
		// mode=ro: the file itself cannot change.
		{"DELETE FROM orders", "readonly"},
		{"UPDATE orders SET quantity = 0", "readonly"},
		{"DROP TABLE orders", "readonly"},
		{"CREATE TABLE stolen (x)", "readonly"},
		{"PRAGMA query_only = 0; DELETE FROM orders", "readonly"},
		// The driver runs every statement in the text, so without the guard
		// this reaches the DELETE, and the connection is what stops it.
		{"SELECT 1; DELETE FROM orders", "readonly"},
		// SQLite reads $a(--) as one parameter, named a(--), and not as the
		// start of a comment that hides the DELETE: the reason the guard reads
		// parameters SQLite's way. Here the driver stops first, having no
		// value for the parameter.
		{"SELECT $a(--) ; DELETE FROM orders", `missing named argument "a(--)"`},
		// query_only: mode=ro alone allows a TEMP table, which is not the file.
		{"CREATE TEMP TABLE scratch (x)", "readonly"},
		// The attach limit: mode=ro alone lets ATTACH create this file and
		// VACUUM INTO write a whole copy of the database into it.
		{"ATTACH DATABASE '" + other + "' AS other", "too many attached databases"},
		{"VACUUM INTO '" + other + "'", "too many attached databases"},
	} {
		err := d.introspect(context.Background(), func(c *sql.Conn) error {
			_, err := d.read(context.Background(), c, tc.sql)
			return err
		})
		if err == nil {
			t.Errorf("%s: ran on the read-only connection", tc.sql)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want it to mention %q", tc.sql, err, tc.want)
		}
	}
	if after := orderCount(t, d); after != before {
		t.Errorf("orders went from %d to %d", before, after)
	}
	if _, err := os.Stat(other); err == nil {
		t.Errorf("a statement created %s", other)
	}
}

// query_only is a pragma, and a statement can switch a pragma off. Nothing a
// query does to its connection may reach the next query.
func TestAQueryCannotWeakenTheNextOne(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	_ = d.introspect(context.Background(), func(c *sql.Conn) error {
		_, err := d.read(context.Background(), c, "PRAGMA query_only = 0; CREATE TEMP TABLE scratch (x)")
		return err
	})
	err := d.introspect(context.Background(), func(c *sql.Conn) error {
		var queryOnly, temps int
		if err := c.QueryRowContext(context.Background(), "SELECT query_only FROM pragma_query_only").Scan(&queryOnly); err != nil {
			return err
		}
		if err := c.QueryRowContext(context.Background(), "SELECT count(*) FROM temp.sqlite_schema").Scan(&temps); err != nil {
			return err
		}
		if queryOnly != 1 || temps != 0 {
			t.Errorf("the next connection has query_only = %d and %d temporary tables", queryOnly, temps)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// SQLite takes a string, or a name behind a byte order mark, for the name of
// a table-valued function, which is why the guard checks both. Bypassed, each
// of these returns the file's path, which the agent is never told.
func TestSQLiteReadsThesePragmaFunctions(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	for _, q := range []string{
		"SELECT file FROM 'pragma_database_list'",
		"SELECT file FROM \xEF\xBB\xBFpragma_database_list",
	} {
		if err := checkSQL(q); err == nil {
			t.Errorf("the guard allows %q", q)
		}
		var got *table
		err := d.introspect(context.Background(), func(c *sql.Conn) error {
			var err error
			got, err = d.read(context.Background(), c, q)
			return err
		})
		if err != nil || len(got.Rows) == 0 || !strings.HasSuffix(fmt.Sprint(got.Rows[0][0]), "shop.db") {
			t.Errorf("%q, bypassing the guard: %v, %v", q, got, err)
		}
	}
}

func TestRunChecksTheQueryFirst(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	_, err := d.run(context.Background(), "WITH x AS (SELECT 1) DELETE FROM orders")
	if err == nil || !strings.Contains(err.Error(), "leads to DELETE") {
		t.Fatalf("run = %v, want the guard's refusal", err)
	}
}

func TestRunStopsAQueryThatTakesTooLong(t *testing.T) {
	t.Parallel()
	path := sampleDB(t)
	d, err := openReadOnly(path, 1000, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	started := time.Now()
	_, err = d.run(context.Background(), "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c) SELECT count(*) FROM c")
	if err == nil || !strings.Contains(err.Error(), "took longer than 200ms") {
		t.Fatalf("run = %v, want a time-out", err)
	}
	if took := time.Since(started); took > 3*time.Second {
		t.Errorf("the query ran for %s after its limit", took)
	}
}

func TestRunCapsTheRows(t *testing.T) {
	t.Parallel()
	path := sampleDB(t)
	d, err := openReadOnly(path, 10, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	got, err := d.run(context.Background(), "SELECT id FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 10 || !got.Truncated {
		t.Errorf("got %d rows, truncated %v; want 10 and true", len(got.Rows), got.Truncated)
	}
	got, err = d.run(context.Background(), "SELECT id FROM orders LIMIT 10")
	if err != nil {
		t.Fatal(err)
	}
	if got.Truncated {
		t.Error("exactly 10 rows were reported as truncated")
	}
}

func TestRunRefusesAHugeValue(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	if _, err := d.run(context.Background(), "SELECT randomblob(5000000)"); err == nil {
		t.Fatal("a 5 MB value was returned")
	}
}

func TestOpenReadOnly(t *testing.T) {
	t.Parallel()
	_, err := openReadOnly(filepath.Join(t.TempDir(), "missing.db"), 10, time.Second)
	if err == nil || !strings.Contains(err.Error(), "ask-your-db sample") {
		t.Errorf("a missing file: %v", err)
	}
	notDB := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(notDB, []byte("not a database, just some text that is long enough"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openReadOnly(notDB, 10, time.Second); err == nil {
		t.Error("a text file opened as a database")
	}
	// A name SQLite would otherwise read as options.
	odd := filepath.Join(t.TempDir(), "a b?mode=rw#%.db")
	raw, err := os.ReadFile(sampleDB(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(odd, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d := openTestDB(t, odd)
	if n := orderCount(t, d); n == 0 {
		t.Error("the copy has no orders")
	}
	if _, err := d.run(context.Background(), "SELECT 1"); err != nil {
		t.Error(err)
	}
}

func TestCellReadsWhatSQLiteHolds(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "types.db")
	w, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec(`CREATE TABLE t (d DATETIME, day DATE, b BLOB, n);
		INSERT INTO t VALUES ('2026-01-02 10:30:00', '2026-01-02', x'0102', '12.5')`); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	d := openTestDB(t, path)
	got, err := d.run(context.Background(), "SELECT d, day, b, n, NULL FROM t")
	if err != nil {
		t.Fatal(err)
	}
	want := []any{"2026-01-02 10:30:00", "2026-01-02", "(2 bytes)", "12.5", nil}
	for i, w := range want {
		if got.Rows[0][i] != w {
			t.Errorf("column %s = %#v, want %#v", got.Columns[i], got.Rows[0][i], w)
		}
	}
	if f, ok := number(got.Rows[0][3]); !ok || f != 12.5 {
		t.Errorf("number(%q) = %v, %v", got.Rows[0][3], f, ok)
	}
	for _, v := range []any{"NaN", "Inf", "-infinity", "abc", nil, "(2 bytes)"} {
		if _, ok := number(v); ok {
			t.Errorf("number(%#v) said it is a number", v)
		}
	}
}

func TestSchemaIsWhatTheAgentNeedsAndNoMore(t *testing.T) {
	t.Parallel()
	path := sampleDB(t)
	d := openTestDB(t, path)
	got, err := d.schema(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"A SQLite database with 3 tables.",
		"## customers", "## orders", "## products",
		"CREATE TABLE orders", "CHECK (status IN ('paid', 'refunded', 'cancelled'))",
		"A table with 21 rows.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("schema.md does not say %q:\n%s", want, got)
		}
	}
	for _, leak := range []string{path, filepath.Dir(path), "shop.db", "Middle East"} {
		if strings.Contains(got, leak) {
			t.Errorf("schema.md gives away %q with no samples asked for", leak)
		}
	}

	got, err = d.schema(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Its first 2 rows:") || !strings.Contains(got, "| id | name | category | price |") {
		t.Errorf("schema.md with samples:\n%s", got)
	}
}

func TestSchemaKeepsAValueFromBreakingTheFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "odd.db")
	w, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec("CREATE TABLE notes (body TEXT /* ``` */); CREATE VIEW v AS SELECT body FROM notes;" +
		"INSERT INTO notes VALUES ('a | b\n## not a heading')"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	d := openTestDB(t, path)
	got, err := d.schema(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1 table and 1 view", "````sql", `| a \| b ## not a heading |`, "A view."} {
		if !strings.Contains(got, want) {
			t.Errorf("schema.md does not have %q:\n%s", want, got)
		}
	}
}
