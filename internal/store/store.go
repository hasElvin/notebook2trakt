// Package store keeps pages, extracted items and the watched-movie cache in
// SQLite (pure Go driver, no CGO).
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Page statuses.
const (
	PageUploaded  = "uploaded"
	PageExtracted = "extracted"
	PageReviewed  = "reviewed"
	PageSynced    = "synced"
	PageError     = "error"
)

// Item statuses.
const (
	ItemMatched        = "matched"
	ItemNeedsReview    = "needs_review"
	ItemUnresolved     = "unresolved"
	ItemAlreadyWatched = "already_watched"
	ItemApproved       = "approved"
	ItemAdded          = "added"
	ItemFailed         = "failed"
	ItemSkipped        = "skipped" // user decided not to add it
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Page is one photographed notebook page.
type Page struct {
	ID        int64
	PageNo    int
	ImagePath string
	Status    string
	Error     string
	CreatedAt time.Time
}

// Candidate is a Trakt movie offered for review.
type Candidate struct {
	TraktID int    `json:"trakt_id"`
	Title   string `json:"title"`
	Year    int    `json:"year,omitempty"`
	Slug    string `json:"slug,omitempty"`
	Score   int    `json:"score"`
	Watched bool   `json:"watched,omitempty"`
}

// Item is one line of a page and its match.
type Item struct {
	ID            int64
	PageID        int64
	LineNo        *int
	RawText       string
	GuessTitle    string
	GuessYear     *int
	Confidence    string
	IsDocumentary bool
	Status        string
	TraktID       *int
	TraktTitle    string
	TraktYear     *int
	Candidates    []Candidate
	Note          string
	UpdatedAt     time.Time
}

// Store wraps the database.
type Store struct {
	db *sql.DB
}

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	// Create the file owner-only before SQLite opens it with default permissions.
	if f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600); err == nil {
		_ = f.Close()
	} else {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite allows one writer; a single connection avoids "database is locked".
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// migrations run in order; PRAGMA user_version records how many ran.
var migrations = []string{
	`CREATE TABLE pages (
		id          INTEGER PRIMARY KEY,
		page_no     INTEGER NOT NULL,
		image_path  TEXT NOT NULL,
		status      TEXT NOT NULL,
		error       TEXT,
		created_at  TEXT NOT NULL DEFAULT (datetime('now'))
	);
	CREATE TABLE items (
		id              INTEGER PRIMARY KEY,
		page_id         INTEGER NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
		line_no         INTEGER,
		raw_text        TEXT NOT NULL,
		guess_title     TEXT,
		guess_year      INTEGER,
		confidence      TEXT,
		is_documentary  INTEGER DEFAULT 0,
		status          TEXT NOT NULL,
		trakt_id        INTEGER,
		trakt_title     TEXT,
		trakt_year      INTEGER,
		candidates_json TEXT,
		note            TEXT,
		updated_at      TEXT NOT NULL DEFAULT (datetime('now'))
	);
	CREATE INDEX items_page ON items(page_id);
	CREATE INDEX items_trakt ON items(trakt_id);
	CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT);
	CREATE TABLE watched (trakt_id INTEGER PRIMARY KEY);`,
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = "+strconv.Itoa(i+1)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// --- pages ------------------------------------------------------------------

// CreatePage inserts a new page with status "uploaded".
func (s *Store) CreatePage(ctx context.Context, pageNo int, imagePath string) (*Page, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO pages (page_no, image_path, status) VALUES (?, ?, ?)`, pageNo, imagePath, PageUploaded)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.GetPage(ctx, id)
}

const pageCols = `id, page_no, image_path, status, COALESCE(error, ''), created_at`

func scanPage(row interface{ Scan(...any) error }) (*Page, error) {
	var p Page
	var created string
	if err := row.Scan(&p.ID, &p.PageNo, &p.ImagePath, &p.Status, &p.Error, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	p.CreatedAt = parseTime(created)
	return &p, nil
}

// GetPage loads one page.
func (s *Store) GetPage(ctx context.Context, id int64) (*Page, error) {
	return scanPage(s.db.QueryRowContext(ctx, `SELECT `+pageCols+` FROM pages WHERE id = ?`, id))
}

// ListPages returns all pages ordered by notebook page number.
func (s *Store) ListPages(ctx context.Context) ([]Page, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+pageCols+` FROM pages ORDER BY page_no, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Page
	for rows.Next() {
		p, err := scanPage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// NextPageNo suggests the next notebook page number.
func (s *Store) NextPageNo(ctx context.Context) (int, error) {
	var n sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(page_no) FROM pages`).Scan(&n); err != nil {
		return 0, err
	}
	return int(n.Int64) + 1, nil
}

// SetPageStatus updates a page's status and error message.
func (s *Store) SetPageStatus(ctx context.Context, id int64, status, errMsg string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE pages SET status = ?, error = NULLIF(?, '') WHERE id = ?`, status, errMsg, id)
	if err != nil {
		return err
	}
	return mustAffect(res)
}

// DeletePage removes a page and its items.
func (s *Store) DeletePage(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pages WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return mustAffect(res)
}

// --- items ------------------------------------------------------------------

// itemColumns lists the item columns, each prefixed with p (e.g. "i.").
func itemColumns(p string) string {
	return fmt.Sprintf(`%[1]sid, %[1]spage_id, %[1]sline_no, %[1]sraw_text, COALESCE(%[1]sguess_title, ''), %[1]sguess_year,
	COALESCE(%[1]sconfidence, ''), %[1]sis_documentary, %[1]sstatus, %[1]strakt_id, COALESCE(%[1]strakt_title, ''),
	%[1]strakt_year, COALESCE(%[1]scandidates_json, ''), COALESCE(%[1]snote, ''), %[1]supdated_at`, p)
}

var itemCols = itemColumns("")

func scanItem(row interface{ Scan(...any) error }) (*Item, error) {
	var it Item
	var lineNo, guessYear, traktID, traktYear sql.NullInt64
	var doc int
	var cands, updated string
	if err := row.Scan(&it.ID, &it.PageID, &lineNo, &it.RawText, &it.GuessTitle, &guessYear, &it.Confidence,
		&doc, &it.Status, &traktID, &it.TraktTitle, &traktYear, &cands, &it.Note, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	it.LineNo, it.GuessYear, it.TraktID, it.TraktYear = nullInt(lineNo), nullInt(guessYear), nullInt(traktID), nullInt(traktYear)
	it.IsDocumentary = doc != 0
	if cands != "" {
		if err := json.Unmarshal([]byte(cands), &it.Candidates); err != nil {
			return nil, fmt.Errorf("item %d: bad candidates_json: %w", it.ID, err)
		}
	}
	it.UpdatedAt = parseTime(updated)
	return &it, nil
}

// ReplaceItems deletes a page's items and inserts new ones (after
// (re-)extraction), in one transaction. IDs are filled in on items.
func (s *Store) ReplaceItems(ctx context.Context, pageID int64, items []Item) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE page_id = ?`, pageID); err != nil {
		return err
	}
	for i := range items {
		items[i].PageID = pageID
		args, err := itemArgs(&items[i])
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO items (page_id, line_no, raw_text, guess_title, guess_year, confidence,
			is_documentary, status, trakt_id, trakt_title, trakt_year, candidates_json, note)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, append([]any{pageID}, args...)...)
		if err != nil {
			return err
		}
		if items[i].ID, err = res.LastInsertId(); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func itemArgs(it *Item) ([]any, error) {
	var cands any
	if len(it.Candidates) > 0 {
		b, err := json.Marshal(it.Candidates)
		if err != nil {
			return nil, err
		}
		cands = string(b)
	}
	return []any{intArg(it.LineNo), it.RawText, nullStr(it.GuessTitle), intArg(it.GuessYear), nullStr(it.Confidence),
		boolInt(it.IsDocumentary), it.Status, intArg(it.TraktID), nullStr(it.TraktTitle), intArg(it.TraktYear),
		cands, nullStr(it.Note)}, nil
}

// UpdateItem saves an item's match fields (status, chosen movie, candidates, note).
func (s *Store) UpdateItem(ctx context.Context, it *Item) error {
	args, err := itemArgs(it)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE items SET line_no = ?, raw_text = ?, guess_title = ?, guess_year = ?,
		confidence = ?, is_documentary = ?, status = ?, trakt_id = ?, trakt_title = ?, trakt_year = ?,
		candidates_json = ?, note = ?, updated_at = datetime('now') WHERE id = ?`, append(args, it.ID)...)
	if err != nil {
		return err
	}
	return mustAffect(res)
}

// GetItem loads one item.
func (s *Store) GetItem(ctx context.Context, id int64) (*Item, error) {
	return scanItem(s.db.QueryRowContext(ctx, `SELECT `+itemCols+` FROM items WHERE id = ?`, id))
}

// ListItems returns a page's items in notebook order.
func (s *Store) ListItems(ctx context.Context, pageID int64) ([]Item, error) {
	return s.queryItems(ctx, `SELECT `+itemCols+` FROM items WHERE page_id = ? ORDER BY COALESCE(line_no, 1e9), id`, pageID)
}

// ItemWithPage is an item plus the notebook page number it came from.
type ItemWithPage struct {
	Item
	PageNo int
}

// ListByStatus returns items in any of the given statuses across all pages.
func (s *Store) ListByStatus(ctx context.Context, statuses ...string) ([]ItemWithPage, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")
	args := make([]any, len(statuses))
	for i, st := range statuses {
		args[i] = st
	}
	// Only constant column names and "?" placeholders are concatenated; values are bound parameters.
	q := "SELECT " + itemColumns("i.") + ", p.page_no FROM items i JOIN pages p ON p.id = i.page_id WHERE i.status IN (" + ph + ") ORDER BY p.page_no, COALESCE(i.line_no, 1e9), i.id" //nolint:gosec // see above
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ItemWithPage
	for rows.Next() {
		var pageNo int
		it, err := scanItem(scanTail{rows, &pageNo})
		if err != nil {
			return nil, err
		}
		out = append(out, ItemWithPage{Item: *it, PageNo: pageNo})
	}
	return out, rows.Err()
}

// ClaimedTraktIDs returns Trakt IDs chosen (matched/approved/added) on
// pages other than exceptPage, mapped to "p<page_no> #<line_no>" for notes.
func (s *Store) ClaimedTraktIDs(ctx context.Context, exceptPage int64) (map[int]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT i.trakt_id, p.page_no, i.line_no FROM items i JOIN pages p ON p.id = i.page_id
		WHERE i.page_id <> ? AND i.trakt_id IS NOT NULL AND i.status IN (?, ?, ?)
		ORDER BY p.page_no, COALESCE(i.line_no, 1e9)`, exceptPage, ItemMatched, ItemApproved, ItemAdded)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int]string{}
	for rows.Next() {
		var id, pageNo int
		var line sql.NullInt64
		if err := rows.Scan(&id, &pageNo, &line); err != nil {
			return nil, err
		}
		if _, seen := out[id]; !seen {
			out[id] = describeLine(pageNo, nullInt(line))
		}
	}
	return out, rows.Err()
}

func describeLine(pageNo int, line *int) string {
	if line == nil {
		return fmt.Sprintf("p%d", pageNo)
	}
	return fmt.Sprintf("p%d #%d", pageNo, *line)
}

// PreviousContext returns up to n resolved items from the page just before
// pageNo, formatted like "13) Sherlock Holmes 2 → Sherlock Holmes: A Game of Shadows (2011)".
func (s *Store) PreviousContext(ctx context.Context, pageNo, n int) ([]string, error) {
	var prevID int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM pages WHERE page_no < ? ORDER BY page_no DESC, id DESC LIMIT 1`, pageNo).Scan(&prevID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	items, err := s.ListItems(ctx, prevID)
	if err != nil {
		return nil, err
	}
	if len(items) > n {
		items = items[len(items)-n:]
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		var b strings.Builder
		if it.LineNo != nil {
			fmt.Fprintf(&b, "%d) ", *it.LineNo)
		}
		b.WriteString(it.RawText)
		title, year := it.TraktTitle, it.TraktYear
		if title == "" {
			title, year = it.GuessTitle, it.GuessYear
		}
		if title != "" {
			b.WriteString(" → ")
			b.WriteString(title)
			if year != nil {
				fmt.Fprintf(&b, " (%d)", *year)
			}
		}
		out = append(out, b.String())
	}
	return out, nil
}

// Stats summarises progress for the home screen.
type Stats struct {
	Pages, SyncedPages, Items, Added, AlreadyWatched, Unresolved, NeedsReview int
}

// GetStats counts pages and items by status.
func (s *Store) GetStats(ctx context.Context) (*Stats, error) {
	var st Stats
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(status = ?), 0) FROM pages`, PageSynced).
		Scan(&st.Pages, &st.SyncedPages); err != nil {
		return nil, err
	}
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(status = ?), 0), COALESCE(SUM(status = ?), 0),
		COALESCE(SUM(status IN (?, ?)), 0), COALESCE(SUM(status = ?), 0) FROM items`,
		ItemAdded, ItemAlreadyWatched, ItemUnresolved, ItemFailed, ItemNeedsReview).
		Scan(&st.Items, &st.Added, &st.AlreadyWatched, &st.Unresolved, &st.NeedsReview)
	if err != nil {
		return nil, err
	}
	return &st, nil
}

func (s *Store) queryItems(ctx context.Context, q string, args ...any) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

// --- watched cache & kv -----------------------------------------------------

const kvWatchedAt = "watched_refreshed_at"

// ReplaceWatched stores the full watched set from Trakt.
func (s *Store) ReplaceWatched(ctx context.Context, ids map[int]bool, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM watched`); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO watched (trakt_id) VALUES (?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for id := range ids {
		if _, err := stmt.ExecContext(ctx, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`,
		kvWatchedAt, at.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	return tx.Commit()
}

// AddWatched marks IDs as watched (after a successful sync).
func (s *Store) AddWatched(ctx context.Context, ids []int) error {
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO watched (trakt_id) VALUES (?)`, id); err != nil {
			return err
		}
	}
	return nil
}

// WatchedSet returns the cached watched IDs and when they were refreshed
// (zero time if never).
func (s *Store) WatchedSet(ctx context.Context) (map[int]bool, time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT trakt_id FROM watched`)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = rows.Close() }()
	set := map[int]bool{}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, time.Time{}, err
		}
		set[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, err
	}
	at, _ := s.GetKV(ctx, kvWatchedAt)
	t, _ := time.Parse(time.RFC3339, at)
	return set, t, nil
}

// GetKV reads a value ("" if missing).
func (s *Store) GetKV(ctx context.Context, k string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = ?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetKV writes a value.
func (s *Store) SetKV(ctx context.Context, k, v string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v)
	return err
}

// --- helpers ----------------------------------------------------------------

// scanTail scans the item columns plus one trailing column.
type scanTail struct {
	rows  *sql.Rows
	extra any
}

func (s scanTail) Scan(dest ...any) error { return s.rows.Scan(append(dest, s.extra)...) }

func mustAffect(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func nullInt(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

func intArg(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func parseTime(s string) time.Time {
	for _, layout := range []string{time.DateTime, time.RFC3339, time.RFC3339Nano} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}
