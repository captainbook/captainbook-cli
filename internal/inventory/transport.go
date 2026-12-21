// Package inventory wires the generated CLI v1 client (internal/inventory/gen)
// to the ceebee runtime: a chain of http.RoundTrippers handles tenant URL
// validation, bearer auth, idempotency-key minting, and retry with body
// replay.
//
// Audit logging does NOT live in this chain — D37's forensic_summary needs
// per-command context (the typed request body, the resolved ability, the
// command name) that the transport layer has no access to. Audit happens at
// the runMutation layer (Lane H), which has all of that context plus the
// timing data.
//
// Round-tripper chain (outermost to innermost):
//
//	+----------------------+
//	| emptyObjectNormalizer|  rewrite PHP's `[]` into `{}` at dictionary fields
//	+----------+-----------+
//	           v
//	+----------+-----------+
//	| flatErrorNormalizer  |  reshape a flat `{"error":"text"}` refusal
//	+----------+-----------+
//	           v
//	+----------+-----------+
//	| requestURLValidator  |  reject missing scheme; enforce host == profile
//	+----------+-----------+
//	           v
//	+----------+-----------+
//	|     bearerAuth       |  set Authorization: Bearer <token>; redact in verbose
//	+----------+-----------+
//	           v
//	+----------+-----------+
//	|   idempotencyKey     |  mint UUIDv7 once per *http.Request for POST/PATCH/DELETE
//	+----------+-----------+
//	           v
//	+----------+-----------+
//	|    responseLog       |  verbose only: `← 200 OK (31ms, 412B)`
//	+----------+-----------+
//	           v
//	+----------+-----------+
//	|        retry         |  GetBody-driven body replay; max 2 retries; key reused
//	+----------+-----------+
//	           v
//	+----------+-----------+
//	|         base         |  http.DefaultTransport unless overridden
//	+----------------------+
//
// Critical invariants (see plan D13, D24, D25, D27, D32, D34, D36 +
// Critical Rules):
//   - The same Idempotency-Key MUST be reused across every retry attempt of a
//     given mutation. Since the key is set on the *http.Request before retry
//     wraps the call, replays of the same request naturally preserve the key.
//   - The retry layer MUST replay request bodies via req.GetBody (D25). The
//     CLI layer is responsible for setting GetBody when it sends a mutation.
//   - Bearer tokens MUST never appear in verbose output (Critical Rule 3).
//   - 409 IDEMPOTENCY_IN_PROGRESS gets exactly one auto-retry at 250ms (D13);
//     after that the typed error surfaces.
package inventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Config configures the round-tripper chain produced by New.
type Config struct {
	// Token is the Sanctum bearer token for the active profile.
	Token string

	// ExpectedHost is the resolved profile host (e.g. "acme.captainbook.io").
	// Required: every outgoing request URL is asserted to match this host
	// case-insensitively. A mismatch is a hard error so a misconstructed
	// generated client cannot leak the bearer to a different host.
	ExpectedHost string

	// Verbose enables stderr request/response logging. Bearer is redacted.
	Verbose bool

	// VerboseW receives verbose log lines. Defaults to os.Stderr when nil
	// and Verbose is true.
	VerboseW io.Writer
}

// idempotencyInProgressDelay is the single auto-retry delay for D13.
const idempotencyInProgressDelay = 250 * time.Millisecond

// retry tuning. Plan: max 2 retries, exponential 250ms then 500ms cap.
const (
	maxRetries        = 2
	initialBackoff    = 250 * time.Millisecond
	maxBackoff        = 500 * time.Millisecond
	maxRetryAfterSecs = 30
)

// New returns the round-tripper chain wrapping base. If base is nil,
// http.DefaultTransport is used. The chain order, outermost first, is:
//
//	requestURLValidator → bearerAuth → idempotencyKey → retry → base
func New(cfg Config, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	verboseW := cfg.VerboseW
	if cfg.Verbose && verboseW == nil {
		verboseW = os.Stderr
	}

	var rt http.RoundTripper = base
	rt = &retryRT{next: rt, verbose: cfg.Verbose, verboseW: verboseW, sleep: time.Sleep}
	rt = &responseLogRT{next: rt, verbose: cfg.Verbose, verboseW: verboseW}
	rt = &idempotencyKeyRT{next: rt, mint: mintUUIDv7}
	rt = &bearerAuthRT{next: rt, token: cfg.Token, verbose: cfg.Verbose, verboseW: verboseW}
	rt = &requestURLValidatorRT{next: rt, expectedHost: cfg.ExpectedHost}
	rt = &flatErrorNormalizerRT{next: rt}
	// Outermost, so the dictionary rewrite reads the body the flat-error layer
	// has already reshaped rather than racing it.
	rt = &emptyObjectNormalizerRT{next: rt}
	return rt
}

// flatErrorNormalizerRT rewrites a FLAT error body into the enveloped shape the
// generated client expects, for error statuses only.
//
// The spec declares every refusal as `{"error": {code, message, ...}}`, but some
// admission gates answer with `{"error": "<sentence>"}` — the plan gate on
// `GET /workflow-nodes` returns exactly that, with 404, for a tenant whose plan
// excludes workflows.
//
// Handling it in ParseError alone was not enough, and the reason is worth stating:
// oapi-codegen unmarshals a 404 into `gen.NotFound` (= ErrorEnvelope) and the
// generated method returns `(nil, err)` when that fails. The flat body fails it
// with `cannot unmarshal string into Go struct field ErrorEnvelope.error of type
// gen.Error`, so every closure's `if err != nil { return nil, err }` fires BEFORE
// ParseGenResponse is reached and the flat-shape handling downstream never runs.
// The user saw a raw JSON type error instead of "Workflows are not included in
// your subscription plan."
//
// Normalizing here fixes it for every operation at once, and costs nothing on the
// happy path: 2xx bodies are passed through untouched without being read.
type flatErrorNormalizerRT struct {
	next http.RoundTripper
}

// NewFlatErrorNormalizer wraps base with the flat-error rewrite ALONE.
//
// Exported for the test harness, which deliberately builds its gen client without
// the rest of the chain (the host allow-list rejects httptest's loopback
// addresses). This layer has nothing to do with hosts, auth or retries — it only
// reshapes an error body — so installing it on its own keeps the tests faithful
// for response handling without re-introducing the reason the chain was skipped.
func NewFlatErrorNormalizer(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &flatErrorNormalizerRT{next: base}
}

func (r *flatErrorNormalizerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.next.RoundTrip(req)
	if err != nil || resp == nil || resp.StatusCode < 400 {
		return resp, err
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "json") {
		return resp, nil
	}

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	resp.Body.Close()
	if readErr != nil {
		// Hand back what the body said it was; the caller's own error handling
		// reports the read failure.
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, nil
	}

	if rewritten, ok := normalizeFlatError(body); ok {
		body = rewritten
		resp.Header.Del("Content-Length")
		resp.ContentLength = int64(len(body))
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// normalizeFlatError turns `{"error":"text"}` into `{"error":{"message":"text"}}`,
// preserving every other top-level key. Reports false when the body is not that
// shape, in which case it must be passed through byte-for-byte.
func normalizeFlatError(body []byte) ([]byte, bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return nil, false
	}
	raw, ok := top["error"]
	if !ok {
		return nil, false
	}
	var flat string
	if json.Unmarshal(raw, &flat) != nil {
		// Already an object (or something else) — leave it alone.
		return nil, false
	}
	if strings.TrimSpace(flat) == "" {
		return nil, false
	}
	wrapped, err := json.Marshal(map[string]string{"message": flat})
	if err != nil {
		return nil, false
	}
	top["error"] = wrapped
	out, err := json.Marshal(top)
	if err != nil {
		return nil, false
	}
	return out, true
}

// bodyBufferLimit bounds what the two response adapters hold in memory. It is
// NOT a cap on the response: a body past it is streamed through untouched
// rather than truncated. See bufferBody.
const bodyBufferLimit = 10 << 20

// bufferBody reads a response body into memory so an adapter can inspect it,
// and reports whether what it got is the WHOLE body.
//
// `complete` is false when the body is longer than limit. That distinction is
// the entire point of this helper. `io.ReadAll(io.LimitReader(body, limit))`
// returns a short read and a nil error, so the obvious spelling silently drops
// everything past the limit and hands the caller a prefix that looks like a
// successful read — and before these adapters existed the generated client read
// 2xx bodies with no limit at all, so a 10 MB `GET /bookings` page decoded fine.
// Capping it here would have been a regression introduced by a bug fix.
//
// The original body is NOT closed. The caller decides: restoreBuffered when the
// bytes are all there, or streamRest to hand back the prefix followed by the
// unread remainder.
func bufferBody(body io.Reader, limit int) (buf []byte, complete bool, readErr error) {
	// limit+1 is how the overflow is detected at all: reading exactly limit
	// bytes is indistinguishable from a body that is exactly that long.
	buf, readErr = io.ReadAll(io.LimitReader(body, int64(limit)+1))
	return buf, len(buf) <= limit, readErr
}

// restoreBuffered hands back bytes already read, preserving a terminal read
// error so a failed transfer stays visible.
//
// Without the error the caller sees a clean EOF on a body whose transfer
// failed, and when the bytes that did arrive happen to form complete JSON — a
// truncated list page often does — decoding SUCCEEDS on a partial response. The
// caller then acts on a page that is missing rows and has nothing to tell it so.
//
// No retry is attempted here: these bodies answer mutations the server may
// already have applied.
func restoreBuffered(buf []byte, readErr error) io.ReadCloser {
	if readErr == nil {
		return io.NopCloser(bytes.NewReader(buf))
	}
	return io.NopCloser(io.MultiReader(bytes.NewReader(buf), errReader{err: readErr}))
}

// streamRest hands back the buffered prefix followed by whatever is still on the
// wire, so a body too large to inspect passes through byte-for-byte instead of
// being cut at the buffer limit. Closing it closes the original.
func streamRest(buf []byte, rest io.ReadCloser) io.ReadCloser {
	return &joinedBody{
		Reader: io.MultiReader(bytes.NewReader(buf), rest),
		closer: rest,
	}
}

// errReader yields a fixed error and no bytes, so MultiReader can replay a
// terminal read failure after the bytes that preceded it.
type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// joinedBody is a Reader with someone else's Closer.
type joinedBody struct {
	io.Reader
	closer io.Closer
}

func (b *joinedBody) Close() error { return b.closer.Close() }

// emptyObjectKeys are the response fields the spec declares as a DICTIONARY —
// `type: object` with `additionalProperties`, or with no `properties` at all —
// which is the shape PHP's `json_encode` renders as `[]` rather than `{}` when
// the underlying associative array is empty.
//
// Every name here decodes into a Go map (or, for `skip_reasons` on the
// create-rule endpoint, a struct), and `[]` fails that unmarshal outright. The
// list is response-side ONLY, which is what makes a name-keyed rewrite safe:
// `guests` and `answers` are dictionaries on StoreBookingRequest but ARRAYS on
// `Booking`, and rewriting a legitimate empty array into `{}` would trade this
// bug for its mirror image. Pinned in both directions by
// TestSpecDrift_SpecDictionariesAreNormalized and
// TestSpecDrift_NormalizedKeysAreSpecDictionaries.
//
// `details` is here for the error envelope, not a 2xx body, and it is the worst
// instance of the class: a 422 carrying `"details": []` failed
// `gen.ErrorEnvelope` and the caller saw `json: cannot unmarshal array into Go
// struct field Error.error.details` INSTEAD of "The capacity must be at least
// 0." — the same substitution of a type error for the server's sentence that
// flatErrorNormalizerRT exists to prevent.
var emptyObjectKeys = map[string]bool{
	"after":                 true, // data.diff.after
	"before":                true, // data.diff.before
	"config":                true, // workflow trigger / step config
	"custom_attributes":     true, // guests, customers
	"details":               true, // error.details
	"extra_attributes":      true, // customers, segment members
	"first_touch":           true, // booking attribution
	"input_data":            true, // workflow execution logs
	"last_touch":            true, // booking attribution
	"notes":                 true, // bulk-update / products bookable previews
	"output_data":           true, // workflow execution logs
	"skip_reasons":          true, // bulk-update preview
	"trigger_data":          true, // workflow executions
	"unavailable_resources": true, // resource calendar
}

// emptyObjectNormalizerRT rewrites `[]` into `{}` at the response positions the
// spec declares as a dictionary, for every JSON response body.
//
// PHP has one type for both, so an empty associative array serialises as `[]`.
// The spec declares those fields `type: object`, oapi-codegen types them
// `map[string]…`, and `[]` fails that unmarshal — at which point the generated
// `Parse…Response` returns `(nil, err)` and the ENTIRE response is discarded,
// body included. `availabilities bulk-update … --dry-run` returned 200 with
// `total_matched` and `would_apply` and the caller saw only
//
//	json: cannot unmarshal array into Go struct field .data.skip_reasons of type map[string]int
//
// so there was no way to preview a bulk change at all. The commit path was
// unaffected (the 202 schema declares neither `skip_reasons` nor `notes`),
// which is why the broken half was the SAFE half — the preview you run before
// approving the write.
//
// This sits beside flatErrorNormalizerRT and for the identical reason, stated
// in its comment: the failure is inside generated decoding, upstream of every
// closure's `if err != nil`, so no amount of handling in this package's error
// path can reach it. Fixing it here fixes it for every operation at once.
//
// Two properties keep the rewrite conservative:
//
//   - Only EMPTY arrays are rewritten. A non-empty array is never touched, so
//     the worst case for a key that is a dictionary in one place and something
//     else in another is an empty list becoming an empty map — two spellings of
//     "nothing" — rather than a dropped element.
//   - A body needing no rewrite is passed through BYTE-FOR-BYTE. `-f json`
//     echoes the server's bytes, and re-marshalling would reorder every object's
//     keys on the happy path for no reason.
//
// Numbers survive the round-trip because the decoder runs with UseNumber: left
// as float64, a 19-digit booking id re-marshals as 1.0000000000000002e+18.
type emptyObjectNormalizerRT struct {
	next http.RoundTripper
}

// NewEmptyObjectNormalizer wraps base with the empty-dictionary rewrite ALONE.
//
// Exported for the same reason NewFlatErrorNormalizer is: the test harness
// builds its gen client without the rest of the chain, and a response-shape
// adapter left out of that harness makes the tests structurally unable to see
// the class of bug it exists to absorb.
func NewEmptyObjectNormalizer(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &emptyObjectNormalizerRT{next: base}
}

func (r *emptyObjectNormalizerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.next.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "json") {
		return resp, nil
	}

	body, complete, readErr := bufferBody(resp.Body, bodyBufferLimit)
	if !complete {
		// Past the buffer limit, so there is no whole document to rewrite. Hand
		// back everything — the prefix already read plus the rest of the stream
		// — rather than the prefix alone. A body this size has no empty
		// dictionary problem worth cutting a response in half for.
		resp.Body = streamRest(body, resp.Body)
		return resp, nil
	}
	resp.Body.Close()
	if readErr != nil {
		// The transfer failed. Rewriting a partial body would hide that behind
		// JSON that may well parse.
		resp.Body = restoreBuffered(body, readErr)
		return resp, nil
	}

	if rewritten, ok := normalizeEmptyObjects(body); ok {
		body = rewritten
		resp.Header.Del("Content-Length")
		resp.ContentLength = int64(len(body))
	}
	resp.Body = restoreBuffered(body, nil)
	return resp, nil
}

// normalizeEmptyObjects rewrites `[]` to `{}` under every emptyObjectKeys name,
// at any depth. Reports false when nothing changed, in which case the body must
// be passed through unmodified.
func normalizeEmptyObjects(body []byte) ([]byte, bool) {
	// Fast path: no empty array anywhere, nothing this layer can do. PHP's
	// json_encode emits an empty array as exactly `[]`, with or without
	// PRETTY_PRINT, so this does not miss the case it was written for — and a
	// body that somehow spells it `[ ]` is left to decode exactly as it does
	// today rather than being silently mishandled.
	if !bytes.Contains(body, []byte("[]")) {
		return nil, false
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	// Without this a 19-digit id decodes to float64 and re-marshals in
	// exponent form, which would corrupt every id in a rewritten body.
	dec.UseNumber()
	var doc any
	if dec.Decode(&doc) != nil {
		return nil, false
	}
	// Require end of input. dec.More() is NOT that test — it reports whether
	// another element follows inside the container being parsed, so it answers
	// false for the next byte being `]` or `}`. A body spelled
	// `{"data":{"notes":[]}}]` therefore passed it, and this function re-emitted
	// the valid prefix: malformed JSON the server sent, silently repaired into a
	// different document the caller then trusted. A second Decode returns io.EOF
	// for trailing whitespace and an error for anything else.
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, false
	}

	fixed, changed := rewriteEmptyObjects(doc)
	if !changed {
		return nil, false
	}
	out, err := json.Marshal(fixed)
	if err != nil {
		return nil, false
	}
	return out, true
}

// rewriteEmptyObjects walks a decoded document, replacing an EMPTY array held
// by an emptyObjectKeys name with an empty object. Reports whether anything
// changed so the caller can pass an untouched body through verbatim.
func rewriteEmptyObjects(v any) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		changed := false
		for k, child := range x {
			if emptyObjectKeys[k] {
				// A listed key IS a free-form dictionary, so this is both the
				// position to fix and the boundary to stop at. Normalize the
				// value when the server spelled the empty dictionary `[]`, then
				// do NOT descend: everything inside is server-defined data at
				// positions no schema declares, and the containers that hold it
				// are `map[string]interface{}` — they accept any JSON value, so
				// there is nothing in there this layer could be fixing.
				//
				// Descending was over-reach with a concrete cost. `error.details`
				// is `field -> [messages]`, so a refusal carrying
				// `{"capacity":["too low"],"notes":[]}` had `notes` rewritten to
				// `{}`: a type change in a position the SERVER defines, on a key
				// that is a dictionary somewhere else entirely.
				if arr, ok := child.([]any); ok && len(arr) == 0 {
					x[k] = map[string]any{}
					changed = true
				}
				continue
			}
			if fixed, c := rewriteEmptyObjects(child); c {
				x[k] = fixed
				changed = true
			}
		}
		return x, changed
	case []any:
		changed := false
		for i, child := range x {
			if fixed, c := rewriteEmptyObjects(child); c {
				x[i] = fixed
				changed = true
			}
		}
		return x, changed
	default:
		return v, false
	}
}

// requestURLValidatorRT rejects requests whose URL is malformed and enforces
// that req.URL.Host matches the configured profile host. A mismatch is a hard
// error: a misconstructed generated client (or a malicious caller) MUST NOT
// be able to send the bearer to a different tenant or domain.
type requestURLValidatorRT struct {
	next         http.RoundTripper
	expectedHost string
}

func (r *requestURLValidatorRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, fmt.Errorf("inventory transport: request URL is nil")
	}
	if req.URL.Scheme == "" {
		return nil, fmt.Errorf("inventory transport: request URL %q has no scheme; profile must include https://", req.URL.String())
	}
	if req.URL.Host == "" {
		return nil, fmt.Errorf("inventory transport: request URL %q has no host", req.URL.String())
	}
	if r.expectedHost != "" && !strings.EqualFold(req.URL.Host, r.expectedHost) {
		return nil, fmt.Errorf(
			"inventory transport: refusing to send to %q; profile host is %q (token would leak to a different host)",
			req.URL.Host, r.expectedHost,
		)
	}
	return r.next.RoundTrip(req)
}

// bearerAuthRT injects Authorization: Bearer <token>. In verbose mode the
// token is redacted to first-3-chars + "***" before being written to
// verboseW (Critical Rule 3).
type bearerAuthRT struct {
	next     http.RoundTripper
	token    string
	verbose  bool
	verboseW io.Writer
}

func (r *bearerAuthRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	if r.verbose && r.verboseW != nil {
		fmt.Fprintf(r.verboseW, "→ %s %s\n", req.Method, req.URL.String())
		fmt.Fprintf(r.verboseW, "→ Authorization: Bearer %s\n", redactToken(r.token))
	}
	return r.next.RoundTrip(req)
}

// idempotencyKeyRT mints a UUIDv7 Idempotency-Key for mutating methods
// (POST/PATCH/DELETE) IF NOT already set on the request. Pre-set values
// (from --idempotency-key) are preserved verbatim. Since this layer wraps
// the retry layer from the outside, the key is minted exactly once per
// *http.Request and reused on every retry — this is what makes retrying
// mutations safe (server dedupes by key).
type idempotencyKeyRT struct {
	next http.RoundTripper
	mint func() (string, error)
}

func (r *idempotencyKeyRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if isMutating(req.Method) && req.Header.Get("Idempotency-Key") == "" {
		key, err := r.mint()
		if err != nil {
			return nil, fmt.Errorf("inventory transport: minting Idempotency-Key: %w", err)
		}
		req.Header.Set("Idempotency-Key", key)
	}
	return r.next.RoundTrip(req)
}

func isMutating(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func mintUUIDv7() (string, error) {
	u, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// responseLogRT writes the RESPONSE line to verbose output: status, elapsed and
// body size, in the format internal/api/client.go already uses for the
// statistics lane (`← 200 OK (31ms, 412B)`).
//
// Until this existed `-v` on the inventory lane printed the request line and the
// redacted bearer and then nothing at all, so the two questions a failing
// command raises first — did the server answer, and with what status — were both
// unanswerable. That is how `json: cannot unmarshal array into Go struct field
// .data.skip_reasons of type map[string]int` read as a transport fault: the
// server had in fact answered 200 with a complete preview, and the only visible
// evidence said otherwise. The statistics lane has logged this line since it
// shipped; the inventory lane was the inconsistent one.
//
// It sits INSIDE the two response normalizers and OUTSIDE retry, so the status
// and size are the ones the server actually sent rather than a rewritten body's,
// and exactly one line is written per command however many attempts it took.
// Retries announce themselves separately from retryRT.
//
// What it deliberately does NOT print is the body. Response bodies on this API
// carry customer names, emails and confirmation codes, and a flag whose purpose
// is to show the request has no business dumping those to a terminal (or a CI
// log) as a side effect. Size plus status is what distinguishes "the server
// refused", "the server answered with nothing" and "the server answered and the
// client could not read it", which is the discrimination the flag was missing.
type responseLogRT struct {
	next     http.RoundTripper
	verbose  bool
	verboseW io.Writer
	now      func() time.Time // injectable for tests
}

func (r *responseLogRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if !r.verbose || r.verboseW == nil {
		// Zero cost when the flag is off: the body is neither read nor buffered.
		return r.next.RoundTrip(req)
	}
	now := r.now
	if now == nil {
		now = time.Now
	}

	start := now()
	resp, err := r.next.RoundTrip(req)
	elapsed := now().Sub(start)

	if err != nil {
		fmt.Fprintf(r.verboseW, "← transport error after %s: %v\n", elapsed.Round(time.Millisecond), err)
		return resp, err
	}
	if resp == nil {
		return resp, err
	}

	// Buffer so the size is the real one. A Content-Length header is absent on
	// every chunked response, and reporting "unknown" for the bodies most worth
	// measuring would leave the gap this layer exists to close.
	//
	// A debugging aid must not change what the command receives, which rules out
	// the two shapes io.ReadAll invites: truncating a body past the buffer limit,
	// and swallowing a terminal read error. Over the limit the size is reported
	// as a floor and the remainder is streamed through.
	size := "0B"
	if resp.Body != nil {
		body, complete, readErr := bufferBody(resp.Body, bodyBufferLimit)
		if !complete {
			resp.Body = streamRest(body, resp.Body)
			fmt.Fprintf(r.verboseW, "← %s (%s, >%s)\n",
				resp.Status, elapsed.Round(time.Millisecond), formatBytes(bodyBufferLimit))
			return resp, nil
		}
		resp.Body.Close()
		resp.Body = restoreBuffered(body, readErr)
		size = formatBytes(len(body))
		if readErr != nil {
			fmt.Fprintf(r.verboseW, "← %s (%s, %s read before error: %v)\n",
				resp.Status, elapsed.Round(time.Millisecond), size, readErr)
			return resp, nil
		}
	}
	fmt.Fprintf(r.verboseW, "← %s (%s, %s)\n",
		resp.Status, elapsed.Round(time.Millisecond), size)
	return resp, nil
}

// formatBytes renders a body size for verbose output. Mirrors
// internal/api/client.go so the two lanes read identically under -v.
func formatBytes(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%dB", n)
	}
	return fmt.Sprintf("%.1fKB", float64(n)/1024)
}

// retryRT replays the request on transient failures, restoring the body
// from req.GetBody for each attempt (D25). The retry policy:
//
//   - Network error from the inner round-tripper: retry (with backoff).
//   - 429: parse Retry-After; if ≤ 30s use it, otherwise use backoff.
//   - 502/503/504: retry (with backoff).
//   - 500/501: do NOT retry (server bugs replay deterministically).
//   - Other 4xx: do NOT retry.
//
// The same Idempotency-Key is reused on every attempt because the
// idempotencyKeyRT runs once on the OUTSIDE of this layer.
type retryRT struct {
	next     http.RoundTripper
	verbose  bool
	verboseW io.Writer
	sleep    func(time.Duration) // injectable for tests
}

func (r *retryRT) RoundTrip(req *http.Request) (*http.Response, error) {
	var (
		resp                      *http.Response
		lastErr                   error
		idempotencyInProgressUsed bool
	)
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			if err := restoreBody(req); err != nil {
				return nil, fmt.Errorf("inventory transport: replaying body on retry: %w", err)
			}
		}

		resp, lastErr = r.next.RoundTrip(req)

		if lastErr != nil {
			if attempt == maxRetries {
				return nil, lastErr
			}
			r.logRetry(attempt+1, fmt.Sprintf("network error: %v", lastErr))
			r.sleep(backoffFor(attempt))
			continue
		}

		// D13: 409 IDEMPOTENCY_IN_PROGRESS is a transient condition (the
		// original keyed request is still running server-side). Auto-retry
		// exactly once at 250ms; surface the typed error after that. Sniff
		// the body without consuming it for the surfaced response — if we
		// don't retry, the caller must still see the original body.
		if resp.StatusCode == http.StatusConflict && !idempotencyInProgressUsed {
			isInProgress, body := peekIdempotencyInProgress(resp)
			if isInProgress {
				idempotencyInProgressUsed = true
				drainAndClose(resp)
				r.logRetry(attempt+1, "409 IDEMPOTENCY_IN_PROGRESS, retrying once at 250ms")
				r.sleep(idempotencyInProgressDelay)
				continue
			}
			// Not IDEMPOTENCY_IN_PROGRESS — restore the body bytes we read
			// so the caller can parse the typed error normally.
			if body != nil {
				resp.Body = io.NopCloser(bytes.NewReader(body))
			}
		}

		if !shouldRetryStatus(resp.StatusCode) {
			return resp, nil
		}
		if attempt == maxRetries {
			return resp, nil // exhausted; surface last response
		}

		// Compute sleep based on response, then drain+close so the connection
		// is reusable.
		sleep := sleepForResponse(resp, attempt)
		drainAndClose(resp)
		r.logRetry(attempt+1, fmt.Sprintf("status %d, retrying in %s", resp.StatusCode, sleep))
		r.sleep(sleep)
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return resp, nil
}

// peekIdempotencyInProgress reads the response body, parses the standard
// error envelope, and reports whether the code is IDEMPOTENCY_IN_PROGRESS.
// Returns the read body bytes so the caller can either drop them (on retry)
// or restore them as resp.Body (on no-retry). On any read/parse error we
// treat the response as "not IDEMPOTENCY_IN_PROGRESS" — better to surface a
// surprising 409 than to spin on a malformed response.
func peekIdempotencyInProgress(resp *http.Response) (bool, []byte) {
	if resp == nil || resp.Body == nil {
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if err != nil {
		return false, body
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return false, body
	}
	return env.Error.Code == "IDEMPOTENCY_IN_PROGRESS", body
}

func (r *retryRT) logRetry(attempt int, reason string) {
	if r.verbose && r.verboseW != nil {
		fmt.Fprintf(r.verboseW, "→ Retry %d/%d: %s\n", attempt, maxRetries, reason)
	}
}

// shouldRetryStatus reports whether the given status code is in the retry
// allow-list (429, 502, 503, 504). 500/501 are explicitly NOT retried.
func shouldRetryStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// sleepForResponse picks the wait duration before retry. For 429, honor
// Retry-After if present and ≤ 30s. Otherwise (or for 5xx) use exponential
// backoff.
func sleepForResponse(resp *http.Response, attempt int) time.Duration {
	if resp.StatusCode == http.StatusTooManyRequests {
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs > 0 && secs <= maxRetryAfterSecs {
				return time.Duration(secs) * time.Second
			}
		}
	}
	return backoffFor(attempt)
}

// backoffFor returns the exponential backoff for the given 0-indexed
// attempt number, capped at maxBackoff. attempt=0 → 250ms, attempt=1 →
// 500ms (capped), attempt≥2 → 500ms.
func backoffFor(attempt int) time.Duration {
	d := initialBackoff << attempt
	if d > maxBackoff {
		d = maxBackoff
	}
	return d
}

// restoreBody resets req.Body from req.GetBody so the next round-trip
// attempt sees a fresh reader. Bodyless requests (GET, etc.) are a no-op.
func restoreBody(req *http.Request) error {
	if req.Body == nil && req.GetBody == nil {
		return nil
	}
	if req.GetBody == nil {
		// Body present but no GetBody set; the caller violated the
		// retry contract. We can't replay; surface a clear error.
		return fmt.Errorf("request has body but no GetBody; mutation must set GetBody to be retry-safe (D25)")
	}
	body, err := req.GetBody()
	if err != nil {
		return err
	}
	req.Body = body
	return nil
}

func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20)) // bounded drain
	_ = resp.Body.Close()
}

// redactToken renders a bearer for verbose logging: first 3 chars + "***".
// Tokens of length ≤ 6 collapse to "***" entirely so we never accidentally
// echo a short test token in full. Mirrors internal/api/client.go.
func redactToken(token string) string {
	if len(token) <= 6 {
		return "***"
	}
	return token[:3] + "***"
}
