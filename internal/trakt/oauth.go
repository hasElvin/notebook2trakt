package trakt

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OAuth implements Trakt's login flows. Every OAuth route lives on the auth
// host (https://auth.trakt.tv), separate from the API host.
//
// Two flows are supported:
//   - Authorization Code + PKCE: the default; needs only the client ID.
//   - Device code: only when the app was issued a client secret.
//
// Both produce a *Token, and both refresh the same way, so the rest of the
// app does not care which one was used.
type OAuth struct {
	BaseURL      string // e.g. https://auth.trakt.tv
	ClientID     string
	ClientSecret string // empty for PKCE-only apps
	RedirectURI  string
	UserAgent    string
	HTTP         *http.Client

	// sleep is replaceable in tests.
	sleep func(ctx context.Context, d time.Duration) error
}

// SupportsDeviceFlow reports whether device-code login is possible.
func (o *OAuth) SupportsDeviceFlow() bool { return o.ClientSecret != "" }

// PKCEFlow is one in-progress browser login.
type PKCEFlow struct {
	AuthURL  string // send the user here
	State    string // must come back unchanged on the redirect
	Verifier string // proves the token request comes from us
}

// StartPKCE builds the authorization URL with a fresh verifier and state.
func (o *OAuth) StartPKCE() (*PKCEFlow, error) {
	verifier, err := randomString(32)
	if err != nil {
		return nil, err
	}
	state, err := randomString(16)
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {o.ClientID},
		"redirect_uri":          {o.RedirectURI},
		"state":                 {state},
		"code_challenge":        {PKCEChallenge(verifier)},
		"code_challenge_method": {"S256"},
	}
	return &PKCEFlow{
		AuthURL:  o.BaseURL + "/oauth/authorize?" + q.Encode(),
		State:    state,
		Verifier: verifier,
	}, nil
}

// PKCEChallenge derives the S256 code challenge: base64url(sha256(v)), unpadded.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// randomString returns n random bytes encoded as unpadded base64url
// (32 bytes → 43 chars, the minimum PKCE verifier length).
func randomString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Exchange trades an authorization code for tokens. For PKCE apps no client
// secret is sent; the verifier proves the request is ours.
func (o *OAuth) Exchange(ctx context.Context, code, verifier string) (*Token, error) {
	body := map[string]string{
		"code":          code,
		"client_id":     o.ClientID,
		"redirect_uri":  o.RedirectURI,
		"grant_type":    "authorization_code",
		"code_verifier": verifier,
	}
	if o.ClientSecret != "" {
		body["client_secret"] = o.ClientSecret
	}
	var t Token
	if _, err := o.post(ctx, "/oauth/token", body, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// Refresh exchanges a (single-use) refresh token for a new token pair.
func (o *OAuth) Refresh(ctx context.Context, refreshToken string) (*Token, error) {
	body := map[string]string{
		"refresh_token": refreshToken,
		"client_id":     o.ClientID,
		"redirect_uri":  o.RedirectURI,
		"grant_type":    "refresh_token",
	}
	if o.ClientSecret != "" {
		body["client_secret"] = o.ClientSecret
	}
	var t Token
	if _, err := o.post(ctx, "/oauth/token", body, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// ParseCallback extracts the code from a redirect URL (or a bare code) and
// checks the state. Used by the CLI's paste-the-URL fallback and the web UI.
func ParseCallback(input, wantState string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", errors.New("empty input")
	}
	if !strings.Contains(input, "?") && !strings.Contains(input, "=") {
		return input, nil // bare code pasted
	}
	raw := input
	if i := strings.Index(raw, "?"); i >= 0 {
		raw = raw[i+1:]
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "", fmt.Errorf("could not read the URL: %w", err)
	}
	return CallbackCode(q, wantState)
}

// CallbackCode validates redirect query parameters and returns the code.
func CallbackCode(q url.Values, wantState string) (string, error) {
	if e := q.Get("error"); e != "" {
		if d := q.Get("error_description"); d != "" {
			e += ": " + d
		}
		return "", fmt.Errorf("trakt denied the login: %s", e)
	}
	if got := q.Get("state"); got != wantState {
		return "", errors.New("state mismatch: the redirect does not belong to this login attempt")
	}
	code := q.Get("code")
	if code == "" {
		return "", errors.New("no code in redirect")
	}
	return code, nil
}

// DeviceCode is the response of POST /oauth/device/code.
type DeviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// ErrDeviceFlowUnavailable is returned when the app has no client secret.
var ErrDeviceFlowUnavailable = errors.New("device login needs TRAKT_CLIENT_SECRET; this app uses PKCE")

// RequestDeviceCode starts a device-code login.
func (o *OAuth) RequestDeviceCode(ctx context.Context) (*DeviceCode, error) {
	if !o.SupportsDeviceFlow() {
		return nil, ErrDeviceFlowUnavailable
	}
	var dc DeviceCode
	if _, err := o.post(ctx, "/oauth/device/code", map[string]string{"client_id": o.ClientID}, &dc); err != nil {
		return nil, err
	}
	if dc.Interval <= 0 {
		dc.Interval = 5
	}
	return &dc, nil
}

// PollDeviceToken polls until the user approves, denies, or the code expires.
func (o *OAuth) PollDeviceToken(ctx context.Context, dc *DeviceCode) (*Token, error) {
	interval := time.Duration(dc.Interval) * time.Second
	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	body := map[string]string{"code": dc.DeviceCode, "client_id": o.ClientID, "client_secret": o.ClientSecret}
	for {
		if err := o.doSleep(ctx, interval); err != nil {
			return nil, err
		}
		if dc.ExpiresIn > 0 && time.Now().After(deadline) {
			return nil, errors.New("device code expired; run `n2t auth --device` again")
		}
		var t Token
		status, err := o.post(ctx, "/oauth/device/token", body, &t)
		switch {
		case err == nil:
			return &t, nil
		case status == http.StatusBadRequest: // authorization pending
			continue
		case status == http.StatusTooManyRequests: // slow down
			interval += time.Second
			continue
		case status == http.StatusNotFound:
			return nil, errors.New("invalid device code")
		case status == http.StatusConflict:
			return nil, errors.New("device code already used")
		case status == http.StatusGone:
			return nil, errors.New("device code expired; run `n2t auth --device` again")
		case status == http.StatusTeapot:
			return nil, errors.New("login denied on Trakt")
		default:
			return nil, err
		}
	}
}

func (o *OAuth) doSleep(ctx context.Context, d time.Duration) error {
	if o.sleep != nil {
		return o.sleep(ctx, d)
	}
	return sleepCtx(ctx, d)
}

// post sends a JSON body and decodes a 2xx JSON response into out. It
// returns the HTTP status so callers can react to specific codes.
func (o *OAuth) post(ctx context.Context, path string, body any, out any) (int, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.BaseURL+path, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	setCommonHeaders(req, o.ClientID, o.UserAgent)
	resp, err := httpClient(o.HTTP).Do(req)
	if err != nil {
		return 0, fmt.Errorf("trakt: POST %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, newAPIError(http.MethodPost, path, resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("trakt: POST %s: decode response: %w", path, err)
	}
	return resp.StatusCode, nil
}
