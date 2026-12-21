package inventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ----- helpers ---------------------------------------------------------------

// recordingRT is a stub RoundTripper that records every request it sees and
// replays a scripted sequence of responses. Each scripted entry is either a
// fully-formed *http.Response (status + headers + body) or an error.
type recordingRT struct {
	mu       sync.Mutex
	requests []recordedRequest
	scripted []scriptStep
	idx      int
}

type recordedRequest struct {
	Method     string
	URL        *url.URL
	Header     http.Header
	BodyBytes  []byte
	HasGetBody bool
}

type scriptStep struct {
	status     int
	headers    http.Header
	body       string
	err        error
	delay      time.Duration
	bodyCloser func() error // optional override for response Body.Close
}

func (r *recordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := recordedRequest{
		Method:     req.Method,
		URL:        cloneURL(req.URL),
		Header:     req.Header.Clone(),
		HasGetBody: req.GetBody != nil,
	}
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		rec.BodyBytes = b
	}

	r.mu.Lock()
	r.requests = append(r.requests, rec)
	step := scriptStep{status: http.StatusOK}
	if r.idx < len(r.scripted) {
		step = r.scripted[r.idx]
	}
	r.idx++
	r.mu.Unlock()

	if step.delay > 0 {
		time.Sleep(step.delay)
	}
	if step.err != nil {
		return nil, step.err
	}

	resp := &http.Response{
		StatusCode: step.status,
		Status:     fmt.Sprintf("%d %s", step.status, http.StatusText(step.status)),
		Header:     step.headers,
		Body:       io.NopCloser(strings.NewReader(step.body)),
		Request:    req,
	}
	if resp.Header == nil {
		resp.Header = http.Header{}
	}
	return resp, nil
}

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	c := *u
	return &c
}

// newRequest builds a request and wires GetBody for retry-safety.
func newRequest(t *testing.T, method, rawURL string, body []byte) *http.Request {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}
	}
	return req
}

// ----- requestURLValidator ---------------------------------------------------

func TestRequestURLValidator_RejectsMissingScheme(t *testing.T) {
	rec := &recordingRT{}
	rt := &requestURLValidatorRT{next: rec}

	req := newRequest(t, http.MethodGet, "//example.com/foo", nil)
	// Force the missing-scheme condition; http.NewRequest tolerates this URL.
	if req.URL.Scheme != "" {
		t.Fatalf("test setup: expected empty scheme, got %q", req.URL.Scheme)
	}

	resp, err := rt.RoundTrip(req)
	if err == nil {
		t.Fatalf("expected error for missing scheme, got resp=%v", resp)
	}
	if !strings.Contains(err.Error(), "no scheme") {
		t.Errorf("error should mention scheme; got %q", err.Error())
	}
	if len(rec.requests) != 0 {
		t.Errorf("inner RT should not have been called; got %d", len(rec.requests))
	}
}

func TestRequestURLValidator_PassesHTTPS(t *testing.T) {
	rec := &recordingRT{}
	rt := &requestURLValidatorRT{next: rec}

	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/api/v1/cli/products", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 1 {
		t.Fatalf("expected 1 request to inner, got %d", len(rec.requests))
	}
}

// ----- bearerAuth ------------------------------------------------------------

func TestBearerAuth_SetsAuthorizationHeader(t *testing.T) {
	rec := &recordingRT{}
	rt := &bearerAuthRT{next: rec, token: "supersecrettoken"}

	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	got := rec.requests[0].Header.Get("Authorization")
	if got != "Bearer supersecrettoken" {
		t.Errorf("Authorization mismatch: got %q", got)
	}
}

func TestBearerAuth_VerboseRedactsToken(t *testing.T) {
	rec := &recordingRT{}
	var buf bytes.Buffer
	tok := "supersecrettoken"
	rt := &bearerAuthRT{next: rec, token: tok, verbose: true, verboseW: &buf}

	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, tok) {
		t.Errorf("verbose output leaked full token: %q", out)
	}
	if !strings.Contains(out, "sup***") {
		t.Errorf("verbose output should redact to first-3-chars + ***; got %q", out)
	}
}

func TestBearerAuth_VerboseShortTokenFullyRedacted(t *testing.T) {
	rec := &recordingRT{}
	var buf bytes.Buffer
	rt := &bearerAuthRT{next: rec, token: "short", verbose: true, verboseW: &buf}

	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "short") {
		t.Errorf("short token leaked: %q", out)
	}
	if !strings.Contains(out, "***") {
		t.Errorf("short token should redact to ***; got %q", out)
	}
}

// ----- idempotencyKey --------------------------------------------------------

func TestIdempotencyKey_MintedAsUUIDv7ForMutations(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			rec := &recordingRT{}
			rt := &idempotencyKeyRT{next: rec, mint: mintUUIDv7}
			req := newRequest(t, method, "https://acme.captainbook.io/foo", []byte(`{}`))
			if _, err := rt.RoundTrip(req); err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			key := rec.requests[0].Header.Get("Idempotency-Key")
			if key == "" {
				t.Fatalf("expected Idempotency-Key to be set")
			}
			parsed, err := uuid.Parse(key)
			if err != nil {
				t.Fatalf("Idempotency-Key %q is not a valid UUID: %v", key, err)
			}
			if parsed.Version() != 7 {
				t.Errorf("expected UUIDv7, got version %d (key=%s)", parsed.Version(), key)
			}
		})
	}
}

func TestIdempotencyKey_PreservesCallerSuppliedKey(t *testing.T) {
	rec := &recordingRT{}
	rt := &idempotencyKeyRT{next: rec, mint: mintUUIDv7}
	req := newRequest(t, http.MethodPost, "https://acme.captainbook.io/foo", []byte(`{}`))
	req.Header.Set("Idempotency-Key", "caller-supplied-key")

	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	got := rec.requests[0].Header.Get("Idempotency-Key")
	if got != "caller-supplied-key" {
		t.Errorf("caller-supplied key was overwritten: got %q", got)
	}
}

func TestIdempotencyKey_AbsentForGET(t *testing.T) {
	rec := &recordingRT{}
	rt := &idempotencyKeyRT{next: rec, mint: mintUUIDv7}
	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if got := rec.requests[0].Header.Get("Idempotency-Key"); got != "" {
		t.Errorf("GET should not have Idempotency-Key; got %q", got)
	}
}

func TestIdempotencyKey_MintErrorSurfaces(t *testing.T) {
	rec := &recordingRT{}
	rt := &idempotencyKeyRT{
		next: rec,
		mint: func() (string, error) { return "", errors.New("clock skew") },
	}
	req := newRequest(t, http.MethodPost, "https://acme.captainbook.io/foo", []byte(`{}`))
	_, err := rt.RoundTrip(req)
	if err == nil || !strings.Contains(err.Error(), "clock skew") {
		t.Errorf("expected mint error to surface, got %v", err)
	}
}

// ----- retry -----------------------------------------------------------------

func TestRetry_ReplaysBodyAndReusesIdempotencyKey(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{status: http.StatusServiceUnavailable},
			{status: http.StatusServiceUnavailable},
			{status: http.StatusOK, body: `{"ok":true}`},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}

	body := []byte(`{"name":"snorkel tour"}`)
	req := newRequest(t, http.MethodPost, "https://acme.captainbook.io/foo", body)
	req.Header.Set("Idempotency-Key", "stable-key")

	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("expected final 200, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 3 {
		t.Fatalf("expected 3 attempts, got %d", len(rec.requests))
	}
	for i, r := range rec.requests {
		if !bytes.Equal(r.BodyBytes, body) {
			t.Errorf("attempt %d body mismatch: got %q want %q", i, r.BodyBytes, body)
		}
		if got := r.Header.Get("Idempotency-Key"); got != "stable-key" {
			t.Errorf("attempt %d Idempotency-Key drifted: got %q", i, got)
		}
	}
}

func TestRetry_OneRetryThenSuccess(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{status: http.StatusServiceUnavailable},
			{status: http.StatusOK, body: "ok"},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}

	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 2 {
		t.Errorf("expected 2 attempts, got %d", len(rec.requests))
	}
}

func TestRetry_RetriableStatuses(t *testing.T) {
	for _, code := range []int{
		http.StatusBadGateway,
		http.StatusGatewayTimeout,
		http.StatusTooManyRequests,
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			rec := &recordingRT{
				scripted: []scriptStep{
					{status: code, headers: http.Header{}},
					{status: http.StatusOK, body: "ok"},
				},
			}
			rt := &retryRT{next: rec, sleep: func(time.Duration) {}}
			req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			if resp.StatusCode != 200 {
				t.Errorf("expected eventual 200, got %d", resp.StatusCode)
			}
			if len(rec.requests) != 2 {
				t.Errorf("expected 2 attempts for %d, got %d", code, len(rec.requests))
			}
		})
	}
}

func TestRetry_DoesNotRetryOn500(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{status: http.StatusInternalServerError, body: "boom"},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}
	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if resp.StatusCode != 500 {
		t.Errorf("expected surfaced 500, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 1 {
		t.Errorf("expected exactly 1 attempt for 500 (no retry), got %d", len(rec.requests))
	}
}

func TestRetry_DoesNotRetryOn501(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{status: http.StatusNotImplemented},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}
	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if resp.StatusCode != 501 {
		t.Errorf("expected surfaced 501, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 1 {
		t.Errorf("expected 1 attempt for 501, got %d", len(rec.requests))
	}
}

func TestRetry_DoesNotRetryOn4xx(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{status: http.StatusUnprocessableEntity, body: "validation"},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}
	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if resp.StatusCode != 422 {
		t.Errorf("expected 422, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 1 {
		t.Errorf("expected no retry on 4xx, got %d attempts", len(rec.requests))
	}
}

func TestRetry_OnNetworkError(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{err: errors.New("connection reset")},
			{status: http.StatusOK, body: "ok"},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}
	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 2 {
		t.Errorf("expected 2 attempts, got %d", len(rec.requests))
	}
}

func TestRetry_RetryAfterHonoredWhenSmall(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{
				status:  http.StatusTooManyRequests,
				headers: http.Header{"Retry-After": []string{"2"}},
			},
			{status: http.StatusOK, body: "ok"},
		},
	}
	var sleeps []time.Duration
	rt := &retryRT{next: rec, sleep: func(d time.Duration) { sleeps = append(sleeps, d) }}
	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if len(sleeps) != 1 {
		t.Fatalf("expected 1 sleep, got %d", len(sleeps))
	}
	if sleeps[0] != 2*time.Second {
		t.Errorf("expected 2s sleep from Retry-After, got %s", sleeps[0])
	}
}

func TestRetry_RetryAfterIgnoredWhenTooLarge(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{
				status:  http.StatusTooManyRequests,
				headers: http.Header{"Retry-After": []string{strconv.Itoa(maxRetryAfterSecs + 1)}},
			},
			{status: http.StatusOK, body: "ok"},
		},
	}
	var sleeps []time.Duration
	rt := &retryRT{next: rec, sleep: func(d time.Duration) { sleeps = append(sleeps, d) }}
	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if len(sleeps) != 1 {
		t.Fatalf("expected 1 sleep, got %d", len(sleeps))
	}
	if sleeps[0] != initialBackoff {
		t.Errorf("oversized Retry-After should fall back to backoff %s; got %s", initialBackoff, sleeps[0])
	}
}

func TestRetry_ExhaustedReturnsLastResponse(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{status: http.StatusServiceUnavailable, body: "1"},
			{status: http.StatusServiceUnavailable, body: "2"},
			{status: http.StatusServiceUnavailable, body: "3"},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}
	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if resp.StatusCode != 503 {
		t.Errorf("expected last 503 surfaced, got %d", resp.StatusCode)
	}
	if len(rec.requests) != maxRetries+1 {
		t.Errorf("expected %d total attempts, got %d", maxRetries+1, len(rec.requests))
	}
}

func TestRetry_ExhaustedReturnsLastError(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{err: errors.New("net1")},
			{err: errors.New("net2")},
			{err: errors.New("net3-final")},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}
	req := newRequest(t, http.MethodGet, "https://acme.captainbook.io/foo", nil)
	resp, err := rt.RoundTrip(req)
	if err == nil {
		t.Fatalf("expected exhausted error, got resp=%v", resp)
	}
	if !strings.Contains(err.Error(), "net3-final") {
		t.Errorf("expected last error surfaced; got %v", err)
	}
}

func TestRetry_BodyWithoutGetBodyFailsClearly(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{
			{status: http.StatusServiceUnavailable},
			{status: http.StatusOK, body: "ok"},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}

	// Build a request with a body but no GetBody — violates the contract.
	req, err := http.NewRequest(http.MethodPost, "https://acme.captainbook.io/foo", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.GetBody = nil

	_, err = rt.RoundTrip(req)
	if err == nil || !strings.Contains(err.Error(), "GetBody") {
		t.Errorf("expected clear GetBody error on retry replay; got %v", err)
	}
}

// ----- end-to-end via httptest ------------------------------------------------

func TestNew_EndToEndChainOrder(t *testing.T) {
	// httptest server records request headers and body, returning 503 once
	// then 200. Verifies New() composes the chain correctly: bearer set,
	// idempotency key minted+reused on retry, body replayed.
	var (
		mu      sync.Mutex
		seen    []http.Header
		bodies  [][]byte
		callCnt int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		bodies = append(bodies, body)
		mu.Unlock()
		n := atomic.AddInt32(&callCnt, 1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	chain := New(Config{
		Token:        "endtoendtoken",
		ExpectedHost: srvURL.Host,
		Verbose:      false,
	}, nil)

	body := []byte(`{"thing":"value"}`)
	req := newRequest(t, http.MethodPost, srv.URL+"/foo", body)

	resp, err := chain.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected eventual 200, got %d", resp.StatusCode)
	}
	if len(seen) != 2 {
		t.Fatalf("expected 2 server hits, got %d", len(seen))
	}

	// Bearer set on every attempt.
	for i, h := range seen {
		if got := h.Get("Authorization"); got != "Bearer endtoendtoken" {
			t.Errorf("attempt %d Authorization: got %q", i, got)
		}
	}
	// Same Idempotency-Key on every attempt; valid UUIDv7.
	key1 := seen[0].Get("Idempotency-Key")
	key2 := seen[1].Get("Idempotency-Key")
	if key1 == "" || key1 != key2 {
		t.Errorf("Idempotency-Key must be set and reused on retry: %q vs %q", key1, key2)
	}
	if u, err := uuid.Parse(key1); err != nil || u.Version() != 7 {
		t.Errorf("Idempotency-Key %q is not a valid UUIDv7", key1)
	}
	// Body replayed identically.
	for i, b := range bodies {
		if !bytes.Equal(b, body) {
			t.Errorf("attempt %d body: got %q want %q", i, b, body)
		}
	}
}

func TestNew_RejectsHTTPSchemelessURL(t *testing.T) {
	chain := New(Config{Token: "tok"}, nil)
	req := newRequest(t, http.MethodGet, "//missing-scheme.example/foo", nil)
	_, err := chain.RoundTrip(req)
	if err == nil || !strings.Contains(err.Error(), "scheme") {
		t.Errorf("expected scheme error from chain; got %v", err)
	}
}

func TestNew_NilBaseUsesDefault(t *testing.T) {
	// Just exercise the nil-base branch. Use a stopped server URL so we
	// don't actually hit anything; we expect a transport-level error.
	chain := New(Config{Token: "tok"}, nil)
	req := newRequest(t, http.MethodGet, "https://127.0.0.1:1/never", nil)
	resp, err := chain.RoundTrip(req)
	if err == nil {
		_ = resp.Body.Close()
		// Connection refused is the expected outcome; tolerate weird CI
		// where something happens to listen there.
		t.Logf("unexpected success against 127.0.0.1:1; tolerating")
	}
}

// ----- F5: host validation ---------------------------------------------------

func TestRequestURLValidator_RefusesHostMismatch(t *testing.T) {
	// Token MUST NOT leak to a different host than the configured profile.
	// Construct a chain expecting acme.captainbook.io; send to evil.example.
	rec := &recordingRT{
		scripted: []scriptStep{{status: http.StatusOK, body: "ok"}},
	}
	rt := &requestURLValidatorRT{next: rec, expectedHost: "acme.captainbook.io"}

	req := newRequest(t, http.MethodPost, "https://evil.example/foo", []byte(`{}`))
	_, err := rt.RoundTrip(req)
	if err == nil {
		t.Fatal("expected host-mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "evil.example") || !strings.Contains(err.Error(), "acme.captainbook.io") {
		t.Errorf("error must name both hosts; got %v", err)
	}
	// Critical: the inner round-tripper must NOT have been called.
	if len(rec.requests) != 0 {
		t.Errorf("inner RT was called %d times; must be 0 on host mismatch", len(rec.requests))
	}
}

func TestRequestURLValidator_PassesMatchingHost(t *testing.T) {
	rec := &recordingRT{
		scripted: []scriptStep{{status: http.StatusOK, body: "ok"}},
	}
	rt := &requestURLValidatorRT{next: rec, expectedHost: "acme.captainbook.io"}

	req := newRequest(t, http.MethodPost, "https://ACME.captainbook.io/foo", []byte(`{}`))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("expected pass with case-insensitive host match; got %v", err)
	}
	if resp.StatusCode != 200 {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
}

func TestRequestURLValidator_EmptyExpectedHostSkipsCheck(t *testing.T) {
	// expectedHost == "" preserves backward compat for tests / callers that
	// don't want host enforcement. Production callers should always set it.
	rec := &recordingRT{
		scripted: []scriptStep{{status: http.StatusOK, body: "ok"}},
	}
	rt := &requestURLValidatorRT{next: rec, expectedHost: ""}

	req := newRequest(t, http.MethodPost, "https://anywhere.example/foo", []byte(`{}`))
	if _, err := rt.RoundTrip(req); err != nil {
		t.Errorf("empty expectedHost should skip host check; got %v", err)
	}
}

// ----- F4 / D13: IDEMPOTENCY_IN_PROGRESS auto-retry --------------------------

func TestRetry_IdempotencyInProgress_RetriesOnceAt250ms(t *testing.T) {
	inProgressBody := `{"error":{"code":"IDEMPOTENCY_IN_PROGRESS","message":"still processing"}}`
	successBody := `{"data":{"id":"prod_1"}}`

	rec := &recordingRT{
		scripted: []scriptStep{
			{status: http.StatusConflict, headers: http.Header{"Content-Type": []string{"application/json"}}, body: inProgressBody},
			{status: http.StatusOK, body: successBody},
		},
	}
	var slept []time.Duration
	rt := &retryRT{
		next:  rec,
		sleep: func(d time.Duration) { slept = append(slept, d) },
	}

	req := newRequest(t, http.MethodPost, "https://acme.captainbook.io/products", []byte(`{}`))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("expected 200 after IN_PROGRESS retry, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 2 {
		t.Errorf("expected 2 attempts, got %d", len(rec.requests))
	}
	if len(slept) != 1 || slept[0] != idempotencyInProgressDelay {
		t.Errorf("expected one 250ms sleep, got %v", slept)
	}
}

func TestRetry_IdempotencyInProgress_OnlyOneAutoRetry(t *testing.T) {
	// Per D13: ONE auto-retry. If still in-progress, surface the typed error.
	body := `{"error":{"code":"IDEMPOTENCY_IN_PROGRESS","message":"still processing"}}`
	rec := &recordingRT{
		scripted: []scriptStep{
			{status: http.StatusConflict, body: body},
			{status: http.StatusConflict, body: body},
		},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}

	req := newRequest(t, http.MethodPost, "https://acme.captainbook.io/products", []byte(`{}`))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Errorf("expected 409 surfaced after one retry, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 2 {
		t.Errorf("expected exactly 2 attempts (one retry), got %d", len(rec.requests))
	}
	// Body must be readable (we restored it before surfacing).
	got, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(got), "IDEMPOTENCY_IN_PROGRESS") {
		t.Errorf("body lost or unreadable on surfaced response: %q", string(got))
	}
}

func TestRetry_IdempotencyConflict_NotAutoRetried(t *testing.T) {
	// Plain IDEMPOTENCY_CONFLICT (different request body, same key) must
	// NOT auto-retry — the caller minted the wrong key. Surface immediately.
	body := `{"error":{"code":"IDEMPOTENCY_CONFLICT","message":"key reused with different body"}}`
	rec := &recordingRT{
		scripted: []scriptStep{{status: http.StatusConflict, body: body}},
	}
	rt := &retryRT{next: rec, sleep: func(time.Duration) {}}

	req := newRequest(t, http.MethodPost, "https://acme.captainbook.io/products", []byte(`{}`))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Errorf("expected 409, got %d", resp.StatusCode)
	}
	if len(rec.requests) != 1 {
		t.Errorf("plain IDEMPOTENCY_CONFLICT must not auto-retry; got %d attempts", len(rec.requests))
	}
	got, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(got), "IDEMPOTENCY_CONFLICT") {
		t.Errorf("body must be preserved on surfaced 409: %q", string(got))
	}
}

// TestFlatErrorNormalizerRT covers the transport rewrite that makes a FLAT error
// body readable by the generated client.
//
// Why a transport layer and not just ParseError: oapi-codegen unmarshals a 404
// into gen.NotFound (= ErrorEnvelope, whose `error` is an OBJECT) and the generated
// method returns (nil, err) when that fails. A flat `{"error":"<sentence>"}` fails
// it with "cannot unmarshal string into Go struct field ErrorEnvelope.error", so
// every closure's `if err != nil { return nil, err }` fires BEFORE ParseGenResponse
// runs — and the flat-shape handling added downstream never executes. The user got
// a raw JSON type error instead of the plan-gate explanation.
//
// `GET /workflow-nodes` returns exactly that shape, with 404, for a tenant whose
// plan excludes workflows.
//
// Value: protects=a flat {"error":"text"} refusal is reshaped so generated decoding succeeds and the sentence survives; fails_when=the normalizer is removed from the chain, or starts rewriting 2xx bodies or already-enveloped errors; why_new=ParseError-level tests pass a body directly and cannot see that generated decoding rejects it first; seam=http.RoundTripper
func TestFlatErrorNormalizerRT(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		ctype      string
		body       string
		wantChange bool
		wantSub    string
	}{
		{
			name: "flat 404 is enveloped", status: 404, ctype: "application/json",
			body:       `{"error":"Workflows are not included in your subscription plan."}`,
			wantChange: true,
			wantSub:    `"error":{"message":"Workflows are not included in your subscription plan."}`,
		},
		{
			name: "already enveloped is untouched", status: 404, ctype: "application/json",
			body:       `{"error":{"code":"NOT_FOUND","message":"nope"}}`,
			wantChange: false,
		},
		{
			name: "success body is never touched", status: 200, ctype: "application/json",
			body:       `{"error":"this is data, not an error"}`,
			wantChange: false,
		},
		{
			name: "non-json error is untouched", status: 500, ctype: "text/html",
			body:       `<html>502</html>`,
			wantChange: false,
		},
		{
			name: "null error value is untouched", status: 400, ctype: "application/json",
			body:       `{"error":null}`,
			wantChange: false,
		},
		{
			name: "empty string error is untouched", status: 400, ctype: "application/json",
			body:       `{"error":"   "}`,
			wantChange: false,
		},
		{
			name: "sibling keys survive the rewrite", status: 403, ctype: "application/json",
			body:       `{"error":"denied","meta":{"request_id":"r1"}}`,
			wantChange: true,
			wantSub:    `"request_id":"r1"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := &flatErrorNormalizerRT{next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				h := http.Header{}
				h.Set("Content-Type", tc.ctype)
				return &http.Response{
					StatusCode: tc.status,
					Header:     h,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})}

			req, _ := http.NewRequest(http.MethodGet, "https://example.test/x", nil)
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}

			if !tc.wantChange {
				if string(got) != tc.body {
					t.Errorf("body was rewritten but must be passed through byte-for-byte:\n got %s\nwant %s", got, tc.body)
				}
				return
			}
			if string(got) == tc.body {
				t.Fatalf("body was NOT rewritten: %s", got)
			}
			if !strings.Contains(string(got), tc.wantSub) {
				t.Errorf("rewritten body = %s, want it to contain %s", got, tc.wantSub)
			}
			// The rewritten body must satisfy the shape generated decoding needs:
			// `error` must be an OBJECT.
			var probe struct {
				Error map[string]any `json:"error"`
			}
			if err := json.Unmarshal(got, &probe); err != nil {
				t.Errorf("rewritten body still fails object decoding: %v", err)
			}
		})
	}
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestNew_InstallsFlatErrorNormalizer asserts the production chain actually
// CONTAINS the normalizer.
//
// The end-to-end test in cmd/inventory proves the layer works, but the test
// harness installs its own copy, so deleting the layer from New() left that test
// green — it verified the behaviour without verifying the wiring. Confirmed by
// seeding: removing `rt = &flatErrorNormalizerRT{next: rt}` from New() failed
// nothing. This closes that.
//
// Value: protects=New() installs the flat-error normalizer, so the layer is reachable in production; fails_when=the layer is dropped from the chain while its own unit tests and the cmd-level end-to-end test (which installs its own copy) stay green; why_new=no test asserted chain MEMBERSHIP, only the layer's behaviour; seam=http.RoundTripper
func TestNew_InstallsFlatErrorNormalizer(t *testing.T) {
	const reason = "Workflows are not included in your subscription plan."

	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Content-Type", "application/json")
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     h,
			Body:       io.NopCloser(strings.NewReader(`{"error":"` + reason + `"}`)),
		}, nil
	})

	rt := New(Config{Token: "tok", ExpectedHost: "example.test"}, base)

	req, _ := http.NewRequest(http.MethodGet, "https://example.test/workflow-nodes", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	// `error` must have become an OBJECT, which is what generated decoding needs.
	var probe struct {
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		t.Fatalf("the production chain did not normalize the flat error body (%s): %v", body, err)
	}
	if probe.Error["message"] != reason {
		t.Errorf("error.message = %v, want %q — the normalizer is missing from New()'s chain", probe.Error["message"], reason)
	}
}

// --- emptyObjectNormalizerRT -------------------------------------------------
//
// These cover the rewrite itself. The pairing with the spec lives in
// empty_object_spec_drift_test.go; what is asserted here is behaviour the spec
// cannot describe: that a body needing no rewrite comes back byte-for-byte, and
// that a rewritten one does not quietly mangle the values it carried past.

// TestNormalizeEmptyObjects_RewritesDictionaryFields is the reported bug,
// reduced: a bulk-update dry-run whose preview carried two empty dictionaries.
func TestNormalizeEmptyObjects_RewritesDictionaryFields(t *testing.T) {
	in := []byte(`{"data":{"would_apply":true,"total_matched":31,"skip_reasons":[],"notes":[]},"meta":{"request_id":"r1"}}`)
	out, ok := normalizeEmptyObjects(in)
	if !ok {
		t.Fatal("expected a rewrite")
	}
	var got struct {
		Data struct {
			WouldApply   bool           `json:"would_apply"`
			TotalMatched int            `json:"total_matched"`
			SkipReasons  map[string]int `json:"skip_reasons"`
			Notes        map[string]int `json:"notes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("rewritten body still does not decode: %v\n%s", err, out)
	}
	if !got.Data.WouldApply || got.Data.TotalMatched != 31 {
		t.Errorf("preview lost: %+v", got.Data)
	}
	if got.Data.SkipReasons == nil || len(got.Data.SkipReasons) != 0 {
		t.Errorf("skip_reasons = %v, want an empty map", got.Data.SkipReasons)
	}
	if got.Data.Notes == nil || len(got.Data.Notes) != 0 {
		t.Errorf("notes = %v, want an empty map", got.Data.Notes)
	}
}

// TestNormalizeEmptyObjects_PassesCleanBodiesThroughUntouched pins the
// byte-for-byte contract. `-f json` echoes the server's bytes, so re-marshalling
// a body that needed no fix would reorder every object's keys for nothing — and
// would make this layer visible on the happy path, which is how a response
// adapter earns a reputation it cannot pay off.
func TestNormalizeEmptyObjects_PassesCleanBodiesThroughUntouched(t *testing.T) {
	for _, body := range []string{
		`{"data":{"skip_reasons":{"has_active_bookings":2},"notes":{}},"meta":{"request_id":"r1"}}`,
		`{"data":{"side_effects":[],"guests":[]},"meta":{"request_id":"r1"}}`,
		`{"data":[],"meta":{"request_id":"r1"}}`,
		`not json at all`,
	} {
		if out, ok := normalizeEmptyObjects([]byte(body)); ok {
			t.Errorf("body %q was rewritten to %q; it needed no fix", body, out)
		}
	}
}

// TestNormalizeEmptyObjects_LeavesNonEmptyArraysAlone is the safety property the
// whole name-keyed design rests on: only an EMPTY array is ever touched, so the
// worst a wrong name can do is turn one spelling of "nothing" into another.
func TestNormalizeEmptyObjects_LeavesNonEmptyArraysAlone(t *testing.T) {
	in := []byte(`{"data":{"details":["a","b"],"notes":[]}}`)
	out, ok := normalizeEmptyObjects(in)
	if !ok {
		t.Fatal("expected a rewrite (notes is empty)")
	}
	var got struct {
		Data struct {
			Details []string       `json:"details"`
			Notes   map[string]int `json:"notes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode rewritten body: %v\n%s", err, out)
	}
	if len(got.Data.Details) != 2 {
		t.Errorf("non-empty array under a listed key was altered: %v", got.Data.Details)
	}
}

// TestNormalizeEmptyObjects_PreservesNumbersExactly is why the decoder runs with
// UseNumber. Decoded into interface{} the default way, every number becomes a
// float64, and re-marshalling a 19-digit id emits 1.0000000000000002e+18 — this
// layer would hand back a body that decodes cleanly and names a different row.
func TestNormalizeEmptyObjects_PreservesNumbersExactly(t *testing.T) {
	in := []byte(`{"data":{"availability_id":9007199254740993,"amount":13000.50,"total":1000000,"notes":[]}}`)
	out, ok := normalizeEmptyObjects(in)
	if !ok {
		t.Fatal("expected a rewrite")
	}
	for _, want := range []string{"9007199254740993", "13000.50", "1000000"} {
		if !bytes.Contains(out, []byte(want)) {
			t.Errorf("number %s did not survive the round-trip:\n%s", want, out)
		}
	}
}

// TestNormalizeEmptyObjects_RewritesAtEveryDepth covers the positions that are
// not top-level: a per-row dictionary inside a list, and the diff payload, which
// is the one the renderer reads. An unparsed `diff.before` is worse than the
// reported bug rather than equal to it — tryParseDiffEnvelope returns
// (nil, false) on a decode failure, so the preview renders NOTHING and reports
// no error at all.
func TestNormalizeEmptyObjects_RewritesAtEveryDepth(t *testing.T) {
	in := []byte(`{"data":{"diff":{"before":[],"after":{"capacity":10}},` +
		`"rows":[{"id":"a","custom_attributes":[]},{"id":"b","custom_attributes":{"x":"y"}}]}}`)
	out, ok := normalizeEmptyObjects(in)
	if !ok {
		t.Fatal("expected a rewrite")
	}
	var got struct {
		Data struct {
			Diff DiffPayload `json:"diff"`
			Rows []struct {
				ID               string            `json:"id"`
				CustomAttributes map[string]string `json:"custom_attributes"`
			} `json:"rows"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode rewritten body: %v\n%s", err, out)
	}
	if got.Data.Diff.Before == nil || len(got.Data.Diff.Before) != 0 {
		t.Errorf("diff.before = %v, want an empty map", got.Data.Diff.Before)
	}
	if got.Data.Diff.After["capacity"] == nil {
		t.Errorf("diff.after lost its content: %v", got.Data.Diff.After)
	}
	if len(got.Data.Rows) != 2 || got.Data.Rows[0].CustomAttributes == nil ||
		got.Data.Rows[1].CustomAttributes["x"] != "y" {
		t.Errorf("rows not normalized in place: %+v", got.Data.Rows)
	}
}

// TestEmptyObjectNormalizer_RoundTripRewritesAndFixesContentLength drives the
// round-tripper rather than the helper, because a rewrite that leaves a stale
// Content-Length behind produces a body the next reader truncates.
func TestEmptyObjectNormalizer_RoundTripRewritesAndFixesContentLength(t *testing.T) {
	body := `{"data":{"would_apply":true,"skip_reasons":[]},"meta":{"request_id":"r1"}}`
	rt := NewEmptyObjectNormalizer(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Content-Type", "application/json")
		h.Set("Content-Length", strconv.Itoa(len(body)))
		return &http.Response{
			StatusCode:    200,
			Header:        h,
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
		}, nil
	}))

	resp, err := rt.RoundTrip(httptest.NewRequest("POST", "https://x.test/availabilities/bulk-update", nil))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.ContentLength != int64(len(got)) {
		t.Errorf("ContentLength = %d, body is %d bytes", resp.ContentLength, len(got))
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Errorf("stale Content-Length header survived: %q", resp.Header.Get("Content-Length"))
	}
	var env struct {
		Data struct {
			SkipReasons map[string]int `json:"skip_reasons"`
		} `json:"data"`
	}
	if err := json.Unmarshal(got, &env); err != nil {
		t.Fatalf("rewritten body does not decode: %v\n%s", err, got)
	}
	if env.Data.SkipReasons == nil {
		t.Error("skip_reasons is still not a map")
	}
}

// TestEmptyObjectNormalizer_IgnoresNonJSON keeps the layer off bodies it has no
// business reading.
func TestEmptyObjectNormalizer_IgnoresNonJSON(t *testing.T) {
	const body = "plain text [] body"
	rt := NewEmptyObjectNormalizer(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Content-Type", "text/plain")
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	resp, err := rt.RoundTrip(httptest.NewRequest("GET", "https://x.test/", nil))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	if string(got) != body {
		t.Errorf("non-JSON body altered: %q", got)
	}
}

// --- responseLogRT -----------------------------------------------------------

// TestResponseLog_WritesTheResponseLine is the diagnosis gap from the report:
// `-v` printed the request and then nothing, so a decode failure was
// indistinguishable from the server never answering.
func TestResponseLog_WritesTheResponseLine(t *testing.T) {
	var log bytes.Buffer
	body := strings.Repeat("x", 412)
	rt := &responseLogRT{
		verbose:  true,
		verboseW: &log,
		now:      stepClock(31 * time.Millisecond),
		next: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				Status:     "200 OK",
				StatusCode: 200,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	}

	resp, err := rt.RoundTrip(httptest.NewRequest("POST", "https://x.test/availabilities/bulk-update", nil))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if got := log.String(); got != "← 200 OK (31ms, 412B)\n" {
		t.Errorf("verbose line = %q", got)
	}
	// The body must still be readable by the layer above; buffering it to
	// measure the size and forgetting to put it back would make -v change what
	// the command does, which is worse than printing nothing.
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body after logging: %v", err)
	}
	if string(got) != body {
		t.Errorf("body was consumed by the logger: %d of %d bytes survived", len(got), len(body))
	}
}

// TestResponseLog_SilentAndNonBufferingWhenOff pins the no-flag path. Reading
// and re-wrapping every response body to compute a size nobody asked for would
// make a debugging aid cost something on every call.
func TestResponseLog_SilentAndNonBufferingWhenOff(t *testing.T) {
	var log bytes.Buffer
	original := io.NopCloser(strings.NewReader(`{"data":{}}`))
	rt := &responseLogRT{
		verbose:  false,
		verboseW: &log,
		next: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{Status: "200 OK", StatusCode: 200, Header: http.Header{}, Body: original}, nil
		}),
	}
	resp, err := rt.RoundTrip(httptest.NewRequest("GET", "https://x.test/", nil))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if log.Len() != 0 {
		t.Errorf("wrote %q with verbose off", log.String())
	}
	if resp.Body != original {
		t.Error("body was re-wrapped with verbose off; the pass-through should be untouched")
	}
}

// TestResponseLog_ReportsTransportErrors covers the other half of the
// discrimination: "the server never answered" has to look different from "the
// server answered and the client could not read what it said".
func TestResponseLog_ReportsTransportErrors(t *testing.T) {
	var log bytes.Buffer
	rt := &responseLogRT{
		verbose:  true,
		verboseW: &log,
		now:      stepClock(2 * time.Second),
		next: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp: connection refused")
		}),
	}
	if _, err := rt.RoundTrip(httptest.NewRequest("GET", "https://x.test/", nil)); err == nil {
		t.Fatal("expected the transport error to surface")
	}
	if got := log.String(); !strings.Contains(got, "transport error after 2s") ||
		!strings.Contains(got, "connection refused") {
		t.Errorf("verbose line = %q", got)
	}
}

// TestResponseLog_DoesNotPrintTheBody is a privacy assertion, not a formatting
// one. These bodies carry customer names, emails and confirmation codes, and a
// flag that shows the REQUEST must not start dumping them into terminals and CI
// logs as a side effect.
func TestResponseLog_DoesNotPrintTheBody(t *testing.T) {
	var log bytes.Buffer
	const secret = "ada.lovelace@example.test"
	rt := &responseLogRT{
		verbose:  true,
		verboseW: &log,
		now:      stepClock(time.Millisecond),
		next: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				Status: "200 OK", StatusCode: 200, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(`{"data":{"email":"` + secret + `"}}`)),
			}, nil
		}),
	}
	if _, err := rt.RoundTrip(httptest.NewRequest("GET", "https://x.test/customers/1", nil)); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if strings.Contains(log.String(), secret) {
		t.Errorf("response body leaked into verbose output: %q", log.String())
	}
}

// TestNew_InstallsEmptyObjectNormalizerAndResponseLog guards the wiring rather
// than the layers, for the reason TestNew_InstallsFlatErrorNormalizer records:
// every unit test above drives its layer through its own stub, and all of them
// pass just as happily with New() having installed nothing. For the normalizer
// that mistake puts the reported bug straight back while the whole suite —
// cmd/inventory included, since its harness installs its own copy — stays green.
func TestNew_InstallsEmptyObjectNormalizerAndResponseLog(t *testing.T) {
	var log bytes.Buffer
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Content-Type", "application/json")
		return &http.Response{
			Status: "200 OK", StatusCode: 200, Header: h,
			Body: io.NopCloser(strings.NewReader(`{"data":{"skip_reasons":[],"notes":[]}}`)),
		}, nil
	})
	rt := New(Config{Token: "tok", ExpectedHost: "x.test", Verbose: true, VerboseW: &log}, base)

	req := httptest.NewRequest("POST", "https://x.test/availabilities/bulk-update", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	var env struct {
		Data struct {
			SkipReasons map[string]int `json:"skip_reasons"`
			Notes       map[string]int `json:"notes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(got, &env); err != nil {
		t.Fatalf("New() did not install the empty-dictionary normalizer: %v\n%s", err, got)
	}
	if env.Data.SkipReasons == nil || env.Data.Notes == nil {
		t.Errorf("dictionaries not normalized: %s", got)
	}
	if !strings.Contains(log.String(), "← 200 OK") {
		t.Errorf("New() did not install the response logger; verbose output was %q", log.String())
	}
}

// stepClock returns a now() that advances by step on each call, so an elapsed
// duration is exact instead of flaky.
func stepClock(step time.Duration) func() time.Time {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var n int64
	return func() time.Time {
		t := base.Add(time.Duration(n) * step)
		n++
		return t
	}
}

// --- response-body buffering -------------------------------------------------
//
// Both adapters hold a body in memory to inspect it, and both must hand the
// caller back exactly what the server sent. These cover the two ways
// `io.ReadAll(io.LimitReader(...))` quietly fails to do that.

// errAfterBytes yields data and then a terminal error, standing in for a
// transfer that drops mid-body.
type errAfterBytes struct {
	data   []byte
	i      int
	err    error
	closed bool
}

func (r *errAfterBytes) Read(p []byte) (int, error) {
	if r.i >= len(r.data) {
		return 0, r.err
	}
	n := copy(p, r.data[r.i:])
	r.i += n
	return n, nil
}

func (r *errAfterBytes) Close() error { r.closed = true; return nil }

// jsonResponder answers with one body under a JSON content type.
func jsonResponder(body io.ReadCloser) roundTripFunc {
	return func(*http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Content-Type", "application/json")
		return &http.Response{Status: "200 OK", StatusCode: 200, Header: h, Body: body}, nil
	}
}

// TestBufferBody_ReportsOverflowRatherThanTruncating pins the distinction the
// obvious spelling cannot make: io.ReadAll over a LimitReader returns a short
// read and a NIL error, so a body past the limit looks like a complete one.
func TestBufferBody_ReportsOverflowRatherThanTruncating(t *testing.T) {
	for _, tc := range []struct {
		name         string
		size         int
		wantComplete bool
	}{
		{"under the limit", 7, true},
		{"exactly the limit", 64, true},
		{"one byte over", 65, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := bytes.Repeat([]byte("x"), tc.size)
			buf, complete, err := bufferBody(bytes.NewReader(src), 64)
			if err != nil {
				t.Fatalf("bufferBody: %v", err)
			}
			if complete != tc.wantComplete {
				t.Errorf("complete = %v, want %v (read %d of %d)", complete, tc.wantComplete, len(buf), tc.size)
			}
			if tc.wantComplete && !bytes.Equal(buf, src) {
				t.Errorf("buffered %d bytes of %d", len(buf), tc.size)
			}
		})
	}
}

// TestEmptyObjectNormalizer_PassesOversizedBodiesThroughWhole is the regression
// that matters most here, because it is one this fix could have INTRODUCED.
// Before these adapters existed the generated client read a 2xx body with no
// limit, so a 10 MB list page decoded fine. Cutting it at the buffer limit would
// hand the caller a prefix with no error — `unexpected end of JSON input` on a
// response the server delivered in full.
func TestEmptyObjectNormalizer_PassesOversizedBodiesThroughWhole(t *testing.T) {
	// Valid JSON comfortably past bodyBufferLimit, with the tail — the part a
	// truncating read drops — carrying the field the assertion reads.
	body := `{"data":{"pad":"` + strings.Repeat("x", bodyBufferLimit) + `"},"meta":{"request_id":"r1"}}`
	if len(body) <= bodyBufferLimit {
		t.Fatalf("fixture is only %d bytes; it must exceed the %d-byte limit", len(body), bodyBufferLimit)
	}

	src := &errAfterBytes{data: []byte(body), err: io.EOF}
	rt := NewEmptyObjectNormalizer(jsonResponder(src))
	resp, err := rt.RoundTrip(httptest.NewRequest("GET", "https://x.test/bookings", nil))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	got, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("read body: %v", readErr)
	}
	if len(got) != len(body) {
		t.Fatalf("caller got %d bytes of %d; %d were dropped", len(got), len(body), len(body)-len(got))
	}
	var env struct {
		Meta struct {
			RequestID string `json:"request_id"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(got, &env); err != nil {
		t.Fatalf("oversized body no longer decodes: %v", err)
	}
	if env.Meta.RequestID != "r1" {
		t.Errorf("the tail of the body was lost: request_id = %q", env.Meta.RequestID)
	}
	// Closing the handed-back body must close the original, or the connection
	// leaks on exactly the largest responses.
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !src.closed {
		t.Error("closing the replacement body did not close the underlying one")
	}
}

// TestEmptyObjectNormalizer_PreservesTerminalReadErrors covers the subtler half:
// bytes that form a COMPLETE document followed by a failed transfer. Replacing
// the body with a plain reader turns that into a clean EOF, so the body parses
// and the caller acts on a response the server never finished sending.
func TestEmptyObjectNormalizer_PreservesTerminalReadErrors(t *testing.T) {
	const partial = `{"data":{"total_matched":31,"notes":[]},"meta":{"request_id":"r1"}}`
	rt := NewEmptyObjectNormalizer(jsonResponder(
		&errAfterBytes{data: []byte(partial), err: io.ErrUnexpectedEOF}))

	resp, err := rt.RoundTrip(httptest.NewRequest("GET", "https://x.test/bookings", nil))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	got, readErr := io.ReadAll(resp.Body)
	if !errors.Is(readErr, io.ErrUnexpectedEOF) {
		t.Errorf("read error = %v, want io.ErrUnexpectedEOF; the failed transfer is invisible", readErr)
	}
	// The bytes that DID arrive still reach the caller — the error is additional
	// information, not a reason to throw the partial response away.
	if !bytes.Contains(got, []byte("total_matched")) {
		t.Errorf("buffered bytes were lost alongside the error: %q", got)
	}
	// And nothing was rewritten: normalizing a partial body would be the layer
	// asserting a shape for a document that never finished.
	if bytes.Contains(got, []byte(`"notes":{}`)) {
		t.Error("a body whose transfer failed was rewritten anyway")
	}
}

// TestResponseLog_OversizedAndFailedBodiesStayIntact is the same pair for the
// verbose layer. A flag that shows the request must not change what the command
// receives.
func TestResponseLog_OversizedAndFailedBodiesStayIntact(t *testing.T) {
	t.Run("oversized streams through and reports a floor", func(t *testing.T) {
		body := strings.Repeat("y", bodyBufferLimit+500)
		var log bytes.Buffer
		rt := &responseLogRT{
			verbose: true, verboseW: &log, now: stepClock(5 * time.Millisecond),
			next: jsonResponder(&errAfterBytes{data: []byte(body), err: io.EOF}),
		}
		resp, err := rt.RoundTrip(httptest.NewRequest("GET", "https://x.test/", nil))
		if err != nil {
			t.Fatalf("RoundTrip: %v", err)
		}
		got, _ := io.ReadAll(resp.Body)
		if len(got) != len(body) {
			t.Errorf("logger truncated the body: %d of %d bytes survived", len(got), len(body))
		}
		// A floor, not a guess: the layer cannot know the full size without
		// buffering a body it has just decided not to buffer.
		want := "← 200 OK (5ms, >" + formatBytes(bodyBufferLimit) + ")\n"
		if log.String() != want {
			t.Errorf("verbose line = %q, want %q", log.String(), want)
		}
	})

	t.Run("read error survives", func(t *testing.T) {
		var log bytes.Buffer
		rt := &responseLogRT{
			verbose: true, verboseW: &log, now: stepClock(5 * time.Millisecond),
			next: jsonResponder(&errAfterBytes{data: []byte(`{"data":{}}`), err: io.ErrUnexpectedEOF}),
		}
		resp, err := rt.RoundTrip(httptest.NewRequest("GET", "https://x.test/", nil))
		if err != nil {
			t.Fatalf("RoundTrip: %v", err)
		}
		if _, readErr := io.ReadAll(resp.Body); !errors.Is(readErr, io.ErrUnexpectedEOF) {
			t.Errorf("read error = %v, want io.ErrUnexpectedEOF", readErr)
		}
		if !strings.Contains(log.String(), "read before error") {
			t.Errorf("the failed transfer was not reported: %q", log.String())
		}
	})
}

// TestNormalizeEmptyObjects_RejectsTrailingContent pins end-of-input.
//
// dec.More() does not test for it: it reports whether another element follows
// inside the container being parsed, so it answers false when the next byte is
// `]` or `}`. `{"data":{"notes":[]}}]` passed that check and this function
// re-emitted the valid prefix — malformed JSON the server sent, silently
// repaired into a different document.
func TestNormalizeEmptyObjects_RejectsTrailingContent(t *testing.T) {
	for _, body := range []string{
		`{"data":{"notes":[]}}]`,
		`{"data":{"notes":[]}}}`,
		`{"data":{"notes":[]}} garbage`,
		`{"data":{"notes":[]}}{"data":{}}`,
	} {
		if out, ok := normalizeEmptyObjects([]byte(body)); ok {
			t.Errorf("malformed body %q was repaired into %q", body, out)
		}
	}

	// Trailing whitespace is not trailing content; a server that pretty-prints
	// must still get the fix.
	if _, ok := normalizeEmptyObjects([]byte("{\"data\":{\"notes\":[]}}\n\n  ")); !ok {
		t.Error("a valid document with trailing whitespace was not normalized")
	}
}

// TestNormalizeEmptyObjects_StopsAtFreeFormDictionaries is the over-reach fix.
//
// The listed names are the free-form dictionaries themselves, so each one is
// both a position to fix and a boundary to stop at. `error.details` is
// `field -> [messages]`: descending into it rewrote a validation entry for a
// field named `notes` into `{}` — a type change in a position the SERVER
// defines, on a key that is a dictionary somewhere else entirely.
func TestNormalizeEmptyObjects_StopsAtFreeFormDictionaries(t *testing.T) {
	in := []byte(`{"error":{"message":"bad","details":{"capacity":["too low"],"notes":[],"before":[]}}}`)
	out, ok := normalizeEmptyObjects(in)
	if ok {
		t.Fatalf("entries inside a free-form dictionary were rewritten: %s", out)
	}

	// The dictionary ITSELF is still fixed when the server spells it `[]` —
	// that is the refusal whose sentence was being replaced by a type error.
	fixed, ok := normalizeEmptyObjects([]byte(`{"error":{"message":"bad","details":[]}}`))
	if !ok {
		t.Fatal("an empty error.details was not normalized")
	}
	var env struct {
		Error struct {
			Message string                 `json:"message"`
			Details map[string]interface{} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(fixed, &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Error.Details == nil || env.Error.Message != "bad" {
		t.Errorf("error envelope not usable after the rewrite: %+v", env.Error)
	}
}
