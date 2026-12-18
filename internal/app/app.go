// Package app ties the pieces together: store a page photo, read it with
// Gemini, match the lines against Trakt and save the result. Both the CLI
// and the web UI use it. Only SyncPage and ChooseMovie (for a page that is
// already synced) write to Trakt, and only after an explicit user action.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/hasElvin/notebook2trakt/internal/gemini"
	"github.com/hasElvin/notebook2trakt/internal/imageutil"
	"github.com/hasElvin/notebook2trakt/internal/matcher"
	"github.com/hasElvin/notebook2trakt/internal/store"
	"github.com/hasElvin/notebook2trakt/internal/trakt"
)

// contextLines is how many lines of the previous page go into the prompt.
const contextLines = 5

// Extractor reads a page photo (implemented by *gemini.Client).
type Extractor interface {
	ExtractPage(ctx context.Context, jpeg []byte, prevContext []string) (*gemini.PageResult, error)
}

// TraktAPI is the part of the Trakt client the app needs (implemented by
// *trakt.Client).
type TraktAPI interface {
	WatchedSet(ctx context.Context) (map[int]bool, error)
	Movie(ctx context.Context, id string) (*trakt.Movie, error)
	SearchMovies(ctx context.Context, query string, limit int) ([]trakt.SearchResult, error)
	AddMoviesToHistory(ctx context.Context, traktIDs []int) (*trakt.HistoryResult, error)
}

// Service is the application core.
type Service struct {
	Store     *store.Store
	Extractor Extractor
	Trakt     TraktAPI
	Matcher   *matcher.Matcher
	PhotoDir  string

	// WatchedMaxAge: the cached watched list is refreshed from Trakt when
	// older than this.
	WatchedMaxAge time.Duration

	now func() time.Time
	// writeMu serialises item changes and Trakt writes, so a double tap on
	// "sync" can never add a movie twice.
	writeMu sync.Mutex
}

// ErrPageExists means a page with that number was already added.
var ErrPageExists = errors.New("page already exists")

func (s *Service) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// WatchedSet returns the watched Trakt IDs, refreshing the cache from Trakt
// if it is older than WatchedMaxAge or force is set.
func (s *Service) WatchedSet(ctx context.Context, force bool) (map[int]bool, error) {
	set, at, err := s.Store.WatchedSet(ctx)
	if err != nil {
		return nil, err
	}
	if !force && !at.IsZero() && s.clock().Sub(at) < s.WatchedMaxAge {
		return set, nil
	}
	fresh, err := s.Trakt.WatchedSet(ctx)
	if err != nil {
		return nil, fmt.Errorf("load watched movies from Trakt: %w", err)
	}
	if err := s.Store.ReplaceWatched(ctx, fresh, s.clock()); err != nil {
		return nil, err
	}
	return fresh, nil
}

// AddPage stores a new page photo and processes it right away (CLI).
func (s *Service) AddPage(ctx context.Context, pageNo int, photo io.Reader) (*store.Page, error) {
	page, err := s.SavePage(ctx, pageNo, photo)
	if err != nil {
		return nil, err
	}
	if err := s.ProcessPage(ctx, page.ID); err != nil {
		// The page is kept with status "error" so it can be re-run.
		return page, err
	}
	return s.Store.GetPage(ctx, page.ID)
}

// SavePage stores a new page photo with status "uploaded" without
// processing it (the web UI processes pages in the background). The photo
// is saved already rotated, resized and stripped of EXIF/GPS metadata.
func (s *Service) SavePage(ctx context.Context, pageNo int, photo io.Reader) (*store.Page, error) {
	if pageNo <= 0 {
		return nil, errors.New("page number must be 1 or more")
	}
	if existing, err := s.FindPage(ctx, pageNo); err != nil {
		return nil, err
	} else if existing != nil {
		return nil, fmt.Errorf("%w: page %d (id %d)", ErrPageExists, pageNo, existing.ID)
	}

	img, err := imageutil.Prepare(photo, imageutil.DefaultMaxEdge)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.PhotoDir, 0o700); err != nil {
		return nil, err
	}
	name := fmt.Sprintf("page-%03d-%d.jpg", pageNo, s.clock().UnixNano())
	path := filepath.Join(s.PhotoDir, name)
	if err := os.WriteFile(path, img.JPEG, 0o600); err != nil {
		return nil, err
	}
	page, err := s.Store.CreatePage(ctx, pageNo, path)
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return page, nil
}

// FindPage returns the page with this notebook number, or nil.
func (s *Service) FindPage(ctx context.Context, pageNo int) (*store.Page, error) {
	pages, err := s.Store.ListPages(ctx)
	if err != nil {
		return nil, err
	}
	for i := range pages {
		if pages[i].PageNo == pageNo {
			return &pages[i], nil
		}
	}
	return nil, nil
}

// DeletePage removes a page, its items and its photo.
func (s *Service) DeletePage(ctx context.Context, id int64) error {
	p, err := s.Store.GetPage(ctx, id)
	if err != nil {
		return err
	}
	if err := s.Store.DeletePage(ctx, id); err != nil {
		return err
	}
	if err := os.Remove(p.ImagePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ProcessPage (re-)extracts a page and matches its lines. On failure the
// page gets status "error" with the message, and the error is returned.
func (s *Service) ProcessPage(ctx context.Context, pageID int64) (err error) {
	page, err := s.Store.GetPage(ctx, pageID)
	if err != nil {
		return err
	}
	if page.Status == store.PageSynced {
		return errors.New("page is already synced to Trakt; re-running it is not allowed")
	}
	defer func() {
		if err != nil {
			_ = s.Store.SetPageStatus(context.WithoutCancel(ctx), pageID, store.PageError, err.Error())
		}
	}()

	jpeg, err := os.ReadFile(page.ImagePath)
	if err != nil {
		return fmt.Errorf("read photo: %w", err)
	}
	prev, err := s.Store.PreviousContext(ctx, page.PageNo, contextLines)
	if err != nil {
		return err
	}
	res, err := s.Extractor.ExtractPage(ctx, jpeg, prev)
	if err != nil {
		return err
	}

	watched, err := s.WatchedSet(ctx, false)
	if err != nil {
		return err
	}
	claimed, err := s.Store.ClaimedTraktIDs(ctx, pageID)
	if err != nil {
		return err
	}
	inputs := make([]matcher.Input, len(res.Items))
	for i, it := range res.Items {
		inputs[i] = matcher.FromGemini(it)
	}
	decisions, err := s.Matcher.MatchPage(ctx, inputs, watched, claimed)
	if err != nil {
		return err
	}

	items := make([]store.Item, len(res.Items))
	for i, it := range res.Items {
		items[i] = toItem(it, decisions[i])
	}
	if err := s.Store.ReplaceItems(ctx, pageID, items); err != nil {
		return err
	}
	return s.Store.SetPageStatus(ctx, pageID, store.PageExtracted, "")
}

func toItem(g gemini.Item, d matcher.Decision) store.Item {
	it := store.Item{
		LineNo:        g.LineNo,
		RawText:       g.RawText,
		GuessYear:     g.Year,
		Confidence:    g.Confidence,
		IsDocumentary: g.IsDocumentary,
		Status:        d.Status,
		Candidates:    d.Candidates,
		Note:          d.Note,
	}
	if g.Title != nil {
		it.GuessTitle = *g.Title
	}
	if d.Chosen != nil {
		id, year := d.Chosen.TraktID, d.Chosen.Year
		it.TraktID, it.TraktTitle = &id, d.Chosen.Title
		if year != 0 {
			it.TraktYear = &year
		}
	}
	return it
}

// PageImage returns a page's stored photo (for the web UI).
func (s *Service) PageImage(ctx context.Context, pageID int64) ([]byte, error) {
	p, err := s.Store.GetPage(ctx, pageID)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p.ImagePath)
}

// compile-time checks that the real clients fit the interfaces.
var (
	_ Extractor        = (*gemini.Client)(nil)
	_ TraktAPI         = (*trakt.Client)(nil)
	_ matcher.Searcher = (*trakt.Client)(nil)
)
