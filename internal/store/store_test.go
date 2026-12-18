package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func ip(v int) *int { return &v }

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "sub", "n2t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestMigrateIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n2t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.CreatePage(ctx, 1, "a.jpg"); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s2, err := Open(path) // re-open: migrations must not re-run
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()
	pages, err := s2.ListPages(ctx)
	if err != nil || len(pages) != 1 {
		t.Fatalf("pages=%v err=%v", pages, err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("db file should be 0600: %v %v", fi, err)
	}
}

func TestPagesLifecycle(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if n, _ := s.NextPageNo(ctx); n != 1 {
		t.Fatalf("NextPageNo on empty db = %d", n)
	}
	p2, _ := s.CreatePage(ctx, 2, "p2.jpg")
	p1, err := s.CreatePage(ctx, 1, "p1.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if p1.Status != PageUploaded || p1.CreatedAt.IsZero() {
		t.Errorf("new page = %+v", p1)
	}
	if n, _ := s.NextPageNo(ctx); n != 3 {
		t.Errorf("NextPageNo = %d, want 3", n)
	}
	pages, _ := s.ListPages(ctx)
	if len(pages) != 2 || pages[0].PageNo != 1 || pages[1].PageNo != 2 {
		t.Errorf("pages not ordered by page_no: %+v", pages)
	}

	if err := s.SetPageStatus(ctx, p2.ID, PageError, "gemini 503"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetPage(ctx, p2.ID)
	if got.Status != PageError || got.Error != "gemini 503" {
		t.Errorf("page after error = %+v", got)
	}
	_ = s.SetPageStatus(ctx, p2.ID, PageExtracted, "")
	if got, _ = s.GetPage(ctx, p2.ID); got.Error != "" {
		t.Errorf("error not cleared: %q", got.Error)
	}

	if err := s.SetPageStatus(ctx, 999, PageSynced, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing page err = %v", err)
	}
	if _, err := s.GetPage(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetPage missing = %v", err)
	}
}

func TestItemsRoundTripAndCascade(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	p, _ := s.CreatePage(ctx, 1, "p1.jpg")

	items := []Item{
		{LineNo: ip(2), RawText: "Harry Potter 2", GuessTitle: "Harry Potter and the Chamber of Secrets", GuessYear: ip(2002),
			Confidence: "high", Status: ItemMatched, TraktID: ip(546), TraktTitle: "Harry Potter and the Chamber of Secrets", TraktYear: ip(2002),
			Candidates: []Candidate{{TraktID: 546, Title: "Harry Potter and the Chamber of Secrets", Year: 2002, Score: 130}}},
		{LineNo: ip(1), RawText: "The Green Mile", GuessTitle: "The Green Mile", GuessYear: ip(1999), Confidence: "high", Status: ItemMatched, TraktID: ip(390)},
		{RawText: "illegible", Confidence: "low", Status: ItemUnresolved, IsDocumentary: true, Note: "no title"},
	}
	if err := s.ReplaceItems(ctx, p.ID, items); err != nil {
		t.Fatal(err)
	}
	if items[0].ID == 0 || items[0].PageID != p.ID {
		t.Fatal("IDs not filled in")
	}

	got, err := s.ListItems(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].RawText != "The Green Mile" || got[1].RawText != "Harry Potter 2" || got[2].LineNo != nil {
		t.Fatalf("order by line_no (nulls last) broken: %+v", got)
	}
	hp := got[1]
	if !reflect.DeepEqual(hp.Candidates, items[0].Candidates) || *hp.TraktID != 546 || *hp.GuessYear != 2002 {
		t.Errorf("round trip mismatch: %+v", hp)
	}
	if !got[2].IsDocumentary || got[2].Note != "no title" || got[2].TraktID != nil {
		t.Errorf("nullable fields wrong: %+v", got[2])
	}

	// Update: approve a candidate.
	hp.Status = ItemApproved
	hp.Note = "picked by hand"
	if err := s.UpdateItem(ctx, &hp); err != nil {
		t.Fatal(err)
	}
	one, _ := s.GetItem(ctx, hp.ID)
	if one.Status != ItemApproved || one.Note != "picked by hand" {
		t.Errorf("update not saved: %+v", one)
	}

	// Re-extraction replaces items.
	if err := s.ReplaceItems(ctx, p.ID, []Item{{RawText: "x", Status: ItemUnresolved}}); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.ListItems(ctx, p.ID); len(got) != 1 {
		t.Fatalf("items not replaced: %d", len(got))
	}

	// Deleting the page cascades to items.
	if err := s.DeletePage(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetItem(ctx, got[0].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("item survived page delete: %v", err)
	}
}

func TestListByStatusClaimedAndStats(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	p1, _ := s.CreatePage(ctx, 1, "p1.jpg")
	p2, _ := s.CreatePage(ctx, 2, "p2.jpg")
	_ = s.ReplaceItems(ctx, p1.ID, []Item{
		{LineNo: ip(1), RawText: "A", Status: ItemAdded, TraktID: ip(10)},
		{LineNo: ip(2), RawText: "B", Status: ItemUnresolved},
		{LineNo: ip(3), RawText: "C", Status: ItemAlreadyWatched, TraktID: ip(11)},
	})
	_ = s.ReplaceItems(ctx, p2.ID, []Item{
		{LineNo: ip(15), RawText: "D", Status: ItemFailed, TraktID: ip(12)},
		{LineNo: ip(16), RawText: "E", Status: ItemMatched, TraktID: ip(13)},
		{LineNo: ip(17), RawText: "F", Status: ItemNeedsReview},
	})
	_ = s.SetPageStatus(ctx, p1.ID, PageSynced, "")

	un, err := s.ListByStatus(ctx, ItemUnresolved, ItemFailed)
	if err != nil {
		t.Fatal(err)
	}
	if len(un) != 2 || un[0].RawText != "B" || un[0].PageNo != 1 || un[1].RawText != "D" || un[1].PageNo != 2 {
		t.Fatalf("unresolved = %+v", un)
	}

	claimed, err := s.ClaimedTraktIDs(ctx, p2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(claimed, map[int]string{10: "p1 #1"}) {
		t.Errorf("claimed = %v", claimed)
	}

	st, err := s.GetStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := Stats{Pages: 2, SyncedPages: 1, Items: 6, Added: 1, AlreadyWatched: 1, Unresolved: 2, NeedsReview: 1}
	if *st != want {
		t.Errorf("stats = %+v, want %+v", *st, want)
	}
}

func TestPreviousContext(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if prev, err := s.PreviousContext(ctx, 1, 5); err != nil || prev != nil {
		t.Fatalf("first page context = %v, %v", prev, err)
	}
	p1, _ := s.CreatePage(ctx, 1, "p1.jpg")
	var items []Item
	for i := 1; i <= 7; i++ {
		items = append(items, Item{LineNo: ip(i), RawText: "line", Status: ItemUnresolved})
	}
	items[5] = Item{LineNo: ip(6), RawText: "Sherlock Holmes 1", GuessTitle: "Sherlock Holmes", GuessYear: ip(2009), Status: ItemNeedsReview}
	items[6] = Item{LineNo: ip(7), RawText: "Sherlock Holmes 2", GuessTitle: "x", Status: ItemMatched,
		TraktTitle: "Sherlock Holmes: A Game of Shadows", TraktYear: ip(2011)}
	_ = s.ReplaceItems(ctx, p1.ID, items)

	prev, err := s.PreviousContext(ctx, 2, 5)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"3) line", "4) line", "5) line",
		"6) Sherlock Holmes 1 → Sherlock Holmes (2009)",
		"7) Sherlock Holmes 2 → Sherlock Holmes: A Game of Shadows (2011)"}
	if !reflect.DeepEqual(prev, want) {
		t.Errorf("context =\n%q\nwant\n%q", prev, want)
	}
}

func TestWatchedCache(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	set, at, err := s.WatchedSet(ctx)
	if err != nil || len(set) != 0 || !at.IsZero() {
		t.Fatalf("empty cache: %v %v %v", set, at, err)
	}
	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	if err := s.ReplaceWatched(ctx, map[int]bool{545: true, 1: true}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.AddWatched(ctx, []int{546, 545}); err != nil {
		t.Fatal(err)
	}
	set, at, _ = s.WatchedSet(ctx)
	if !reflect.DeepEqual(set, map[int]bool{1: true, 545: true, 546: true}) || !at.Equal(now) {
		t.Errorf("set=%v at=%v", set, at)
	}
	_ = s.ReplaceWatched(ctx, map[int]bool{7: true}, now.Add(time.Hour))
	if set, _, _ = s.WatchedSet(ctx); !reflect.DeepEqual(set, map[int]bool{7: true}) {
		t.Errorf("replace did not clear old ids: %v", set)
	}
}
