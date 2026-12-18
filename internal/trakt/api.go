package trakt

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

// IDs identifies a movie across services.
type IDs struct {
	Trakt int    `json:"trakt"`
	Slug  string `json:"slug,omitempty"`
	IMDB  string `json:"imdb,omitempty"`
	TMDB  int    `json:"tmdb,omitempty"`
}

// Movie is a Trakt movie (fields from extended=full where available).
type Movie struct {
	Title    string   `json:"title"`
	Year     int      `json:"year"`
	IDs      IDs      `json:"ids"`
	Overview string   `json:"overview,omitempty"`
	Released string   `json:"released,omitempty"`
	Runtime  int      `json:"runtime,omitempty"`
	Genres   []string `json:"genres,omitempty"`
}

// SearchResult is one hit from /search/movie.
type SearchResult struct {
	Type  string  `json:"type"`
	Score float64 `json:"score"`
	Movie Movie   `json:"movie"`
}

// SearchMovies searches Trakt for movies. No login needed.
func (c *Client) SearchMovies(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	q := url.Values{"query": {query}, "extended": {"full"}}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out []SearchResult
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/search/movie", query: q}, &out)
	return out, err
}

// Movie fetches one movie by Trakt ID (or slug). No login needed.
func (c *Client) Movie(ctx context.Context, id string) (*Movie, error) {
	var m Movie
	_, err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/movies/" + url.PathEscape(id),
		query:  url.Values{"extended": {"full"}},
	}, &m)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// WatchedMovie is one entry of /sync/watched/movies.
type WatchedMovie struct {
	Plays         int    `json:"plays"`
	LastWatchedAt string `json:"last_watched_at"`
	Movie         Movie  `json:"movie"`
}

const (
	watchedPageSize = 250
	maxPages        = 1000 // safety stop
)

// WatchedMovies returns every movie in the user's watched list, following
// X-Pagination-Page-Count. If the endpoint is not paginated (no header),
// the first response is the whole list.
func (c *Client) WatchedMovies(ctx context.Context) ([]WatchedMovie, error) {
	var all []WatchedMovie
	for page := 1; page <= maxPages; page++ {
		var batch []WatchedMovie
		h, err := c.do(ctx, request{
			method: http.MethodGet,
			path:   "/sync/watched/movies",
			query:  url.Values{"page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(watchedPageSize)}},
			auth:   true,
		}, &batch)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		pageCount, err := strconv.Atoi(h.Get("X-Pagination-Page-Count"))
		if err != nil || page >= pageCount || len(batch) == 0 {
			break
		}
	}
	return all, nil
}

// WatchedSet returns the Trakt IDs of all watched movies.
func (c *Client) WatchedSet(ctx context.Context) (map[int]bool, error) {
	ms, err := c.WatchedMovies(ctx)
	if err != nil {
		return nil, err
	}
	set := make(map[int]bool, len(ms))
	for _, m := range ms {
		set[m.Movie.IDs.Trakt] = true
	}
	return set, nil
}

// UnknownWatchedAt tells Trakt the watch date is unknown.
const UnknownWatchedAt = "unknown"

type historyMovie struct {
	IDs       IDs    `json:"ids"`
	WatchedAt string `json:"watched_at"`
}

type historyRequest struct {
	Movies []historyMovie `json:"movies"`
}

// Counts is a movies/episodes counter in sync responses.
type Counts struct {
	Movies   int `json:"movies"`
	Episodes int `json:"episodes"`
}

// HistoryResult is the response of POST /sync/history.
type HistoryResult struct {
	Added    Counts `json:"added"`
	Updated  Counts `json:"updated"`
	NotFound struct {
		Movies []struct {
			IDs IDs `json:"ids"`
		} `json:"movies"`
	} `json:"not_found"`
}

// NotFoundMovieIDs lists Trakt IDs Trakt did not recognise.
func (r *HistoryResult) NotFoundMovieIDs() []int {
	ids := make([]int, 0, len(r.NotFound.Movies))
	for _, m := range r.NotFound.Movies {
		ids = append(ids, m.IDs.Trakt)
	}
	return ids
}

// AddMoviesToHistory marks movies as watched with an unknown date, in one
// request. Callers must filter out already-watched movies first: Trakt adds
// another play otherwise.
func (c *Client) AddMoviesToHistory(ctx context.Context, traktIDs []int) (*HistoryResult, error) {
	body := historyRequest{Movies: make([]historyMovie, 0, len(traktIDs))}
	for _, id := range traktIDs {
		body.Movies = append(body.Movies, historyMovie{IDs: IDs{Trakt: id}, WatchedAt: UnknownWatchedAt})
	}
	var out HistoryResult
	_, err := c.do(ctx, request{method: http.MethodPost, path: "/sync/history", body: body, auth: true}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// User is the logged-in Trakt account.
type User struct {
	Username string `json:"username"`
	Name     string `json:"name"`
}

// Me returns the logged-in user (GET /users/settings).
func (c *Client) Me(ctx context.Context) (*User, error) {
	var out struct {
		User User `json:"user"`
	}
	if _, err := c.do(ctx, request{method: http.MethodGet, path: "/users/settings", auth: true}, &out); err != nil {
		return nil, err
	}
	return &out.User, nil
}

// Alias is an alternative (often regional) title of a movie.
type Alias struct {
	Title   string `json:"title"`
	Country string `json:"country"`
}

// MovieAliases lists a movie's alternative titles, e.g. the US title
// "Harry Potter and the Sorcerer's Stone" for Trakt's "…Philosopher's Stone".
func (c *Client) MovieAliases(ctx context.Context, traktID int) ([]Alias, error) {
	var out []Alias
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/movies/" + strconv.Itoa(traktID) + "/aliases"}, &out)
	return out, err
}
