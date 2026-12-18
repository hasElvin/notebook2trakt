package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hasElvin/notebook2trakt/internal/app"
	"github.com/hasElvin/notebook2trakt/internal/config"
	"github.com/hasElvin/notebook2trakt/internal/gemini"
	"github.com/hasElvin/notebook2trakt/internal/matcher"
	"github.com/hasElvin/notebook2trakt/internal/store"
)

const watchedMaxAge = 10 * time.Minute

// newService wires store, Gemini, Trakt and the matcher.
func newService(cfg *config.Config) (*app.Service, func(), error) {
	if err := cfg.RequireGemini(); err != nil {
		return nil, nil, err
	}
	d, err := newTrakt(cfg)
	if err != nil {
		return nil, nil, err
	}
	if !d.tokens.Connected() {
		return nil, nil, errors.New("not connected to Trakt: run `n2t auth` first")
	}
	if err := cfg.EnsureDataDir(); err != nil {
		return nil, nil, err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return nil, nil, err
	}
	g := gemini.NewClient(cfg.GeminiAPIKey, cfg.GeminiModel)
	g.ThinkingLevel = cfg.GeminiThinking
	g.OnWait = func(d time.Duration, reason string) {
		fmt.Fprintf(os.Stderr, "%s, retrying in %s…\n", reason, d.Round(time.Second))
	}
	svc := &app.Service{
		Store:         st,
		Extractor:     g,
		Trakt:         d.client,
		Matcher:       &matcher.Matcher{Trakt: d.client},
		PhotoDir:      cfg.PhotoDir(),
		WatchedMaxAge: watchedMaxAge,
	}
	return svc, func() { _ = st.Close() }, nil
}

func runProcess(ctx context.Context, cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("process", flag.ContinueOnError)
	pageNo := fs.Int("page", 0, "notebook page number (default: next free number)")
	replace := fs.Bool("replace", false, "replace an existing (not yet synced) page with this number")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), "Usage: n2t process [-page N] [-replace] path/to/page.jpg\n\nReads the photo, matches it against Trakt and saves it for review. Nothing is sent to Trakt.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("process: exactly one photo path is required")
	}
	svc, closeFn, err := newService(cfg)
	if err != nil {
		return err
	}
	defer closeFn()

	if *pageNo == 0 {
		if *pageNo, err = svc.Store.NextPageNo(ctx); err != nil {
			return err
		}
	}
	if existing, err := svc.FindPage(ctx, *pageNo); err != nil {
		return err
	} else if existing != nil {
		if !*replace {
			return fmt.Errorf("page %d already exists (status %s); use -replace to redo it", *pageNo, existing.Status)
		}
		if existing.Status == store.PageSynced {
			return fmt.Errorf("page %d is already synced to Trakt; it can't be replaced", *pageNo)
		}
		if err := svc.DeletePage(ctx, existing.ID); err != nil {
			return err
		}
	}

	f, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	fmt.Fprintf(os.Stderr, "Processing page %d…\n", *pageNo)
	start := time.Now()
	page, err := svc.AddPage(ctx, *pageNo, f)
	if err != nil {
		if page != nil {
			return fmt.Errorf("page %d saved with status \"error\": %w", *pageNo, err)
		}
		return err
	}
	fmt.Fprintf(os.Stderr, "Done in %s.\n\n", time.Since(start).Round(100*time.Millisecond))
	return printPage(ctx, svc.Store, page)
}

func runPages(ctx context.Context, cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("pages", flag.ContinueOnError)
	show := fs.Int("show", 0, "print the items of this page number")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	pages, err := st.ListPages(ctx)
	if err != nil {
		return err
	}
	if *show != 0 {
		for i := range pages {
			if pages[i].PageNo == *show {
				return printPage(ctx, st, &pages[i])
			}
		}
		return fmt.Errorf("no page %d", *show)
	}
	if len(pages) == 0 {
		fmt.Println("No pages yet. Add one with: n2t process path/to/page.jpg")
		return nil
	}
	for _, p := range pages {
		items, err := st.ListItems(ctx, p.ID)
		if err != nil {
			return err
		}
		fmt.Printf("Page %-3d %-10s %s", p.PageNo, p.Status, summarize(items))
		if p.Error != "" {
			fmt.Printf("  error: %s", p.Error)
		}
		fmt.Println()
	}
	st2, err := st.GetStats(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("\nTotal: %d pages (%d synced), %d lines, %d added, %d already watched, %d need review, %d unresolved\n",
		st2.Pages, st2.SyncedPages, st2.Items, st2.Added, st2.AlreadyWatched, st2.NeedsReview, st2.Unresolved)
	return nil
}

var statusGroups = []struct {
	status, label string
}{
	{store.ItemMatched, "✅ Matched (will be added on sync)"},
	{store.ItemApproved, "👍 Approved (will be added on sync)"},
	{store.ItemNeedsReview, "🤔 Needs review"},
	{store.ItemUnresolved, "❌ Unresolved"},
	{store.ItemFailed, "⚠️  Failed"},
	{store.ItemAlreadyWatched, "⏭  Already watched / duplicate (skipped)"},
	{store.ItemAdded, "📺 Added to Trakt"},
}

func summarize(items []store.Item) string {
	counts := map[string]int{}
	for _, it := range items {
		counts[it.Status]++
	}
	parts := []string{fmt.Sprintf("%d lines", len(items))}
	for _, g := range statusGroups {
		if n := counts[g.status]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, strings.ReplaceAll(g.status, "_", " ")))
		}
	}
	return strings.Join(parts, ", ")
}

func printPage(ctx context.Context, st *store.Store, p *store.Page) error {
	items, err := st.ListItems(ctx, p.ID)
	if err != nil {
		return err
	}
	fmt.Printf("Page %d — %s\n", p.PageNo, summarize(items))
	for _, g := range statusGroups {
		var group []store.Item
		for _, it := range items {
			if it.Status == g.status {
				group = append(group, it)
			}
		}
		if len(group) == 0 {
			continue
		}
		fmt.Printf("\n%s\n", g.label)
		for _, it := range group {
			fmt.Printf("  %-4s %-36s", "#"+intPtr(it.LineNo), it.RawText)
			if it.TraktID != nil {
				fmt.Printf(" → %s (%s) [trakt %d]", it.TraktTitle, intPtr(it.TraktYear), *it.TraktID)
			}
			fmt.Println()
			if it.Note != "" {
				fmt.Printf("       %s\n", it.Note)
			}
			if it.Status == store.ItemNeedsReview && len(it.Candidates) > 1 {
				var others []string
				for _, c := range it.Candidates[1:] {
					others = append(others, fmt.Sprintf("%s (%d) [%d]", c.Title, c.Year, c.TraktID))
				}
				fmt.Printf("       other candidates: %s\n", strings.Join(others, "; "))
			}
		}
	}
	fmt.Println("\nNothing was sent to Trakt. `n2t batch FOLDER` adds the matches (it asks first).")
	return nil
}
