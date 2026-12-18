package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hasElvin/notebook2trakt/internal/gemini"
	"github.com/hasElvin/notebook2trakt/internal/matcher"
	"github.com/hasElvin/notebook2trakt/internal/store"
	"github.com/hasElvin/notebook2trakt/internal/trakt"
)

func ip(v int) *int       { return &v }
func sp(v string) *string { return &v }

type fakeExtractor struct {
	result *gemini.PageResult
	err    error
	prevs  [][]string
}

func (f *fakeExtractor) ExtractPage(_ context.Context, jpg []byte, prev []string) (*gemini.PageResult, error) {
	if _, err := jpeg.Decode(bytes.NewReader(jpg)); err != nil {
		return nil, errors.New("extractor got a non-JPEG")
	}
	f.prevs = append(f.prevs, prev)
	return f.result, f.err
}

type fakeTrakt struct {
	watched      map[int]bool
	watchedCalls int
	notFound     map[int]bool
	added        []int // accepted by Trakt
	sent         []int // everything sent to Trakt
	addErr       error
}

func (f *fakeTrakt) Movie(_ context.Context, id string) (*trakt.Movie, error) {
	return &trakt.Movie{Title: "Movie " + id, Year: 2000}, nil
}

func (f *fakeTrakt) AddMoviesToHistory(_ context.Context, ids []int) (*trakt.HistoryResult, error) {
	if f.addErr != nil {
		return nil, f.addErr
	}
	f.sent = append(f.sent, ids...)
	res := &trakt.HistoryResult{}
	for _, id := range ids {
		if f.notFound[id] {
			res.NotFound.Movies = append(res.NotFound.Movies, struct {
				IDs trakt.IDs `json:"ids"`
			}{IDs: trakt.IDs{Trakt: id}})
			continue
		}
		f.added = append(f.added, id)
		res.Added.Movies++
	}
	return res, nil
}

func (f *fakeTrakt) WatchedSet(context.Context) (map[int]bool, error) {
	f.watchedCalls++
	return f.watched, nil
}

func (f *fakeTrakt) SearchMovies(_ context.Context, q string, _ int) ([]trakt.SearchResult, error) {
	movies := map[string]trakt.Movie{
		"The Green Mile": {Title: "The Green Mile", Year: 1999, IDs: trakt.IDs{Trakt: 390}},
		"Harry Potter and the Philosopher's Stone": {Title: "Harry Potter and the Philosopher's Stone", Year: 2001, IDs: trakt.IDs{Trakt: 545}},
		"Harry Potter and the Chamber of Secrets":  {Title: "Harry Potter and the Chamber of Secrets", Year: 2002, IDs: trakt.IDs{Trakt: 546}},
	}
	if m, ok := movies[q]; ok {
		return []trakt.SearchResult{{Type: "movie", Movie: m}}, nil
	}
	return nil, nil
}

func (f *fakeTrakt) MovieAliases(context.Context, int) ([]trakt.Alias, error) { return nil, nil }

func photo(t *testing.T) *bytes.Reader {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 60, 80))
	img.Set(1, 1, color.Black)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(buf.Bytes())
}

func newService(t *testing.T, ex *fakeExtractor, ft *fakeTrakt) *Service {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "n2t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &Service{
		Store: st, Extractor: ex, Trakt: ft, Matcher: &matcher.Matcher{Trakt: ft},
		PhotoDir: filepath.Join(dir, "pages"), WatchedMaxAge: 10 * time.Minute,
	}
}

func page1() *gemini.PageResult {
	return &gemini.PageResult{Items: []gemini.Item{
		{LineNo: ip(1), RawText: "The Green Mile", Title: sp("The Green Mile"), Year: ip(1999), Confidence: "high"},
		{LineNo: ip(4), RawText: "Harry Potter 1", Title: sp("Harry Potter and the Philosopher's Stone"), Year: ip(2001), Confidence: "high"},
		{LineNo: ip(5), RawText: "Harry Potter 2", Title: sp("Harry Potter and the Chamber of Secrets"), Year: ip(2002), Confidence: "high"},
		{LineNo: ip(9), RawText: "???", Confidence: "low"},
	}}
}

func TestAddPageEndToEnd(t *testing.T) {
	ex := &fakeExtractor{result: page1()}
	ft := &fakeTrakt{watched: map[int]bool{545: true}}
	s := newService(t, ex, ft)
	ctx := context.Background()

	p, err := s.AddPage(ctx, 1, photo(t))
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != store.PageExtracted {
		t.Fatalf("page status = %s (%s)", p.Status, p.Error)
	}
	fi, err := os.Stat(p.ImagePath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("photo not stored privately: %v %v", fi, err)
	}

	items, _ := s.Store.ListItems(ctx, p.ID)
	got := map[string]string{}
	for _, it := range items {
		got[it.RawText] = it.Status
	}
	want := map[string]string{
		"The Green Mile": store.ItemMatched,
		"Harry Potter 1": store.ItemAlreadyWatched,
		"Harry Potter 2": store.ItemMatched,
		"???":            store.ItemUnresolved,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: status %s, want %s", k, got[k], v)
		}
	}
	if items[0].TraktID == nil || *items[0].TraktID != 390 || items[0].TraktTitle != "The Green Mile" || *items[0].TraktYear != 1999 {
		t.Errorf("chosen movie not stored: %+v", items[0])
	}

	// Same page number again is refused.
	if _, err := s.AddPage(ctx, 1, photo(t)); !errors.Is(err, ErrPageExists) {
		t.Errorf("duplicate page err = %v", err)
	}

	// Page 2: gets page 1's tail as context; HP2 again is a cross-page duplicate.
	ex.result = &gemini.PageResult{Items: []gemini.Item{
		{LineNo: ip(15), RawText: "HP 2 again", Title: sp("Harry Potter and the Chamber of Secrets"), Year: ip(2002), Confidence: "high"},
	}}
	p2, err := s.AddPage(ctx, 2, photo(t))
	if err != nil {
		t.Fatal(err)
	}
	if prev := ex.prevs[1]; len(prev) != 4 || prev[2] != "5) Harry Potter 2 → Harry Potter and the Chamber of Secrets (2002)" {
		t.Errorf("previous-page context = %q", prev)
	}
	items2, _ := s.Store.ListItems(ctx, p2.ID)
	if items2[0].Status != store.ItemAlreadyWatched || !strings.Contains(items2[0].Note, "p1 #5") {
		t.Errorf("cross-page duplicate: %+v", items2[0])
	}

	// Watched list fetched from Trakt once, then served from the cache.
	if ft.watchedCalls != 1 {
		t.Errorf("watched fetched %d times, want 1", ft.watchedCalls)
	}

	// Delete removes the photo too.
	if err := s.DeletePage(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.ImagePath); !os.IsNotExist(err) {
		t.Errorf("photo not deleted: %v", err)
	}
}

func TestProcessErrorMarksPage(t *testing.T) {
	ex := &fakeExtractor{err: errors.New("gemini: 503 Service Unavailable")}
	s := newService(t, ex, &fakeTrakt{})
	ctx := context.Background()
	p, err := s.AddPage(ctx, 3, photo(t))
	if err == nil || p == nil {
		t.Fatalf("expected error and a kept page, got %v %v", p, err)
	}
	got, _ := s.Store.GetPage(ctx, p.ID)
	if got.Status != store.PageError || !strings.Contains(got.Error, "503") {
		t.Errorf("page = %+v", got)
	}
	// Re-run after the outage succeeds.
	ex.err, ex.result = nil, page1()
	if err := s.ProcessPage(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.Store.GetPage(ctx, p.ID); got.Status != store.PageExtracted || got.Error != "" {
		t.Errorf("after re-run = %+v", got)
	}
}

func TestSyncedPageCannotBeReprocessed(t *testing.T) {
	s := newService(t, &fakeExtractor{result: page1()}, &fakeTrakt{})
	ctx := context.Background()
	p, err := s.AddPage(ctx, 1, photo(t))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Store.SetPageStatus(ctx, p.ID, store.PageSynced, "")
	if err := s.ProcessPage(ctx, p.ID); err == nil {
		t.Fatal("re-processing a synced page must be refused")
	}
}

func TestWatchedCacheRefresh(t *testing.T) {
	ft := &fakeTrakt{watched: map[int]bool{1: true}}
	s := newService(t, &fakeExtractor{}, ft)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	ctx := context.Background()

	if _, err := s.WatchedSet(ctx, false); err != nil || ft.watchedCalls != 1 {
		t.Fatalf("first load: calls=%d err=%v", ft.watchedCalls, err)
	}
	now = now.Add(5 * time.Minute)
	_, _ = s.WatchedSet(ctx, false)
	if ft.watchedCalls != 1 {
		t.Errorf("fresh cache should not hit Trakt")
	}
	now = now.Add(10 * time.Minute)
	_, _ = s.WatchedSet(ctx, false)
	if ft.watchedCalls != 2 {
		t.Errorf("stale cache should refresh")
	}
	_, _ = s.WatchedSet(ctx, true)
	if ft.watchedCalls != 3 {
		t.Errorf("force should refresh")
	}
}

func TestAddPageRejectsBadInput(t *testing.T) {
	s := newService(t, &fakeExtractor{}, &fakeTrakt{})
	if _, err := s.AddPage(context.Background(), 0, photo(t)); err == nil {
		t.Error("page 0 accepted")
	}
	if _, err := s.AddPage(context.Background(), 1, strings.NewReader("not an image")); err == nil {
		t.Error("garbage photo accepted")
	}
}
