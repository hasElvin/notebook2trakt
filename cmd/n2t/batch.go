package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hasElvin/notebook2trakt/internal/app"
	"github.com/hasElvin/notebook2trakt/internal/config"
	"github.com/hasElvin/notebook2trakt/internal/store"
)

func runBatch(ctx context.Context, cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("batch", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "read and match all pages, but don't add anything to Trakt")
	yes := fs.Bool("yes", false, "add to Trakt without asking")
	redo := fs.String("redo", "", "comma-separated page numbers to read again (only pages not yet added to Trakt)")
	fs.Usage = func() {
		_, _ = fmt.Fprint(fs.Output(), `Usage: n2t batch [-dry-run] [-yes] [-redo 3,7] FOLDER

Processes FOLDER/1.jpg, 2.jpg, 3.jpg … in page order: reads each page with
Gemini and matches it against Trakt. Pages done in an earlier run are skipped,
so the command can simply be run again after an interruption. At the end it
asks once before adding the confident matches to Trakt (unknown watch date)
and lists every line that needs your attention.

`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("batch: the folder with the page photos is required")
	}
	redoPages, err := parseIntList(*redo)
	if err != nil {
		return fmt.Errorf("-redo: %w", err)
	}

	files, warnings, err := app.ScanFolder(fs.Arg(0))
	if err != nil {
		return err
	}
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, "⚠️ ", w)
	}
	if len(files) == 0 {
		return fmt.Errorf("no page photos found in %s (expected 1.jpg, 2.jpg, …)", fs.Arg(0))
	}

	svc, closeFn, err := newService(cfg)
	if err != nil {
		return err
	}
	defer closeFn()

	fmt.Printf("Found %d pages (%d–%d) in %s\n\n", len(files), files[0].PageNo, files[len(files)-1].PageNo, fs.Arg(0))
	for _, f := range files {
		if err := batchPage(ctx, svc, f, slices.Contains(redoPages, f.PageNo)); err != nil {
			fmt.Printf("\n⛔ Stopped at page %d: %v\n", f.PageNo, err)
			fmt.Println("Finished pages are saved. Run the same command again to continue from here.")
			return errors.New("batch stopped")
		}
	}

	pending, err := svc.PendingAdds(ctx)
	if err != nil {
		return err
	}
	fmt.Println()
	if len(pending) == 0 {
		fmt.Println("Nothing new to add to Trakt.")
	} else {
		fmt.Printf("Ready to add %d movies to Trakt:\n", len(pending))
		for _, it := range pending {
			fmt.Printf("  p%-3d %-5s %s (%s)\n", it.PageNo, "#"+intPtr(it.LineNo), it.TraktTitle, intPtr(it.TraktYear))
		}
		switch {
		case *dryRun:
			fmt.Println("\nDry run: nothing was added. Run without -dry-run to add them.")
		case *yes || confirm(fmt.Sprintf("\nAdd these %d movies to your Trakt history (watch date unknown)?", len(pending))):
			if err := syncAndReport(ctx, svc); err != nil {
				return err
			}
		default:
			fmt.Println("Not added. Run the same command again when you're ready (pages won't be read again).")
		}
	}

	return reportProblems(ctx, svc, cfg)
}

// batchPage reads and matches one page unless it was already done.
func batchPage(ctx context.Context, svc *app.Service, f app.PageFile, redo bool) error {
	existing, err := svc.FindPage(ctx, f.PageNo)
	if err != nil {
		return err
	}
	if existing != nil {
		done := existing.Status == store.PageExtracted || existing.Status == store.PageSynced
		switch {
		case existing.Status == store.PageSynced && redo:
			fmt.Printf("Page %-3d already added to Trakt, can't redo — skipped\n", f.PageNo)
			return nil
		case done && !redo:
			items, err := svc.Store.ListItems(ctx, existing.ID)
			if err != nil {
				return err
			}
			fmt.Printf("Page %-3d done earlier — %s\n", f.PageNo, pageSummary(items))
			return nil
		}
		// Failed, interrupted or redo: start this page over.
		if err := svc.DeletePage(ctx, existing.ID); err != nil {
			return err
		}
	}

	photo, err := os.Open(f.Path)
	if err != nil {
		return err
	}
	page, err := svc.SavePage(ctx, f.PageNo, photo)
	_ = photo.Close()
	if err != nil {
		return err
	}
	fmt.Printf("Page %-3d reading %s … ", f.PageNo, filepath.Base(f.Path))
	start := time.Now()
	if err := svc.ProcessPage(ctx, page.ID); err != nil {
		fmt.Println("failed")
		return err
	}
	items, err := svc.Store.ListItems(ctx, page.ID)
	if err != nil {
		return err
	}
	fmt.Printf("%s (%s)\n", pageSummary(items), time.Since(start).Round(100*time.Millisecond))
	return nil
}

func pageSummary(items []store.Item) string {
	var add, watched, problems, added int
	for _, it := range items {
		switch it.Status {
		case store.ItemMatched, store.ItemApproved:
			add++
		case store.ItemAlreadyWatched, store.ItemSkipped:
			watched++
		case store.ItemAdded:
			added++
		default:
			problems++
		}
	}
	parts := []string{fmt.Sprintf("%d lines", len(items))}
	if added > 0 {
		parts = append(parts, fmt.Sprintf("%d added", added))
	}
	if add > 0 {
		parts = append(parts, fmt.Sprintf("%d to add", add))
	}
	if watched > 0 {
		parts = append(parts, fmt.Sprintf("%d already watched/skipped", watched))
	}
	if problems > 0 {
		parts = append(parts, fmt.Sprintf("%d problems", problems))
	}
	return strings.Join(parts, ", ")
}

func syncAndReport(ctx context.Context, svc *app.Service) error {
	fmt.Println("Adding to Trakt…")
	res, err := svc.SyncAll(ctx)
	if res != nil {
		fmt.Printf("✅ Added %d movies.", len(res.Added))
		if n := len(res.AlreadyWatched); n > 0 {
			fmt.Printf(" %d were already in your history or duplicates, skipped.", n)
		}
		if n := len(res.NotFound); n > 0 {
			fmt.Printf(" %d not recognised by Trakt (listed under problems).", n)
		}
		fmt.Println()
	}
	return err
}

func confirm(question string) bool {
	if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		fmt.Println(question, "→ no terminal to ask; use -yes to add without asking.")
		return false
	}
	fmt.Print(question, " [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}

// --- problems -----------------------------------------------------------------

func runProblems(ctx context.Context, cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("problems", flag.ContinueOnError)
	csvPath := fs.String("csv", "", "also write the list to this CSV file")
	skip := fs.Int64("skip", 0, "mark this item ID as handled without adding it")
	reason := fs.String("reason", "", "optional note for -skip")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	svc := &app.Service{Store: st}

	if *skip != 0 {
		if err := svc.MarkItemSkipped(ctx, *skip, *reason); err != nil {
			return err
		}
		fmt.Printf("Item %d marked as skipped.\n\n", *skip)
	}
	if *csvPath != "" {
		if err := writeProblemsCSV(ctx, svc, *csvPath); err != nil {
			return err
		}
		fmt.Printf("Written to %s\n\n", *csvPath)
	}
	return printProblems(ctx, svc)
}

func reportProblems(ctx context.Context, svc *app.Service, cfg *config.Config) error {
	fmt.Println()
	if err := printProblems(ctx, svc); err != nil {
		return err
	}
	path := filepath.Join(cfg.DataDir, "problems.csv")
	if err := writeProblemsCSV(ctx, svc, path); err != nil {
		return err
	}
	fmt.Printf("\nThe same list is in %s and always available with `n2t problems`.\n", path)
	return nil
}

var problemLabels = map[string]string{
	store.ItemNeedsReview: "needs review",
	store.ItemUnresolved:  "not found",
	store.ItemFailed:      "rejected by Trakt",
}

func printProblems(ctx context.Context, svc *app.Service) error {
	problems, err := svc.Problems(ctx)
	if err != nil {
		return err
	}
	if len(problems) == 0 {
		fmt.Println("🎉 No problems: every line was added, skipped or already watched.")
		return nil
	}
	fmt.Printf("⚠️  %d lines need your attention:\n", len(problems))
	for _, it := range problems {
		fmt.Printf("\n  [item %d] page %d %s  %q — %s\n", it.ID, it.PageNo, "#"+intPtr(it.LineNo), it.RawText, problemLabels[it.Status])
		if it.Note != "" {
			fmt.Printf("      why: %s\n", it.Note)
		}
		if it.GuessTitle != "" {
			fmt.Printf("      Gemini read it as: %s (%s)\n", it.GuessTitle, intPtr(it.GuessYear))
		}
		for i, c := range it.Candidates {
			if i == 3 {
				break
			}
			watched := ""
			if c.Watched {
				watched = " — already watched"
			}
			fmt.Printf("      candidate: %s (%d) [trakt %d]%s\n", c.Title, c.Year, c.TraktID, watched)
		}
	}
	fmt.Print(`
To fix one:  n2t search "title"   then   n2t add --trakt <TRAKT ID> -item <ITEM>
To ignore:   n2t problems -skip <ITEM>
`)
	return nil
}

func writeProblemsCSV(ctx context.Context, svc *app.Service, path string) error {
	problems, err := svc.Problems(ctx)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	_ = w.Write([]string{"item_id", "page", "line", "written", "problem", "why", "gemini_title", "gemini_year", "best_candidate", "best_candidate_year", "best_candidate_trakt_id"})
	for _, it := range problems {
		var cTitle, cYear, cID string
		if len(it.Candidates) > 0 {
			c := it.Candidates[0]
			cTitle, cYear, cID = c.Title, strconv.Itoa(c.Year), strconv.Itoa(c.TraktID)
		}
		_ = w.Write([]string{strconv.FormatInt(it.ID, 10), strconv.Itoa(it.PageNo), intPtr(it.LineNo), it.RawText,
			problemLabels[it.Status], it.Note, it.GuessTitle, intPtr(it.GuessYear), cTitle, cYear, cID})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func parseIntList(s string) ([]int, error) {
	var out []int
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("%q is not a page number", p)
		}
		out = append(out, n)
	}
	return out, nil
}
