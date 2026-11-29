package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Bounds on what one query may cost. Rows and time are flags; these are not,
// because no dashboard needs more and they are the last word on memory.
const (
	maxValueBytes  = 1 << 20 // SQLITE_LIMIT_LENGTH: one string, blob or row
	maxSQLBytes    = 100_000 // SQLITE_LIMIT_SQL_LENGTH
	maxResultBytes = 8 << 20 // everything one query returns, roughly counted
)

// database is the user's SQLite file, opened so that nothing can change it.
type database struct {
	db      *sql.DB
	name    string // the file's base name, for the page
	maxRows int
	timeout time.Duration
}

// openReadOnly opens a SQLite file for dashboard queries, with three settings
// that each close a different door:
//
//   - mode=ro opens the file without write access, the way
//     SQLITE_OPEN_READONLY does, so no statement can change it, and a missing
//     file is an error rather than a new, empty database.
//   - query_only refuses every statement that writes, on every database the
//     connection has: a TEMP table, and the copy VACUUM INTO would make.
//     mode=ro alone allows both, because neither of them is the main file.
//     It is a pragma, so a statement could switch it off again, which is why
//     no connection is ever reused: whatever one query does to its
//     connection is gone before the next query starts.
//   - A limit of zero attached databases means no second file can be opened
//     or created. ATTACH creates the file it names before anything gets the
//     chance to refuse a write to it, and VACUUM INTO attaches its output the
//     same way, so without the limit a query could still leave files behind.
//
// checkSQL refuses all of those statements before they get here. The settings
// are what still holds if it is ever wrong, and
// TestTheConnectionRefusesWritesWithoutTheGuard shows each one doing its part.
//
// The path goes into a file: URI, escaped, so a name with ? or # in it is a
// file name and not the start of options.
func openReadOnly(path string, maxRows int, timeout time.Duration) (*database, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("there is no database at %s (ask-your-db sample writes one)", path)
	case err != nil:
		return nil, err
	case info.IsDir():
		return nil, fmt.Errorf("%s is a directory, not a SQLite file", path)
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed // C:/data/shop.db becomes file:///C:/data/shop.db
	}
	dsn := (&url.URL{Scheme: "file", Path: slashed, RawQuery: "mode=ro&_query_only=1"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(0) // a fresh connection, with fresh settings, for every query
	d := &database{db: db, name: filepath.Base(abs), maxRows: maxRows, timeout: timeout}
	// sql.Open does not touch the file, so a file that is not a database
	// would otherwise be found out by the first query, as a query problem.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var tables int
	err = d.introspect(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&tables)
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	return d, nil
}

func (d *database) Close() error { return d.db.Close() }

// table is what a query returned.
type table struct {
	Columns   []string
	Rows      [][]any // int64, float64, string or nil; see cell
	Truncated bool    // there were more rows than maxRows
}

// run runs one query from dashboard.json: checked, on a read-only connection,
// with a row cap and a time limit.
//
// The check is here and not only in the caller, so that there is no way to
// run the agent's SQL that skips it.
func (d *database) run(ctx context.Context, query string) (*table, error) {
	if err := checkSQL(query); err != nil {
		return nil, err
	}
	var out *table
	timedOut := false
	err := d.introspect(ctx, func(c *sql.Conn) error {
		// The clock starts once the connection is in hand, so a query is not
		// blamed for the time it waited for one.
		qctx, cancel := context.WithTimeout(ctx, d.timeout)
		defer cancel()
		var err error
		out, err = d.read(qctx, c, query)
		timedOut = err != nil && errors.Is(qctx.Err(), context.DeadlineExceeded)
		return err
	})
	if timedOut {
		return nil, fmt.Errorf("took longer than %s and was stopped; make it cheaper", d.timeout)
	}
	return out, plainError(err)
}

var resultCode = regexp.MustCompile(` \(\d+\)$`)

// plainError is SQLite's own message, without what the driver puts round it:
// "SQL logic error: no such column: o.totl (1)" becomes "no such column:
// o.totl". The message goes back to the agent, and the part it can act on is
// the part SQLite wrote.
func plainError(err error) error {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return err
	}
	msg := resultCode.ReplaceAllString(se.Error(), "")
	return errors.New(strings.TrimPrefix(msg, "SQL logic error: "))
}

func (d *database) read(ctx context.Context, c *sql.Conn, query string) (*table, error) {
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := &table{Columns: cols}
	size := 0
	for rows.Next() {
		if len(out.Rows) == d.maxRows {
			out.Truncated = true
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, v := range vals {
			vals[i] = cell(v)
			if s, ok := vals[i].(string); ok {
				size += len(s)
			}
			size += 8
		}
		if size > maxResultBytes {
			return nil, fmt.Errorf("returned more than %d MB; select fewer rows or columns", maxResultBytes>>20)
		}
		out.Rows = append(out.Rows, vals)
	}
	return out, rows.Err()
}

// introspect runs fn on a new connection with the limits set. It is for this
// program's own fixed statements, the schema queries; the agent's go through
// run.
//
// A limit is set with a function call, not a statement, so unlike a pragma no
// SQL can raise it again.
func (d *database) introspect(ctx context.Context, fn func(*sql.Conn) error) error {
	c, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	for _, l := range []struct{ id, val int }{
		{sqlite3.SQLITE_LIMIT_ATTACHED, 0},
		{sqlite3.SQLITE_LIMIT_LENGTH, maxValueBytes},
		{sqlite3.SQLITE_LIMIT_SQL_LENGTH, maxSQLBytes},
	} {
		if _, err := sqlite.Limit(c, l.id, l.val); err != nil {
			return err
		}
	}
	return fn(c)
}

// cell turns a value from the driver into one a dashboard can show.
//
// The driver reads a column declared DATE, DATETIME or TIMESTAMP as a
// time.Time, and it comes back as text in SQLite's own format, which is how
// every other date in the file reads. A blob is described rather than shown.
func cell(v any) any {
	switch x := v.(type) {
	case nil, int64, float64, string:
		return x
	case []byte:
		return fmt.Sprintf("(%d bytes)", len(x))
	case bool:
		if x {
			return int64(1)
		}
		return int64(0)
	case time.Time:
		if x.Hour() == 0 && x.Minute() == 0 && x.Second() == 0 && x.Nanosecond() == 0 {
			return x.Format(time.DateOnly)
		}
		return x.Format(time.DateTime)
	default:
		return fmt.Sprint(x)
	}
}

// number reads a cell as a number. Text that spells one counts: SQLite keeps
// whatever type a value was written with, so a column of numbers stored as
// text is common. Infinity and NaN do not: there is nowhere to draw them.
func number(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case int64:
		f = float64(x)
	case float64:
		f = x
	case string:
		var err error
		if f, err = strconv.ParseFloat(strings.TrimSpace(x), 64); err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}
