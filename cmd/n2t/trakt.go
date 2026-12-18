package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hasElvin/notebook2trakt/internal/app"
	"github.com/hasElvin/notebook2trakt/internal/config"
	"github.com/hasElvin/notebook2trakt/internal/store"
	"github.com/hasElvin/notebook2trakt/internal/trakt"
)

const loginTimeout = 5 * time.Minute

func userAgent() string { return "notebook2trakt/" + version }

// traktDeps wires the OAuth helper, token source and API client together.
type traktDeps struct {
	oauth  *trakt.OAuth
	tokens *trakt.TokenSource
	client *trakt.Client
	store  trakt.FileStore
}

func newTrakt(cfg *config.Config) (*traktDeps, error) {
	if err := cfg.RequireTrakt(); err != nil {
		return nil, err
	}
	o := &trakt.OAuth{
		BaseURL:      cfg.TraktAuthURL,
		ClientID:     cfg.TraktClientID,
		ClientSecret: cfg.TraktClientSecret,
		RedirectURI:  cfg.TraktRedirectURI,
		UserAgent:    userAgent(),
		HTTP:         &http.Client{Timeout: 30 * time.Second},
	}
	store := trakt.FileStore{Path: cfg.TokenPath()}
	ts := trakt.NewTokenSource(store, o)
	return &traktDeps{
		oauth:  o,
		tokens: ts,
		client: trakt.NewClient(cfg.TraktAPIURL, cfg.TraktClientID, userAgent(), ts),
		store:  store,
	}, nil
}

// --- auth -------------------------------------------------------------------

func runAuth(ctx context.Context, cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("auth", flag.ContinueOnError)
	device := fs.Bool("device", false, "use device-code login (needs TRAKT_CLIENT_SECRET)")
	manual := fs.Bool("manual", false, "paste the redirect URL instead of catching it on a local server")
	noBrowser := fs.Bool("no-browser", false, "don't try to open the browser automatically")
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := newTrakt(cfg)
	if err != nil {
		return err
	}
	if err := cfg.EnsureDataDir(); err != nil {
		return err
	}

	var tok *trakt.Token
	if *device {
		tok, err = deviceLogin(ctx, d.oauth)
	} else {
		tok, err = pkceLogin(ctx, d.oauth, *manual, *noBrowser)
	}
	if err != nil {
		return err
	}
	if err := d.tokens.Set(tok); err != nil {
		return fmt.Errorf("save token: %w", err)
	}

	u, err := d.client.Me(ctx)
	if err != nil {
		return fmt.Errorf("logged in, but checking the account failed: %w", err)
	}
	fmt.Printf("\n✅ Connected to Trakt as @%s. Token saved to %s (expires %s; refreshed automatically).\n",
		u.Username, d.store.Path, tok.Expiry().Local().Format("2006-01-02"))
	return nil
}

func deviceLogin(ctx context.Context, o *trakt.OAuth) (*trakt.Token, error) {
	dc, err := o.RequestDeviceCode(ctx)
	if err != nil {
		return nil, err
	}
	fmt.Printf("Open %s and enter the code: %s\nWaiting for approval…\n", dc.VerificationURL, dc.UserCode)
	return o.PollDeviceToken(ctx, dc)
}

func pkceLogin(ctx context.Context, o *trakt.OAuth, manual, noBrowser bool) (*trakt.Token, error) {
	flow, err := o.StartPKCE()
	if err != nil {
		return nil, err
	}
	redirect, err := url.Parse(o.RedirectURI)
	if err != nil {
		return nil, fmt.Errorf("invalid TRAKT_REDIRECT_URI: %w", err)
	}

	var codeCh <-chan callbackResult
	if !manual {
		if !isLoopbackHTTP(redirect) {
			fmt.Printf("Redirect URI %s is not a local http address, so it can't be caught automatically.\n", o.RedirectURI)
		} else {
			ch, stop, err := listenForCallback(ctx, redirect, flow.State)
			if err != nil {
				fmt.Printf("Could not listen on %s (%v).\nIs `n2t serve` running? Falling back to copy & paste.\n", redirect.Host, err)
			} else {
				defer stop()
				codeCh = ch
			}
		}
	}

	fmt.Printf("\nOpen this link to approve notebook2trakt on Trakt:\n\n  %s\n\n", flow.AuthURL)
	if !noBrowser {
		if err := openBrowser(ctx, flow.AuthURL); err == nil {
			fmt.Println("(Opened in your browser.)")
		}
	}

	var code string
	if codeCh != nil {
		fmt.Printf("Waiting for Trakt to redirect back to %s …\n", o.RedirectURI)
		ctx, cancel := context.WithTimeout(ctx, loginTimeout)
		defer cancel()
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("login not completed: %w", ctx.Err())
		case res := <-codeCh:
			if res.err != nil {
				return nil, res.err
			}
			code = res.code
		}
	} else {
		fmt.Printf("After you approve, the browser goes to %s (the page may not load — that's fine).\n", o.RedirectURI)
		fmt.Print("Copy the full URL from the address bar and paste it here: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return nil, fmt.Errorf("read pasted URL: %w", err)
		}
		if code, err = trakt.ParseCallback(line, flow.State); err != nil {
			return nil, err
		}
	}

	tok, err := o.Exchange(ctx, code, flow.Verifier)
	if err != nil {
		return nil, fmt.Errorf("exchange code for token: %w", err)
	}
	return tok, nil
}

func isLoopbackHTTP(u *url.URL) bool {
	if u.Scheme != "http" {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

type callbackResult struct {
	code string
	err  error
}

// listenForCallback serves the redirect path on loopback (IPv4 and, if
// possible, IPv6, since browsers may resolve "localhost" to either).
func listenForCallback(ctx context.Context, redirect *url.URL, state string) (<-chan callbackResult, func(), error) {
	port := redirect.Port()
	if port == "" {
		port = "80"
	}
	path := redirect.Path
	if path == "" {
		path = "/"
	}

	ch := make(chan callbackResult, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		code, err := trakt.CallbackCode(r.URL.Query(), state)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<h2>Login failed</h2><p>%s</p><p>Return to the terminal.</p>", html.EscapeString(err.Error()))
		} else {
			_, _ = fmt.Fprint(w, "<h2>✅ notebook2trakt is connected</h2><p>You can close this tab and return to the terminal.</p>")
		}
		select {
		case ch <- callbackResult{code: code, err: err}:
		default:
		}
	})

	var lc net.ListenConfig
	ln4, err := lc.Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return nil, nil, err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln4) }()
	if ln6, err := lc.Listen(ctx, "tcp", net.JoinHostPort("::1", port)); err == nil {
		go func() { _ = srv.Serve(ln6) }()
	}
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return ch, stop, nil
}

// openBrowser opens an http(s) URL we built ourselves in the default browser.
func openBrowser(ctx context.Context, target string) error {
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("refusing to open %q", target)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", u.String()) //nolint:gosec // validated http(s) URL
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", u.String()) //nolint:gosec // validated http(s) URL
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", u.String()) //nolint:gosec // validated http(s) URL
	}
	return cmd.Start()
}

// --- search -----------------------------------------------------------------

func runSearch(ctx context.Context, cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	limit := fs.Int("limit", 10, "maximum results")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), `Usage: n2t search [-limit N] "movie title"`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	query := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if query == "" {
		fs.Usage()
		return errors.New("search: missing query")
	}
	d, err := newTrakt(cfg)
	if err != nil {
		return err
	}
	results, err := d.client.SearchMovies(ctx, query, *limit)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		fmt.Println("No movies found.")
		return nil
	}

	// Mark already-watched movies if we're logged in.
	var watched map[int]bool
	if d.tokens.Connected() {
		if watched, err = d.client.WatchedSet(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "note: could not load watched movies:", err)
		}
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "TRAKT ID\tYEAR\tTITLE\tWATCHED\tSLUG")
	for _, r := range results {
		m := r.Movie
		w := ""
		if watched[m.IDs.Trakt] {
			w = "yes"
		}
		_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", m.IDs.Trakt, yearString(m.Year), m.Title, w, m.IDs.Slug)
	}
	return tw.Flush()
}

func yearString(y int) string {
	if y == 0 {
		return "—"
	}
	return strconv.Itoa(y)
}

// --- add --------------------------------------------------------------------

func runAdd(ctx context.Context, cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	id := fs.Int("trakt", 0, "Trakt movie ID to add (see `n2t search`)")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	itemID := fs.Int64("item", 0, "problem item this resolves (see `n2t problems`)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id <= 0 {
		fs.Usage()
		return errors.New("add: --trakt <id> is required")
	}
	d, err := newTrakt(cfg)
	if err != nil {
		return err
	}
	if !d.tokens.Connected() {
		return trakt.ErrNoToken
	}

	m, err := d.client.Movie(ctx, strconv.Itoa(*id))
	if err != nil {
		if trakt.IsStatus(err, http.StatusNotFound) {
			return fmt.Errorf("no Trakt movie with ID %d", *id)
		}
		return err
	}
	label := fmt.Sprintf("%s (%s) [trakt %d]", m.Title, yearString(m.Year), m.IDs.Trakt)

	watched, err := d.client.WatchedSet(ctx)
	if err != nil {
		return fmt.Errorf("load watched movies: %w", err)
	}
	if watched[m.IDs.Trakt] {
		fmt.Printf("⏭  %s is already in your history — skipped (no extra play added).\n", label)
		return markResolved(ctx, cfg, *itemID, m)
	}

	if !*yes {
		fmt.Printf("Add %s to your Trakt history with an unknown watch date? [y/N] ", label)
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			fmt.Println("Cancelled.")
			return nil
		}
	}

	res, err := d.client.AddMoviesToHistory(ctx, []int{m.IDs.Trakt})
	if err != nil {
		return err
	}
	if nf := res.NotFoundMovieIDs(); len(nf) > 0 {
		return fmt.Errorf("trakt did not find movie IDs %v", nf)
	}
	fmt.Printf("✅ Added %d movie(s): %s\n", res.Added.Movies, label)
	return markResolved(ctx, cfg, *itemID, m)
}

// markResolved records a problem item as added, if -item was given.
func markResolved(ctx context.Context, cfg *config.Config, itemID int64, m *trakt.Movie) error {
	if itemID == 0 {
		return nil
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	svc := &app.Service{Store: st}
	if err := svc.MarkItemAdded(ctx, itemID, m.IDs.Trakt, m.Title, m.Year); err != nil {
		return err
	}
	fmt.Printf("Item %d marked as resolved.\n", itemID)
	return nil
}
