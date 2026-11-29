package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// The sample shop: a small coffee retailer selling in five regions. The
// numbers are invented, and shaped so that the obvious questions have
// interesting answers: regions grow at different rates, one shrinks, and
// November and December sell more.

type sampleRegion struct {
	name    string
	monthly float64 // orders a month at the start
	growth  float64 // month-on-month growth
}

type sampleProduct struct {
	name, category string
	price          float64
	weight         int  // how often it is bought, relative to the rest
	bulk           bool // bought two or three at a time as often as one
}

var (
	sampleRegions = []sampleRegion{
		{"North America", 90, 0.015},
		{"Europe", 80, 0.002},
		{"Asia Pacific", 40, 0.04},
		{"Latin America", 35, -0.01},
		{"Middle East & Africa", 20, 0.02},
	}

	sampleProducts = []sampleProduct{
		{"House Blend 1kg", "Beans", 24.00, 30, true},
		{"Single Origin Ethiopia 250g", "Beans", 14.50, 18, true},
		{"Decaf Colombia 500g", "Beans", 16.00, 8, true},
		{"Espresso Roast 1kg", "Beans", 26.00, 22, true},
		{"Cold Brew Coarse 500g", "Beans", 13.00, 10, true},
		{"Burr Grinder", "Equipment", 129.00, 4, false},
		{"Pour-Over Kettle", "Equipment", 59.00, 4, false},
		{"Espresso Machine", "Equipment", 649.00, 1, false},
		{"French Press", "Equipment", 34.00, 5, false},
		{"Digital Scale", "Equipment", 29.00, 4, false},
		{"Paper Filters (100)", "Accessories", 6.50, 16, true},
		{"Ceramic Mug", "Accessories", 18.00, 9, true},
		{"Travel Tumbler", "Accessories", 27.00, 7, false},
		{"Cleaning Tablets", "Accessories", 9.00, 6, true},
		{"Milk Jug", "Accessories", 21.00, 4, false},
		{"Green Sencha 100g", "Tea", 12.00, 7, true},
		{"Earl Grey 100g", "Tea", 10.00, 8, true},
		{"Chai Spice 200g", "Tea", 15.00, 6, true},
		{"Gift Card 25", "Gifts", 25.00, 4, false},
		{"Gift Card 50", "Gifts", 50.00, 3, false},
		{"Tasting Box", "Gifts", 45.00, 5, false},
	}

	sampleFirstNames = []string{"Amara", "Bo", "Carmen", "Dmitri", "Elif", "Farah", "Goran", "Hana", "Ines",
		"Jonas", "Kofi", "Leila", "Mateo", "Noor", "Oskar", "Priya", "Quinn", "Rafael", "Sanna", "Tariq",
		"Uma", "Viktor", "Wen", "Ximena", "Yusuf", "Zara"}
	sampleLastNames = []string{"Abara", "Berg", "Castillo", "Dahl", "Eze", "Fontaine", "Gupta", "Haddad",
		"Ito", "Jansen", "Kowalski", "Lindqvist", "Mensah", "Nakamura", "Ortega", "Petrov", "Qureshi",
		"Rossi", "Silva", "Tanaka", "Usman", "Varga", "Weber", "Yilmaz", "Zhou"}
)

const sampleSchema = `
CREATE TABLE customers (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  email TEXT NOT NULL UNIQUE,
  region TEXT NOT NULL,
  signed_up TEXT NOT NULL -- YYYY-MM-DD
);
CREATE TABLE products (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  category TEXT NOT NULL,
  price REAL NOT NULL
);
CREATE TABLE orders (
  id INTEGER PRIMARY KEY,
  customer_id INTEGER NOT NULL REFERENCES customers (id),
  product_id INTEGER NOT NULL REFERENCES products (id),
  quantity INTEGER NOT NULL CHECK (quantity > 0),
  unit_price REAL NOT NULL, -- what was paid for one, after any discount
  ordered_at TEXT NOT NULL, -- YYYY-MM-DD HH:MM:SS, UTC
  status TEXT NOT NULL CHECK (status IN ('paid', 'refunded', 'cancelled'))
);
CREATE INDEX orders_by_date ON orders (ordered_at);
CREATE INDEX orders_by_customer ON orders (customer_id);
`

// sampleMonths is how far back the orders go, counting the current month.
const sampleMonths = 24

type sampleStats struct{ customers, products, orders int }

// writeSample creates the sample shop database at path, with two years of
// orders up to now. The same seed and the same day give the same rows.
//
// It refuses a path that exists: the file is claimed with O_EXCL before
// SQLite opens it, so nothing that was there is ever overwritten.
func writeSample(ctx context.Context, path string, seed uint64, now time.Time) (sampleStats, error) {
	if strings.ContainsAny(path, "?#") {
		// SQLite would read what follows as options rather than as the name.
		return sampleStats{}, fmt.Errorf("the sample's file name cannot contain ? or #: %s", path)
	}
	// #nosec G304 -- the user names the file to create, and O_EXCL refuses one that exists.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return sampleStats{}, fmt.Errorf("%s already exists; remove it or choose another --out", path)
	}
	if err != nil {
		return sampleStats{}, err
	}
	if err := f.Close(); err != nil {
		return sampleStats{}, err
	}
	stats, err := fillSample(ctx, path, newSampleShop(seed, now))
	if err != nil {
		_ = os.Remove(path) // #nosec G703 -- the file this call created, half written.
	}
	return stats, err
}

type shopCustomer struct {
	name, region string
	signed       time.Time
	id           int // set once every customer is made, in order of signing up
}

type shopOrder struct {
	customer  *shopCustomer
	product   int // index into sampleProducts
	quantity  int
	unitPrice float64
	at        time.Time
	status    string
}

type sampleShop struct {
	customers []*shopCustomer
	orders    []shopOrder
}

// newSampleShop invents the shop's customers and orders, then numbers both in
// time order, the way a real shop's ids would run.
func newSampleShop(seed uint64, now time.Time) sampleShop {
	// #nosec G404 -- sample data, seeded so that a run can be repeated.
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	now = now.UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -(sampleMonths - 1), 0)
	totalWeight := 0
	for _, p := range sampleProducts {
		totalWeight += p.weight
	}

	var shop sampleShop
	newCustomer := func(region string, signed time.Time) *shopCustomer {
		c := &shopCustomer{
			name:   sampleFirstNames[rng.IntN(len(sampleFirstNames))] + " " + sampleLastNames[rng.IntN(len(sampleLastNames))],
			region: region,
			signed: signed,
		}
		shop.customers = append(shop.customers, c)
		return c
	}

	for _, region := range sampleRegions {
		// Customers who signed up before the first order, so that the first
		// month has someone to sell to.
		var pool []*shopCustomer
		for range int(region.monthly / 3) {
			pool = append(pool, newCustomer(region.name, start.AddDate(0, 0, -1-rng.IntN(365))))
		}
		for m := range sampleMonths {
			month := start.AddDate(0, m, 0)
			length := month.AddDate(0, 1, -1).Day()
			days := length
			if month.Year() == now.Year() && month.Month() == now.Month() {
				days = now.Day() // the current month is still going
			}
			expected := region.monthly * math.Pow(1+region.growth, float64(m)) * float64(days) / float64(length)
			if month.Month() == time.November || month.Month() == time.December {
				expected *= 1.25
			}
			count := int(expected*(0.9+0.2*rng.Float64()) + 0.5)

			for range max(1, count/6) {
				pool = append(pool, newCustomer(region.name, month.AddDate(0, 0, rng.IntN(days))))
			}
			sort.SliceStable(pool, func(i, j int) bool { return pool[i].signed.Before(pool[j].signed) })

			for range count {
				at := month.AddDate(0, 0, rng.IntN(days)).Add(time.Duration(8*3600+rng.IntN(14*3600)) * time.Second)
				if at.After(now) {
					at = now
				}
				eligible := sort.Search(len(pool), func(i int) bool { return pool[i].signed.After(at) })
				if eligible == 0 {
					continue
				}
				o := shopOrder{customer: pool[rng.IntN(eligible)], quantity: 1, at: at, status: "paid"}
				o.product = pickProduct(rng, totalWeight)
				p := sampleProducts[o.product]
				if p.bulk {
					o.quantity += rng.IntN(3)
				}
				o.unitPrice = p.price
				if rng.IntN(100) < 15 {
					o.unitPrice = math.Round(p.price*90) / 100 // ten percent off
				}
				switch r := rng.IntN(100); {
				case r < 5:
					o.status = "refunded"
				case r < 8:
					o.status = "cancelled"
				}
				shop.orders = append(shop.orders, o)
			}
		}
	}

	slices.SortStableFunc(shop.customers, func(a, b *shopCustomer) int { return a.signed.Compare(b.signed) })
	for i, c := range shop.customers {
		c.id = i + 1
	}
	slices.SortStableFunc(shop.orders, func(a, b shopOrder) int { return a.at.Compare(b.at) })
	return shop
}

// pickProduct draws a product by its weight.
func pickProduct(rng *rand.Rand, totalWeight int) int {
	n := rng.IntN(totalWeight)
	for i, p := range sampleProducts {
		if n < p.weight {
			return i
		}
		n -= p.weight
	}
	return len(sampleProducts) - 1
}

// fillSample writes the shop into the empty database at path, in one
// transaction, so that a failure leaves nothing half done.
func fillSample(ctx context.Context, path string, shop sampleShop) (sampleStats, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return sampleStats{}, err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return sampleStats{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, sampleSchema); err != nil {
		return sampleStats{}, err
	}

	for i, p := range sampleProducts {
		if _, err := tx.ExecContext(ctx, "INSERT INTO products (id, name, category, price) VALUES (?, ?, ?, ?)",
			i+1, p.name, p.category, p.price); err != nil {
			return sampleStats{}, err
		}
	}
	add, err := tx.PrepareContext(ctx, "INSERT INTO customers (id, name, email, region, signed_up) VALUES (?, ?, ?, ?, ?)")
	if err != nil {
		return sampleStats{}, err
	}
	defer func() { _ = add.Close() }()
	for _, c := range shop.customers {
		first, last, _ := strings.Cut(strings.ToLower(c.name), " ")
		email := fmt.Sprintf("%s.%s.%d@example.com", first, last, c.id)
		if _, err := add.ExecContext(ctx, c.id, c.name, email, c.region, c.signed.Format(time.DateOnly)); err != nil {
			return sampleStats{}, err
		}
	}
	order, err := tx.PrepareContext(ctx, `INSERT INTO orders
		(id, customer_id, product_id, quantity, unit_price, ordered_at, status) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return sampleStats{}, err
	}
	defer func() { _ = order.Close() }()
	for i, o := range shop.orders {
		if _, err := order.ExecContext(ctx, i+1, o.customer.id, o.product+1, o.quantity, o.unitPrice,
			o.at.Format(time.DateTime), o.status); err != nil {
			return sampleStats{}, err
		}
	}
	stats := sampleStats{customers: len(shop.customers), products: len(sampleProducts), orders: len(shop.orders)}
	return stats, tx.Commit()
}
