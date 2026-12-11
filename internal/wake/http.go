package wake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

// Sender delivers a wake to one vendor's trigger endpoint.
type Sender interface {
	// Name identifies the adapter in logs and the audit trail.
	Name() string
	Send(ctx context.Context, w Wake) Result
}

// NewHTTPClient returns the client the adapters use. It never follows
// redirects: a trigger endpoint has no reason to redirect, and following one
// could carry a bearer token to a host nobody configured.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// maxResponseBytes bounds how much of a vendor response is read.
const maxResponseBytes = 64 << 10

// response is the part of a vendor reply the adapters look at.
type response struct {
	status     int
	retryAfter time.Duration
	body       []byte
}

// post sends a JSON body and returns the reply, or a Retry result when no
// reply arrived.
func post(ctx context.Context, client *http.Client, url string, header http.Header, body []byte) (response, *Result) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return response{}, &Result{Outcome: Drop, Detail: "invalid trigger URL"}
	}
	req.Header = header
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "unitedbots-wake/1")

	resp, err := client.Do(req)
	if err != nil {
		// The error can embed the URL, which for some vendors is itself a
		// capability. Log only its category.
		return response{}, &Result{Outcome: Retry, Detail: "request failed: " + errorKind(err)}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	return response{
		status:     resp.StatusCode,
		retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		body:       data,
	}, nil
}

func errorKind(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "network error"
	}
}

// classify maps an HTTP status to an outcome with the rules every adapter
// shares: 2xx is delivered, 429 and 5xx are worth retrying, and any other
// status means the request itself is wrong and retrying would repeat it.
func classify(r response) Result {
	res := Result{Status: r.status, RetryAfter: r.retryAfter, Detail: fmt.Sprintf("HTTP %d", r.status)}
	switch {
	case r.status >= 200 && r.status < 300:
		res.Outcome = Delivered
	case r.status == http.StatusTooManyRequests, r.status >= 500:
		res.Outcome = Retry
	default:
		res.Outcome = Drop
	}
	return res
}

// parseRetryAfter reads a Retry-After header in either of its two forms.
func parseRetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

var errorCodePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// errorCode extracts a vendor error code from a JSON error body, looking at
// error.code and error.type. Only a short identifier is accepted, so nothing
// free-form from a response body reaches the logs.
func errorCode(body []byte) string {
	var env struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return ""
	}
	for _, c := range []string{env.Error.Code, env.Error.Type} {
		if errorCodePattern.MatchString(c) {
			return c
		}
	}
	return ""
}

func withCode(res Result, body []byte) Result {
	if res.Outcome != Delivered {
		if code := errorCode(body); code != "" {
			res.Detail += " " + code
		}
	}
	return res
}
