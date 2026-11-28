package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/uhp"

	// The driver is pure Go. That is the requirement, not a preference: the
	// image builds with CGO_ENABLED=0, so a cgo-linked SQLite would not be in
	// the binary this repository actually ships.
	_ "modernc.org/sqlite"
)

// SQLiteStore keeps tasks and sessions in a single SQLite file, satisfying
// service.Store.
//
// It exists because everything above it is lost on restart: a client stores a
// response id, comes back, and gets a 404 for work this server actually did.
// The specification is silent on storage — no engine, no durability guarantee,
// no retention rules — so this is a product decision rather than a conformance
// one, and the decision is the same one the reference implementation makes:
// the state lives on a volume the operator owns.
//
// Being the second implementation of service.Store is the other half of the
// point. An interface with one implementation is a description of that
// implementation; two is what turns MemoryStore's copy semantics, ordering and
// paging into a contract, which is why the suite in store_contract_test.go
// runs against both rather than against either.
type SQLiteStore struct {
	db *sql.DB
}

// sqliteSchemaVersion is written to `PRAGMA user_version` and checked on open.
// It is the file format's version, so it changes when a migration is added and
// not when this package is edited.
//
// Version 2 adds the `shares` table. The migration is additive and every
// statement is CREATE ... IF NOT EXISTS, so a version-1 file is brought forward
// by running the whole list again; nothing already in it is touched.
const sqliteSchemaVersion = 2

// The columns are what has to be searched, ordered or filtered; everything
// else lives in `data` as one JSON document. Splitting a task across nineteen
// columns would buy nothing — no query selects on a task's usage or its error
// code — and would turn every field added to domain.Task into a migration.
//
// `created_at` is Unix seconds and is derived: the authoritative timestamp is
// the one inside `data`, and this copy exists only so the index can order on
// it.
//
// It used to be nanoseconds, written through a `sortKey` helper that saturated
// rather than let time.Time.UnixNano wrap outside 1678–2262 — where the zero
// time came back as a large positive number and sorted as the newest row in
// the table. Both are gone: a task and a session now carry their created_at as
// the Unix seconds the wire object uses, so the value written here is the value
// itself, and there is no conversion left to get wrong.
var sqliteSchema = []string{
	`CREATE TABLE IF NOT EXISTS tasks (
		id         TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		data       TEXT NOT NULL
	)`,
	// ListSessionTasks reads a session's tasks oldest first, and this index
	// serves that query.
	//
	// The query breaks ties on rowid rather than on the `id` column here,
	// which is deliberate and is why the two do not match. created_at is Unix
	// seconds — the protocol's resolution — so two tasks in one session
	// routinely share it, and a task id is a UUID: ordering on it would shuffle
	// a transcript rather than order it. rowid is the order the rows were
	// inserted, which is the order the tasks ran. The residual sort within one
	// second is over a handful of rows.
	`CREATE INDEX IF NOT EXISTS tasks_by_session ON tasks (session_id, created_at, id)`,
	`CREATE TABLE IF NOT EXISTS sessions (
		id         TEXT PRIMARY KEY,
		harness_id TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		data       TEXT NOT NULL
	)`,
	// Newest first with the tie-break ascending, which is the exact order
	// ListSessions pages over. An index in any other direction would leave the
	// paging query sorting the whole table on every page.
	`CREATE INDEX IF NOT EXISTS sessions_by_recency ON sessions (created_at DESC, id ASC)`,
	`CREATE INDEX IF NOT EXISTS sessions_by_harness ON sessions (harness_id, created_at DESC, id ASC)`,
	// A share is the one row here with no `data` document, because it has no
	// fields beyond the three columns and inventing a JSON blob to hold nothing
	// would only make the next reader look for what is in it.
	//
	// `session_id` is UNIQUE, and that is the constraint rather than a comment:
	// a session has at most one share, and the rule that a second POST replaces
	// the first is then enforced by the file itself. An engine that got the
	// replacement wrong would fail loudly here instead of quietly leaving a
	// capability nobody was told about.
	`CREATE TABLE IF NOT EXISTS shares (
		id         TEXT PRIMARY KEY,
		session_id TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL
	)`,
}

// NewSQLiteStore opens (or creates) the database at path and brings its schema
// up to date.
//
// A missing file is a new database, not an error: the first start of a server
// has no tasks and that is a valid state.
func NewSQLiteStore(path string) (*SQLiteStore, error) {
	if path == "" {
		return nil, fmt.Errorf("store: sqlite path is empty")
	}
	// The driver splits its DSN at the first '?', so a path containing one
	// would open a different database than the operator named — silently, and
	// with the difference visible only as missing data. There is a URI form
	// that can escape it, and it brings its own rules on every platform;
	// refusing the character is the answer that cannot open the wrong file.
	if strings.Contains(path, "?") {
		return nil, fmt.Errorf("store: sqlite path must not contain '?': %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("store: create sqlite directory: %w", err)
	}
	if err := createPrivate(path); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", path+"?"+strings.Join([]string{
		// A second process on the same volume waits rather than failing.
		"_pragma=busy_timeout(5000)",
		// WAL so a reader never blocks the writer. Every request that
		// streams reads this database while the run writing to it is still
		// going.
		"_pragma=journal_mode(WAL)",
		// NORMAL, not FULL, and the reason is the write rate: the service
		// calls UpdateTask on every streamed delta, so FULL would put an
		// fsync between a harness and each fragment of its answer. NORMAL
		// still survives a crash of this process; what it gives up is the
		// last few commits if the machine loses power, which is a trade worth
		// naming rather than a default left unread.
		"_pragma=synchronous(NORMAL)",
		// Every transaction takes its write lock up front. A deferred one
		// that starts by reading and then upgrades is how two writers deadlock
		// instead of queueing, and AppendArtifact is exactly that shape.
		"_txlock=immediate",
	}, "&"))
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}

	// One connection. SQLite serialises writers whatever the pool does, and
	// every read here is a single-row lookup or one page of a listing, so
	// further connections would buy contention handling for contention that
	// cannot arise — while multiplying the driver's per-connection state.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	// sql.Open does not connect, so without this an unwritable path is not
	// discovered until the first request — long after the operator who could
	// have fixed it stopped watching the logs.
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: open sqlite %s: %w", path, err)
	}
	if err := migrateSQLite(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &SQLiteStore{db: db}, nil
}

// Close releases the database. Every write is committed before its call
// returns, so nothing is lost by skipping it; it is here so tests can let go
// of a temporary file and so a shutdown checkpoints the WAL rather than
// leaving one behind.
func (s *SQLiteStore) Close() error { return s.db.Close() }

// createPrivate makes sure a database this call is about to create exists with
// 0600 before SQLite opens it.
//
// SQLite would create it at 0666 less the umask, which on a shared host leaves
// every client's prompts and every harness's answers readable by anyone with
// an account. FileHarnesses takes the same care with its document, and for a
// weaker reason: that one may carry a bearer token, this one carries the
// conversations.
//
// Creating it here rather than chmod-ing afterwards is deliberate: SQLite
// gives the -wal and -shm files the mode of the database file, so the mode has
// to be right before the first connection rather than after it. A file that
// already exists is left as the operator has it.
func createPrivate(path string) error {
	// #nosec G304 -- the database path is operator configuration (UHP_DB), not
	// anything a request can reach.
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: create sqlite database: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("store: create sqlite database: %w", err)
	}
	return nil
}

func migrateSQLite(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("store: read sqlite schema version: %w", err)
	}
	if version == sqliteSchemaVersion {
		return nil
	}
	// A file written by a newer uhpd is not one this build can safely write
	// to: the columns it would ignore are the ones the other binary needs.
	// Refusing is a startup failure an operator can act on; opening it is data
	// loss they find out about later.
	if version > sqliteSchemaVersion {
		return fmt.Errorf("store: sqlite database is schema version %d, this build understands %d", version, sqliteSchemaVersion)
	}

	// DDL and the version stamp go in together. Half a schema recorded as a
	// whole one is the failure mode a migration has to rule out, and SQLite's
	// DDL is transactional, so ruling it out costs nothing.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin sqlite migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, stmt := range sqliteSchema {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: apply sqlite schema: %w", err)
		}
	}
	// A pragma cannot take a bound parameter, so the value is formatted in.
	// It is a constant in this package and never reaches here from input.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, sqliteSchemaVersion)); err != nil {
		return fmt.Errorf("store: stamp sqlite schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit sqlite migration: %w", err)
	}
	return nil
}

func (s *SQLiteStore) CreateTask(ctx context.Context, t *domain.Task) error {
	data, err := encodeTask(t)
	if err != nil {
		return err
	}
	// Upsert, because MemoryStore's CreateTask overwrites and the two engines
	// answer to one contract. Creating the same id twice is not something the
	// service does; an engine that rejected it would differ from the other one
	// only in how a bug elsewhere surfaced.
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO tasks (id, session_id, created_at, data) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			session_id = excluded.session_id,
			created_at = excluded.created_at,
			data       = excluded.data`,
		t.ID, t.SessionID, t.CreatedAt, data)
	if err != nil {
		return fmt.Errorf("store: create task %s: %w", t.ID, err)
	}
	return nil
}

func (s *SQLiteStore) UpdateTask(ctx context.Context, t *domain.Task) error {
	data, err := encodeTask(t)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE tasks SET session_id = ?, created_at = ?, data = ? WHERE id = ?`,
		t.SessionID, t.CreatedAt, data, t.ID)
	if err != nil {
		return fmt.Errorf("store: update task %s: %w", t.ID, err)
	}
	// SQLite counts every row the statement matched, not only those whose
	// values changed, so an update that rewrites a task identically still
	// reports one row — which is what lets "no rows" mean "no such task".
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update task %s: %w", t.ID, err)
	}
	if n == 0 {
		return fmt.Errorf("store: task %s not found", t.ID)
	}
	return nil
}

// GetTask separates the row that is not there from the read that did not
// happen: sql.ErrNoRows is found=false and no error, and everything else — a
// locked file, a corrupt page, a cancelled context — stays an error. Folding
// the two together is what let a storage failure be answered as a 404.
func (s *SQLiteStore) GetTask(ctx context.Context, id string) (*domain.Task, bool, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM tasks WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: get task %s: %w", id, err)
	}
	// A row that is there but will not decode is this store's failure, not a
	// missing task. The error is what a caller acts on; found is reported
	// truthfully beside it rather than left saying the row was never there.
	t, err := decodeTask(id, data)
	if err != nil {
		return nil, true, err
	}
	return t, true, nil
}

// DeleteTask removes a task's row.
//
// One statement and no transaction: the row is the whole task, artifacts
// included, because this engine stores a task as one JSON document. There is
// nothing else to keep consistent with it.
func (s *SQLiteStore) DeleteTask(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("store: delete task %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: delete task %s: %w", id, err)
	}
	return n > 0, nil
}

// AppendArtifact adds one artifact to a task's list.
//
// Read, decode, append, write — inside one transaction, because two harness
// updates producing files at the same time would otherwise each append to the
// list they read and one of the two files would not be there afterwards. The
// connection's _txlock=immediate takes the write lock at BEGIN, so the second
// caller queues rather than reading a document it is about to lose.
func (s *SQLiteStore) AppendArtifact(ctx context.Context, taskID string, a domain.Artifact) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: append artifact to %s: %w", taskID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var data string
	err = tx.QueryRowContext(ctx, `SELECT data FROM tasks WHERE id = ?`, taskID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: task %s not found", taskID)
	}
	if err != nil {
		return fmt.Errorf("store: append artifact to %s: %w", taskID, err)
	}
	task, err := decodeTask(taskID, data)
	if err != nil {
		return err
	}
	task.Artifacts = append(task.Artifacts, a)
	updated, err := encodeTask(task)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET data = ? WHERE id = ?`, updated, taskID); err != nil {
		return fmt.Errorf("store: append artifact to %s: %w", taskID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: append artifact to %s: %w", taskID, err)
	}
	return nil
}

func (s *SQLiteStore) CreateSession(ctx context.Context, sess *domain.Session) error {
	data, err := encodeSession(sess)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO sessions (id, harness_id, created_at, data) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			harness_id = excluded.harness_id,
			created_at = excluded.created_at,
			data       = excluded.data`,
		sess.ID, sess.HarnessID, sess.CreatedAt, data)
	if err != nil {
		return fmt.Errorf("store: create session %s: %w", sess.ID, err)
	}
	return nil
}

// GetSession splits absence from failure the way GetTask does.
func (s *SQLiteStore) GetSession(ctx context.Context, id string) (*domain.Session, bool, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM sessions WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: get session %s: %w", id, err)
	}
	sess, err := decodeSession(id, data)
	if err != nil {
		return nil, true, err
	}
	return sess, true, nil
}

func (s *SQLiteStore) UpdateSession(ctx context.Context, sess *domain.Session) error {
	data, err := encodeSession(sess)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE sessions SET harness_id = ?, created_at = ?, data = ? WHERE id = ?`,
		sess.HarnessID, sess.CreatedAt, data, sess.ID)
	if err != nil {
		return fmt.Errorf("store: update session %s: %w", sess.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update session %s: %w", sess.ID, err)
	}
	if n == 0 {
		return fmt.Errorf("store: session %s not found", sess.ID)
	}
	return nil
}

// DeleteSession removes a session's row and every task row that names it.
//
// Two statements and therefore a transaction, unlike DeleteTask: the two tables
// have no foreign key between them — the schema has never declared one, and
// adding one now would be a migration for a rule this method already enforces —
// so nothing but this transaction stops a crash between the statements from
// leaving a session unreadable and its history behind. The tasks go first, so a
// reader that finds the session still there also finds its turns.
//
// The `found` flag is the session's own row, not the tasks': a session with no
// tasks yet is still a session, and deleting it is still a delete.
func (s *SQLiteStore) DeleteSession(ctx context.Context, id string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("store: delete session %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()

	// The share first. It is the only row here that is a live capability rather
	// than a record, so if this transaction is going to fail part-way, the id
	// that lets a stranger read the conversation is the one that should already
	// be gone.
	if _, err := tx.ExecContext(ctx, `DELETE FROM shares WHERE session_id = ?`, id); err != nil {
		return false, fmt.Errorf("store: delete session %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE session_id = ?`, id); err != nil {
		return false, fmt.Errorf("store: delete session %s: %w", id, err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("store: delete session %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: delete session %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("store: delete session %s: %w", id, err)
	}
	return n > 0, nil
}

// ListSessions returns one page of sessions, newest first.
//
// The order is total — newest created_at first, ties broken by id ascending —
// for the reason MemoryStore gives: cursor paging over an unstable order
// silently skips and repeats rows.
func (s *SQLiteStore) ListSessions(ctx context.Context, f domain.SessionFilter) (domain.SessionPage, error) {
	// The upper arm is load-bearing, not politeness about page sizes. f.Limit
	// is `?limit=` off the query string, which the transport passes through
	// without a range of its own, and it sizes the slice the page is read into
	// as well as the SQL LIMIT. Without it one request asking for a billion
	// would have this preallocate eight gigabytes of pointers before reading a
	// row. Anything out of range takes the default rather than the nearest
	// legal value, because a client that asked for 10000 has misread the
	// endpoint and handing back a full 100 would hide that; MemoryStore reads
	// it the same way, so paging does not depend on which store is behind it.
	limit := f.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	var (
		where []string
		args  []any
	)
	if f.HarnessID != "" {
		where = append(where, `harness_id = ?`)
		args = append(args, f.HarnessID)
	}
	if f.Cursor != "" {
		after, found, err := s.cursorPosition(ctx, f)
		if err != nil {
			return domain.SessionPage{}, err
		}
		// A cursor is the id of the previous page's last row, so the boundary
		// is that row's place in the order — an id alone orders nothing. When
		// the row is not there, or this filter cannot see it, there is no
		// boundary to resume from and the listing starts at the beginning
		// rather than guessing; that is also what MemoryStore does, and
		// guessing would skip rows the client has never seen.
		if found {
			where = append(where, `(created_at < ? OR (created_at = ? AND id > ?))`)
			args = append(args, after, after, f.Cursor)
		}
	}

	query := `SELECT data FROM sessions`
	if len(where) > 0 {
		// #nosec G202 -- the fragments joined here are backtick literals
		// written above, and every value is a `?` bound through args. Nothing
		// a caller sends reaches the statement text.
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY created_at DESC, id ASC LIMIT ?`
	// One row past the page. UHP forbids making a client infer the end from a
	// short page — the heuristic is wrong exactly when a page is full — so the
	// question is answered rather than guessed at.
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return domain.SessionPage{}, fmt.Errorf("store: list sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	page := make([]*domain.Session, 0, limit)
	more := false
	for rows.Next() {
		if len(page) == limit {
			more = true
			break
		}
		var data string
		if err := rows.Scan(&data); err != nil {
			return domain.SessionPage{}, fmt.Errorf("store: list sessions: %w", err)
		}
		sess, err := decodeSession("", data)
		if err != nil {
			return domain.SessionPage{}, err
		}
		page = append(page, sess)
	}
	if err := rows.Err(); err != nil {
		return domain.SessionPage{}, fmt.Errorf("store: list sessions: %w", err)
	}

	next := ""
	if more && len(page) > 0 {
		next = page[len(page)-1].ID
	}
	return domain.SessionPage{Sessions: page, NextCursor: next}, nil
}

// cursorPosition resolves a cursor id to the ordering value of its row, under
// the same filter the listing uses.
func (s *SQLiteStore) cursorPosition(ctx context.Context, f domain.SessionFilter) (int64, bool, error) {
	query := `SELECT created_at FROM sessions WHERE id = ?`
	args := []any{f.Cursor}
	if f.HarnessID != "" {
		query += ` AND harness_id = ?`
		args = append(args, f.HarnessID)
	}
	var createdAt int64
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("store: resolve session cursor: %w", err)
	}
	return createdAt, true, nil
}

// ListUnfinishedTasks returns every task still in_progress. See service.Store.
//
// The status lives inside `data`, so this reads it with json_extract and scans
// the table: there is no index on it, and none is worth a migration. The one
// caller runs once, at boot, before anything else is served.
func (s *SQLiteStore) ListUnfinishedTasks(ctx context.Context) ([]*domain.Task, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, data FROM tasks WHERE json_extract(data, '$.status') = ?`,
		string(uhp.StatusInProgress))
	if err != nil {
		return nil, fmt.Errorf("store: list unfinished tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*domain.Task
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return nil, fmt.Errorf("store: list unfinished tasks: %w", err)
		}
		task, err := decodeTask(id, data)
		if err != nil {
			return nil, err
		}
		out = append(out, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list unfinished tasks: %w", err)
	}
	return out, nil
}

// ListSessionTasks returns a session's tasks in the order they ran.
func (s *SQLiteStore) ListSessionTasks(ctx context.Context, sessionID string) ([]*domain.Task, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT data FROM tasks WHERE session_id = ? ORDER BY created_at ASC, rowid ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: list tasks for %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]*domain.Task, 0, 4)
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, fmt.Errorf("store: list tasks for %s: %w", sessionID, err)
		}
		task, err := decodeTask("", data)
		if err != nil {
			return nil, err
		}
		out = append(out, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list tasks for %s: %w", sessionID, err)
	}
	return out, nil
}

// CreateShare records a session's read-only view, or reports the one it already
// has.
//
// The read and the insert are one transaction, and the connection is opened
// with `_txlock=immediate`, so BEGIN takes the write lock and a second caller
// asking the same question waits rather than reading "no share" alongside the
// first. Without that, two concurrent shares of one session would both decide
// to mint and the `session_id` UNIQUE constraint would fail one of them — a 500
// where an idempotent endpoint owes a 200 carrying the id that won.
func (s *SQLiteStore) CreateShare(ctx context.Context, sh *domain.Share) (*domain.Share, bool, error) {
	fail := func(err error) (*domain.Share, bool, error) {
		return nil, false, fmt.Errorf("store: create share for %s: %w", sh.SessionID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback() }()

	// The session, inside the transaction. The two tables have no foreign key —
	// see DeleteSession — so this is what stops a share being inserted for a
	// conversation a concurrent DELETE /v1/sessions/{id} is removing.
	var present int
	switch err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM sessions WHERE id = ?`, sh.SessionID).Scan(&present); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return fail(err)
	}

	var existing domain.Share
	err = tx.QueryRowContext(ctx,
		`SELECT id, session_id, created_at FROM shares WHERE session_id = ?`, sh.SessionID).
		Scan(&existing.ID, &existing.SessionID, &existing.CreatedAt)
	switch {
	case err == nil:
		// Committing a read-only transaction rather than letting the deferred
		// rollback take it, so the write lock is given back at the same point
		// on both paths.
		if err := tx.Commit(); err != nil {
			return fail(err)
		}
		return &existing, true, nil
	case !errors.Is(err, sql.ErrNoRows):
		return fail(err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO shares (id, session_id, created_at) VALUES (?, ?, ?)`,
		sh.ID, sh.SessionID, sh.CreatedAt); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	out := *sh
	return &out, true, nil
}

// GetShare resolves a share id, splitting absence from failure the way
// GetSession does. A revoked id is absent, which is the same answer an id that
// never existed gets: a probe learns nothing from the difference.
func (s *SQLiteStore) GetShare(ctx context.Context, shareID string) (*domain.Share, bool, error) {
	return s.readShare(ctx, `SELECT id, session_id, created_at FROM shares WHERE id = ?`, shareID)
}

// GetSessionShare finds a session's share, if it has one.
func (s *SQLiteStore) GetSessionShare(ctx context.Context, sessionID string) (*domain.Share, bool, error) {
	return s.readShare(ctx, `SELECT id, session_id, created_at FROM shares WHERE session_id = ?`, sessionID)
}

// readShare runs one of the two single-row share queries. The two differ only
// in which column they select on, and a second hand-written scan is a second
// place for the column order to drift from the struct.
func (s *SQLiteStore) readShare(ctx context.Context, query, key string) (*domain.Share, bool, error) {
	var sh domain.Share
	err := s.db.QueryRowContext(ctx, query, key).Scan(&sh.ID, &sh.SessionID, &sh.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: read share %s: %w", key, err)
	}
	return &sh, true, nil
}

// CountShares reports how many shares this store holds.
//
// COUNT(*) rather than a listing for the caller to measure, because the number
// is all the caller wants and a share id is a credential: rows nobody asked for
// should not travel to somebody who only wanted to know whether there are any.
func (s *SQLiteStore) CountShares(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM shares`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count shares: %w", err)
	}
	return n, nil
}

// DeleteSessionShare revokes a session's share and reports which id it removed,
// with found=false for a session that had none.
//
// `DELETE ... RETURNING` rather than a read and then a delete: the id reported
// has to be the id this statement removed, or a revoke racing a re-share would
// name the wrong link. SQLite has had RETURNING since 3.35 and the driver is
// well past it.
func (s *SQLiteStore) DeleteSessionShare(ctx context.Context, sessionID string) (string, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx,
		`DELETE FROM shares WHERE session_id = ? RETURNING id`, sessionID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: revoke share for %s: %w", sessionID, err)
	}
	return id, true, nil
}
