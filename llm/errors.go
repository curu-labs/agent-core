package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrStreamIncomplete is returned when a model stream ends before the model
// finished and produced nothing usable.
var ErrStreamIncomplete = errors.New("model stream disconnected prematurely before completion")

// StatusError is an error response from a model API.
type StatusError struct {
	Provider   string // "anthropic", "openai-compat"
	StatusCode int
	Body       string
	// RetryAfter is the wait the server asked for, if it sent Retry-After.
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s status %d: %s", e.Provider, e.StatusCode, e.Body)
}

func statusError(provider string, resp *http.Response) *StatusError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	return &StatusError{
		Provider:   provider,
		StatusCode: resp.StatusCode,
		Body:       string(body),
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}
}

// parseRetryAfter reads a Retry-After value: delay seconds or an HTTP date.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// Retryable reports whether a failed model call is worth repeating on the same
// model, and the wait the server asked for (zero when it did not say): network
// errors, interrupted streams, 408, 429 and 5xx responses are; cancellations,
// other 4xx responses and anything unrecognised are not. A provider can mark its
// own errors by implementing Retryable() bool.
func Retryable(err error) (bool, time.Duration) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, 0
	}
	var se *StatusError
	if errors.As(err, &se) {
		switch {
		case se.StatusCode == http.StatusRequestTimeout, se.StatusCode == http.StatusTooManyRequests, se.StatusCode >= 500:
			return true, se.RetryAfter
		}
		return false, 0
	}
	var marked interface{ Retryable() bool }
	if errors.As(err, &marked) {
		return marked.Retryable(), 0
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true, 0
	}
	for _, target := range []error{ErrStreamIncomplete, io.ErrUnexpectedEOF, io.EOF, syscall.ECONNRESET, syscall.ECONNREFUSED, syscall.EPIPE} {
		if errors.Is(err, target) {
			return true, 0
		}
	}
	return false, 0
}
