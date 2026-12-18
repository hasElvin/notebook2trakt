// Package gemini reads a photo of a handwritten notebook page with Google's
// Gemini API (plain REST, structured JSON output) and returns the movies on it.
package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the public Generative Language API.
	DefaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	// DefaultModel reads a page correctly in ~10s on the free tier. Tested
	// 2026-12-18 on page 1: gemini-3.5-flash-lite 14/14 lines in 7–12s (3 runs);
	// gemini-3.8-flash 14/14 but 56s, and timed out on a retry. Override with
	// GEMINI_MODEL.
	DefaultModel = "gemini-3.5-flash-lite"

	maxRateLimitRetries = 3
	defaultRateWait     = 20 * time.Second
	maxRateWait         = 90 * time.Second
)

// serverRetryWaits are the pauses before retrying a 5xx ("model is
// experiencing high demand" is common on the free tier and usually brief).
var serverRetryWaits = []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second}

// Confidence levels returned by the model.
const (
	ConfidenceHigh   = "high"
	ConfidenceMedium = "medium"
	ConfidenceLow    = "low"
)

// Alternative is another plausible reading of an ambiguous line.
type Alternative struct {
	Title string `json:"title"`
	Year  *int   `json:"year"`
}

// Item is one line of the notebook page.
type Item struct {
	LineNo        *int          `json:"line_no"`
	RawText       string        `json:"raw_text"`
	Title         *string       `json:"title"`
	Year          *int          `json:"year"`
	IsDocumentary bool          `json:"is_documentary"`
	Confidence    string        `json:"confidence"`
	Alternatives  []Alternative `json:"alternatives"`
}

// PageResult is the model's reading of one page.
type PageResult struct {
	Items []Item `json:"items"`
	Model string `json:"-"` // model version that answered
}

// Client calls generateContent.
type Client struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client

	// ThinkingLevel (minimal | low | medium | high) trades accuracy for speed
	// on Gemini 3 models. Empty = model default.
	ThinkingLevel string

	// OnWait, if set, is told when we pause for the free-tier rate limit,
	// so the UI can say "Gemini free-tier limit, retrying in Ns".
	OnWait func(d time.Duration, reason string)

	sleep func(ctx context.Context, d time.Duration) error
}

// NewClient returns a client with sensible defaults.
func NewClient(apiKey, model string) *Client {
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if model == "" {
		model = DefaultModel
	}
	return &Client{
		BaseURL: DefaultBaseURL,
		APIKey:  apiKey,
		Model:   model,
		// Thinking models can take a while on a dense page.
		HTTP: &http.Client{Timeout: 3 * time.Minute},
	}
}

// ExtractPage sends one page photo (JPEG bytes) and returns its items.
// prevContext describes how the previous page ended, e.g.
// "13) Sherlock Holmes 2 → Sherlock Holmes: A Game of Shadows (2011)".
func (c *Client) ExtractPage(ctx context.Context, jpeg []byte, prevContext []string) (*PageResult, error) {
	body, err := json.Marshal(c.buildRequest(jpeg, prevContext))
	if err != nil {
		return nil, err
	}

	var lastErr error
	invalidRetried, serverRetries, rateRetries := false, 0, 0
	for {
		text, model, err := c.generate(ctx, body)
		if err == nil {
			res, perr := parseResult(text)
			if perr == nil {
				res.Model = model
				return res, nil
			}
			if !invalidRetried {
				invalidRetried = true
				continue
			}
			return nil, perr
		}
		lastErr = err

		var ae *APIError
		if !errors.As(err, &ae) {
			return nil, err
		}
		switch {
		case ae.Status == http.StatusTooManyRequests && rateRetries < maxRateLimitRetries:
			rateRetries++
			wait := ae.RetryAfter
			if wait <= 0 {
				wait = defaultRateWait
			}
			if wait > maxRateWait {
				wait = maxRateWait
			}
			if c.OnWait != nil {
				c.OnWait(wait, "Gemini free-tier limit")
			}
			if err := c.doSleep(ctx, wait); err != nil {
				return nil, err
			}
		case ae.Status >= 500 && serverRetries < len(serverRetryWaits):
			wait := serverRetryWaits[serverRetries]
			serverRetries++
			if c.OnWait != nil {
				c.OnWait(wait, fmt.Sprintf("Gemini is busy (%d)", ae.Status))
			}
			if err := c.doSleep(ctx, wait); err != nil {
				return nil, err
			}
		default:
			return nil, lastErr
		}
	}
}

// --- request ----------------------------------------------------------------

type part struct {
	Text       string      `json:"text,omitempty"`
	InlineData *inlineData `json:"inlineData,omitempty"`
	Thought    bool        `json:"thought,omitempty"`
}

type inlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type generateRequest struct {
	Contents         []content        `json:"contents"`
	GenerationConfig generationConfig `json:"generationConfig"`
}

type generationConfig struct {
	ResponseMimeType string          `json:"responseMimeType"`
	ResponseSchema   map[string]any  `json:"responseSchema"`
	ThinkingConfig   *thinkingConfig `json:"thinkingConfig,omitempty"`
}

type thinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

func (c *Client) buildRequest(jpeg []byte, prev []string) generateRequest {
	var tc *thinkingConfig
	if c.ThinkingLevel != "" {
		tc = &thinkingConfig{ThinkingLevel: c.ThinkingLevel}
	}
	return generateRequest{
		Contents: []content{{
			Role: "user",
			Parts: []part{
				{InlineData: &inlineData{MimeType: "image/jpeg", Data: base64.StdEncoding.EncodeToString(jpeg)}},
				{Text: BuildPrompt(prev)},
			},
		}},
		GenerationConfig: generationConfig{
			ResponseMimeType: "application/json",
			ResponseSchema:   responseSchema(),
			ThinkingConfig:   tc,
		},
	}
}

// responseSchema is the OpenAPI-subset schema Gemini must follow.
func responseSchema() map[string]any {
	nullableInt := func(desc string) map[string]any {
		return map[string]any{"type": "INTEGER", "nullable": true, "description": desc}
	}
	item := map[string]any{
		"type": "OBJECT",
		"properties": map[string]any{
			"line_no":        nullableInt("number written before the title; null if none"),
			"raw_text":       map[string]any{"type": "STRING", "description": "text exactly as written, without the line number"},
			"title":          map[string]any{"type": "STRING", "nullable": true, "description": "official English movie title; null if unreadable"},
			"year":           nullableInt("release year of that movie"),
			"is_documentary": map[string]any{"type": "BOOLEAN"},
			"confidence":     map[string]any{"type": "STRING", "enum": []string{ConfidenceHigh, ConfidenceMedium, ConfidenceLow}},
			"alternatives": map[string]any{
				"type": "ARRAY",
				"items": map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"title": map[string]any{"type": "STRING"},
						"year":  nullableInt("release year"),
					},
					"required":         []string{"title"},
					"propertyOrdering": []string{"title", "year"},
				},
			},
		},
		"required":         []string{"line_no", "raw_text", "title", "year", "is_documentary", "confidence", "alternatives"},
		"propertyOrdering": []string{"line_no", "raw_text", "title", "year", "is_documentary", "confidence", "alternatives"},
	}
	return map[string]any{
		"type":       "OBJECT",
		"properties": map[string]any{"items": map[string]any{"type": "ARRAY", "items": item}},
		"required":   []string{"items"},
	}
}

// BuildPrompt returns the instructions sent with every page.
func BuildPrompt(prev []string) string {
	var b strings.Builder
	b.WriteString(`You are reading a photo of a handwritten notebook page listing movies the owner has watched.
The page may be photographed at an angle or held in a hand; ignore everything outside the page.
Each line looks like "<number>) <title>" and may be abbreviated or misspelled.

For each line, top to bottom, return:
- line_no: the number written (null if none)
- raw_text: the text exactly as written, without the number (keep notes like "(documentary)")
- title: the official English movie title you believe is meant, as listed on TMDB/Trakt
- year: its original release year
- is_documentary: true if marked "(documentary)" or similar, or if the film is a documentary
- confidence: high | medium | low
- alternatives: up to 3 other plausible {title, year} if ambiguous, otherwise []

Rules:
- "X 1", "X 2", … means the Nth film of franchise X in release order
  (e.g. "Harry Potter 8" = Harry Potter and the Deathly Hallows: Part 2, 2011).
- Only movies (no TV series). If a title is shared by several films, prefer the most famous one,
  lower the confidence and list the others as alternatives.
- Do not put annotations such as "(documentary)" into title.
- If a line is unreadable, still return it with raw_text as best you can, confidence "low" and title null.
- Do not invent lines that aren't on the page. Ignore text bleeding through from the other side of the paper.
`)
	b.WriteString("\nContext from previous page: ")
	if len(prev) == 0 {
		b.WriteString("none (this is the first page or the context is unknown).")
	} else {
		b.WriteString("the previous page ended with:\n")
		for _, l := range prev {
			b.WriteString("  ")
			b.WriteString(l)
			b.WriteString("\n")
		}
		b.WriteString("A numbered series may continue across the page break.")
	}
	b.WriteString("\n")
	return b.String()
}

// --- response ---------------------------------------------------------------

type generateResponse struct {
	Candidates []struct {
		Content      content `json:"content"`
		FinishReason string  `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	ModelVersion string `json:"modelVersion"`
}

// APIError is a non-2xx response from Gemini.
type APIError struct {
	Status     int
	Message    string
	RetryAfter time.Duration // from RetryInfo / Retry-After, if any
}

func (e *APIError) Error() string {
	return fmt.Sprintf("gemini: %d %s: %s", e.Status, http.StatusText(e.Status), e.Message)
}

// generate performs one HTTP call and returns the concatenated answer text.
func (c *Client) generate(ctx context.Context, body []byte) (string, string, error) {
	url := strings.TrimRight(c.BaseURL, "/") + "/models/" + c.Model + ":generateContent"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	// Key in a header, not the URL, so it never appears in logged URLs/errors.
	req.Header.Set("x-goog-api-key", c.APIKey)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("gemini: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", "", fmt.Errorf("gemini: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", parseAPIError(resp, raw)
	}

	var gr generateResponse
	if err := json.Unmarshal(raw, &gr); err != nil {
		return "", "", fmt.Errorf("gemini: decode response: %w", err)
	}
	if gr.PromptFeedback != nil && gr.PromptFeedback.BlockReason != "" {
		return "", "", fmt.Errorf("gemini blocked the request: %s", gr.PromptFeedback.BlockReason)
	}
	if len(gr.Candidates) == 0 {
		return "", "", errors.New("gemini: empty response (no candidates)")
	}
	cand := gr.Candidates[0]
	var text strings.Builder
	for _, p := range cand.Content.Parts {
		if !p.Thought {
			text.WriteString(p.Text)
		}
	}
	if text.Len() == 0 {
		return "", "", fmt.Errorf("gemini: no text in response (finishReason %s)", cand.FinishReason)
	}
	return text.String(), gr.ModelVersion, nil
}

func parseAPIError(resp *http.Response, raw []byte) error {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
			Details []struct {
				Type       string `json:"@type"`
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	ae := &APIError{Status: resp.StatusCode}
	if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
		ae.Message = e.Error.Message
		for _, d := range e.Error.Details {
			if strings.HasSuffix(d.Type, "RetryInfo") && d.RetryDelay != "" {
				if dur, err := time.ParseDuration(d.RetryDelay); err == nil {
					ae.RetryAfter = dur
				}
			}
		}
	} else {
		ae.Message = strings.TrimSpace(string(raw))
		if len(ae.Message) > 300 {
			ae.Message = ae.Message[:300] + "…"
		}
	}
	if ae.RetryAfter == 0 {
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
			ae.RetryAfter = time.Duration(secs) * time.Second
		}
	}
	return ae
}

// parseResult decodes and sanity-checks the model's JSON.
func parseResult(text string) (*PageResult, error) {
	text = strings.TrimSpace(text)
	// Tolerate a ```json fence even though JSON mode shouldn't produce one.
	if strings.HasPrefix(text, "```") {
		text = strings.TrimPrefix(text, "```json")
		text = strings.TrimPrefix(text, "```")
		text = strings.TrimSuffix(strings.TrimSpace(text), "```")
	}
	var res PageResult
	dec := json.NewDecoder(strings.NewReader(text))
	if err := dec.Decode(&res); err != nil {
		return nil, fmt.Errorf("gemini returned invalid JSON: %w", err)
	}
	for i := range res.Items {
		it := &res.Items[i]
		it.RawText = strings.TrimSpace(it.RawText)
		switch it.Confidence {
		case ConfidenceHigh, ConfidenceMedium, ConfidenceLow:
		default:
			it.Confidence = ConfidenceLow
		}
		if it.Title != nil {
			t := strings.TrimSpace(*it.Title)
			if t == "" {
				it.Title = nil
			} else {
				it.Title = &t
			}
		}
		if it.Title == nil {
			it.Confidence = ConfidenceLow
		}
		if it.Alternatives == nil {
			it.Alternatives = []Alternative{}
		}
	}
	return &res, nil
}

func (c *Client) doSleep(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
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
