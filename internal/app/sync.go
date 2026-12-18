package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/hasElvin/notebook2trakt/internal/store"
)

// historyBatchSize is how many movies go into one POST /sync/history.
const historyBatchSize = 100

// ProblemStatuses are the item statuses the user has to look at by hand.
var ProblemStatuses = []string{store.ItemNeedsReview, store.ItemUnresolved, store.ItemFailed}

// SyncResult reports what SyncAll did.
type SyncResult struct {
	Added          []store.ItemWithPage
	AlreadyWatched []store.ItemWithPage // found in Trakt history just before adding, or duplicates
	NotFound       []store.ItemWithPage // Trakt rejected the ID
}

// PendingAdds lists items that SyncAll would add (matched or approved).
func (s *Service) PendingAdds(ctx context.Context) ([]store.ItemWithPage, error) {
	return s.Store.ListByStatus(ctx, store.ItemMatched, store.ItemApproved)
}

// Problems lists items that need a human: needs review, unresolved, failed.
func (s *Service) Problems(ctx context.Context) ([]store.ItemWithPage, error) {
	return s.Store.ListByStatus(ctx, ProblemStatuses...)
}

// SyncAll adds every matched/approved item to the Trakt history with an
// unknown watch date. The watched list is re-fetched from Trakt first, so a
// movie that is already there (e.g. after an interrupted earlier run) is
// skipped instead of getting a second play.
//
// On a Trakt error the items of the failed batch keep their status, so
// running SyncAll again is safe.
func (s *Service) SyncAll(ctx context.Context) (*SyncResult, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	pending, err := s.PendingAdds(ctx)
	if err != nil {
		return nil, err
	}
	res := &SyncResult{}
	if len(pending) == 0 {
		return res, s.markPagesDone(ctx)
	}
	watched, err := s.WatchedSet(ctx, true)
	if err != nil {
		return nil, err
	}

	var toSend []store.ItemWithPage
	firstSeen := map[int]store.ItemWithPage{}
	for _, it := range pending {
		if it.TraktID == nil {
			continue
		}
		id := *it.TraktID
		switch first, dup := firstSeen[id]; {
		case watched[id]:
			it.Status, it.Note = store.ItemAlreadyWatched, "already in your Trakt history (checked before adding)"
		case dup:
			it.Status, it.Note = store.ItemAlreadyWatched, fmt.Sprintf("duplicate in notebook (p%d %s)", first.PageNo, lineLabel(first.LineNo))
		default:
			firstSeen[id] = it
			toSend = append(toSend, it)
			continue
		}
		if err := s.Store.UpdateItem(ctx, &it.Item); err != nil {
			return res, err
		}
		res.AlreadyWatched = append(res.AlreadyWatched, it)
	}

	for start := 0; start < len(toSend); start += historyBatchSize {
		batch := toSend[start:min(start+historyBatchSize, len(toSend))]
		ids := make([]int, len(batch))
		for i, it := range batch {
			ids[i] = *it.TraktID
		}
		hr, err := s.Trakt.AddMoviesToHistory(ctx, ids)
		if err != nil {
			return res, fmt.Errorf("add to Trakt (%d already added this run; run again to continue): %w", len(res.Added), err)
		}
		notFound := map[int]bool{}
		for _, id := range hr.NotFoundMovieIDs() {
			notFound[id] = true
		}
		var added []int
		for _, it := range batch {
			if notFound[*it.TraktID] {
				it.Status, it.Note = store.ItemFailed, "Trakt did not recognise this movie ID"
				res.NotFound = append(res.NotFound, it)
			} else {
				it.Status = store.ItemAdded
				added = append(added, *it.TraktID)
				res.Added = append(res.Added, it)
			}
			if err := s.Store.UpdateItem(ctx, &it.Item); err != nil {
				return res, err
			}
		}
		if err := s.Store.AddWatched(ctx, added); err != nil {
			return res, err
		}
	}
	return res, s.markPagesDone(ctx)
}

// markPagesDone sets extracted pages with nothing left to add to "synced".
func (s *Service) markPagesDone(ctx context.Context) error {
	pages, err := s.Store.ListPages(ctx)
	if err != nil {
		return err
	}
	for _, p := range pages {
		if p.Status != store.PageExtracted {
			continue
		}
		items, err := s.Store.ListItems(ctx, p.ID)
		if err != nil {
			return err
		}
		done := true
		for _, it := range items {
			if it.Status == store.ItemMatched || it.Status == store.ItemApproved {
				done = false
				break
			}
		}
		if done {
			if err := s.Store.SetPageStatus(ctx, p.ID, store.PageSynced, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// MarkItemAdded records that the user added a problem item by hand
// (e.g. `n2t add --trakt 123 -item 45`).
func (s *Service) MarkItemAdded(ctx context.Context, itemID int64, traktID int, title string, year int) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	it, err := s.Store.GetItem(ctx, itemID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("no item with id %d (see `n2t problems`)", itemID)
		}
		return err
	}
	it.Status = store.ItemAdded
	it.TraktID, it.TraktTitle = &traktID, title
	if year != 0 {
		it.TraktYear = &year
	}
	it.Note = "added by hand"
	if err := s.Store.UpdateItem(ctx, it); err != nil {
		return err
	}
	return s.Store.AddWatched(ctx, []int{traktID})
}

// MarkItemSkipped records that the user decided not to add a problem item.
func (s *Service) MarkItemSkipped(ctx context.Context, itemID int64, reason string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	it, err := s.Store.GetItem(ctx, itemID)
	if err != nil {
		return err
	}
	if it.Status == store.ItemAdded {
		return errors.New("this item was already added to Trakt")
	}
	it.Status = store.ItemSkipped
	it.Note = "skipped by you"
	if reason != "" {
		it.Note += ": " + reason
	}
	return s.Store.UpdateItem(ctx, it)
}

func lineLabel(n *int) string {
	if n == nil {
		return "#?"
	}
	return fmt.Sprintf("#%d", *n)
}
