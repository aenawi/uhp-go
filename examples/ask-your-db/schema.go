package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode/utf8"
)

// maxSchemaObjects bounds schema.md. A database with more tables than this
// gets the first ones described and the rest named.
const maxSchemaObjects = 200

// schemaObject is one table or view.
type schemaObject struct {
	kind, name, ddl string
}

// schema writes schema.md, which is everything the agent learns about the
// database: each table and view, the statement that created it, how many rows
// a table has, and with samples > 0, its first rows.
//
// The statement is SQLite's own record of the table, from sqlite_schema, so
// the columns, their types and every constraint arrive as the database has
// them: a CHECK (status IN ('paid', 'refunded')) tells the agent the values to
// filter on. Rows are sent only when asked for, because they are the user's
// data and they go to the agent and to whichever model provider it uses. The
// file names no path and no connection: there is nothing in it to open the
// database with.
func (d *database) schema(ctx context.Context, samples int) (string, error) {
	var objs []schemaObject
	err := d.introspect(ctx, func(c *sql.Conn) error {
		rows, err := c.QueryContext(ctx, `SELECT type, name, coalesce(sql, '') FROM sqlite_schema
			WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
			ORDER BY CASE type WHEN 'table' THEN 0 ELSE 1 END, name`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var o schemaObject
			if err := rows.Scan(&o.kind, &o.name, &o.ddl); err != nil {
				return err
			}
			objs = append(objs, o)
		}
		return rows.Err()
	})
	if err != nil {
		return "", fmt.Errorf("reading the schema: %w", err)
	}

	tables, views := 0, 0
	for _, o := range objs {
		if o.kind == "table" {
			tables++
		} else {
			views++
		}
	}
	var b strings.Builder
	b.WriteString("# The database\n\n")
	what := plural(tables, "table")
	if views > 0 {
		what += " and " + plural(views, "view")
	}
	fmt.Fprintf(&b, "A SQLite database with %s. This file is everything you know about it. "+
		"You cannot open the database: write SQL into dashboard.json, and ask-your-db runs it.\n", what)
	if len(objs) == 0 {
		b.WriteString("\nIt is empty: there is nothing to query.\n")
	}
	for i, o := range objs {
		if i == maxSchemaObjects {
			var rest []string
			for _, r := range objs[i:] {
				rest = append(rest, r.name)
			}
			fmt.Fprintf(&b, "\n## %d more, not described here\n\n%s\n", len(rest), strings.Join(rest, ", "))
			break
		}
		d.describe(ctx, &b, o, samples)
	}
	return b.String(), nil
}

// describe writes one table or view. A count or a sample that fails, or takes
// too long, is said to have failed and the rest goes on: a table too big to
// count is still a table to query.
func (d *database) describe(ctx context.Context, b *strings.Builder, o schemaObject, samples int) {
	fmt.Fprintf(b, "\n## %s\n\n", o.name)
	if o.kind == "view" {
		b.WriteString("A view.\n")
	} else {
		n, err := d.count(ctx, o.name)
		if err != nil {
			b.WriteString("A table. Its rows could not be counted in time.\n")
		} else {
			fmt.Fprintf(b, "A table with %s.\n", plural(n, "row"))
		}
	}
	if o.ddl != "" {
		fence := codeFence(o.ddl)
		fmt.Fprintf(b, "\n%ssql\n%s\n%s\n", fence, strings.TrimSpace(o.ddl), fence)
	}
	if samples <= 0 {
		return
	}
	t, err := d.sample(ctx, o.name, samples)
	switch {
	case err != nil:
		fmt.Fprintf(b, "\nIts first rows could not be read: %v\n", err)
	case len(t.Rows) == 0:
		b.WriteString("\nIt has no rows to show.\n")
	default:
		fmt.Fprintf(b, "\nIts first %s:\n\n", plural(len(t.Rows), "row"))
		writeMarkdownTable(b, t)
	}
}

func (d *database) count(ctx context.Context, name string) (int, error) {
	var n int
	err := d.introspect(ctx, func(c *sql.Conn) error {
		qctx, cancel := context.WithTimeout(ctx, d.timeout)
		defer cancel()
		return c.QueryRowContext(qctx, "SELECT count(*) FROM "+quoteName(name)).Scan(&n)
	})
	return n, err
}

func (d *database) sample(ctx context.Context, name string, n int) (*table, error) {
	var t *table
	err := d.introspect(ctx, func(c *sql.Conn) error {
		qctx, cancel := context.WithTimeout(ctx, d.timeout)
		defer cancel()
		var err error
		t, err = d.read(qctx, c, fmt.Sprintf("SELECT * FROM %s LIMIT %d", quoteName(name), n))
		return err
	})
	return t, err
}

// quoteName quotes a table name read from sqlite_schema for use in this
// program's own statements, doubling any quote inside it.
func quoteName(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// writeMarkdownTable writes sample rows. Each value is cut short and kept on
// one line, and a | in it is escaped, so that no value can break the table
// apart.
func writeMarkdownTable(b *strings.Builder, t *table) {
	row := func(cells []string) {
		b.WriteString("|")
		for _, c := range cells {
			b.WriteString(" " + c + " |")
		}
		b.WriteString("\n")
	}
	head := make([]string, len(t.Columns))
	rule := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		head[i], rule[i] = markdownCell(c), "---"
	}
	row(head)
	row(rule)
	for _, r := range t.Rows {
		cells := make([]string, len(r))
		for i, v := range r {
			if v == nil {
				cells[i] = "NULL"
				continue
			}
			cells[i] = markdownCell(fmt.Sprint(v))
		}
		row(cells)
	}
}

func markdownCell(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 60 {
		s = string([]rune(s)[:59]) + "…"
	}
	return strings.ReplaceAll(s, "|", `\|`)
}

// codeFence is a run of backticks longer than any inside text, so that a
// CREATE statement with ``` in a comment cannot end its own code block.
func codeFence(text string) string {
	longest, run := 0, 0
	for _, r := range text {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

// plural says how many of something there are, in words a person writes:
// "1 panel", "2 panels", "3 queries".
func plural(n int, noun string) string {
	switch {
	case n == 1:
		return "1 " + noun
	case strings.HasSuffix(noun, "y") && !strings.HasSuffix(noun, "ay"):
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(noun, "y"))
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
