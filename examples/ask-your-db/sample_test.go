package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSampleIsTheSameEveryTime(t *testing.T) {
	t.Parallel()
	sum := func(path string) []any {
		d := openTestDB(t, path)
		got, err := d.run(context.Background(), `SELECT count(*), sum(quantity * unit_price),
			(SELECT count(*) FROM customers), (SELECT group_concat(name) FROM (SELECT name FROM customers ORDER BY id LIMIT 5))
			FROM orders`)
		if err != nil {
			t.Fatal(err)
		}
		return got.Rows[0]
	}
	made := func() string {
		path := filepath.Join(t.TempDir(), "shop.db")
		if _, err := writeSample(context.Background(), path, 1, testNow); err != nil {
			t.Fatal(err)
		}
		return path
	}
	a, b := sum(made()), sum(made())
	for i := range a {
		if a[i] != b[i] {
			t.Errorf("two sample databases made the same way differ: %v and %v", a, b)
			break
		}
	}
}

func TestSampleRefusesToOverwrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "precious.db")
	if err := os.WriteFile(path, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := writeSample(context.Background(), path, 1, testNow)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("writeSample over a file = %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "keep me" {
		t.Errorf("the file now holds %q", got)
	}
}

// The sample is shaped so that the questions in the README have something to
// find. These are the shapes they rely on.
func TestSampleHasSomethingToFind(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	one := func(query string) any {
		t.Helper()
		got, err := d.run(context.Background(), query)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return got.Rows[0][0]
	}
	checks := []struct {
		name, query string
	}{
		{"no order is in the future", "SELECT count(*) = 0 FROM orders WHERE ordered_at > '2026-11-28 15:04:05'"},
		{"two years of orders", "SELECT min(ordered_at) >= '2024-12-01' AND min(ordered_at) < '2025-01-01' FROM orders"},
		{"nobody orders before signing up", `SELECT count(*) = 0 FROM orders o JOIN customers c ON c.id = o.customer_id
			WHERE date(o.ordered_at) < c.signed_up`},
		{"ids run in time order", `SELECT count(*) = 0 FROM orders a JOIN orders b ON b.id = a.id + 1
			WHERE b.ordered_at < a.ordered_at`},
		{"every status appears", "SELECT count(DISTINCT status) = 3 FROM orders"},
		{"five regions", "SELECT count(DISTINCT region) = 5 FROM customers"},
		{"Asia Pacific grew over the year", `SELECT
			(SELECT count(*) FROM orders o JOIN customers c ON c.id = o.customer_id
			  WHERE c.region = 'Asia Pacific' AND o.ordered_at >= '2026-08-01' AND o.ordered_at < '2026-11-01') >
			(SELECT count(*) FROM orders o JOIN customers c ON c.id = o.customer_id
			  WHERE c.region = 'Asia Pacific' AND o.ordered_at >= '2025-08-01' AND o.ordered_at < '2025-11-01')`},
		{"Latin America shrank over the year", `SELECT
			(SELECT count(*) FROM orders o JOIN customers c ON c.id = o.customer_id
			  WHERE c.region = 'Latin America' AND o.ordered_at >= '2026-08-01' AND o.ordered_at < '2026-11-01') <
			(SELECT count(*) FROM orders o JOIN customers c ON c.id = o.customer_id
			  WHERE c.region = 'Latin America' AND o.ordered_at >= '2025-08-01' AND o.ordered_at < '2025-11-01')`},
	}
	for _, c := range checks {
		if one(c.query) != int64(1) {
			t.Errorf("%s: no", c.name)
		}
	}
	if n := one("SELECT count(*) FROM orders").(int64); n < 5000 || n > 12000 {
		t.Errorf("%d orders; the README promises a few thousand", n)
	}
}
