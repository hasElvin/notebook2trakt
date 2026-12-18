package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hasElvin/notebook2trakt/internal/gemini"
	"github.com/hasElvin/notebook2trakt/internal/store"
)

func TestScanFolder(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"10.jpg", "2.JPG", "1.jpeg", "3.png", "notes.txt", "cover.jpg", "4.heic", ".DS_Store", "02.jpg"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Mkdir(filepath.Join(dir, "5.jpg"), 0o700) // a directory, ignored

	files, warnings, err := ScanFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, f := range files {
		got = append(got, f.PageNo)
	}
	if fmt.Sprint(got) != "[1 2 3 10]" {
		t.Errorf("pages = %v, want [1 2 3 10]", got)
	}
	all := strings.Join(warnings, "\n")
	for _, w := range []string{"notes.txt: ignored", "cover.jpg: ignored", "4.heic: HEIC", "page 2 already taken", "page 4 is missing", "page 9 is missing"} {
		if !strings.Contains(all, w) {
			t.Errorf("missing warning %q in:\n%s", w, all)
		}
	}
	if strings.Contains(all, ".DS_Store") {
		t.Error("hidden files should be ignored silently")
	}
}

func TestSyncAll(t *testing.T) {
	ft := &fakeTrakt{watched: map[int]bool{545: true}, notFound: map[int]bool{390: true}}
	ex := &fakeExtractor{result: page1()}
	s := newService(t, ex, ft)
	ctx := context.Background()

	p1, err := s.AddPage(ctx, 1, photo(t))
	if err != nil {
		t.Fatal(err)
	}
	// HP2 watched on Trakt *after* matching (e.g. an interrupted earlier run).
	ft.watched = map[int]bool{545: true, 546: true}

	res, err := s.SyncAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ft.sent) != "[390]" {
		t.Errorf("sent to Trakt = %v, want only 390 (546 is watched now)", ft.sent)
	}
	if len(res.AlreadyWatched) != 1 || *res.AlreadyWatched[0].TraktID != 546 {
		t.Errorf("already watched = %+v", res.AlreadyWatched)
	}
	if len(res.NotFound) != 1 || len(res.Added) != 0 {
		t.Errorf("not found = %d, added = %d", len(res.NotFound), len(res.Added))
	}

	problems, _ := s.Problems(ctx)
	var raws []string
	for _, p := range problems {
		raws = append(raws, p.RawText+"="+p.Status)
	}
	if strings.Join(raws, ",") != "The Green Mile=failed,???=unresolved" {
		t.Errorf("problems = %v", raws)
	}
	pg, _ := s.Store.GetPage(ctx, p1.ID)
	if pg.Status != store.PageSynced {
		t.Errorf("page status = %s", pg.Status)
	}

	// Second run sends nothing.
	ft.sent = nil
	if _, err := s.SyncAll(ctx); err != nil || len(ft.sent) != 0 {
		t.Fatalf("second sync sent %v (%v)", ft.sent, err)
	}
}

func TestSyncAllAddsAndDedupesAcrossPages(t *testing.T) {
	ft := &fakeTrakt{watched: map[int]bool{}}
	ex := &fakeExtractor{result: &gemini.PageResult{Items: []gemini.Item{
		{LineNo: ip(1), RawText: "GM", Title: sp("The Green Mile"), Year: ip(1999), Confidence: "high"},
		{LineNo: ip(2), RawText: "HP2", Title: sp("Harry Potter and the Chamber of Secrets"), Year: ip(2002), Confidence: "high"},
	}}}
	s := newService(t, ex, ft)
	ctx := context.Background()
	if _, err := s.AddPage(ctx, 1, photo(t)); err != nil {
		t.Fatal(err)
	}
	// Force a duplicate that matching could not see: approve the same ID on page 2.
	ex.result = &gemini.PageResult{Items: []gemini.Item{{LineNo: ip(3), RawText: "???", Confidence: "low"}}}
	p2, _ := s.AddPage(ctx, 2, photo(t))
	items, _ := s.Store.ListItems(ctx, p2.ID)
	items[0].Status, items[0].TraktID = store.ItemApproved, ip(390)
	_ = s.Store.UpdateItem(ctx, &items[0])

	res, err := s.SyncAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ft.added) != 2 || len(res.Added) != 2 || len(res.AlreadyWatched) != 1 || !strings.Contains(res.AlreadyWatched[0].Note, "duplicate in notebook (p1 #1)") {
		t.Fatalf("added=%v res=%+v", ft.added, res)
	}
	set, _, _ := s.Store.WatchedSet(ctx)
	if !set[390] || !set[546] {
		t.Errorf("local watched cache not updated: %v", set)
	}
}

func TestSyncAllKeepsItemsOnTraktError(t *testing.T) {
	ft := &fakeTrakt{watched: map[int]bool{}, addErr: errors.New("trakt 502")}
	s := newService(t, &fakeExtractor{result: page1()}, ft)
	ctx := context.Background()
	if _, err := s.AddPage(ctx, 1, photo(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncAll(ctx); err == nil || !strings.Contains(err.Error(), "run again") {
		t.Fatalf("err = %v", err)
	}
	pending, _ := s.PendingAdds(ctx)
	if len(pending) != 3 {
		t.Errorf("items should stay pending after a failed sync, got %d", len(pending))
	}
}

func TestMarkItemAddedAndSkipped(t *testing.T) {
	s := newService(t, &fakeExtractor{result: page1()}, &fakeTrakt{watched: map[int]bool{}})
	ctx := context.Background()
	if _, err := s.AddPage(ctx, 1, photo(t)); err != nil {
		t.Fatal(err)
	}
	problems, _ := s.Problems(ctx)
	if len(problems) != 1 {
		t.Fatalf("problems = %d", len(problems))
	}
	id := problems[0].ID
	if err := s.MarkItemAdded(ctx, id, 777, "Some Movie", 2001); err != nil {
		t.Fatal(err)
	}
	it, _ := s.Store.GetItem(ctx, id)
	if it.Status != store.ItemAdded || *it.TraktID != 777 {
		t.Errorf("item = %+v", it)
	}
	if err := s.MarkItemSkipped(ctx, id, ""); err == nil {
		t.Error("skipping an added item should fail")
	}
	if err := s.MarkItemAdded(ctx, 99999, 1, "", 0); err == nil {
		t.Error("unknown item should fail")
	}

	pending, _ := s.PendingAdds(ctx)
	if err := s.MarkItemSkipped(ctx, pending[0].ID, "watched a remake"); err != nil {
		t.Fatal(err)
	}
	it, _ = s.Store.GetItem(ctx, pending[0].ID)
	if it.Status != store.ItemSkipped || !strings.Contains(it.Note, "remake") {
		t.Errorf("skipped item = %+v", it)
	}
}
