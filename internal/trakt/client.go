// Package trakt is a small client for the parts of the Trakt API that
// notebook2trakt needs: login, movie search, watched movies and history.
package trakt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxRetries        = 3
	defaultRetryAfter = 2 * time.Second
	maxRetryAfter     = 60 * time.Second
	// Trakt asks for at most one authenticated POST/PUT/DELETE per second.
	writeInterval = time.Second
)

// TokenProvider supplies access tokens; *TokenSource implements it.
type TokenProvider interface {
	Token(ctx context.Context) (*Token, error)
	ForceRefresh(ctx context.Context, staleAccess string) (*Token, error)
}

// Client talks to https://api.trakt.tv.
type Client struct {
	BaseURL   string
	ClientID  string
	UserAgent string
	HTTP      *http.Client
	Tokens    TokenProvider

	writes limiter
	// sleep is replaceable in tests.
	sleep func(ctx context.Context, d time.Duration) error
}

// NewClient builds an API client.
func NewClient(baseURL, clientID, userAgent string, tokens TokenProvider) *Client {
	return &Client{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		ClientID:  clientID,
		UserAgent: userAgent,
		HTTP:      &http.Client{Timeout: 30 * time.Second},
		Tokens:    tokens,
		writes:    limiter{interval: writeInterval},
	}
}

// APIError is a non-2xx response from Trakt.
type APIError struct {
	Method string
	Path   string
	Status int
	Body   string // truncated; Trakt error bodies never contain our secrets
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("trakt: %s %s: %d %s", e.Method, e.Path, e.Status, http.StatusText(e.Status))
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// IsStatus reports whether err is an APIError with the given status.
func IsStatus(err error, status int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == status
}

func newAPIError(method, path string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	body := strings.TrimSpace(string(b))
	if len(body) > 300 {
		body = body[:300] + "…"
	}
	return &APIError{Method: method, Path: path, Status: resp.StatusCode, Body: body}
}

func setCommonHeaders(req *http.Request, clientID, userAgent string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("trakt-api-version", "2")
	req.Header.Set("trakt-api-key", clientID)
	req.Header.Set("User-Agent", userAgent)
}

func httpClient(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) doSleep(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	return sleepCtx(ctx, d)
}

// limiter spaces calls at least interval apart.
type limiter struct {
	interval time.Duration
	mu       sync.Mutex
	next     time.Time
}

// reserve returns how long the caller must wait before its turn.
func (l *limiter) reserve(now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := l.next
	if at.Before(now) {
		at = now
	}
	l.next = at.Add(l.interval)
	return at.Sub(now)
}

// request describes one API call.
type request struct {
	method string
	path   string
	query  url.Values
	body   any
	auth   bool // send the user's access token
}

// do performs the request with rate limiting, 429/5xx retries and one token
// refresh on 401. On success it decodes the JSON body into out (if non-nil)
// and returns the response headers.
func (c *Client) do(ctx context.Context, r request, out any) (http.Header, error) {
	var payload []byte
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return nil, err
		}
		payload = b
	}
	target := c.BaseURL + r.path
	if len(r.query) > 0 {
		target += "?" + r.query.Encode()
	}

	refreshed := false
	for attempt := 0; ; attempt++ {
		if r.method != http.MethodGet && r.auth {
			if err := c.doSleep(ctx, c.writes.reserve(time.Now())); err != nil {
				return nil, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, r.method, target, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		setCommonHeaders(req, c.ClientID, c.UserAgent)
		var access string
		if r.auth {
			if c.Tokens == nil {
				return nil, ErrNoToken
			}
			tok, err := c.Tokens.Token(ctx)
			if err != nil {
				return nil, err
			}
			access = tok.AccessToken
			req.Header.Set("Authorization", "Bearer "+access)
		}

		resp, err := httpClient(c.HTTP).Do(req)
		if err != nil {
			return nil, fmt.Errorf("trakt: %s %s: %w", r.method, r.path, err)
		}

		switch {
		case resp.StatusCode == http.StatusUnauthorized && r.auth && !refreshed:
			drain(resp)
			refreshed = true
			if _, err := c.Tokens.ForceRefresh(ctx, access); err != nil {
				return nil, err
			}
			continue
		case resp.StatusCode == http.StatusTooManyRequests && attempt < maxRetries:
			wait := retryAfter(resp.Header.Get("Retry-After"))
			drain(resp)
			if err := c.doSleep(ctx, wait); err != nil {
				return nil, err
			}
			continue
		case resp.StatusCode >= 500 && r.method == http.MethodGet && attempt < maxRetries-1:
			drain(resp)
			if err := c.doSleep(ctx, time.Duration(attempt+1)*time.Second); err != nil {
				return nil, err
			}
			continue
		case resp.StatusCode < 200 || resp.StatusCode > 299:
			err := newAPIError(r.method, r.path, resp)
			_ = resp.Body.Close()
			return nil, err
		}

		defer func() { _ = resp.Body.Close() }()
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				return nil, fmt.Errorf("trakt: %s %s: decode response: %w", r.method, r.path, err)
			}
		}
		return resp.Header, nil
	}
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

// retryAfter parses a Retry-After header given in seconds.
func retryAfter(h string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(h))
	if err != nil || secs <= 0 {
		return defaultRetryAfter
	}
	d := time.Duration(secs) * time.Second
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}
