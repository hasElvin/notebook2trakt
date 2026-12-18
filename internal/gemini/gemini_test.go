package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "dummy"

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClient(testKey, "test-model")
	c.BaseURL = srv.URL
	c.sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

// answer wraps model text in a generateContent response, with a thought part
// first (thinking models emit one) that must be ignored.
func answer(text string) string {
	b, _ := json.Marshal(map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"parts": []any{
				map[string]any{"text": "thinking about it…", "thought": true},
				map[string]any{"text": text},
			}},
			"finishReason": "STOP",
		}},
		"modelVersion": "test-model-001",
	})
	return string(b)
}

const pageJSON = `{"items":[
 {"line_no":1,"raw_text":"The Green Mile","title":"The Green Mile","year":1999,"is_documentary":false,"confidence":"high","alternatives":[]},
 {"line_no":3,"raw_text":"I am Alive (documentary)","title":"I Am Alive: Surviving the Andes Plane Crash","year":2010,"is_documentary":true,"confidence":"medium","alternatives":[{"title":"Alive","year":1993}]},
 {"line_no":null,"raw_text":"xx??","title":"  ","year":null,"is_documentary":false,"confidence":"weird","alternatives":null}
]}`

func TestExtractPageRequestAndParsing(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/models/test-model:generateContent" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("x-goog-api-key") != testKey {
			t.Error("API key header missing")
		}
		if strings.Contains(r.URL.RawQuery, testKey) {
			t.Error("API key must not be in the URL")
		}
		var req generateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		parts := req.Contents[0].Parts
		if len(parts) != 2 || parts[0].InlineData == nil || parts[0].InlineData.MimeType != "image/jpeg" || parts[0].InlineData.Data != "/9gAAA==" {
			t.Errorf("image part wrong: %+v", parts)
		}
		if !strings.Contains(parts[1].Text, "13) Sherlock Holmes 2 → Sherlock Holmes: A Game of Shadows (2011)") {
			t.Error("previous-page context missing from prompt")
		}
		if req.GenerationConfig.ResponseMimeType != "application/json" || req.GenerationConfig.ResponseSchema["type"] != "OBJECT" {
			t.Errorf("structured output not requested: %+v", req.GenerationConfig)
		}
		_, _ = w.Write([]byte(answer(pageJSON)))
	})

	res, err := c.ExtractPage(context.Background(), []byte{0xFF, 0xD8, 0, 0},
		[]string{"13) Sherlock Holmes 2 → Sherlock Holmes: A Game of Shadows (2011)"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "test-model-001" || len(res.Items) != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}
	gm := res.Items[0]
	if *gm.LineNo != 1 || *gm.Title != "The Green Mile" || *gm.Year != 1999 || gm.Confidence != "high" {
		t.Errorf("item 0 = %+v", gm)
	}
	doc := res.Items[1]
	if !doc.IsDocumentary || len(doc.Alternatives) != 1 || doc.Alternatives[0].Title != "Alive" {
		t.Errorf("item 1 = %+v", doc)
	}
	bad := res.Items[2]
	if bad.LineNo != nil || bad.Title != nil || bad.Confidence != ConfidenceLow || bad.Alternatives == nil {
		t.Errorf("item 2 should be normalized to unresolved/low: %+v", bad)
	}
}

func TestRetriesOnceOnInvalidJSON(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(answer(`{"items": [ oops`)))
			return
		}
		_, _ = w.Write([]byte(answer("```json\n" + pageJSON + "\n```")))
	})
	res, err := c.ExtractPage(context.Background(), []byte{1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || len(res.Items) != 3 {
		t.Fatalf("calls=%d items=%d", calls.Load(), len(res.Items))
	}
}

func TestGivesUpAfterSecondInvalidJSON(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(answer(`not json`)))
	})
	if _, err := c.ExtractPage(context.Background(), []byte{1}, nil); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestRateLimitWaitsUsingRetryInfo(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded",
				"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"17s"}]}}`))
			return
		}
		_, _ = w.Write([]byte(answer(pageJSON)))
	})
	var waits []time.Duration
	var reasons []string
	c.OnWait = func(d time.Duration, reason string) { waits = append(waits, d); reasons = append(reasons, reason) }
	if _, err := c.ExtractPage(context.Background(), []byte{1}, nil); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != 17*time.Second || !strings.Contains(reasons[0], "free-tier") {
		t.Fatalf("waits=%v reasons=%v", waits, reasons)
	}
}

func TestRateLimitGivesUpEventually(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Quota exceeded"}}`))
	})
	_, err := c.ExtractPage(context.Background(), []byte{1}, nil)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 429 {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != maxRateLimitRetries+1 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestServerErrorRetriedWithBackoff(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":{"code":503,"message":"overloaded"}}`))
	})
	var waits []time.Duration
	c.OnWait = func(d time.Duration, reason string) {
		waits = append(waits, d)
		if !strings.Contains(reason, "busy (503)") {
			t.Errorf("reason = %q", reason)
		}
	}
	if _, err := c.ExtractPage(context.Background(), []byte{1}, nil); err == nil || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 4 || fmt.Sprint(waits) != "[5s 10s 20s]" {
		t.Fatalf("calls = %d waits = %v, want 4 calls with 5s/10s/20s waits", calls.Load(), waits)
	}
}

func TestClientErrorNotRetriedAndKeyNotLeaked(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"API key not valid"}}`))
	})
	_, err := c.ExtractPage(context.Background(), []byte{1}, nil)
	if err == nil || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatal("error leaks the API key")
	}
}

func TestBlockedPrompt(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"promptFeedback":{"blockReason":"SAFETY"}}`))
	})
	if _, err := c.ExtractPage(context.Background(), []byte{1}, nil); err == nil || !strings.Contains(err.Error(), "SAFETY") {
		t.Fatalf("err = %v", err)
	}
}

func TestPromptWithoutContext(t *testing.T) {
	p := BuildPrompt(nil)
	if !strings.Contains(p, "Harry Potter 8") || !strings.Contains(p, "Context from previous page: none") {
		t.Fatalf("prompt missing pieces:\n%s", p)
	}
}

func TestNewClientDefaults(t *testing.T) {
	if c := NewClient("k", ""); c.Model != DefaultModel {
		t.Errorf("model = %q", c.Model)
	}
	if c := NewClient("k", "models/gemini-x"); c.Model != "gemini-x" {
		t.Errorf("models/ prefix not stripped: %q", c.Model)
	}
}
