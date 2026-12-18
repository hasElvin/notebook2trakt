package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testClientID = "test-client-id"

func noSleep(context.Context, time.Duration) error { return nil }

// checkHeaders asserts the headers Trakt requires on every request.
func checkHeaders(t *testing.T, r *http.Request) {
	t.Helper()
	want := map[string]string{
		"Content-Type":      "application/json",
		"trakt-api-version": "2",
		"trakt-api-key":     testClientID,
		"User-Agent":        "notebook2trakt/test",
	}
	for k, v := range want {
		if got := r.Header.Get(k); got != v {
			t.Errorf("%s %s: header %s = %q, want %q", r.Method, r.URL.Path, k, got, v)
		}
	}
}

func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return m
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// staticTokens is a TokenProvider for API tests.
type staticTokens struct {
	mu        sync.Mutex
	access    string
	refreshes int
}

func (s *staticTokens) Token(context.Context) (*Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &Token{AccessToken: s.access}, nil
}

func (s *staticTokens) ForceRefresh(_ context.Context, stale string) (*Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.access == stale {
		s.refreshes++
		s.access = fmt.Sprintf("access-%d", s.refreshes+1)
	}
	return &Token{AccessToken: s.access}, nil
}

func newTestClient(t *testing.T, h http.Handler, tokens TokenProvider) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, testClientID, "notebook2trakt/test", tokens)
	c.sleep = noSleep
	return c
}

// --- PKCE / OAuth ---------------------------------------------------------

func TestPKCEChallengeRFC7636Vector(t *testing.T) {
	// RFC 7636 Appendix B.
	got := PKCEChallenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
	if want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"; got != want {
		t.Fatalf("challenge = %q, want %q", got, want)
	}
}

func TestStartPKCEBuildsAuthorizeURL(t *testing.T) {
	o := &OAuth{BaseURL: "https://auth.trakt.tv", ClientID: testClientID, RedirectURI: "http://localhost:8080/auth/callback"}
	f, err := o.StartPKCE()
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Verifier) < 43 || len(f.Verifier) > 128 {
		t.Errorf("verifier length %d outside 43..128", len(f.Verifier))
	}
	u, err := url.Parse(f.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "auth.trakt.tv" || u.Path != "/oauth/authorize" {
		t.Errorf("auth URL = %s", f.AuthURL)
	}
	q := u.Query()
	checks := map[string]string{
		"response_type":         "code",
		"client_id":             testClientID,
		"redirect_uri":          "http://localhost:8080/auth/callback",
		"state":                 f.State,
		"code_challenge":        PKCEChallenge(f.Verifier),
		"code_challenge_method": "S256",
	}
	for k, v := range checks {
		if q.Get(k) != v {
			t.Errorf("query %s = %q, want %q", k, q.Get(k), v)
		}
	}
	f2, _ := o.StartPKCE()
	if f2.Verifier == f.Verifier || f2.State == f.State {
		t.Error("verifier/state must be random per flow")
	}
}

func TestExchangePKCESendsVerifierNotSecret(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(t, r)
		if r.Method != http.MethodPost || r.URL.Path != "/oauth/token" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		b := decodeBody(t, r)
		want := map[string]string{
			"code": "the-code", "client_id": testClientID, "redirect_uri": "http://localhost:8080/auth/callback",
			"grant_type": "authorization_code", "code_verifier": "the-verifier",
		}
		for k, v := range want {
			if b[k] != v {
				t.Errorf("body %s = %v, want %q", k, b[k], v)
			}
		}
		if _, ok := b["client_secret"]; ok {
			t.Error("client_secret must not be sent for PKCE apps")
		}
		writeJSON(w, 200, map[string]any{"access_token": "acc", "refresh_token": "ref", "expires_in": 604800, "created_at": 1700000000, "token_type": "bearer"})
	}))
	defer srv.Close()

	o := &OAuth{BaseURL: srv.URL, ClientID: testClientID, RedirectURI: "http://localhost:8080/auth/callback", UserAgent: "notebook2trakt/test"}
	tok, err := o.Exchange(context.Background(), "the-code", "the-verifier")
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "acc" || tok.RefreshToken != "ref" || tok.Expiry() != time.Unix(1700000000+604800, 0) {
		t.Fatalf("unexpected token %+v", *tok)
	}
}

func TestExchangeErrorIncludesStatusButNotVerifier(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 400, map[string]string{"error": "invalid_grant", "error_description": "session not found"})
	}))
	defer srv.Close()
	o := &OAuth{BaseURL: srv.URL, ClientID: testClientID}
	_, err := o.Exchange(context.Background(), "c", "secret-verifier")
	if !IsStatus(err, 400) || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "secret-verifier") {
		t.Fatal("error leaks the verifier")
	}
}

func TestRefreshSendsSecretOnlyWhenConfigured(t *testing.T) {
	for _, secret := range []string{"", "s3cret"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b := decodeBody(t, r)
			if b["grant_type"] != "refresh_token" || b["refresh_token"] != "old-ref" {
				t.Errorf("bad refresh body %v", b)
			}
			_, has := b["client_secret"]
			if has != (secret != "") {
				t.Errorf("secret=%q: client_secret present = %v", secret, has)
			}
			writeJSON(w, 200, map[string]any{"access_token": "new", "refresh_token": "new-ref"})
		}))
		o := &OAuth{BaseURL: srv.URL, ClientID: testClientID, ClientSecret: secret}
		if _, err := o.Refresh(context.Background(), "old-ref"); err != nil {
			t.Fatal(err)
		}
		srv.Close()
	}
}

func TestParseCallback(t *testing.T) {
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{"http://localhost:8080/auth/callback?code=abc&state=st", "abc", false},
		{"code=abc&state=st", "abc", false},
		{"rawcode123", "rawcode123", false},
		{"http://localhost:8080/auth/callback?code=abc&state=other", "", true},
		{"http://localhost:8080/auth/callback?error=access_denied&state=st", "", true},
		{"http://localhost:8080/auth/callback?state=st", "", true},
		{"  ", "", true},
	}
	for _, tt := range tests {
		got, err := ParseCallback(tt.in, "st")
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("ParseCallback(%q) = %q, %v; want %q, err=%v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestDeviceFlowRequiresSecret(t *testing.T) {
	o := &OAuth{ClientID: testClientID}
	if _, err := o.RequestDeviceCode(context.Background()); !errors.Is(err, ErrDeviceFlowUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestDeviceFlowPolling(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(t, r)
		switch r.URL.Path {
		case "/oauth/device/code":
			writeJSON(w, 200, DeviceCode{DeviceCode: "dev", UserCode: "ABCD1234", VerificationURL: "https://trakt.tv/activate", ExpiresIn: 600, Interval: 5})
		case "/oauth/device/token":
			b := decodeBody(t, r)
			if b["code"] != "dev" || b["client_secret"] != "s3cret" {
				t.Errorf("bad poll body %v", b)
			}
			switch polls.Add(1) {
			case 1:
				w.WriteHeader(400) // pending
			case 2:
				w.WriteHeader(429) // slow down
			default:
				writeJSON(w, 200, map[string]any{"access_token": "acc", "refresh_token": "ref", "expires_in": 7776000, "created_at": 1})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var slept []time.Duration
	o := &OAuth{BaseURL: srv.URL, ClientID: testClientID, ClientSecret: "s3cret", UserAgent: "notebook2trakt/test",
		sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }}
	dc, err := o.RequestDeviceCode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tok, err := o.PollDeviceToken(context.Background(), dc)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "acc" || polls.Load() != 3 {
		t.Fatalf("tok=%v polls=%d", tok, polls.Load())
	}
	if want := []time.Duration{5 * time.Second, 5 * time.Second, 6 * time.Second}; fmt.Sprint(slept) != fmt.Sprint(want) {
		t.Errorf("sleeps = %v, want %v (slow down should add 1s)", slept, want)
	}
}

func TestDeviceFlowDenied(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(418) }))
	defer srv.Close()
	o := &OAuth{BaseURL: srv.URL, ClientID: testClientID, ClientSecret: "x", sleep: noSleep}
	if _, err := o.PollDeviceToken(context.Background(), &DeviceCode{DeviceCode: "d", Interval: 1}); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("err = %v", err)
	}
}

// --- Token storage & refresh ----------------------------------------------

func TestFileStoreRoundTripAndPermissions(t *testing.T) {
	s := FileStore{Path: filepath.Join(t.TempDir(), "sub", "trakt_token.json")}
	if _, err := s.Load(); !errors.Is(err, ErrNoToken) {
		t.Fatalf("Load on missing file = %v, want ErrNoToken", err)
	}
	in := &Token{AccessToken: "a", RefreshToken: "r", ExpiresIn: 10, CreatedAt: 20}
	if err := s.Save(in); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("token file mode = %o, want 600", perm)
	}
	out, err := s.Load()
	if err != nil || *out != *in {
		t.Fatalf("round trip: %+v, %v", out, err)
	}
	if err := s.Delete(); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(); err != nil {
		t.Fatalf("second delete should be a no-op: %v", err)
	}
}

func TestTokenStringRedacts(t *testing.T) {
	tok := Token{AccessToken: "super-secret-access", RefreshToken: "super-secret-refresh", ExpiresIn: 1, CreatedAt: 1}
	for _, s := range []string{fmt.Sprint(tok), fmt.Sprintf("%v", &tok), fmt.Sprintf("%#v", tok), fmt.Sprintf("%+v", tok)} {
		if strings.Contains(s, "super-secret") {
			t.Errorf("token formatting leaks secrets: %s", s)
		}
	}
}

type fakeRefresher struct {
	calls int
	err   error
}

func (f *fakeRefresher) Refresh(_ context.Context, rt string) (*Token, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &Token{AccessToken: "new-access", RefreshToken: "new-refresh-from-" + rt, ExpiresIn: 604800}, nil
}

func TestTokenSourceRefreshesNearExpiryAndPersists(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	store := FileStore{Path: filepath.Join(t.TempDir(), "t.json")}
	// Expires in 1 hour: inside the 24h refresh margin.
	if err := store.Save(&Token{AccessToken: "old", RefreshToken: "r1", CreatedAt: now.Unix() - 604800 + 3600, ExpiresIn: 604800}); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRefresher{}
	ts := NewTokenSource(store, fr)
	ts.now = func() time.Time { return now }

	tok, err := ts.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "new-access" || fr.calls != 1 {
		t.Fatalf("tok=%v calls=%d", tok, fr.calls)
	}
	if tok.CreatedAt != now.Unix() {
		t.Errorf("created_at default not applied: %d", tok.CreatedAt)
	}
	saved, _ := store.Load()
	if saved.RefreshToken != "new-refresh-from-r1" {
		t.Errorf("refreshed token not persisted: %+v", saved)
	}
	// Fresh token now: no more refreshes.
	if _, err := ts.Token(context.Background()); err != nil || fr.calls != 1 {
		t.Fatalf("unexpected refresh: calls=%d err=%v", fr.calls, err)
	}
}

func TestTokenSourceForceRefreshOnlyForStaleToken(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	store := FileStore{Path: filepath.Join(t.TempDir(), "t.json")}
	_ = store.Save(&Token{AccessToken: "cur", RefreshToken: "r", CreatedAt: now.Unix(), ExpiresIn: 604800})
	fr := &fakeRefresher{}
	ts := NewTokenSource(store, fr)
	ts.now = func() time.Time { return now }

	if tok, _ := ts.ForceRefresh(context.Background(), "someone-elses-old-token"); tok.AccessToken != "cur" || fr.calls != 0 {
		t.Fatalf("should not refresh a token that was already replaced: %v calls=%d", tok, fr.calls)
	}
	if tok, _ := ts.ForceRefresh(context.Background(), "cur"); tok.AccessToken != "new-access" || fr.calls != 1 {
		t.Fatalf("expected refresh: %v calls=%d", tok, fr.calls)
	}
}

func TestTokenSourceNoToken(t *testing.T) {
	ts := NewTokenSource(FileStore{Path: filepath.Join(t.TempDir(), "none.json")}, &fakeRefresher{})
	if _, err := ts.Token(context.Background()); !errors.Is(err, ErrNoToken) {
		t.Fatalf("err = %v", err)
	}
	if ts.Connected() {
		t.Fatal("Connected() should be false")
	}
}

// --- API calls --------------------------------------------------------------

func TestSearchMovies(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(t, r)
		if r.URL.Path != "/search/movie" || r.URL.Query().Get("query") != "green mile" || r.URL.Query().Get("extended") != "full" {
			t.Errorf("unexpected request %s", r.URL)
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("search should not send the user token")
		}
		_, _ = w.Write([]byte(`[{"type":"movie","score":1000,"movie":{"title":"The Green Mile","year":1999,"ids":{"trakt":384,"slug":"the-green-mile-1999","imdb":"tt0120689","tmdb":497},"overview":"..."}}]`))
	}), nil)
	res, err := c.SearchMovies(context.Background(), "green mile", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Movie.Title != "The Green Mile" || res[0].Movie.Year != 1999 || res[0].Movie.IDs.Trakt != 384 {
		t.Fatalf("unexpected result %+v", res)
	}
}

func TestWatchedMoviesFollowsPagination(t *testing.T) {
	var pages []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(t, r)
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing bearer token")
		}
		p := r.URL.Query().Get("page")
		pages = append(pages, p)
		w.Header().Set("X-Pagination-Page-Count", "3")
		_, _ = fmt.Fprintf(w, `[{"plays":1,"movie":{"title":"M%s","year":2000,"ids":{"trakt":%s00}}}]`, p, p)
	}), &staticTokens{access: "tok"})
	set, err := c.WatchedSet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(pages, ",") != "1,2,3" {
		t.Errorf("pages requested = %v", pages)
	}
	if len(set) != 3 || !set[100] || !set[200] || !set[300] {
		t.Errorf("watched set = %v", set)
	}
}

func TestWatchedMoviesWithoutPaginationHeader(t *testing.T) {
	calls := 0
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`[{"plays":2,"movie":{"title":"Harry Potter and the Philosopher's Stone","year":2001,"ids":{"trakt":545}}}]`))
	}), &staticTokens{access: "tok"})
	set, err := c.WatchedSet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !set[545] {
		t.Fatalf("calls=%d set=%v", calls, set)
	}
}

func TestAddMoviesToHistory(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(t, r)
		if r.Method != http.MethodPost || r.URL.Path != "/sync/history" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Movies []struct {
				IDs       IDs    `json:"ids"`
				WatchedAt string `json:"watched_at"`
			} `json:"movies"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Movies) != 2 || body.Movies[0].IDs.Trakt != 546 || body.Movies[0].WatchedAt != "unknown" || body.Movies[1].IDs.Trakt != 999999999 {
			t.Errorf("unexpected body %+v", body)
		}
		_, _ = w.Write([]byte(`{"added":{"movies":1,"episodes":0},"updated":{"movies":0,"episodes":0},
			"not_found":{"movies":[{"ids":{"trakt":999999999}}],"shows":[],"seasons":[],"episodes":[],"people":[],"users":[]}}`))
	}), &staticTokens{access: "tok"})
	res, err := c.AddMoviesToHistory(context.Background(), []int{546, 999999999})
	if err != nil {
		t.Fatal(err)
	}
	if res.Added.Movies != 1 || fmt.Sprint(res.NotFoundMovieIDs()) != "[999999999]" {
		t.Fatalf("unexpected result %+v", res)
	}
}

func TestRetryOn429HonorsRetryAfter(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(429)
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}), nil)
	var slept []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	if _, err := c.SearchMovies(context.Background(), "x", 0); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || len(slept) != 1 || slept[0] != 7*time.Second {
		t.Fatalf("calls=%d slept=%v", calls.Load(), slept)
	}
}

func TestGivesUpAfterRepeated429(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429) }), nil)
	if _, err := c.SearchMovies(context.Background(), "x", 0); !IsStatus(err, 429) {
		t.Fatalf("err = %v", err)
	}
}

func TestRefreshOnceOn401(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer access-2" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(`{"user":{"username":"testuser","name":"Test User"}}`))
	}), &staticTokens{access: "access-1"})
	u, err := c.Me(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if u.Username != "testuser" || calls.Load() != 2 {
		t.Fatalf("user=%+v calls=%d", u, calls.Load())
	}
}

func TestPersistent401IsNotRetriedForever(t *testing.T) {
	var calls atomic.Int32
	tokens := &staticTokens{access: "a"}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(401)
	}), tokens)
	if _, err := c.Me(context.Background()); !IsStatus(err, 401) {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 2 || tokens.refreshes != 1 {
		t.Fatalf("calls=%d refreshes=%d", calls.Load(), tokens.refreshes)
	}
}

func TestWritesAreRateLimited(t *testing.T) {
	l := limiter{interval: time.Second}
	now := time.Unix(100, 0)
	if d := l.reserve(now); d != 0 {
		t.Errorf("first write wait = %v", d)
	}
	if d := l.reserve(now); d != time.Second {
		t.Errorf("second write wait = %v, want 1s", d)
	}
	if d := l.reserve(now.Add(500 * time.Millisecond)); d != 1500*time.Millisecond {
		t.Errorf("third write wait = %v, want 1.5s", d)
	}
	if d := l.reserve(now.Add(10 * time.Second)); d != 0 {
		t.Errorf("after idle wait = %v, want 0", d)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	cases := map[string]time.Duration{"": defaultRetryAfter, "abc": defaultRetryAfter, "0": defaultRetryAfter, "3": 3 * time.Second, "999": maxRetryAfter}
	for in, want := range cases {
		if got := retryAfter(in); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestMovieAliases(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(t, r)
		if r.URL.Path != "/movies/545/aliases" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`[{"title":"Harry Potter and the Sorcerer's Stone","country":"us"}]`))
	}), nil)
	got, err := c.MovieAliases(context.Background(), 545)
	if err != nil || len(got) != 1 || got[0].Country != "us" {
		t.Fatalf("got %+v, %v", got, err)
	}
}
