package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hasElvin/notebook2trakt/internal/config"
	"github.com/hasElvin/notebook2trakt/internal/gemini"
	"github.com/hasElvin/notebook2trakt/internal/imageutil"
)

// stringList is a repeatable string flag.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, "; ") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

func runExtract(ctx context.Context, cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("extract", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print the raw JSON instead of a table")
	model := fs.String("model", "", "Gemini model (default: GEMINI_MODEL or "+gemini.DefaultModel+")")
	thinking := fs.String("thinking", "", "thinking level: minimal | low | medium | high (default: GEMINI_THINKING or model default)")
	maxEdge := fs.Int("max-edge", imageutil.DefaultMaxEdge, "downscale the photo's long edge to this many pixels")
	var prev stringList
	fs.Var(&prev, "prev", `how the previous page ended, repeatable: -prev "13) Sherlock Holmes 2 → Sherlock Holmes: A Game of Shadows (2011)"`)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), "Usage: n2t extract [flags] path/to/page.jpg")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("extract: exactly one photo path is required")
	}
	if err := cfg.RequireGemini(); err != nil {
		return err
	}

	f, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	img, err := imageutil.Prepare(f, *maxEdge)
	_ = f.Close()
	if err != nil {
		return err
	}

	m := *model
	if m == "" {
		m = cfg.GeminiModel
	}
	c := gemini.NewClient(cfg.GeminiAPIKey, m)
	c.ThinkingLevel = cfg.GeminiThinking
	if *thinking != "" {
		c.ThinkingLevel = *thinking
	}
	c.OnWait = func(d time.Duration, reason string) {
		fmt.Fprintf(os.Stderr, "%s, retrying in %s…\n", reason, d.Round(time.Second))
	}

	fmt.Fprintf(os.Stderr, "Reading %s (%dx%d, %d KB) with %s…\n", fs.Arg(0), img.Width, img.Height, len(img.JPEG)/1024, c.Model)
	start := time.Now()
	res, err := c.ExtractPage(ctx, img.JPEG, prev)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Done in %s (model %s).\n\n", time.Since(start).Round(100*time.Millisecond), res.Model)

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		return enc.Encode(res)
	}
	return printItems(res.Items)
}

func printItems(items []gemini.Item) error {
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "#\tWRITTEN\tTITLE\tYEAR\tDOC\tCONF\tALTERNATIVES")
	for _, it := range items {
		alts := make([]string, 0, len(it.Alternatives))
		for _, a := range it.Alternatives {
			alts = append(alts, fmt.Sprintf("%s (%s)", a.Title, intPtr(a.Year)))
		}
		doc := ""
		if it.IsDocumentary {
			doc = "yes"
		}
		title := "—"
		if it.Title != nil {
			title = *it.Title
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			intPtr(it.LineNo), it.RawText, title, intPtr(it.Year), doc, it.Confidence, strings.Join(alts, "; "))
	}
	return tw.Flush()
}

func intPtr(p *int) string {
	if p == nil {
		return "—"
	}
	return strconv.Itoa(*p)
}
