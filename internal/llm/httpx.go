package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// HTTPError is a non-2xx answer from the provider, kept small enough to log.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("provider answered %d: %s", e.Status, e.Body)
}

// Retryable reports whether the same request may succeed later.
func (e *HTTPError) Retryable() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// maxResponseBytes caps how much of an answer is read into memory.
const maxResponseBytes = 8 << 20

// postJSON sends payload as JSON and returns the response body.
// Transient failures (network, 429, 5xx) are retried with exponential backoff.
func postJSON(ctx context.Context, client *http.Client, url string, headers map[string]string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	const attempts = 3
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			delay := time.Duration(1<<uint(attempt-1)) * 500 * time.Millisecond
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("call provider: %w", err)
			if ctx.Err() != nil {
				return nil, lastErr
			}
			continue
		}

		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		wait := retryAfter(resp)
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read provider response: %w", readErr)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return raw, nil
		}

		httpErr := &HTTPError{Status: resp.StatusCode, Body: trimBody(raw)}
		lastErr = httpErr
		if !httpErr.Retryable() {
			return nil, httpErr
		}
		if wait > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}
	}
	return nil, lastErr
}

func retryAfter(resp *http.Response) time.Duration {
	value := resp.Header.Get("Retry-After")
	if value == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && secs > 0 && secs <= 30 {
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := time.Until(when); d > 0 && d <= 30*time.Second {
			return d
		}
	}
	return 0
}

func trimBody(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 500 {
		s = s[:500] + "..."
	}
	return s
}

// errorMessage pulls a human readable message out of a provider error body,
// falling back to the raw body when the shape is unknown.
func errorMessage(raw []byte, keys ...string) string {
	var probe map[string]any
	if err := json.Unmarshal(raw, &probe); err == nil {
		for _, key := range keys {
			if nested, ok := probe[key].(map[string]any); ok {
				if msg, ok := nested["message"].(string); ok && msg != "" {
					return msg
				}
			}
			if msg, ok := probe[key].(string); ok && msg != "" {
				return msg
			}
		}
	}
	return trimBody(raw)
}

// isContextError lets callers distinguish cancellation from provider failures.
func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
