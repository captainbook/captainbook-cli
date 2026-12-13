package inventory

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// renderFn lets each fixture pick its tuned renderer. The signature
// matches all RenderXxxDiff funcs.
type renderFn func(w *bytes.Buffer, id string, env DiffEnvelope) error

func TestRenderDiff_GoldenFiles(t *testing.T) {
	cases := []struct {
		name     string
		fixture  string
		render   renderFn
		resource string
	}{
		{
			name:     "product price update",
			fixture:  "product_update_price",
			resource: "42",
			render: func(w *bytes.Buffer, id string, env DiffEnvelope) error {
				return RenderProductDiff(w, id, env)
			},
		},
		{
			// No `published_at`: it was in this fixture until the response-side
			// drift test went in, and neither the Product schema nor
			// ProductResource has ever carried it. A golden file is a claim
			// about the shape the server returns, so an invented field in one
			// is a claim that is false.
			name:     "product publish status transition",
			fixture:  "product_update_status",
			resource: "99",
			render: func(w *bytes.Buffer, id string, env DiffEnvelope) error {
				return RenderProductDiff(w, id, env)
			},
		},
		{
			name:     "booking cancel",
			fixture:  "booking_cancel",
			resource: "bk_01H8XYZA",
			render: func(w *bytes.Buffer, id string, env DiffEnvelope) error {
				return RenderBookingDiff(w, id, env)
			},
		},
		{
			name:     "discount create",
			fixture:  "discount_create",
			resource: "7",
			render: func(w *bytes.Buffer, id string, env DiffEnvelope) error {
				return RenderDiscountDiff(w, id, env)
			},
		},
		{
			name:     "gift cert void",
			fixture:  "giftcert_void",
			resource: "gc_01H8AAAA",
			render: func(w *bytes.Buffer, id string, env DiffEnvelope) error {
				return RenderGiftCertificateDiff(w, id, env)
			},
		},
		{
			// A deferred ISSUE, which is where 1.66.0's two new timestamps and
			// the sixth status land in a preview. deliver_at has to read as a
			// date beside expires_at rather than as a raw ISO string sorted to
			// the end with the ids — the alphabetical fallback is what an
			// untuned field gets, and it puts the delivery date three lines
			// away from the expiry it has to be read against.
			name:     "gift cert issue with a deferred delivery",
			fixture:  "giftcert_issue_scheduled",
			resource: "gc_01H8BBBB",
			render: func(w *bytes.Buffer, id string, env DiffEnvelope) error {
				return RenderGiftCertificateDiff(w, id, env)
			},
		},
		{
			// Availability-scoped, which is the only read that carries
			// `default_amount` and `is_override` — and `default_amount` is the
			// Money field the renderer did not tune until the drift test named
			// it, so this case fails if it is dropped again. The previous
			// fixture's `name`, `product_option_id` and `availability_id` are
			// gone: all three are request-side only.
			name:     "pricing tier amount update",
			fixture:  "pricingtier_update",
			resource: "tier_42",
			render: func(w *bytes.Buffer, id string, env DiffEnvelope) error {
				return RenderPricingTierDiff(w, id, env)
			},
		},
		// Generic-renderer cases for resources without tuned renderers.
		// resourceID is intentionally empty: RenderDiff extracts the ID from
		// the diff envelope itself via extractID().
		{
			name:     "product option update capacity",
			fixture:  "productoption_update_capacity",
			resource: "",
			render: func(w *bytes.Buffer, _ string, env DiffEnvelope) error {
				return RenderDiff(w, "ProductOption", env)
			},
		},
		{
			name:     "availability update capacity",
			fixture:  "availability_update_capacity",
			resource: "",
			render: func(w *bytes.Buffer, _ string, env DiffEnvelope) error {
				return RenderDiff(w, "Availability", env)
			},
		},
		{
			name:     "extra update amount",
			fixture:  "extra_update_amount",
			resource: "",
			render: func(w *bytes.Buffer, _ string, env DiffEnvelope) error {
				return RenderDiff(w, "Extra", env)
			},
		},
		{
			name:     "question update label",
			fixture:  "question_update_label",
			resource: "",
			render: func(w *bytes.Buffer, _ string, env DiffEnvelope) error {
				return RenderDiff(w, "Question", env)
			},
		},
		{
			name:     "category update position",
			fixture:  "category_update_position",
			resource: "",
			render: func(w *bytes.Buffer, _ string, env DiffEnvelope) error {
				return RenderDiff(w, "Category", env)
			},
		},
		{
			name:     "guest update passport",
			fixture:  "guest_update_passport",
			resource: "",
			render: func(w *bytes.Buffer, _ string, env DiffEnvelope) error {
				return RenderDiff(w, "Guest", env)
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			env := loadEnvelope(t, tc.fixture+".golden.json")
			var buf bytes.Buffer
			if err := tc.render(&buf, tc.resource, env); err != nil {
				t.Fatalf("render: %v", err)
			}
			got := buf.String()
			expectedPath := filepath.Join("testdata", "diff", tc.fixture+".expected.txt")
			compareGolden(t, expectedPath, got)
		})
	}
}

func TestRenderDiff_GenericArbitraryFields(t *testing.T) {
	env := DiffEnvelope{
		WouldApply: true,
		Diff: DiffPayload{
			Before: map[string]interface{}{
				"id":    "q_99",
				"label": "Old label",
				"order": float64(3),
			},
			After: map[string]interface{}{
				"id":    "q_99",
				"label": "New label",
				"order": float64(5),
			},
		},
	}
	var buf bytes.Buffer
	if err := RenderDiff(&buf, "Question", env); err != nil {
		t.Fatalf("render: %v", err)
	}
	out := buf.String()

	mustContain(t, out, "Dry-run preview for Question q_99 (would_apply: true):")
	mustContain(t, out, "label:")
	mustContain(t, out, `"Old label"`)
	mustContain(t, out, `"New label"`)
	mustContain(t, out, "order:")
	mustContain(t, out, "3")
	mustContain(t, out, "5")
	mustContain(t, out, "Run without --dry-run to apply.")
	// id is unchanged → must NOT show as a diff line
	if strings.Contains(out, "  - id:") {
		t.Errorf("unchanged id field leaked into diff output:\n%s", out)
	}
	// no ANSI when writing to bytes.Buffer
	if strings.Contains(out, "\x1b[") {
		t.Errorf("ANSI escape leaked into non-TTY output:\n%s", out)
	}
}

func TestRenderDiff_EmptyDiff(t *testing.T) {
	env := DiffEnvelope{
		WouldApply: true,
		Diff: DiffPayload{
			Before: map[string]interface{}{"id": "1", "title": "Same"},
			After:  map[string]interface{}{"id": "1", "title": "Same"},
		},
	}
	var buf bytes.Buffer
	if err := RenderDiff(&buf, "Product", env); err != nil {
		t.Fatalf("render: %v", err)
	}
	out := buf.String()
	mustContain(t, out, "(no field changes)")
	mustContain(t, out, "Run without --dry-run to apply.")
}

func TestRenderDiff_WouldApplyFalse(t *testing.T) {
	env := DiffEnvelope{
		WouldApply: false,
		Diff: DiffPayload{
			Before: map[string]interface{}{"id": "5", "status": "draft"},
			After:  map[string]interface{}{"id": "5", "status": "published"},
		},
	}
	var buf bytes.Buffer
	if err := RenderDiff(&buf, "Product", env); err != nil {
		t.Fatalf("render: %v", err)
	}
	out := buf.String()
	mustContain(t, out, "(would_apply: false)")
	// The server sets would_apply=true on every dry run, so this branch is only
	// reachable after a real commit. Telling the user it "will not be applied"
	// there is a lie, and the most dangerous place for it is a committed ticket
	// reissue that already invalidated live QR codes.
	mustContain(t, out, "Committed")
	if strings.Contains(out, "will not be applied") {
		t.Errorf("would_apply=false is the COMMITTED path; must not claim the change was not applied:\n%s", out)
	}
	if strings.Contains(out, "Run without --dry-run") {
		t.Errorf("would_apply=false should not show 'Run without --dry-run' line:\n%s", out)
	}
}

func TestRenderDiff_TTYColorPath(t *testing.T) {
	// Use an os.Pipe; the read end is a *os.File but not a TTY, so the
	// renderer should emit no ANSI codes. This proves the TTY check is
	// gating the colour output (we cannot easily fake a real PTY in a
	// portable unit test).
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	env := DiffEnvelope{
		WouldApply: true,
		Diff: DiffPayload{
			Before: map[string]interface{}{"id": "1", "title": "A"},
			After:  map[string]interface{}{"id": "1", "title": "B"},
		},
	}
	go func() {
		_ = RenderDiff(w, "Product", env)
		w.Close()
	}()
	out, err := readAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("pipe (non-TTY *os.File) produced ANSI escapes:\n%s", out)
	}

	// Sanity check: the colour helper still resolves ANSI when forced
	// on. This locks the colour code constants.
	opts := renderOptions{color: true, resourceType: "Product"}
	line := formatChange(FieldChange{Path: "title", Before: "A", After: "B"}, len("title"), opts)
	if !strings.Contains(line, "\x1b[31m") || !strings.Contains(line, "\x1b[32m") {
		t.Errorf("color=true did not produce red/green ANSI codes: %q", line)
	}
}

func TestRenderDiff_SideEffects(t *testing.T) {
	env := DiffEnvelope{
		WouldApply: true,
		Diff: DiffPayload{
			Before: map[string]interface{}{"id": "1", "status": "active"},
			After:  map[string]interface{}{"id": "1", "status": "void"},
		},
		SideEffects: []SideEffect{
			{Type: "mail", Identifier: "GiftCertVoidedMail", PayloadSummary: "to: alice@example.com"},
			{Type: "stripe", Identifier: "refund:re_xyz", PayloadSummary: "amount: 5000 EUR"},
		},
	}
	var buf bytes.Buffer
	if err := RenderGiftCertificateDiff(&buf, "gc_1", env); err != nil {
		t.Fatalf("render: %v", err)
	}
	out := buf.String()
	mustContain(t, out, "Side effects (would run on apply):")
	mustContain(t, out, "mail GiftCertVoidedMail: to: alice@example.com")
	mustContain(t, out, "stripe refund:re_xyz: amount: 5000 EUR")
}

// A delivery_method flip renders as an unremarkable one-line field change.
// The blast radius only reaches the operator if the sibling ticket_reissue
// block is parsed and printed, so assert it is.
func TestRenderDiff_TicketReissue(t *testing.T) {
	env := DiffEnvelope{
		WouldApply: true,
		Diff: DiffPayload{
			Before: map[string]interface{}{"id": "42", "delivery_method": "VOUCHER"},
			After:  map[string]interface{}{"id": "42", "delivery_method": "TICKET"},
		},
		TicketReissue: &TicketReissue{
			From: "VOUCHER", To: "TICKET", AffectedBookings: 12, CustomersNotified: false,
		},
	}
	var buf bytes.Buffer
	if err := RenderProductDiff(&buf, "42", env); err != nil {
		t.Fatalf("render: %v", err)
	}
	out := buf.String()
	mustContain(t, out, "Ticket reissue: VOUCHER -> TICKET, reissuing tickets for 12 existing booking(s).")
	mustContain(t, out, "NOT notified")
	mustContain(t, out, "--confirm-ticket-reissue")
}

// customers_notified is always false today, but the renderer branches on it.
// If the server ever starts notifying, the "you have to resend" line becomes a
// lie — so it must be tied to the flag, not printed unconditionally.
func TestRenderDiff_TicketReissueCustomersNotified(t *testing.T) {
	env := DiffEnvelope{
		WouldApply: true,
		Diff: DiffPayload{
			Before: map[string]interface{}{"id": "42", "delivery_method": "VOUCHER"},
			After:  map[string]interface{}{"id": "42", "delivery_method": "TICKET"},
		},
		TicketReissue: &TicketReissue{
			From: "VOUCHER", To: "TICKET", AffectedBookings: 3, CustomersNotified: true,
		},
	}
	var buf bytes.Buffer
	if err := RenderProductDiff(&buf, "42", env); err != nil {
		t.Fatalf("render: %v", err)
	}
	out := buf.String()
	mustContain(t, out, "Ticket reissue: VOUCHER -> TICKET, reissuing tickets for 3 existing booking(s).")
	if strings.Contains(out, "NOT notified") {
		t.Errorf("claimed customers are not notified when customers_notified=true:\n%s", out)
	}
}

// affected_bookings 0 means nothing is currently invalidated and the server
// does not require the confirmation, so the renderer must not demand it.
func TestRenderDiff_TicketReissueZeroBookings(t *testing.T) {
	env := DiffEnvelope{
		WouldApply: true,
		Diff: DiffPayload{
			Before: map[string]interface{}{"id": "42", "delivery_method": "VOUCHER"},
			After:  map[string]interface{}{"id": "42", "delivery_method": "TICKET"},
		},
		TicketReissue: &TicketReissue{From: "VOUCHER", To: "TICKET", AffectedBookings: 0},
	}
	var buf bytes.Buffer
	if err := RenderProductDiff(&buf, "42", env); err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(buf.String(), "--confirm-ticket-reissue") {
		t.Errorf("demanded confirmation for 0 affected bookings:\n%s", buf.String())
	}
}

// No ticket_reissue block means the request never moved delivery_method —
// nothing to warn about, and a stray warning here would train operators to
// ignore it.
func TestRenderDiff_NoTicketReissueWhenAbsent(t *testing.T) {
	env := DiffEnvelope{
		WouldApply: true,
		Diff: DiffPayload{
			Before: map[string]interface{}{"id": "42", "title": "Old"},
			After:  map[string]interface{}{"id": "42", "title": "New"},
		},
	}
	var buf bytes.Buffer
	if err := RenderProductDiff(&buf, "42", env); err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(buf.String(), "Ticket reissue") {
		t.Errorf("unexpected reissue block:\n%s", buf.String())
	}
}

func TestFormatMoney(t *testing.T) {
	cases := []struct {
		name     string
		v        interface{}
		currency string
		want     string
	}{
		{"euro 12.00", float64(1200), "EUR", "€ 12.00"},
		{"euro 0.01", float64(1), "EUR", "€ 0.01"},
		{"euro negative", float64(-2599), "EUR", "-€ 25.99"},
		{"jpy whole units", float64(1500), "JPY", "¥ 1500"},
		{"unknown currency", float64(1500), "ZAR", "ZAR 15.00"},
		{"empty currency", float64(1500), "", "15.00"},
		{"int input", int(500), "EUR", "€ 5.00"},
		{"int64 input", int64(500), "EUR", "€ 5.00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := formatMoney(tc.v, tc.currency)
			if !ok {
				t.Fatalf("formatMoney(%v, %q) returned ok=false", tc.v, tc.currency)
			}
			if got != tc.want {
				t.Errorf("formatMoney(%v, %q): got %q, want %q", tc.v, tc.currency, got, tc.want)
			}
		})
	}
}

func TestFormatMoney_NonNumeric(t *testing.T) {
	if _, ok := formatMoney("nope", "EUR"); ok {
		t.Errorf("expected ok=false on non-numeric input")
	}
}

func TestFormatTimestamp(t *testing.T) {
	got, ok := formatTimestamp("2026-04-27T10:30:00Z")
	if !ok || got != "2026-04-27 10:30 UTC" {
		t.Errorf("formatTimestamp: got %q ok=%v, want %q ok=true", got, ok, "2026-04-27 10:30 UTC")
	}
	if _, ok := formatTimestamp("not a timestamp"); ok {
		t.Errorf("expected ok=false on bad timestamp")
	}
	if _, ok := formatTimestamp(123); ok {
		t.Errorf("expected ok=false on non-string input")
	}
}

func loadEnvelope(t *testing.T, name string) DiffEnvelope {
	t.Helper()
	path := filepath.Join("testdata", "diff", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	var env DiffEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	return env
}

func compareGolden(t *testing.T, expectedPath, got string) {
	t.Helper()
	want, err := os.ReadFile(expectedPath)
	if err != nil {
		t.Fatalf("read expected %s: %v", expectedPath, err)
	}
	if string(want) != got {
		t.Errorf("rendered output does not match %s\n--- want ---\n%s\n--- got ---\n%s",
			expectedPath, string(want), got)
	}
}

func mustContain(t *testing.T, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Errorf("output missing %q:\n%s", needle, haystack)
	}
}

// readAll drains a reader to a string. Avoids io.ReadAll just so we
// don't pull in additional imports; the renderer's output is small.
func readAll(r interface{ Read(p []byte) (int, error) }) (string, error) {
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			b.Write(buf[:n])
		}
		if err != nil {
			if err.Error() == "EOF" {
				return b.String(), nil
			}
			return b.String(), err
		}
	}
}

// TestRenderDiff_SurfacesGuestMixWarnings pins the one response field on
// POST /bookings that the operator must act on and that a diff-only render
// dropped.
//
// `guest_mix_warnings` is a SIBLING of `diff`, so a renderer that walked only
// the diff showed nothing — and what it carries is a companion-rule violation
// the booking was allowed ANYWAY (a child with no adult). The dashboard warns
// on screen; the spec's own words for this surface before 1.47.0 are that "the
// rule was waived for every AI caller silently". TicketReissue is parsed into
// the same struct for the identical reason.
//
// Value: protects=a waived companion rule is visible in table output, not only in raw JSON; fails_when=GuestMixWarnings is dropped from DiffEnvelope or stops being rendered, which silently hides a child booked with no adult; why_new=the field is new in this sync and the renderer walked only `diff` and `side_effects`; seam=none
func TestRenderDiff_SurfacesGuestMixWarnings(t *testing.T) {
	env := DiffEnvelope{
		WouldApply: true,
		GuestMixWarnings: []GuestMixWarning{
			{Title: "Child without adult", Message: "A Child must travel with at least 1 Adult."},
		},
	}
	var buf bytes.Buffer
	if err := RenderDiff(&buf, "Booking", env); err != nil {
		t.Fatalf("RenderDiff: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Child without adult", "must travel with at least 1 Adult", "allowed anyway"} {
		if !strings.Contains(out, want) {
			t.Errorf("table output is missing %q — the waived rule is invisible:\n%s", want, out)
		}
	}

	// Absent and empty both mean "nothing to warn about" and must print no
	// heading: an empty array is the documented "the mix satisfies every rule".
	for _, tc := range []struct {
		name string
		env  DiffEnvelope
	}{
		{"absent", DiffEnvelope{WouldApply: true}},
		{"empty", DiffEnvelope{WouldApply: true, GuestMixWarnings: []GuestMixWarning{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			if err := RenderDiff(&b, "Booking", tc.env); err != nil {
				t.Fatalf("RenderDiff: %v", err)
			}
			if strings.Contains(b.String(), "Guest-mix warnings") {
				t.Errorf("printed a warnings heading with no warnings:\n%s", b.String())
			}
		})
	}
}
