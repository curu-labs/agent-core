package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRetryable(t *testing.T) {
	timeout := &net.OpError{Op: "read", Err: syscall.ETIMEDOUT}
	cases := []struct {
		name  string
		err   error
		retry bool
		after time.Duration
	}{
		{"429 with Retry-After", &StatusError{StatusCode: 429, RetryAfter: 3 * time.Second}, true, 3 * time.Second},
		{"408", &StatusError{StatusCode: 408}, true, 0},
		{"500", &StatusError{StatusCode: 500}, true, 0},
		{"529 overloaded", fmt.Errorf("wrapped: %w", &StatusError{StatusCode: 529}), true, 0},
		{"400", &StatusError{StatusCode: 400}, false, 0},
		{"401", &StatusError{StatusCode: 401}, false, 0},
		{"network", timeout, true, 0},
		{"connection reset", fmt.Errorf("read: %w", syscall.ECONNRESET), true, 0},
		{"unexpected EOF", io.ErrUnexpectedEOF, true, 0},
		{"incomplete stream", ErrStreamIncomplete, true, 0},
		{"cancelled", context.Canceled, false, 0},
		{"deadline", fmt.Errorf("x: %w", context.DeadlineExceeded), false, 0},
		{"unknown", errors.New("boom"), false, 0},
		{"marked by provider", markedErr{true}, true, 0},
		{"marked final by provider", markedErr{false}, false, 0},
	}
	for _, tc := range cases {
		if retry, after := Retryable(tc.err); retry != tc.retry || after != tc.after {
			t.Errorf("%s: Retryable = %v %v, want %v %v", tc.name, retry, after, tc.retry, tc.after)
		}
	}
}

type markedErr struct{ retry bool }

func (e markedErr) Error() string   { return "marked" }
func (e markedErr) Retryable() bool { return e.retry }

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"":                              0,
		"7":                             7 * time.Second,
		"-1":                            0,
		"soon":                          0,
		"Wed, 09 Dec 2026 10:00:30 GMT": 30 * time.Second,
		"Wed, 09 Dec 2026 09:00:00 GMT": 0,
	} {
		if got := parseRetryAfter(v, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", v, got, want)
		}
	}
}

// Both HTTP providers report error responses as *StatusError, keeping the v0.2
// message and reading Retry-After.
func TestProvidersReturnStatusError(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Retry-After", "4")
		return &http.Response{StatusCode: 429, Header: h, Body: io.NopCloser(strings.NewReader("rate limited"))}, nil
	})}
	anth := NewAnthropicProvider("http://x", "k")
	anth.Client = client
	oai := NewOpenAICompatibleProvider("http://x", "k")
	oai.Client = client
	for name, p := range map[string]Provider{"anthropic": anth, "openai-compat": oai} {
		_, err := p.StreamTurn(context.Background(), StreamRequest{Model: "test-model"}, StreamCallbacks{})
		var se *StatusError
		if !errors.As(err, &se) || se.StatusCode != 429 || se.RetryAfter != 4*time.Second || err.Error() != name+" status 429: rate limited" {
			t.Fatalf("%s: err = %v (%+v)", name, err, se)
		}
	}
}
