---
name: dashboard-json
description: The format of dashboard.json, the file ask-your-db turns into a live dashboard. Read it before you write or change dashboard.json.
---

# dashboard.json

ask-your-db draws a dashboard from one file, `dashboard.json`, in your working directory. You
write the file. ask-your-db runs its SQL against the user's SQLite database, read-only, and draws
the results. It runs the SQL again every time the dashboard is opened, so write queries that stay
right as the data changes, not ones that bake in today's numbers.

You never see the database. `schema.md`, in your working directory, is everything you know about
it. Use only the tables and columns it names.

## An example

```json
{
  "version": 1,
  "title": "Orders by region this month",
  "summary": "Paid orders, counted by the customer's region.",
  "queries": {
    "orders_by_region": "SELECT c.region, COUNT(*) AS orders FROM orders o JOIN customers c ON c.id = o.customer_id WHERE o.status = 'paid' AND o.ordered_at >= date('now', 'start of month') GROUP BY c.region ORDER BY orders DESC",
    "total": "SELECT COUNT(*) AS orders FROM orders WHERE status = 'paid' AND ordered_at >= date('now', 'start of month')"
  },
  "panels": [
    {"title": "Paid orders this month", "query": "total", "chart": "number"},
    {"title": "By region", "query": "orders_by_region", "chart": "bar", "x": "region", "y": ["orders"]}
  ]
}
```

## The fields

| Field | |
| --- | --- |
| `version` | Always `1`. |
| `title` | What the dashboard answers, in a few words. |
| `summary` | Optional. One or two sentences: what is counted, and over what period. |
| `queries` | Named SQL queries. A name is lower-case letters, digits and `_`, starting with a letter. |
| `panels` | 1 to 12 panels, drawn in this order. |

Each panel:

| Field | |
| --- | --- |
| `title` | Required. |
| `query` | Required: the name of one of `queries`. Two panels may use the same query. |
| `chart` | Required: `number`, `bar`, `line` or `table`. See below. |
| `x` | The column along the axis, for `bar` and `line` only. |
| `y` | A list of column names. See below. |
| `note` | Optional. A sentence under the panel. |
| `prefix`, `suffix` | Optional, at most 8 characters each: `"$"`, `"%"`, `" kg"`. Put on the numbers the panel shows. |

| `chart` | The query returns | `x` | `y` |
| --- | --- | --- | --- |
| `number` | One row. Its value is shown large. | none | one column, or none for the first column |
| `bar` | One row per category. Bars are horizontal, in the query's order. | the category column | 1 to 4 numeric columns, one bar each |
| `line` | One row per point, in order along the bottom. | usually a date or a month | 1 to 4 numeric columns, one line each |
| `table` | Any rows. | none | optional: the columns that get `prefix` and `suffix` |

Any field not in these tables is an error.

## The SQL

- SQLite. One statement per query: a `SELECT`, which may start with `WITH`.
- Nothing that changes data or reads the connection: no `INSERT`, `UPDATE`, `DELETE`, `CREATE`,
  `DROP`, `PRAGMA` or `pragma_` functions, `ATTACH`, `VACUUM`. They are refused, and the database is
  read-only anyway.
- Each query has a time limit of a few seconds and a row limit, 1,000 by default. Aggregate in SQL;
  never return raw rows to be counted.
- Name every column with `AS`. The names are the labels people read, and `_` is shown as a space.
- `bar`: at most 20 categories (`ORDER BY … LIMIT 20`). `line`: `ORDER BY` the `x` column.
- Dates in SQLite are text. Group with `strftime('%Y-%m', column)` for months, and filter with
  `date('now', …)`, so that "this month" still means this month when the dashboard is opened
  next week. If the question names a period relative to the data instead ("the latest quarter"),
  anchor it to `(SELECT max(column) FROM table)`.
- `ROUND` money to 2 places, and percentages to 1.
- A percentage is a number from 0 to 100 with `"suffix": "%"`, not a fraction.

## Making a good dashboard

- The first panel answers the question asked, usually as a `number` or a `bar`.
- Three to six panels. Then the breakdowns that explain the answer: by region, by month, top ten.
- When the question asks how something moved, show the change, not only the latest value: a
  `number` with the change in percent, a `bar` with this period and the last as two `y` columns,
  or a `line` over time.

## Changing a dashboard

Edit `dashboard.json` in place. Keep the panels and queries the request does not mention, and
change only what it asks for. When ask-your-db sends back problems, fix each one it lists and
change nothing else.
