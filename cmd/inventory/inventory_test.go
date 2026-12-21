package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/captainbook/captainbook-cli/internal/api"
	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
	"github.com/captainbook/captainbook-cli/internal/inventory/gen"
	"github.com/spf13/cobra"

	"github.com/captainbook/captainbook-cli/internal/docscan"
)

// fakeServer returns an httptest.Server that returns canned responses
// based on URL + method. Each handler replaces the server's mux and is
// scoped to one test.
func fakeServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *Runner) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	// Build a gen client WITHOUT most of the round-tripper chain: the test handler
	// is the source of truth, and the chain's host allow-list rejects httptest's
	// loopback addresses.
	//
	// The flat-error normalizer IS installed, because it is a response-shape
	// adapter rather than an auth/host/retry concern, and leaving it out made the
	// tests structurally unable to see a whole class of bug: generated decoding
	// rejects a flat `{"error":"text"}` body and returns (nil, err) before any of
	// this package's error handling runs. Without this layer every test would pass
	// while the user got `json: cannot unmarshal string into Go struct field
	// ErrorEnvelope.error`.
	//
	// The empty-dictionary normalizer is installed for exactly the same reason
	// and would have been missed for exactly the same one: PHP renders an empty
	// associative array as `[]`, generated decoding rejects that for a field the
	// spec declares `type: object`, and the whole response — 200 status, body and
	// all — is thrown away before this package sees it. Every test here would
	// pass while `bulk-update … --dry-run` printed nothing but `json: cannot
	// unmarshal array into Go struct field .data.skip_reasons of type
	// map[string]int`.
	//
	// The rest of the chain is still absent here — idempotency minting, URL
	// validation and retry are exercised by internal/inventory/transport_test.go
	// against their own stubs. That split is recorded in TODOS.md.
	httpClient := &http.Client{
		Transport: invpkg.NewEmptyObjectNormalizer(invpkg.NewFlatErrorNormalizer(nil)),
	}
	client, err := gen.NewClientWithResponses(srv.URL, gen.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("build gen client: %v", err)
	}

	// Audit logger pointed at a temp file so tests can assert entries.
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "audit.jsonl")
	logger, err := invpkg.NewFileLogger(auditPath)
	if err != nil {
		t.Fatalf("new audit logger: %v", err)
	}

	runner := &Runner{
		Client:      client,
		HTTPClient:  &http.Client{},
		AuditLogger: logger,
		Abilities:   invpkg.Set{invpkg.Read, invpkg.Write, invpkg.CS},
		ProfileName: "test",
		Tenant:      u.Host,
		Format:      "json",
		Out:         &bytes.Buffer{},
		Err:         &bytes.Buffer{},
	}
	return srv, runner
}

// TestRunMutation_Success_DryRunDiff verifies the happy path: a successful
// dry-run returns a diff envelope which the runner renders + audits.
func TestRunMutation_Success_DryRunDiff(t *testing.T) {
	body := `{
		"data": {
			"would_apply": true,
			"diff": {
				"before": {"title": "Old"},
				"after": {"title": "New"}
			}
		},
		"meta": {"request_id": "req_abc"}
	}`
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PATCH" {
			t.Errorf("expected PATCH, got %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	})
	out := &bytes.Buffer{}
	runner.Out = out

	def := CommandDef{
		Use:        "update <id>",
		Kind:       KindMutation,
		Verb:       "PATCH",
		Path:       "/products/{id}",
		Ability:    invpkg.Write,
		DryRunMode: DryRunBody,
		Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
			b, _ := JSONBodyFromArgs(args, args.DryRun, nil)
			resp, err := r.Client.UpdateProductWithBodyWithResponse(ctx, "abc", &gen.UpdateProductParams{}, "application/json", asReader(b))
			if err != nil {
				return nil, err
			}
			return ParseGenResponse(resp.Body, resp.HTTPResponse, "Product", "abc")
		},
	}

	args := RunArgs{DryRun: true, Flags: map[string]any{}}
	if err := runMutation(context.Background(), runner, def, args); err != nil {
		t.Fatalf("runMutation: %v", err)
	}
	if out.Len() == 0 {
		t.Fatalf("expected output, got empty")
	}
}

// TestRunMutation_ValidationError verifies that a 422 maps to a typed
// ValidationError whose UserMessage is renderable.
func TestRunMutation_ValidationError(t *testing.T) {
	errBody := `{
		"meta": {"request_id": "req_xyz"},
		"error": {
			"code": "VALIDATION_FAILED",
			"message": "fields invalid",
			"details": {
				"capacity": ["The capacity must be at least 0."],
				"from": ["The from field is required."]
			}
		}
	}`
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(errBody))
	})

	def := CommandDef{
		Use: "create", Kind: KindMutation, Verb: "POST", Path: "/products",
		Ability: invpkg.Write, DryRunMode: DryRunBody,
		Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
			b, _ := JSONBodyFromArgs(args, args.DryRun, nil)
			resp, err := r.Client.CreateProductWithBodyWithResponse(ctx, &gen.CreateProductParams{}, "application/json", asReader(b))
			if err != nil {
				return nil, err
			}
			return ParseGenResponse(resp.Body, resp.HTTPResponse, "Product", "")
		},
	}
	err := runMutation(context.Background(), runner, def, RunArgs{Flags: map[string]any{}})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ve *invpkg.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *ValidationError, got %T: %v", err, err)
	}
	if !strings.Contains(ve.UserMessage(), "capacity") {
		t.Errorf("UserMessage missing field name: %q", ve.UserMessage())
	}
}

// TestRunMutation_DryRunGate_NotSupported verifies D32: --dry-run on a
// NotSupported endpoint hard-errors before any network call.
// TestEnumFlagGate_RejectsInvalidValue exercises the client-side enum
// validation in makeRunE: any flag whose Description leads with a
// "tok|tok|tok" run gates user input against those tokens BEFORE the
// network call. Without this, server endpoints with lax filter
// validation (e.g. transactions list ?type= silently ignores unknown
// values) would hand the agent unfiltered results without any signal.
func TestEnumFlagGate_RejectsInvalidValue(t *testing.T) {
	hits := 0
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
	})

	def := CommandDef{
		Use: "list", Kind: KindRead, Verb: "GET", Path: "/transactions",
		Ability: invpkg.Read,
		Flags: []FlagDef{
			{Name: "type", Type: "string", Description: "charge|refund|comp"},
		},
		Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
			t.Errorf("Run closure should not be invoked when validation rejects input")
			return nil, nil
		},
	}

	parent := &cobra.Command{Use: "test"}
	bindCommands(parent, []CommandDef{def}, runner)
	parent.SetArgs([]string{"list", "--type", "refunds"})
	parent.SetOut(&bytes.Buffer{})
	parent.SetErr(&bytes.Buffer{})

	err := parent.Execute()
	if err == nil {
		t.Fatal("expected error on --type refunds, got nil")
	}
	var exitErr *api.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *api.ExitError, got %T: %v", err, err)
	}
	if !strings.Contains(exitErr.Err.Error(), "refunds") || !strings.Contains(exitErr.Err.Error(), "charge, refund, comp") {
		t.Errorf("error must name the bad value and the allowed set; got: %v", exitErr.Err)
	}
	if hits != 0 {
		t.Errorf("server hit %d times; expected 0 (gate must fire pre-network)", hits)
	}
}

// TestEnumFlagGate_AcceptsValidValue verifies a valid enum value passes
// through (no false positives).
func TestEnumFlagGate_AcceptsValidValue(t *testing.T) {
	hits := 0
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[],"meta":{"request_id":"r1"}}`))
	})

	def := CommandDef{
		Use: "list", Kind: KindRead, Verb: "GET", Path: "/transactions",
		Ability: invpkg.Read,
		Flags: []FlagDef{
			{Name: "type", Type: "string", Description: "charge|refund|comp"},
		},
		Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
			// Just succeed — we only care that the validator didn't reject.
			return &RunResult{Status: 200, Body: []byte(`{}`), ResourceType: "Transaction"}, nil
		},
	}

	parent := &cobra.Command{Use: "test"}
	bindCommands(parent, []CommandDef{def}, runner)
	parent.SetArgs([]string{"list", "--type", "comp"})
	parent.SetOut(&bytes.Buffer{})
	parent.SetErr(&bytes.Buffer{})

	if err := parent.Execute(); err != nil {
		t.Errorf("valid --type comp should pass validation; got: %v", err)
	}
}

func TestRunMutation_DryRunGate_NotSupported(t *testing.T) {
	calls := 0
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		t.Errorf("server should not be reached on NotSupported dry-run")
	})

	def := CommandDef{
		Use: "delete", Kind: KindMutation, Verb: "DELETE", Path: "/products/{id}",
		Ability: invpkg.Write, DryRunMode: DryRunNotSupported,
		Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
			t.Errorf("Run closure should not be invoked")
			return nil, nil
		},
	}
	err := runMutation(context.Background(), runner, def, RunArgs{DryRun: true, Flags: map[string]any{}})
	if err == nil {
		t.Fatal("expected hard error on --dry-run + NotSupported, got nil")
	}
	var exitErr *api.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *api.ExitError, got %T", err)
	}
	if calls != 0 {
		t.Errorf("server hit %d times; expected 0", calls)
	}
}

// TestRunMutation_AbilityRefuse verifies that a missing ability is
// rejected before any network call.
func TestRunMutation_AbilityRefuse(t *testing.T) {
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("server should not be reached on ability refusal")
	})
	runner.Abilities = invpkg.Set{invpkg.Read} // missing Write

	def := CommandDef{
		Use: "create", Kind: KindMutation, Verb: "POST", Path: "/products",
		Ability: invpkg.Write, DryRunMode: DryRunBody,
		Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
			t.Error("Run should not be invoked")
			return nil, nil
		},
	}
	err := runMutation(context.Background(), runner, def, RunArgs{Flags: map[string]any{}})
	if err == nil {
		t.Fatal("expected ability error, got nil")
	}
	var am *invpkg.AbilityMissingError
	if !errors.As(err, &am) {
		t.Fatalf("expected *AbilityMissingError, got %T: %v", err, err)
	}
}

// TestParseGenResponse_AsyncJobID verifies that a 202 response with a
// bulk_update_id triggers AsyncJobID extraction (D31).
func TestParseGenResponse_AsyncJobID(t *testing.T) {
	body := []byte(`{"data": {"bulk_update_id": "01900000-0000-7000-8000-000000000000"}, "meta": {"request_id": "r"}}`)
	resp := &http.Response{StatusCode: http.StatusAccepted}
	res, err := ParseGenResponse(body, resp, "Availability", "")
	if err != nil {
		t.Fatalf("ParseGenResponse: %v", err)
	}
	if res.AsyncJobID != "01900000-0000-7000-8000-000000000000" {
		t.Errorf("AsyncJobID = %q, expected the uuid", res.AsyncJobID)
	}
	if res.Status != http.StatusAccepted {
		t.Errorf("Status = %d, want 202", res.Status)
	}
}

// TestForensicSummary_CapturesAllowedFields asserts that
// ForensicFields-listed flags land in the audit entry's forensic_summary
// (D37) and only those — never arbitrary flag values.
func TestForensicSummary_CapturesAllowedFields(t *testing.T) {
	def := CommandDef{
		ForensicFields: []string{"reason", "amount"},
	}
	args := RunArgs{
		Flags: map[string]any{
			"reason":      "duplicate-charge",
			"amount":      5000,
			"some-secret": "hunter2", // must NOT leak
		},
	}
	got := forensicSummary(def, args)
	if len(got) != 2 {
		t.Errorf("expected 2 entries, got %d: %v", len(got), got)
	}
	if got["reason"] != "duplicate-charge" {
		t.Errorf("reason: got %v", got["reason"])
	}
	if got["amount"] != 5000 {
		t.Errorf("amount: got %v", got["amount"])
	}
	if _, ok := got["some-secret"]; ok {
		t.Errorf("forensic_summary leaked unlisted flag")
	}
}

// TestJSONBodyFromArgs_DryRunInjection verifies D24: dry_run is set on
// the body BEFORE marshaling.
func TestJSONBodyFromArgs_DryRunInjection(t *testing.T) {
	args := RunArgs{Flags: map[string]any{"title": "Hi"}}
	body, err := JSONBodyFromArgs(args, true, map[string]string{"title": "title"})
	if err != nil {
		t.Fatalf("JSONBodyFromArgs: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed["dry_run"] != true {
		t.Errorf("dry_run not set: %v", parsed)
	}
	if parsed["title"] != "Hi" {
		t.Errorf("title not mapped: %v", parsed)
	}
}

// TestTryParseDiffEnvelope_CommittedPayloads pins the envelope guard against
// the spec's actual contract: `diff` is "always present on dry-run, optional on
// commit", and would_apply is false exactly on commit. Keying the guard on the
// diff alone dropped committed envelopes whose only payload was the
// ticket-reissue block — silencing the warning on the one path that has already
// stopped real customers' QR codes from scanning.
func TestTryParseDiffEnvelope_CommittedPayloads(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "committed ticket reissue with no diff is kept",
			body: `{"meta":{},"data":{"would_apply":false,"ticket_reissue":{"delivery_method_from":"VOUCHER","delivery_method_to":"TICKET","affected_bookings":12,"customers_notified":false}}}`,
			want: true,
		},
		{
			name: "committed side effects with no diff are kept",
			body: `{"meta":{},"data":{"would_apply":false,"side_effects":[{"type":"job","identifier":"DeliverTicketOrVoucher","payload_summary":"12 bookings"}]}}`,
			want: true,
		},
		{
			name: "dry run with a diff is kept",
			body: `{"meta":{},"data":{"would_apply":true,"diff":{"before":{"id":"1"},"after":{"id":"1"}}}}`,
			want: true,
		},
		{
			name: "committed diff is kept",
			body: `{"meta":{},"data":{"would_apply":false,"diff":{"before":{"id":"1"},"after":{"id":"1"}}}}`,
			want: true,
		},
		{
			// An ordinary resource read is not a mutation result and must not
			// be rendered as one.
			name: "plain resource payload is not a diff envelope",
			body: `{"meta":{},"data":{"id":"42","title":"Sunset Snorkeling"}}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, ok := tryParseDiffEnvelope([]byte(tc.body))
			if ok != tc.want {
				t.Fatalf("parsed = %v; want %v (env: %+v)", ok, tc.want, env)
			}
			if tc.want && env == nil {
				t.Fatal("reported parsed but returned a nil envelope")
			}
		})
	}
}

// TestErrorCode_Mapping covers the audit error_code mapping for each
// typed error.
func TestErrorCode_Mapping(t *testing.T) {
	cases := map[string]error{
		"UNAUTHENTICATED":                    &invpkg.AuthError{},
		"NOT_FOUND":                          &invpkg.NotFoundError{},
		"VALIDATION_FAILED":                  &invpkg.ValidationError{},
		"IDEMPOTENCY_CONFLICT":               &invpkg.IdempotencyConflictError{},
		"IDEMPOTENCY_IN_PROGRESS":            &invpkg.IdempotencyInProgressError{},
		"IDEMPOTENCY_UNKNOWN":                &invpkg.IdempotencyUnknownError{},
		"DISCOUNT_NOT_APPLICABLE":            &invpkg.DiscountNotApplicableError{},
		"RESOURCE_IN_USE":                    &invpkg.ResourceInUseError{},
		"AVAILABILITY_HAS_CONFIRMED_BOOKING": &invpkg.AvailabilityHasConfirmedBookingError{},
		"BOOKING_RESOURCE_STATE_STALE":       &invpkg.BookingResourceStateStaleError{},
		"BOOKING_RESOURCE_CONFLICT":          &invpkg.BookingResourceConflictError{},
		"TICKET_REISSUE_NOT_CONFIRMED":       &invpkg.TicketReissueNotConfirmedError{},
		"PAYLOAD_TOO_LARGE":                  &invpkg.PayloadTooLargeError{},
		"UNSUPPORTED_MEDIA_TYPE":             &invpkg.UnsupportedMediaTypeError{},
		"RATE_LIMITED":                       &invpkg.RateLimitError{},
		"INTERNAL_ERROR":                     &invpkg.ServerError{},
	}
	for want, err := range cases {
		got := errorCode(err)
		if got != want {
			t.Errorf("errorCode(%T) = %q; want %q", err, got, want)
		}
	}
	// RawAPIError preserves the server-supplied code.
	rawCode := errorCode(&invpkg.RawAPIError{Code: "FOO_BAR"})
	if rawCode != "FOO_BAR" {
		t.Errorf("RawAPIError code = %q; want FOO_BAR", rawCode)
	}
}

// TestMultipartUpload_OversizedFile verifies the pre-flight size check
// rejects a file > 10 MiB before any network call (Critical Rule §5).
//
// Drives the real uploadCmd against a httptest server; if the pre-flight
// check broke, the server would see a request and the test would fail.
// Sparse-file truncate keeps disk usage trivial.
func TestMultipartUpload_OversizedFile(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "huge.bin")
	f, err := os.Create(path)
	if err != nil {
		t.Skipf("create temp file: %v", err)
	}
	if err := f.Truncate(maxUploadBytes + 1); err != nil {
		t.Skipf("truncate: %v", err)
	}
	_ = f.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() <= maxUploadBytes {
		t.Skipf("filesystem doesn't support sparse files; got size %d", info.Size())
	}

	// Server records every hit so we can assert it never fired.
	var hits int32
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	})

	cmd := uploadCmd(runner)
	cmd.SetArgs([]string{"prod_42", "--file", path})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	err = cmd.Execute()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var pte *invpkg.PayloadTooLargeError
	if !errors.As(err, &pte) {
		t.Fatalf("expected *PayloadTooLargeError, got %T: %v", err, err)
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Errorf("expected zero network calls before size check; got %d", got)
	}
}

// TestMultipartUpload_MIMECheck verifies isAllowedMIME against the spec's
// allowed list.
func TestMultipartUpload_MIMECheck(t *testing.T) {
	for _, m := range []string{"image/jpeg", "image/png", "image/webp", "image/gif", "application/pdf"} {
		if !isAllowedMIME(m) {
			t.Errorf("expected %q to be allowed", m)
		}
	}
	for _, m := range []string{"application/octet-stream", "text/plain", "video/mp4"} {
		if isAllowedMIME(m) {
			t.Errorf("expected %q to be rejected", m)
		}
	}
	// Allow well-formed Content-Type headers with parameters.
	if !isAllowedMIME("image/jpeg; charset=binary") {
		t.Errorf("expected image/jpeg with parameters to be allowed")
	}
}

// TestBindCommands_FormatDefaults verifies cherry-pick #6: read commands
// default to --format=table; mutations default to --format=json.
func TestBindCommands_FormatDefaults(t *testing.T) {
	// Build a runner-less test: we only need the flag default, which is
	// set during bindCommands.
	runner := &Runner{}
	parent := newTestParent()
	defs := []CommandDef{
		{Use: "list", Kind: KindRead, Run: noopRun},
		{Use: "create", Kind: KindMutation, DryRunMode: DryRunBody, Run: noopRun},
	}
	bindCommands(parent, defs, runner)
	listCmd, _, err := parent.Find([]string{"list"})
	if err != nil {
		t.Fatalf("find list: %v", err)
	}
	createCmd, _, err := parent.Find([]string{"create"})
	if err != nil {
		t.Fatalf("find create: %v", err)
	}
	if got := listCmd.Flag("format").DefValue; got != "table" {
		t.Errorf("read default = %q; want table", got)
	}
	if got := createCmd.Flag("format").DefValue; got != "json" {
		t.Errorf("mutation default = %q; want json", got)
	}
}

// noopRun is a CommandDef.Run stub used by tests that only inspect cobra
// metadata.
func noopRun(_ context.Context, _ *Runner, _ RunArgs) (*RunResult, error) {
	return &RunResult{Status: 200}, nil
}

func newTestParent() *cobra.Command {
	return &cobra.Command{Use: "test"}
}

// TestAllResourceDefs_Buildable iterates every per-resource defs slice
// and asserts that each CommandDef has Use+Short+Run set, that mutations
// have a sensible DryRunMode, and that Verb+Path are non-empty so the
// audit entry's `command` field is never blank. This catches drift
// between the resource files and any future schema additions.
func TestAllResourceDefs_Buildable(t *testing.T) {
	groups := map[string][]CommandDef{
		"auth":                authDefs(),
		"products":            productsDefs(),
		"product_options":     productOptionsDefs(),
		"availabilities":      availabilitiesDefs(),
		"pricing_categories":  pricingCategoriesDefs(),
		"pricing_tiers":       pricingTiersDefs(),
		"resources":           resourcesDefs(),
		"locations":           locationsDefs(),
		"answers":             answersDefs(),
		"media":               mediaDefs(),
		"workflows":           workflowsDefs(),
		"workflow_executions": workflowExecutionsDefs(),
		"discounts":           discountsDefs(),
		"gift_certificates":   giftCertificatesDefs(),
		"bookings":            bookingsDefs(),
		"transactions":        transactionsDefs(),
		"customers":           customersDefs(),
		"guests":              guestsDefs(),
		"extras":              extrasDefs(),
		"questions":           questionsDefs(),
		"categories":          categoriesDefs(),
		"notifications":       notificationsDefs(),
	}
	for name, defs := range groups {
		if len(defs) == 0 {
			t.Errorf("%s: empty defs slice", name)
		}
		for _, d := range defs {
			if d.Use == "" {
				t.Errorf("%s: empty Use", name)
			}
			if d.Short == "" {
				t.Errorf("%s/%s: empty Short", name, d.Use)
			}
			if d.Run == nil {
				t.Errorf("%s/%s: nil Run", name, d.Use)
			}
			if d.Verb == "" || d.Path == "" {
				t.Errorf("%s/%s: missing Verb/Path", name, d.Use)
			}
		}
	}
}

// TestCmd_TopLevel verifies `inventory --help` lists exactly the 16
// resources the brief calls out (15 nested + whoami at top-level).
func TestCmd_TopLevel(t *testing.T) {
	root := Cmd()
	got := map[string]bool{}
	for _, c := range root.Commands() {
		got[c.Name()] = true
	}
	want := []string{
		"whoami",
		"products", "product-options", "availabilities",
		"pricing-tiers", "discounts", "gift-certificates",
		"bookings", "transactions", "customers", "guests",
		"extras", "questions", "categories", "media",
		"notifications",
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing top-level resource: %q", w)
		}
	}
}

// TestGiftCertsIssue_SendNowMapsToSpecField verifies the --send-now flag
// maps to the spec's `send_now` JSON field, NOT `send_email` (which the
// server silently drops). Drives the actual Run closure with a flag set
// and asserts the wire body contains the correct key.
func TestGiftCertsIssue_SendNowMapsToSpecField(t *testing.T) {
	var defs []CommandDef
	for _, d := range giftCertificatesDefs() {
		if d.Use == "gift-certificates issue" {
			defs = append(defs, d)
		}
	}
	if len(defs) != 1 {
		t.Fatalf("expected exactly one gift-certificates issue CommandDef, got %d", len(defs))
	}
	def := defs[0]

	args := RunArgs{
		Flags: map[string]any{
			"available-gift-certificate-id": "agc_1",
			"recipient-email":               "alice@example.com",
			"recipient-name":                "Alice",
			"amount":                        15000,
			"send-now":                      true,
		},
		DryRun: false,
	}
	srv, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"data":{"gift_certificate":{"id":"gc_42"}},"meta":{"request_id":"r1"}}`))
	})
	_ = srv

	res, err := def.Run(context.Background(), runner, args)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res == nil || res.WireBody == nil {
		t.Fatal("expected non-nil RunResult with WireBody set")
	}
	var parsed map[string]any
	if err := json.Unmarshal(res.WireBody, &parsed); err != nil {
		t.Fatalf("unmarshal wire body: %v", err)
	}
	if _, hasOldKey := parsed["send_email"]; hasOldKey {
		t.Errorf("wire body has obsolete `send_email` key (server would silently drop it): %v", parsed)
	}
	if got, ok := parsed["send_now"]; !ok || got != true {
		t.Errorf("wire body must carry send_now=true; got %v (full body: %v)", got, parsed)
	}
}

// TestGiftCertsIssue_SenderMessageMapping verifies the --sender-message
// flag maps to the spec's sender_message JSON field. Same pattern as
// TestGiftCertsIssue_SendNowMapsToSpecField; codex flagged that the
// previous regression test only covered send_now and would silently miss
// any drift on sender_message.
func TestGiftCertsIssue_SenderMessageMapping(t *testing.T) {
	var def CommandDef
	for _, d := range giftCertificatesDefs() {
		if d.Use == "gift-certificates issue" {
			def = d
			break
		}
	}
	args := RunArgs{
		Flags: map[string]any{
			"available-gift-certificate-id": "agc_1",
			"recipient-email":               "alice@example.com",
			"recipient-name":                "Alice",
			"amount":                        15000,
			"sender-message":                "Happy birthday!",
		},
	}
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"data":{"gift_certificate":{"id":"gc_42"}},"meta":{"request_id":"r1"}}`))
	})

	res, err := def.Run(context.Background(), runner, args)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(res.WireBody, &parsed); err != nil {
		t.Fatalf("unmarshal wire body: %v", err)
	}
	if got, ok := parsed["sender_message"]; !ok || got != "Happy birthday!" {
		t.Errorf("wire body must carry sender_message; got %v (full body: %v)", got, parsed)
	}
}

// bookingsDefFor returns the single CommandDef with the given Use, failing
// the test if it isn't there exactly once.
func bookingsDefFor(t *testing.T, use string) CommandDef {
	t.Helper()
	var found []CommandDef
	for _, d := range bookingsDefs() {
		if d.Use == use {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly one %q CommandDef, got %d", use, len(found))
	}
	return found[0]
}

// TestBookingsCancel_IsCSGated locks the resolution of issue #19: `bookings
// cancel` binds cli:cs, statically, for every --refund-policy value.
//
// The drift test only proves the docs agree with the binding, so a
// coordinated edit could flip both back to cli:write and stay green. This
// asserts against the spec instead, which is what actually decides it:
// CancelBookingRequest.refund_policy is required, and the spec says of its
// enum members that they "override the product's cancellation policy (CS
// only — operator tokens are 403 on overrides)". Every reachable cancel is
// therefore a CS-attributed override, and an operator token that got past a
// cli:write gate here would just eat a server 403 after the request left the
// machine — with a Stripe refund on the line.
//
// The second half is the forward guard. `auto` — the one value that would
// NOT be an override, and the reason the old docs promised "cli:write for
// refund_policy=auto" — is out of the V1 enum pending the structured policy
// engine. If a spec re-sync puts it back, this fails, because that is the
// point at which conditional gating becomes a real question again (and needs
// the ability check moved after body parsing, since Refuse runs first).
func TestBookingsCancel_IsCSGated(t *testing.T) {
	def := bookingsDefFor(t, "bookings cancel <id>")
	if def.Ability != invpkg.CS {
		t.Errorf("bookings cancel binds Ability %q, want %q (cli:cs) — see issue #19: "+
			"refund_policy is required and every V1 enum value is a CS-only policy override",
			def.Ability, invpkg.CS)
	}

	spec := loadSpecDoc(t)
	op := spec.findOp("POST", "/bookings/{id}/cancel")
	if op == nil {
		t.Fatal("spec has no POST /bookings/{id}/cancel")
	}
	f := spec.bodyField(op, "refund_policy")
	if f == nil {
		t.Fatal("spec: CancelBookingRequest has no refund_policy")
	}

	// Set equality, not a scan for the literal "auto". Scanning only catches
	// the value by the name it had in V1: a re-sync that adds the
	// non-override policy back as "standard" or "policy_default", or that
	// drops a value, would leave a name-scan green while the gate silently
	// stops matching the spec. The enum IS the argument for a static gate,
	// so pin the whole set.
	wantEnum := []string{"none", "full", "partial"}
	if !docscan.SameValues(f.Enum, wantEnum) {
		t.Errorf("spec refund_policy enum is now %v, was %v. The static cli:cs gate on "+
			"bookings cancel rests on EVERY member being a CS-only policy override. "+
			"A member that applies the product's own policy instead is operator-reachable "+
			"and makes this gate over-strict — re-open the issue #19 decision (conditional "+
			"gating needs Refuse() moved after body parsing). A member that is merely new "+
			"and still an override: widen wantEnum here.", f.Enum, wantEnum)
	}

	// The other half of the argument: refund_policy is REQUIRED, so there is
	// no omit-the-field path that skips the override. If a re-sync makes it
	// optional, a defaulted cancel becomes reachable and the gate needs
	// revisiting — the enum check above would not notice.
	if !specRequires(t, "CancelBookingRequest", "refund_policy") {
		t.Error("spec no longer marks CancelBookingRequest.refund_policy as required. " +
			"An omitted refund_policy would let the server apply its own default, which is " +
			"the operator-reachable cancel this static cli:cs gate assumes cannot exist. " +
			"Re-open the issue #19 decision.")
	}
}

// specRequires reports whether the named components schema lists field in its
// `required` array. specDoc flattens properties only and drops `required`, and
// teaching the shared parser about it would touch every spec-drift test, so
// this reads the one fact it needs straight from the YAML.
func specRequires(t *testing.T, schema, field string) bool {
	t.Helper()
	data, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var raw struct {
		Components struct {
			Schemas map[string]struct {
				Required []string `yaml:"required"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	sch, ok := raw.Components.Schemas[schema]
	if !ok {
		t.Fatalf("spec has no components.schemas.%s", schema)
	}
	for _, r := range sch.Required {
		if r == field {
			return true
		}
	}
	return false
}

// TestBookingsCancel_OperatorTokenRefusedBeforeNetwork drives the REAL cancel
// CommandDef through runMutation on both sides of the gate.
//
// TestBookingsCancel_IsCSGated asserts the binding; this asserts the behavior
// that binding buys, which is not the same claim. The refusal has to happen
// before the request leaves the machine — a gate that let the call through and
// relied on the server's 403 would still be "cli:cs" by inspection while
// putting a Stripe refund one network hop from an operator token. The handler
// fails the test if it is ever reached.
//
// The second half is the guard against over-correcting: a CS token must still
// get through with refund_policy intact. Tightening a gate is only free if the
// legitimate caller is unaffected.
func TestBookingsCancel_OperatorTokenRefusedBeforeNetwork(t *testing.T) {
	def := bookingsDefFor(t, "bookings cancel <id>")
	cancelArgs := func() RunArgs {
		return RunArgs{
			PathArgs: []string{"bk_1"},
			Flags: map[string]any{
				"reason":        "customer cancellation request",
				"refund-policy": "none",
			},
		}
	}

	t.Run("operator token is refused without sending the cancel", func(t *testing.T) {
		_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("cancel request sent on %s %s — a refused operator token must never "+
				"reach the cancel endpoint, however the gate decides", r.Method, r.URL.Path)
		})
		// The operator token from the spec's recommended issuance: read +
		// write, no CS. refund_policy=none is deliberate — it is the value
		// that moves no money, and it is still refused.
		runner.Abilities = invpkg.Set{invpkg.Read, invpkg.Write}
		// Server confirms the token really is operator-grade, so the
		// re-read changes nothing and the refusal stands.
		refreshes := 0
		runner.RefreshAbilities = func(context.Context) (invpkg.Set, error) {
			refreshes++
			return invpkg.Set{invpkg.Read, invpkg.Write}, nil
		}

		err := runMutation(context.Background(), runner, def, cancelArgs())
		if err == nil {
			t.Fatal("expected ability refusal for a cli:write token, got nil")
		}
		var am *invpkg.AbilityMissingError
		if !errors.As(err, &am) {
			t.Fatalf("expected *AbilityMissingError, got %T: %v", err, err)
		}
		if am.Needed != invpkg.CS {
			t.Errorf("refused for ability %q, want %q", am.Needed, invpkg.CS)
		}
		if refreshes != 1 {
			t.Errorf("re-read the ability set %d times, want exactly 1 — a refusal decided "+
				"on a possibly-stale cache must be confirmed against the server once", refreshes)
		}
	})

	t.Run("cs token passes the gate with refund_policy intact", func(t *testing.T) {
		var gotBody []byte
		_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":{"applied":true,"refund_amount":0,"policy_applied":"none"},"meta":{"request_id":"r1"}}`))
		})
		// fakeServer's default runner already carries CS; state it anyway so
		// the contrast with the case above is on the page.
		runner.Abilities = invpkg.Set{invpkg.Read, invpkg.Write, invpkg.CS}

		if err := runMutation(context.Background(), runner, def, cancelArgs()); err != nil {
			t.Fatalf("runMutation with a cli:cs token: %v", err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(gotBody, &parsed); err != nil {
			t.Fatalf("unmarshal wire body %q: %v", gotBody, err)
		}
		if got := parsed["refund_policy"]; got != "none" {
			t.Errorf("refund_policy = %v; want none (full body: %v)", got, parsed)
		}
		if got := parsed["reason"]; got != "customer cancellation request" {
			t.Errorf("reason = %v; want the passed reason (full body: %v)", got, parsed)
		}
	})
}

// TestRefuseAbility_RefreshRescuesUpgradedToken covers the regression that
// tightening bookings cancel to cli:cs would otherwise introduce.
//
// The whoami cache is keyed on (host, token) and an entry with no expiry is
// kept forever. Granting cli:cs through the Provider panel rewrites the
// abilities array on the SAME token string (updateApiToken), so the key does
// not change and the stale entry survives. With a gate that refuses purely on
// the cache and never calls out, that token could never run cancel again: no
// request means no 401, no 401 means no invalidation, and the error tells the
// user to ask an admin who already granted it. The only escape was deleting
// the cache file by hand — the CLI advertises a --no-cache in abilities.go
// but has never had one.
//
// Three properties, one per subtest: the retry rescues an upgraded token, a
// failed re-read still refuses (and surfaces the ability error, not the
// network error), and a token that passes on the cached set costs no round
// trip at all.
func TestRefuseAbility_RefreshRescuesUpgradedToken(t *testing.T) {
	t.Run("upgraded token passes after the re-read", func(t *testing.T) {
		r := &Runner{
			// What the cache recorded before the upgrade.
			Abilities: invpkg.Set{invpkg.Read, invpkg.Write},
			RefreshAbilities: func(context.Context) (invpkg.Set, error) {
				// What the server says now.
				return invpkg.Set{invpkg.Read, invpkg.Write, invpkg.CS}, nil
			},
		}
		if err := r.refuseAbility(context.Background(), invpkg.CS); err != nil {
			t.Fatalf("upgraded token refused after re-read: %v", err)
		}
		// The refreshed set must stick, or every later gate in the same
		// invocation pays the round trip again.
		if !r.Abilities.Has(invpkg.CS) {
			t.Errorf("Abilities = %v; the refreshed set must replace the stale one", r.Abilities)
		}
	})

	t.Run("failed re-read refuses with the ability error", func(t *testing.T) {
		r := &Runner{
			Abilities: invpkg.Set{invpkg.Read, invpkg.Write},
			RefreshAbilities: func(context.Context) (invpkg.Set, error) {
				return nil, errors.New("whoami: connection refused")
			},
			Err: &bytes.Buffer{},
		}
		err := r.refuseAbility(context.Background(), invpkg.CS)
		var am *invpkg.AbilityMissingError
		if !errors.As(err, &am) {
			t.Fatalf("expected the original *AbilityMissingError when the re-read fails, got %T: %v", err, err)
		}
		// Surfacing "connection refused" would send the user debugging
		// their network when the actual answer is a missing ability.
		if strings.Contains(err.Error(), "connection refused") {
			t.Errorf("refusal leaked the refresh failure: %v", err)
		}
	})

	t.Run("a token that already has the ability never re-reads", func(t *testing.T) {
		refreshed := false
		r := &Runner{
			Abilities: invpkg.Set{invpkg.Read, invpkg.Write, invpkg.CS},
			RefreshAbilities: func(context.Context) (invpkg.Set, error) {
				refreshed = true
				return nil, nil
			},
		}
		if err := r.refuseAbility(context.Background(), invpkg.CS); err != nil {
			t.Fatalf("granted ability refused: %v", err)
		}
		if refreshed {
			t.Error("re-read the ability set on the happy path — the round trip belongs on the refusal path only")
		}
	})
}

// TestAbilityRefresher_BypassesCacheEvenWhenEvictionFails exercises the
// PRODUCTION refresh closure, not a stub.
//
// The first version of this fix bypassed the cache by calling Invalidate and
// then Preflight. That is not a bypass: Invalidate rewrites the cache file, so
// on a read-only filesystem or a full disk it fails while the stale entry
// stays readable, and Preflight then serves the exact entry the refresh exists
// to escape — no network call, lockout intact, caller none the wiser. The
// fake here is that filesystem: eviction always fails and the stale entry
// never goes away, which is the condition the old code got wrong.
func TestAbilityRefresher_BypassesCacheEvenWhenEvictionFails(t *testing.T) {
	stale := invpkg.Entry{Abilities: invpkg.Set{invpkg.Read, invpkg.Write}}
	c := &stubbornCache{entry: stale}

	whoamiCalls := 0
	expires := time.Now().Add(time.Hour)
	whoami := func(context.Context) (invpkg.Set, time.Time, error) {
		whoamiCalls++
		// The server's current answer: the token was upgraded in place.
		return invpkg.Set{invpkg.Read, invpkg.Write, invpkg.CS}, expires, nil
	}

	refresh := abilityRefresher("api.example.com", "tok_1", c, whoami)
	got, err := refresh(context.Background())
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if whoamiCalls != 1 {
		t.Errorf("whoami called %d times, want 1 — the refresh must always hit the "+
			"server, never a cache entry", whoamiCalls)
	}
	if !got.Has(invpkg.CS) {
		t.Errorf("refresh returned %v; want the server's upgraded set including cli:cs "+
			"(a stale entry was served instead)", got)
	}
	if c.setCalls != 1 {
		t.Errorf("cache written %d times, want 1 — the fresh set must be cached so the "+
			"round trip is paid once", c.setCalls)
	}
	if c.wrote.ExpiresAt != expires {
		t.Errorf("cached ExpiresAt = %v, want %v — dropping it would re-create the "+
			"cached-forever entry this whole path exists to escape", c.wrote.ExpiresAt, expires)
	}
}

// TestAbilityRefresher_CacheWriteFailureStillReturnsFreshSet: the abilities
// are already in hand by the time the write happens, so a cache that won't
// persist must not turn a successful re-read into a refusal.
func TestAbilityRefresher_CacheWriteFailureStillReturnsFreshSet(t *testing.T) {
	c := &stubbornCache{entry: invpkg.Entry{Abilities: invpkg.Set{invpkg.Read}}, setErr: errors.New("read-only file system")}
	whoami := func(context.Context) (invpkg.Set, time.Time, error) {
		return invpkg.Set{invpkg.Read, invpkg.CS}, time.Time{}, nil
	}
	got, err := abilityRefresher("h", "t", c, whoami)(context.Background())
	if err != nil {
		t.Fatalf("a failed cache write must not fail the refresh: %v", err)
	}
	if !got.Has(invpkg.CS) {
		t.Errorf("got %v; want the fresh set regardless of the write failure", got)
	}
}

// TestAbilityRefresher_NilCacheIsUsable pairs with newAbilityCache returning
// an untyped nil: the refresher must treat that as "no cache", not panic.
func TestAbilityRefresher_NilCacheIsUsable(t *testing.T) {
	whoami := func(context.Context) (invpkg.Set, time.Time, error) {
		return invpkg.Set{invpkg.Read, invpkg.CS}, time.Time{}, nil
	}
	got, err := abilityRefresher("h", "t", nil, whoami)(context.Background())
	if err != nil {
		t.Fatalf("refresh with no cache: %v", err)
	}
	if !got.Has(invpkg.CS) {
		t.Errorf("got %v; want the fresh set", got)
	}
}

// TestNewAbilityCache_ConstructorFailureYieldsUntypedNil regresses the
// concrete-nil trap: `cache, _ := invpkg.NewDiskCache()` assigned a nil
// *DiskCache into a Cache interface, which is NOT nil, so Preflight's
// `cache != nil` guard passed and cache.Get dereferenced a nil receiver.
// `c == nil` here is the whole assertion — it is false for a typed nil.
func TestNewAbilityCache_ConstructorFailureYieldsUntypedNil(t *testing.T) {
	c := newAbilityCache(func() (*invpkg.DiskCache, error) {
		return nil, errors.New("resolving home directory: no $HOME")
	})
	if c != nil {
		t.Errorf("newAbilityCache returned a non-nil Cache (%T) for a failed constructor — "+
			"a typed nil makes Preflight's nil check pass and panic on the nil receiver", c)
	}

	// A constructor that returns (nil, nil) is the same trap without the error.
	if c := newAbilityCache(func() (*invpkg.DiskCache, error) { return nil, nil }); c != nil {
		t.Errorf("newAbilityCache returned a non-nil Cache (%T) for a nil-without-error constructor", c)
	}
}

// stubbornCache is a Cache whose entry cannot be evicted — Invalidate reports
// success but changes nothing, and Get keeps serving the stale entry. That is
// the read-only-filesystem shape that made Invalidate-then-Preflight unsafe.
type stubbornCache struct {
	entry    invpkg.Entry
	wrote    invpkg.Entry
	setErr   error
	setCalls int
}

func (c *stubbornCache) Get(string, string) (invpkg.Entry, bool) { return c.entry, true }

func (c *stubbornCache) Set(_, _ string, e invpkg.Entry) error {
	c.setCalls++
	if c.setErr != nil {
		return c.setErr
	}
	c.wrote = e
	return nil
}

func (c *stubbornCache) Invalidate(string, string) error { return nil }

// TestBookingsSetResources_DesiredStateBody pins the wire shape of the
// booking-resource write. POST /bookings/{id}/resources is desired-state,
// not a delta, so three things have to hold and each is a silent-corruption
// bug if it drifts:
//
//   - the concurrency guard rides along as expected_resource_state_token
//     (drop it and the server 422s, or worse, a future server default lets
//     an unguarded overwrite through);
//   - an explicitly-empty --auxiliary-resource-ids serializes as `[]`, which
//     is the ONLY way to clear every auxiliary. If it were omitted from the
//     body instead, "clear all" would silently become "leave unchanged";
//   - flags the user didn't pass are absent entirely rather than sent as
//     zero values — main_resource_id: 0 would read as a real resource id.
func TestBookingsSetResources_DesiredStateBody(t *testing.T) {
	def := bookingsDefFor(t, "bookings set-resources <id>")

	args := RunArgs{
		PathArgs: []string{"bk_1"},
		Flags: map[string]any{
			// No "main-resource-id": leaving the primary resource alone.
			// []string is what the stringSlice flag actually delivers; the
			// closure converts it to []int.
			"auxiliary-resource-ids":        []string{},
			"expected-resource-state-token": "tok_abc",
		},
	}
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{"applied":true,"resource_state_token":"tok_def"},"meta":{"request_id":"r1"}}`))
	})

	res, err := def.Run(context.Background(), runner, args)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res == nil || res.WireBody == nil {
		t.Fatal("expected non-nil RunResult with WireBody set")
	}
	var parsed map[string]any
	if err := json.Unmarshal(res.WireBody, &parsed); err != nil {
		t.Fatalf("unmarshal wire body: %v", err)
	}
	if got := parsed["expected_resource_state_token"]; got != "tok_abc" {
		t.Errorf("expected_resource_state_token = %v; want tok_abc (full body: %v)", got, parsed)
	}
	aux, ok := parsed["auxiliary_resource_ids"]
	if !ok {
		t.Fatalf("auxiliary_resource_ids missing — an explicit empty set must be sent as [] to clear auxiliaries, not omitted (full body: %v)", parsed)
	}
	if arr, isArr := aux.([]any); !isArr || len(arr) != 0 {
		t.Errorf("auxiliary_resource_ids = %v; want [] (full body: %v)", aux, parsed)
	}
	if _, present := parsed["main_resource_id"]; present {
		t.Errorf("main_resource_id must be omitted when the flag isn't passed, else 0 reads as a real resource id (full body: %v)", parsed)
	}
}

// TestBookingsSetResources_ClearAllThroughCobra drives the documented clear-all
// invocation through the REAL cobra flag parser, not a hand-built RunArgs.
//
// This exists because a hand-built RunArgs hid a shipped bug: the flag was
// declared intSlice, and pflag's intSlice parser runs strconv.Atoi on the raw
// value, so `--auxiliary-resource-ids=` died at parse time with "invalid
// syntax". Every unit test passed because they injected []int{} directly and
// never touched pflag. The one documented way to unassign every auxiliary
// resource was dead on arrival in the real binary.
//
// Any test that constructs RunArgs by hand is testing the closure, not the
// command. For flag-parsing behavior, go through cobra.
func TestBookingsSetResources_ClearAllThroughCobra(t *testing.T) {
	// Both plural set-flags are desired-state and both document the same
	// clear-all form, so both need the real parser exercised.
	for _, tc := range []struct{ flag, key string }{
		{"auxiliary-resource-ids", "auxiliary_resource_ids"},
		{"equipment-resource-ids", "equipment_resource_ids"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			var gotBody []byte
			_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
				gotBody, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":{"applied":true},"meta":{"request_id":"r1"}}`))
			})

			root := &cobra.Command{Use: "root"}
			root.PersistentFlags().String("profile", "", "")
			root.PersistentFlags().Bool("verbose", false, "")
			root.AddCommand(makeResourceParent("bookings", "", bookingsDefs(), runner))
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			root.SetArgs([]string{
				"bookings", "set-resources", "bk_1",
				"--" + tc.flag + "=",
				"--expected-resource-state-token", "tok_abc",
			})

			if err := root.Execute(); err != nil {
				t.Fatalf("the documented clear-all invocation must parse and run; got: %v", err)
			}

			var parsed map[string]any
			if err := json.Unmarshal(gotBody, &parsed); err != nil {
				t.Fatalf("unmarshal wire body %q: %v", gotBody, err)
			}
			got, ok := parsed[tc.key]
			if !ok {
				t.Fatalf("%s missing — clear-all must send [] (body: %s)", tc.key, gotBody)
			}
			arr, isArr := got.([]any)
			if !isArr || len(arr) != 0 {
				t.Errorf("%s = %v; want [] (body: %s)", tc.key, got, gotBody)
			}
		})
	}
}

// TestBookingsSetResources_SetFlagIDsThroughCobra covers the populated case
// through cobra, and pins the JSON type: both plural flags are stringSlice at
// the cobra layer, so a missing conversion would silently ship ["1","2"]
// instead of [1,2].
//
// Both flags are covered because one shared loop converts them. A loop that
// reuses the wrong flag name would still convert correctly but misreport WHICH
// flag was bad, so the rejection cases assert the message names the flag the
// user actually typed.
func TestBookingsSetResources_SetFlagIDsThroughCobra(t *testing.T) {
	cases := []struct {
		name    string
		flag    string
		key     string
		wantErr string
		wantIDs []any
	}{
		{name: "auxiliary valid ids convert to JSON integers", flag: "--auxiliary-resource-ids=3,5", key: "auxiliary_resource_ids", wantIDs: []any{float64(3), float64(5)}},
		{name: "auxiliary non-integer is rejected", flag: "--auxiliary-resource-ids=abc", wantErr: "not an integer"},
		{name: "auxiliary zero is rejected per spec minimum", flag: "--auxiliary-resource-ids=0", wantErr: ">= 1"},
		{name: "equipment valid ids convert to JSON integers", flag: "--equipment-resource-ids=3,5", key: "equipment_resource_ids", wantIDs: []any{float64(3), float64(5)}},
		{name: "equipment non-integer is rejected", flag: "--equipment-resource-ids=abc", wantErr: "not an integer"},
		{name: "equipment zero is rejected per spec minimum", flag: "--equipment-resource-ids=0", wantErr: ">= 1"},
		// main_resource_id lost its `nullable: true` in spec 1.6.0, so 0 is
		// not "unassign" — it is an invalid id, and must fail locally.
		{name: "main resource zero is rejected per spec minimum", flag: "--main-resource-id=0", wantErr: ">= 1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody []byte
			_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
				gotBody, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":{"applied":true},"meta":{}}`))
			})

			root := &cobra.Command{Use: "root"}
			root.PersistentFlags().String("profile", "", "")
			root.PersistentFlags().Bool("verbose", false, "")
			root.AddCommand(makeResourceParent("bookings", "", bookingsDefs(), runner))
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			root.SilenceErrors = true
			root.SetArgs([]string{
				"bookings", "set-resources", "bk_1", tc.flag,
				"--expected-resource-state-token", "tok_abc",
			})

			err := root.Execute()

			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected an error containing %q, got nil", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error = %v; want it to mention %q", err, tc.wantErr)
				}
				// The flag name in the message must be the one the user typed.
				flagName := strings.SplitN(strings.TrimPrefix(tc.flag, "--"), "=", 2)[0]
				if !strings.Contains(err.Error(), flagName) {
					t.Errorf("error = %v; want it to name the offending flag %q", err, flagName)
				}
				if gotBody != nil {
					t.Error("must reject before sending — a bad id should never reach the server")
				}
				return
			}

			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			var parsed map[string]any
			if uerr := json.Unmarshal(gotBody, &parsed); uerr != nil {
				t.Fatalf("unmarshal %q: %v", gotBody, uerr)
			}
			got, _ := parsed[tc.key].([]any)
			if !reflect.DeepEqual(got, tc.wantIDs) {
				t.Errorf("%s = %#v; want %#v (must be JSON ints, not strings)", tc.key, got, tc.wantIDs)
			}
		})
	}
}

// TestBookingsSetResources_BothSetFlagsConvertTogether sends equipment AND
// auxiliary ids in one request. Each is converted from cobra's stringSlice to
// JSON ints by the same loop over a single copied flag map, so a mistake there
// (copying per-flag and dropping the earlier rewrite, say) would ship one of
// them as quoted strings while the other looked fine.
func TestBookingsSetResources_BothSetFlagsConvertTogether(t *testing.T) {
	var gotBody []byte
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{"applied":true},"meta":{}}`))
	})

	root := &cobra.Command{Use: "root"}
	root.PersistentFlags().String("profile", "", "")
	root.PersistentFlags().Bool("verbose", false, "")
	root.AddCommand(makeResourceParent("bookings", "", bookingsDefs(), runner))
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SilenceErrors = true
	root.SetArgs([]string{
		"bookings", "set-resources", "bk_1",
		"--main-resource-id", "91",
		"--equipment-resource-ids=3,5",
		"--auxiliary-resource-ids=7",
		"--expected-resource-state-token", "tok_abc",
	})

	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(gotBody, &parsed); err != nil {
		t.Fatalf("unmarshal %q: %v", gotBody, err)
	}
	if got, _ := parsed["equipment_resource_ids"].([]any); !reflect.DeepEqual(got, []any{float64(3), float64(5)}) {
		t.Errorf("equipment_resource_ids = %#v; want [3 5] as JSON ints", got)
	}
	if got, _ := parsed["auxiliary_resource_ids"].([]any); !reflect.DeepEqual(got, []any{float64(7)}) {
		t.Errorf("auxiliary_resource_ids = %#v; want [7] as JSON ints", got)
	}
	// main_resource_id is a plain int flag and must stay a bare JSON number.
	if got, _ := parsed["main_resource_id"].(float64); got != 91 {
		t.Errorf("main_resource_id = %#v; want 91", parsed["main_resource_id"])
	}
}

// TestBookingsAvailableResources_HitsCorrectPaths pins the three candidate-listing
// reads to their spec paths. These are the endpoints the agent is told to consult
// after a BOOKING_RESOURCE_CONFLICT, so pointing either at the wrong URL would
// send it in a loop: retry, conflict, "check availability", retry.
//
// The three routes differ by one path segment, which is exactly the kind of thing
// a copy-paste between near-identical closures gets wrong.
func TestBookingsAvailableResources_HitsCorrectPaths(t *testing.T) {
	cases := []struct {
		use      string
		wantPath string
	}{
		{"bookings available-resources <id>", "/bookings/bk_1/resources/available"},
		{"bookings available-equipment-resources <id>", "/bookings/bk_1/resources/equipment/available"},
		{"bookings available-auxiliary-resources <id>", "/bookings/bk_1/resources/auxiliary/available"},
	}

	for _, tc := range cases {
		t.Run(tc.use, func(t *testing.T) {
			def := bookingsDefFor(t, tc.use)

			var gotPath, gotMethod string
			_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotMethod = r.Method
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":[{"id":"7","name":"Oceanis 449","category":"asset"}],"meta":{"request_id":"r1"}}`))
			})

			res, err := def.Run(context.Background(), runner, RunArgs{PathArgs: []string{"bk_1"}})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if gotMethod != http.MethodGet {
				t.Errorf("method = %s; want GET", gotMethod)
			}
			if gotPath != tc.wantPath {
				t.Errorf("path = %q; want %q", gotPath, tc.wantPath)
			}
			if res == nil || len(res.Body) == 0 {
				t.Fatal("expected the candidate list to be returned to the caller")
			}
			if !strings.Contains(string(res.Body), "Oceanis 449") {
				t.Errorf("response body did not survive to the caller: %s", res.Body)
			}
		})
	}
}

// TestBookingsAvailableResources_PropagatesNotFound checks that a 404 on a
// candidate read surfaces as a typed NotFoundError rather than an empty list.
// Silently rendering "no candidates" for a bad booking id would read as "this
// booking can't be reassigned" — the opposite of the truth.
// All three candidate reads must propagate 404 — the equipment list is a
// separate closure and would otherwise be the one that silently returns an
// empty list for a bad booking id.
func TestBookingsAvailableEquipmentResources_PropagatesNotFound(t *testing.T) {
	def := bookingsDefFor(t, "bookings available-equipment-resources <id>")

	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"meta":{},"error":{"code":"NOT_FOUND","message":"no such booking","details":{"resource_type":"booking","id":"bk_nope"}}}`))
	})

	_, err := def.Run(context.Background(), runner, RunArgs{PathArgs: []string{"bk_nope"}})
	if err == nil {
		t.Fatal("expected a NotFoundError, got nil — an empty list would read as \"no equipment available\"")
	}
	var nf *invpkg.NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("want *invpkg.NotFoundError, got %T: %v", err, err)
	}
}

func TestBookingsAvailableResources_PropagatesNotFound(t *testing.T) {
	def := bookingsDefFor(t, "bookings available-resources <id>")

	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"meta":{},"error":{"code":"NOT_FOUND","message":"no such booking","details":{"resource_type":"booking","id":"bk_nope"}}}`))
	})

	_, err := def.Run(context.Background(), runner, RunArgs{PathArgs: []string{"bk_nope"}})
	var nf *invpkg.NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("want *NotFoundError, got %T (%v)", err, err)
	}
}

// TestBookingsSetResources_DryRunInjection verifies --dry-run rides on the
// body (DryRunBody), so the server previews the reassignment instead of
// committing it.
func TestBookingsSetResources_DryRunInjection(t *testing.T) {
	def := bookingsDefFor(t, "bookings set-resources <id>")

	args := RunArgs{
		PathArgs: []string{"bk_1"},
		DryRun:   true,
		Flags: map[string]any{
			"main-resource-id":              7,
			"expected-resource-state-token": "tok_abc",
		},
	}
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{"would_apply":true,"diff":{"before":{},"after":{}}},"meta":{"request_id":"r1"}}`))
	})

	res, err := def.Run(context.Background(), runner, args)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(res.WireBody, &parsed); err != nil {
		t.Fatalf("unmarshal wire body: %v", err)
	}
	if got, ok := parsed["dry_run"]; !ok || got != true {
		t.Errorf("dry_run must be true on the body; got %v (full body: %v)", got, parsed)
	}
	if got := parsed["main_resource_id"]; got != float64(7) {
		t.Errorf("main_resource_id = %v; want 7 (full body: %v)", got, parsed)
	}
}

// TestBookingsList_ResourceFilterParams asserts the two new list filters
// reach the query string. resource_id answers "which trips is this
// auxiliary resource on?"; include=resources is what surfaces the
// resource_state_token that set-resources requires.
func TestBookingsList_ResourceFilterParams(t *testing.T) {
	def := bookingsDefFor(t, "bookings list")

	var gotQuery url.Values
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[],"meta":{"request_id":"r1"}}`))
	})

	args := RunArgs{Flags: map[string]any{
		"resource-id": 42,
		"include":     "resources",
	}}
	if _, err := def.Run(context.Background(), runner, args); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := gotQuery.Get("resource_id"); got != "42" {
		t.Errorf("resource_id query = %q; want 42 (full query: %v)", got, gotQuery)
	}
	if got := gotQuery.Get("include"); got != "resources" {
		t.Errorf("include query = %q; want resources (full query: %v)", got, gotQuery)
	}
}

// TestBookingsList_RejectsZeroResourceID guards the silent-wrong-data path.
// The spec pins resource_id to minimum 1, and the usual `!= 0` unset-guard
// would drop a 0 and return EVERY booking unfiltered — which an agent reads as
// "this resource is assigned to all of them". Fail before the network instead.
//
// This drives the REAL command tree rather than calling def.Run directly, and
// that is load-bearing. The bound is declared as FlagDef.Min and enforced once in
// makeRunE, which is the only path a user can take — but it is also a path a
// hand-built RunArgs skips entirely. An earlier version of this test passed
// `RunArgs{Flags: {"resource-id": 0}}` straight to the closure, so after the
// guard moved it asserted on a code path production does not use. Driving Cmd()
// keeps the assertion pointed at what actually runs.
func TestBookingsList_RejectsZeroResourceID(t *testing.T) {
	q, _, hit, err := capture(t, "bookings", "list", "--resource-id", "0")
	if err == nil {
		t.Fatal("expected an error for --resource-id 0, got nil")
	}
	if !strings.Contains(err.Error(), "resource-id") {
		t.Errorf("error should name the offending flag; got %v", err)
	}
	if hit {
		t.Errorf("must reject before hitting the network — an unfiltered list is worse than an error (query: %v)", q)
	}
}

// TestCommandDef_NoStrayEmptyAbility asserts the only CommandDef with
// Ability == "" is whoami (which is documented as the
// ability-discovery endpoint). This prevents accidental ability-gate
// bypass on other endpoints — Refuse("") short-circuits as a no-op so
// any CommandDef that forgets to set Ability would be wide-open.
func TestCommandDef_NoStrayEmptyAbility(t *testing.T) {
	// EVERY *Defs() in the package must be listed. A resource missing from
	// this slice silently skips the ability-gate assertion below, which is
	// the one thing standing between a typo'd Ability and Refuse("") — a
	// no-op that ships an ungated command. The list had already drifted
	// past pricing-categories, resources, locations, workflows and
	// workflow-executions before `answers` was added to it.
	defGroups := [][]CommandDef{
		authDefs(),
		productsDefs(),
		productOptionsDefs(),
		availabilitiesDefs(),
		pricingCategoriesDefs(),
		pricingTiersDefs(),
		resourcesDefs(),
		locationsDefs(),
		discountsDefs(),
		giftCertificatesDefs(),
		bookingsDefs(),
		transactionsDefs(),
		customersDefs(),
		guestsDefs(),
		extrasDefs(),
		questionsDefs(),
		answersDefs(),
		categoriesDefs(),
		mediaDefs(),
		notificationsDefs(),
		workflowsDefs(),
		workflowExecutionsDefs(),
	}
	for _, defs := range defGroups {
		for _, d := range defs {
			if d.Ability == "" && !strings.Contains(d.Use, "whoami") {
				t.Errorf("CommandDef %q has empty Ability — only whoami may; please set Read/Write/CS explicitly", d.Use)
			}
		}
	}

	// Hand-written outliers: bulkUpdateDef (5 children) + uploadCmd are not
	// in any *Defs() table. Cover them directly.
	bulkSettings := []string{"capacity", "booking-status", "pricing", "start-time", "end-time"}
	for _, s := range bulkSettings {
		def := bulkUpdateDef(s, "test-"+s, "", nil, func(args RunArgs) (any, error) { return map[string]any{}, nil })
		if def.Ability == "" {
			t.Errorf("bulkUpdateDef(%q) has empty Ability", s)
		}
	}
	// uploadCmd is hand-written cobra; it doesn't expose a CommandDef, but
	// the ability gate is hardcoded inline. Static assertion: the source
	// must mention `invpkg.Refuse(invpkg.Write` so we know the gate fires.
	// uploadCmd routes through Runner.refuseAbility (Refuse + one
	// cache-bypassing re-read) like every CommandDef path, so the guard
	// looks for that call rather than the bare Refuse it used to make.
	media, _ := os.ReadFile("media.go")
	if !strings.Contains(string(media), "refuseAbility(cmd.Context(), invpkg.Write)") {
		t.Errorf("media.go: uploadCmd must call runner.refuseAbility(cmd.Context(), invpkg.Write) — ability gate appears missing")
	}
}

// TestParseGenResponse_ErrorReturnsPartialResult asserts ParseGenResponse
// returns a non-nil RunResult on non-2xx so closures can populate
// res.WireBody and runMutation can hash the wire body for audit. Without
// this, error-row body_sha256 falls back to args.RawData (empty for
// typed-flag-only paths) and audit forensics are useless on failures.
func TestParseGenResponse_ErrorReturnsPartialResult(t *testing.T) {
	body := []byte(`{"meta":{"request_id":"r1"},"error":{"code":"VALIDATION_FAILED","message":"bad","retriable":false}}`)
	hr := &http.Response{StatusCode: http.StatusUnprocessableEntity, Header: http.Header{}}
	res, err := ParseGenResponse(body, hr, "Product", "prod_42")
	if err == nil {
		t.Fatal("expected typed error on 422; got nil")
	}
	if res == nil {
		t.Fatal("expected non-nil RunResult alongside error so closures can set WireBody for audit")
	}
	if res.Status != http.StatusUnprocessableEntity {
		t.Errorf("Status: got %d, want 422", res.Status)
	}
	if res.ResourceType != "Product" || res.ResourceID != "prod_42" {
		t.Errorf("ResourceType/ID not threaded: got %q/%q", res.ResourceType, res.ResourceID)
	}
	// Body intentionally empty on error — error-envelope bytes don't
	// belong on a success-shaped RunResult.Body.
	if res.Body != nil {
		t.Errorf("Body must be nil on error, got %d bytes", len(res.Body))
	}
}

// TestTryParseDataID_PascalCaseFallback covers the snake_case fallback for
// multi-word resource types. Spec response shapes use snake_case keys
// (data.product_option.id, data.gift_certificate.id), but closures pass
// PascalCase resource names — so the helper must convert between the two
// or audit response_id silently disappears for ProductOption / PricingTier
// / GiftCertificate / AvailableGiftCertificate creates.
func TestTryParseDataID_PascalCaseFallback(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		resourceType string
		want         string
	}{
		{
			name:         "direct data.id",
			body:         `{"data":{"id":"x_1"}}`,
			resourceType: "Product",
			want:         "x_1",
		},
		{
			name:         "single-word fallback",
			body:         `{"data":{"product":{"id":"prod_42"}}}`,
			resourceType: "Product",
			want:         "prod_42",
		},
		{
			name:         "two-word PascalCase",
			body:         `{"data":{"product_option":{"id":"opt_7"}}}`,
			resourceType: "ProductOption",
			want:         "opt_7",
		},
		{
			name:         "two-word PascalCase (PricingTier)",
			body:         `{"data":{"pricing_tier":{"id":"tier_3"}}}`,
			resourceType: "PricingTier",
			want:         "tier_3",
		},
		{
			name:         "two-word PascalCase (GiftCertificate)",
			body:         `{"data":{"gift_certificate":{"id":"gc_9"}}}`,
			resourceType: "GiftCertificate",
			want:         "gc_9",
		},
		{
			name:         "three-word PascalCase",
			body:         `{"data":{"available_gift_certificate":{"id":"agc_2"}}}`,
			resourceType: "AvailableGiftCertificate",
			want:         "agc_2",
		},
		{
			name:         "no resource type",
			body:         `{"data":{"product":{"id":"prod_42"}}}`,
			resourceType: "",
			want:         "",
		},
		{
			// Workflow trigger/step create responses return numeric ids.
			// Pre-fix, tryParseDataID typed ID as string and these IDs
			// dropped silently from audit.response_id.
			name:         "direct numeric id",
			body:         `{"data":{"id":13}}`,
			resourceType: "WorkflowTrigger",
			want:         "13",
		},
		{
			name:         "nested numeric id under snake_cased key",
			body:         `{"data":{"workflow_step":{"id":42}}}`,
			resourceType: "WorkflowStep",
			want:         "42",
		},
		{
			// Preserve precision for IDs beyond float64's safe integer
			// range (2^53). Without json.RawMessage the digits would
			// silently round.
			name:         "large int64 id",
			body:         `{"data":{"id":9007199254740993}}`,
			resourceType: "WorkflowStep",
			want:         "9007199254740993",
		},
		{
			name:         "null id falls through to nested lookup",
			body:         `{"data":{"id":null,"workflow_step":{"id":7}}}`,
			resourceType: "WorkflowStep",
			want:         "7",
		},
		{
			name:         "object id is not extracted as scalar",
			body:         `{"data":{"id":{"nested":"yes"}}}`,
			resourceType: "Product",
			want:         "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tryParseDataID([]byte(tc.body), tc.resourceType)
			if got != tc.want {
				t.Errorf("tryParseDataID(%q, %q) = %q, want %q", tc.body, tc.resourceType, got, tc.want)
			}
		})
	}
}

// TestMultipartUpload_OptionalFieldsSent verifies that --alt-text and
// --position reach the multipart body. The position case is the reason this
// test exists: the fields are gated on Flags().Changed() rather than on
// emptiness, because position=0 is a legitimate "first in the gallery" and a
// zero-value check would silently drop it.
func TestMultipartUpload_OptionalFieldsSent(t *testing.T) {
	path := writeTestImage(t)

	var gotAlt, gotPos string
	var haveAlt, havePos bool
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
		}
		gotAlt, haveAlt = firstFormValue(r, "alt_text")
		gotPos, havePos = firstFormValue(r, "position")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"data":{"id":"med_1"},"meta":{"request_id":"req_1"}}`))
	})

	cmd := uploadCmd(runner)
	cmd.SetArgs([]string{"prod_42", "--file", path, "--alt-text", "Divers at golden hour", "--position", "0"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("upload: %v", err)
	}

	if !haveAlt {
		t.Error("alt_text missing from multipart body")
	} else if gotAlt != "Divers at golden hour" {
		t.Errorf("alt_text = %q, want %q", gotAlt, "Divers at golden hour")
	}
	// The regression this guards: gating on emptiness instead of Changed()
	// would drop an explicit --position 0 and silently reorder the gallery.
	if !havePos {
		t.Error("position missing from multipart body; explicit --position 0 must still be sent")
	} else if gotPos != "0" {
		t.Errorf("position = %q, want %q", gotPos, "0")
	}
}

// TestMultipartUpload_OmitsUnsetOptionalFields verifies the other half of the
// Changed() gate: fields the user never set must not appear on the wire at
// all, so the server keeps applying its own defaults.
func TestMultipartUpload_OmitsUnsetOptionalFields(t *testing.T) {
	path := writeTestImage(t)

	var haveAlt, havePos bool
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
		}
		_, haveAlt = firstFormValue(r, "alt_text")
		_, havePos = firstFormValue(r, "position")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"data":{"id":"med_1"},"meta":{"request_id":"req_1"}}`))
	})

	cmd := uploadCmd(runner)
	cmd.SetArgs([]string{"prod_42", "--file", path})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("upload: %v", err)
	}

	if haveAlt {
		t.Error("alt_text sent despite --alt-text never being set")
	}
	if havePos {
		t.Error("position sent despite --position never being set; server defaults would be overwritten")
	}
}

// TestProductsList_StatusReachesQueryString verifies the --status filter is
// threaded into the request query. TestSpecQueryParamsAreExposedAsFlags only
// asserts the flag EXISTS; this asserts its value actually reaches the wire.
func TestProductsList_StatusReachesQueryString(t *testing.T) {
	var gotStatus string
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotStatus = r.URL.Query().Get("status")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[],"meta":{"request_id":"req_1"}}`))
	})

	parent := makeResourceParent("products", "Manage products", productsDefs(), runner)
	parent.SetArgs([]string{"list", "--status", "published"})
	parent.SetOut(&bytes.Buffer{})
	parent.SetErr(&bytes.Buffer{})
	if err := parent.Execute(); err != nil {
		t.Fatalf("products list: %v", err)
	}

	if gotStatus != "published" {
		t.Errorf("status query param = %q, want %q", gotStatus, "published")
	}
}

// TestDryRunMode_String pins the annotation values the doc-drift tests match
// against. A rename here silently turns those assertions into no-ops.
func TestDryRunMode_String(t *testing.T) {
	cases := map[DryRunMode]string{
		DryRunNotSupported: "none",
		DryRunBody:         "body",
		DryRunQuery:        "query",
	}
	for mode, want := range cases {
		if got := mode.String(); got != want {
			t.Errorf("DryRunMode(%d).String() = %q, want %q", int(mode), got, want)
		}
	}

	// A mode added without extending the switch must NOT fall through to
	// "none". "none" means DryRunNotSupported, so a silent default would
	// make TestSkillsDocEndpointTables assert that every table row for the
	// new mode reads "none" — enforcing the wrong contract, quietly. The
	// value here is deliberately out of range: it stands in for whatever
	// DryRunMode someone adds next.
	const unhandled = DryRunMode(99)
	got := unhandled.String()
	if got == "none" {
		t.Error(`unhandled DryRunMode returned "none"; an unmapped mode must not ` +
			`masquerade as DryRunNotSupported — the doc tests consume this string`)
	}
	if got != "unknown" {
		t.Errorf("unhandled DryRunMode(99).String() = %q, want %q", got, "unknown")
	}
}

// writeTestImage writes a minimal file that sniffs as image/gif so it clears
// the upload MIME preflight.
func writeTestImage(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pixel.gif")
	// GIF89a magic — http.DetectContentType keys off the first bytes.
	if err := os.WriteFile(path, []byte("GIF89a\x01\x00\x01\x00\x00\xff\x00,"), 0o600); err != nil {
		t.Fatalf("write test image: %v", err)
	}
	return path
}

// firstFormValue reads a multipart form field, reporting whether it was
// present at all — absence and empty-string are different assertions here.
func firstFormValue(r *http.Request, key string) (string, bool) {
	if r.MultipartForm == nil {
		return "", false
	}
	vals, ok := r.MultipartForm.Value[key]
	if !ok || len(vals) == 0 {
		return "", false
	}
	return vals[0], true
}

// TestMultipartUpload_ForensicSummaryRecordsOptionalFields verifies the audit
// entry mirrors the wire request: alt_text/position appear only when they were
// actually sent, so the D37 forensic record can't claim a default the server
// never received.
func TestMultipartUpload_ForensicSummaryRecordsOptionalFields(t *testing.T) {
	for _, tc := range []struct {
		name     string
		extra    []string
		wantKeys bool
	}{
		{name: "fields set", extra: []string{"--alt-text", "Hero shot", "--position", "0"}, wantKeys: true},
		{name: "fields unset", extra: nil, wantKeys: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestImage(t)
			_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"data":{"id":"med_1"},"meta":{"request_id":"req_1"}}`))
			})

			// Own the audit path so the entry can be read back.
			auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
			logger, err := invpkg.NewFileLogger(auditPath)
			if err != nil {
				t.Fatalf("new audit logger: %v", err)
			}
			runner.AuditLogger = logger

			cmd := uploadCmd(runner)
			cmd.SetArgs(append([]string{"prod_42", "--file", path}, tc.extra...))
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("upload: %v", err)
			}

			raw, err := os.ReadFile(auditPath)
			if err != nil {
				t.Fatalf("read audit log: %v", err)
			}
			var entry struct {
				ForensicSummary map[string]any `json:"forensic_summary"`
			}
			line := strings.TrimSpace(string(raw))
			if line == "" {
				t.Fatal("audit log is empty")
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("parse audit entry: %v", err)
			}
			// File metadata is always recorded, regardless of the optional flags.
			if entry.ForensicSummary["file_name"] != "pixel.gif" {
				t.Errorf("file_name = %v, want pixel.gif", entry.ForensicSummary["file_name"])
			}
			_, haveAlt := entry.ForensicSummary["alt_text"]
			_, havePos := entry.ForensicSummary["position"]
			if haveAlt != tc.wantKeys {
				t.Errorf("alt_text present = %v, want %v", haveAlt, tc.wantKeys)
			}
			if havePos != tc.wantKeys {
				t.Errorf("position present = %v, want %v", havePos, tc.wantKeys)
			}
		})
	}
}

// TestLeafCommandsRejectStrayPositionals locks the guard that turns a
// silently-inverted bool flag into a loud error.
//
// pflag gives every bool NoOptDefVal="true", so `--send-now false` sets the
// flag TRUE and leaves "false" as a positional. Under cobra's default
// (ArbitraryArgs) an argument-less command swallowed that token and did the
// opposite of what the operator typed — `gift-certificates issue --send-now
// false` dispatched the redemption email the flag exists to suppress, and it
// returned 0. bindCommands now binds cobra.NoArgs on every leaf that
// declares no positionals.
//
// This walks the REAL tree from Cmd() rather than a hand-built list, so a
// resource added later cannot opt out of the guard by being forgotten.
func TestLeafCommandsRejectStrayPositionals(t *testing.T) {
	var leaves []*cobra.Command
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		if !c.HasSubCommands() {
			if c.Runnable() {
				leaves = append(leaves, c)
			}
			return
		}
		for _, child := range c.Commands() {
			walk(child)
		}
	}
	walk(Cmd())
	if len(leaves) == 0 {
		t.Fatal("no runnable leaf commands found — tree walker broken")
	}

	checked := 0
	for _, c := range leaves {
		if c.Args == nil {
			t.Errorf("%s: Args validator is nil — cobra defaults to ArbitraryArgs, so a "+
				"stray token from `--boolflag false` would be swallowed silently", c.CommandPath())
			continue
		}
		// Feed the validator one more argument than the command declares.
		// ExactArgs(n) commands get n+1; NoArgs commands get 1.
		n := strings.Count(c.Use, "<")
		args := make([]string, n+1)
		for i := range args {
			args[i] = "false" // the exact token a space-form bool leaves behind
		}
		if err := c.Args(c, args); err == nil {
			t.Errorf("%s: accepted %d positional args (declares %d) — a stray `false` from "+
				"`--boolflag false` would be silently swallowed and the flag would read true",
				c.CommandPath(), len(args), n)
		}
		checked++
	}
	t.Logf("verified %d leaf commands reject stray positionals", checked)
}

// productsDefFor mirrors bookingsDefFor for the products resource.
func productsDefFor(t *testing.T, use string) CommandDef {
	t.Helper()
	var found []CommandDef
	for _, d := range productsDefs() {
		if d.Use == use {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly one %q CommandDef, got %d", use, len(found))
	}
	return found[0]
}

// TestProductsList_StatusGateRejectsArchived covers the runtime half of the
// captainbook#8111 fix. TestSpecDrift_FlagDescriptionEnumsMatchSpec proves
// the --status description matches the spec enum, but nothing exercised the
// gate that description drives: makeRunE feeds it through extractEnumTokens
// and inSlice before any request leaves the machine, and that path had no
// test at all.
//
// The distinction is the whole point of the fix. While the spec still listed
// `archived`, the token was on the allow-list, so it sailed past this gate to
// earn a server 422 a round trip later — strictly worse than a typo like
// `publshed`, which failed instantly and locally. Asserting the token set
// alone would not catch a regression in extractEnumTokens (a parser change
// that returns nil disables the gate entirely and stays green against the
// spec), so drive the real allow-list and assert both directions.
func TestProductsList_StatusGateRejectsArchived(t *testing.T) {
	def := productsDefFor(t, "products list")
	var desc string
	for _, f := range def.Flags {
		if f.Name == "status" {
			desc = f.Description
		}
	}
	if desc == "" {
		t.Fatal("products list has no --status flag")
	}

	tokens := extractEnumTokens(desc)
	if tokens == nil {
		t.Fatalf("extractEnumTokens(%q) returned nil — the client-side enum gate "+
			"in makeRunE is disabled for --status, so any value reaches the server", desc)
	}
	if !docscan.SameValues(tokens, []string{"draft", "published"}) {
		t.Errorf("--status allow-list is %v, want [draft published]. status filters the "+
			"two-state is_active column and the server validates it with in:published,draft",
			tokens)
	}

	for _, v := range []string{"draft", "published"} {
		if !slices.Contains(tokens, v) {
			t.Errorf("--status %q rejected locally but the server accepts it", v)
		}
	}
	// `archived` specifically: it was the spec's phantom third state, and a
	// re-sync that reinstates it must fail here as well as in the drift test.
	for _, v := range []string{"archived", "publshed", ""} {
		if v != "" && slices.Contains(tokens, v) {
			t.Errorf("--status %q passes the client-side gate; the server 422s on it, "+
				"so the operator pays a round trip to learn it is invalid", v)
		}
	}
}

// TestErrorCode_CoversEveryRegisteredCode pins the audit row's error_code
// against the spec's own catalogue.
//
// The regression it exists for: typing an error code made the audit WORSE than
// leaving it untyped. `errorCode`'s fallthrough is `""`, and audit's
// `error_code` is `omitempty`, so a type with no case does not record a blank —
// it removes the field from the row entirely. An UNregistered code reaches
// RawAPIError, whose case returns `e.Code`, so before this sync all four of
// CAPACITY_UNAVAILABLE, DEPARTURE_NOT_BOOKABLE, NO_RESOURCE_AVAILABLE and
// PLAN_LIMIT_REACHED were recorded correctly by accident. Registering them
// without adding their cases dropped the field, which skills/index.md tells
// agents to read to recover which refusal they hit and whether the idempotency
// key may be reused.
//
// Driven by the spec's `Error.code` description rather than by the registry or
// a hand-written list, because that prose is the authority ("The list below is
// COMPLETE as of this version") and a list copied off the implementation cannot
// catch the implementation being wrong. A code the registry does not know still
// passes, through RawAPIError — which is the point: the invariant is that the
// row carries a code, however the error got typed.
//
// Value: protects=every documented error code reaches the audit row's error_code, whichever typed error carries it; fails_when=a new typed error is registered without an errorCode() case, which silently removes error_code from the row; why_new=nothing connected the registry to the audit switch and four codes regressed in one sync; seam=none
func TestErrorCode_CoversEveryRegisteredCode(t *testing.T) {
	codes := specErrorCodes(t)
	// 42 is the catalogue's full size at this spec version; raise it when the
	// spec grows, never lower it. A floor below the real count lets a dropped
	// code pass as "the parser found enough". It was 38 before 1.74.0 added the
	// four Airbnb codes — and a stale floor is exactly how those four could have
	// gone unmapped while this test still said it had "verified" the catalogue.
	if len(codes) < 42 {
		t.Fatalf("parsed only %d codes from the spec's Error.code catalogue, want at least 42 — "+
			"the catalogue moved or the parser broke, not the CLI", len(codes))
	}

	for _, code := range codes {
		// Status is irrelevant to the mapping: ParseError dispatches on the
		// code, and errorCode reads the type it produced.
		body := `{"meta":{"request_id":"r1"},"error":{"code":"` + code +
			`","message":"refused.","retriable":false}}`
		err := invpkg.ParseError(409, []byte(body))
		if err == nil {
			t.Errorf("%s: ParseError returned no error for a refusal envelope", code)
			continue
		}
		if got := errorCode(err); got != code {
			t.Errorf("%s: errorCode() = %q, want %q.\n"+
				"  An empty value here does not write a blank field — audit's error_code is\n"+
				"  omitempty, so the row loses the only record of WHICH refusal occurred.\n"+
				"  Add a case for %T to errorCode().", code, got, code, err)
		}
	}
	t.Logf("verified %d documented error codes reach the audit row", len(codes))
}

// specErrorCodes returns the UPPER_SNAKE codes named in the vendored spec's
// `Error.code` description, which the spec declares complete for its version.
//
// Reads the prose rather than an enum because the spec deliberately types the
// field as a bare string: "a client must tolerate a code it does not know,
// because a new domain refusal can ship in a minor version."
func specErrorCodes(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var doc struct {
		Components struct {
			Schemas struct {
				Error struct {
					Properties struct {
						Code struct {
							Description string `yaml:"description"`
						} `yaml:"code"`
					} `yaml:"properties"`
				} `yaml:"Error"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	desc := doc.Components.Schemas.Error.Properties.Code.Description
	if desc == "" {
		t.Fatal("spec has no components.schemas.Error.properties.code.description — " +
			"the error-code catalogue moved; re-point this test rather than deleting it")
	}

	// Single-word codes need naming: the underscore filter below alone drops
	// FORBIDDEN and UNAUTHENTICATED, so without this list neither would be
	// checked at all. Both now type to an error of their own — UNAUTHENTICATED
	// to AuthError, and FORBIDDEN to ForbiddenError, which gained its registry
	// entry and its errorCode case in the cli-v1 1.60.0 sync (spec 1.58.0 gave
	// it a fourth cause, an unpaid free trial, whose remedy contradicts the
	// other three; 1.75.0 removed that cause and the entry stays, for the
	// remaining three). Before that it reached the audit row only by falling
	// through to RawAPIError. Either way this test asserts the same invariant:
	// the row carries the code, however the error got typed. Listed rather than
	// inferred, so a new single-word code is a deliberate addition.
	singleWord := map[string]bool{"FORBIDDEN": true, "UNAUTHENTICATED": true}
	seen := map[string]bool{}
	var out []string
	for _, tok := range regexp.MustCompile(`[A-Z][A-Z_]{4,}`).FindAllString(desc, -1) {
		// The prose also contains ordinary shouted words; a real code either
		// carries an underscore or is one of the two named above.
		if !strings.Contains(tok, "_") && !singleWord[tok] {
			continue
		}
		if seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
	}
	for code := range singleWord {
		if !seen[code] {
			t.Errorf("the spec's Error.code catalogue no longer names %s; if the code was "+
				"removed, drop it from singleWord, but do not let the filter hide it", code)
		}
	}
	sort.Strings(out)
	return out
}

// TestTryParseDiffEnvelope_KeepsAWarningsOnlyCommit is the commit half of the
// guest-mix-warnings render, and sits beside
// TestTryParseDiffEnvelope_CommittedPayloads because it is the same contract:
// the envelope has to survive parsing for the renderer to have anything to
// print.
//
// The spec makes `diff` OPTIONAL on commit, and a commit is where
// `would_apply` is false — so a 201 whose only payload is a waived companion
// rule hit the "nothing renderable survived" discard and the warning was lost
// from table output, while the field's own doc comment claimed "preview and
// commit alike".
//
// Value: protects=a commit body carrying only guest_mix_warnings survives envelope parsing, so the warning reaches table output; fails_when=GuestMixWarnings is dropped from the discard condition in tryParseDiffEnvelope; why_new=the render test proved the printer, not that the envelope reaches it on commit; seam=none
func TestTryParseDiffEnvelope_KeepsAWarningsOnlyCommit(t *testing.T) {
	// What POST /bookings returns on a 201 that waived a companion rule: no
	// diff, would_apply false, nothing else renderable.
	body := []byte(`{"data":{"would_apply":false,"guest_mix_warnings":[` +
		`{"title":"Child without adult","message":"A Child must travel with at least 1 Adult."}]},` +
		`"meta":{"request_id":"r1"}}`)

	env, ok := tryParseDiffEnvelope(body)
	if !ok {
		t.Fatal("a commit body carrying only guest_mix_warnings was discarded as unrenderable, " +
			"so the waived companion rule never reaches the renderer")
	}
	if len(env.GuestMixWarnings) != 1 || env.GuestMixWarnings[0].Title != "Child without adult" {
		t.Fatalf("warnings did not survive parsing: %+v", env.GuestMixWarnings)
	}

	// And it renders.
	var buf bytes.Buffer
	if err := invpkg.RenderDiff(&buf, "Booking", *env); err != nil {
		t.Fatalf("RenderDiff: %v", err)
	}
	if !strings.Contains(buf.String(), "Child without adult") {
		t.Errorf("the surviving warning did not render:\n%s", buf.String())
	}

	// The discard must still drop a body with nothing renderable at all, or
	// this change turns every unrelated response into a diff envelope.
	if _, ok := tryParseDiffEnvelope([]byte(`{"data":{"id":"bk_1"},"meta":{"request_id":"r1"}}`)); ok {
		t.Error("an ordinary resource payload was accepted as a diff envelope")
	}
}
