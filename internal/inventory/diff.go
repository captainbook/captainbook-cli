// Package inventory contains helpers for the inventory CLI v1 namespace.
//
// This file (diff.go) is Lane D of the parallelization plan: a renderer
// for dry-run mutation responses.
//
// # Diff envelope shape (canonical)
//
// The CLI v1 spec (api/inventory/cli-v1.yaml, schema MutationResult)
// formally types `data.diff` as a single object with `before` and `after`
// sub-objects, each holding the resource state:
//
//	diff:
//	  type: object
//	  properties:
//	    before: { type: object, additionalProperties: true }
//	    after:  { type: object, additionalProperties: true }
//
// We follow that shape verbatim. The renderer derives per-field changes
// by diffing the two maps client-side. If the spec ever evolves to a
// richer representation (e.g. server-side per-field changes with
// metadata) FieldChange below is the natural extension point.
//
// # Output
//
// RenderDiff writes a human-readable, optionally ANSI-coloured before /
// after diff to the supplied writer. ANSI is emitted only when the
// writer is a TTY (detected via mattn/go-isatty); piped or captured
// output gets plain text. JSON output mode is not handled here — the
// runMutation helper (Lane H) pretty-prints the response in that case.
//
// # Tuned vs generic renderers
//
// RenderDiff is generic: any envelope, falls back to fmt.Sprintf("%v",
// value). The five top-blast-radius resources (Product, Booking,
// Discount, GiftCertificate, PricingTier) get tuned renderers that
// order known fields, format Money values as currency, and format ISO
// date-times in a human-readable way.
package inventory

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
)

// DiffEnvelope is the dry-run / commit response payload (spec
// MutationResult schema).
//
// SideEffects is parsed and surfaced as a list at the bottom of the diff;
// full payload-summary detail is emitted to stdout in JSON output mode.
type DiffEnvelope struct {
	WouldApply  bool         `json:"would_apply"`
	Diff        DiffPayload  `json:"diff"`
	SideEffects []SideEffect `json:"side_effects,omitempty"`
	// TicketReissue is present on PATCH /products/{id} — preview and commit
	// alike — only when the request moves `delivery_method`. It is a sibling
	// of `diff`, not a field inside it, so without parsing it here the field
	// flip would render as an ordinary one-line change and the operator would
	// never see how many customers it strands.
	TicketReissue *TicketReissue `json:"ticket_reissue,omitempty"`

	// GuestMixWarnings is present on POST /bookings, preview and commit alike,
	// and is parsed here for exactly the reason TicketReissue is: it is a
	// sibling of `diff`, so a table render that only walked the diff dropped it
	// silently.
	//
	// What it carries is a companion-rule violation the booking was allowed
	// ANYWAY — a child booked with no adult, say. The dashboard warns on
	// screen; this surface did not, so "the rule was waived for every AI caller
	// silently" (spec, 1.47.0). An empty array means the mix satisfies every
	// rule and is distinguishable from the key being absent.
	GuestMixWarnings []GuestMixWarning `json:"guest_mix_warnings,omitempty"`

	// AirbnbGuests is present on the DRY RUN of DELETE /availabilities/{id}
	// (spec 1.74.0) when the departure holds Airbnb bookings, and it is parsed
	// here for the same reason the two above are: it sits beside `diff`, not
	// inside it, so a render that walked only the diff dropped it in silence.
	//
	// Dropping it is worse here than for either sibling. This preview is the
	// ONLY place an operator sees who is about to be cancelled, and the commit
	// it precedes cancels every reservation on the departure through Airbnb,
	// messages all of them, may charge the host under Airbnb's cancellation
	// policy, and cannot be undone. A preview that renders a one-line row
	// deletion and says nothing about four guests is the diff misleading
	// someone about what they are approving.
	AirbnbGuests []AirbnbGuest `json:"airbnb_guests,omitempty"`

	// Totals carries the range counts a bulk dry run puts beside `diff`
	// (`total_matched`, `would_update`, `skip_reasons`, and on
	// `setting=pricing` `total_changed` / `preview_limit` /
	// `preview_truncated`). Same class as the three siblings above, and the
	// worst case of it: on a bulk preview the counts ARE the answer and the
	// diff is at most a sample, so a render that walked only the diff showed a
	// capacity preview as "(no field changes)" beside would_update: 200, and a
	// pricing preview as a bare listing — the one thing spec 1.76.0 says never
	// to read the range from, now that the listing is cut to a byte budget.
	//
	// Not decoded with the rest of the envelope (`json:"-"`), and not by the
	// shared parser at all: only the range commands (bulk-update, bulk-delete,
	// create-rule) attach it, via attachRangeTotals. The key names are not
	// range-specific — `data.notes` is one departure's `departure_spans_days`
	// on a single create and a product's readiness codes on create-bookable —
	// so parsing it everywhere relabelled those as "the whole range".
	Totals *BulkTotals `json:"-"`
}

// BulkTotals is the count half of a bulk dry run. Every field is a pointer or
// a map so that "absent" and "zero" stay apart: would_skip: 0 is a finding,
// while a setting that sends no would_skip at all has nothing to say.
type BulkTotals struct {
	TotalMatched *int64 `json:"total_matched"`
	WouldUpdate  *int64 `json:"would_update"`
	WouldCreate  *int64 `json:"would_create"`
	WouldSkip    *int64 `json:"would_skip"`
	// SkipReasons and Notes are dictionaries of counts on bulk-update and
	// create-rule.
	SkipReasons map[string]int64 `json:"skip_reasons"`
	Notes       map[string]int64 `json:"notes"`

	// setting=pricing only.
	TotalChanged     *int64 `json:"total_changed"`
	PreviewLimit     *int64 `json:"preview_limit"`
	PreviewTruncated *bool  `json:"preview_truncated"`
}

func (t *BulkTotals) empty() bool {
	return t == nil || (t.TotalMatched == nil && t.WouldUpdate == nil && t.WouldCreate == nil &&
		t.WouldSkip == nil && len(t.SkipReasons) == 0 && len(t.Notes) == 0 &&
		t.TotalChanged == nil && t.PreviewLimit == nil && t.PreviewTruncated == nil)
}

// ParseBulkTotals reads the counts off `data` of a response body. It returns
// nil when the body carries none of them, or when they do not decode — a
// count block that fails to parse is dropped, never allowed to fail the diff.
func ParseBulkTotals(body []byte) *BulkTotals {
	var env struct {
		Data BulkTotals `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil
	}
	if env.Data.empty() {
		return nil
	}
	return &env.Data
}

// AirbnbGuest mirrors the spec's AirbnbGuest schema: one Airbnb booking on a
// departure, as the dry run and the 422 refusal both name it.
//
// Status is `pending` or `confirmed`, and the difference matters to the reader
// rather than to the call: a pending Airbnb hold still counts as a booking that
// blocks the delete, which is the part an operator does not expect.
type AirbnbGuest struct {
	BookingID        string `json:"booking_id"`
	AvailabilityID   string `json:"availability_id"`
	Name             string `json:"name"`
	Guests           int64  `json:"guests"`
	ConfirmationCode string `json:"confirmation_code"`
	Status           string `json:"status"`
	AirbnbURL        string `json:"airbnb_url"`
}

// Line renders one guest as a single row, shared by the dry-run preview in this
// file and the AIRBNB_CANCELLATION_REQUIRED refusal in errors.go. One spelling
// rather than two, because the two surfaces describe the same set and an
// operator comparing a preview against the refusal that follows it should not
// have to reconcile two layouts.
func (g AirbnbGuest) Line() string {
	var b strings.Builder
	name := g.Name
	if name == "" {
		name = "(unnamed guest)"
	}
	b.WriteString(name)
	if g.Guests > 0 {
		b.WriteString(fmt.Sprintf(", party of %d", g.Guests))
	}
	if g.Status != "" {
		b.WriteString(" [" + g.Status + "]")
	}
	if g.ConfirmationCode != "" {
		b.WriteString(" " + g.ConfirmationCode)
	}
	// availability= before booking= because it is the ACTIONABLE half. Both
	// surfaces that print this line end in the same instruction — clear the
	// departure with `availabilities delete <id>`, one at a time — and on a
	// product or product-option delete the guests span many departures, so a
	// line naming only the booking leaves the operator to find every <id>
	// somewhere else. It was parsed off the payload and rendered nowhere.
	if g.AvailabilityID != "" {
		b.WriteString(" availability=" + g.AvailabilityID)
	}
	if g.BookingID != "" {
		b.WriteString(" booking=" + g.BookingID)
	}
	if g.AirbnbURL != "" {
		b.WriteString("\n      " + g.AirbnbURL)
	}
	return b.String()
}

// GuestMixWarning mirrors the spec's `guest_mix_warnings[]` sub-object, whose
// item shape is closed on `{title, message}`.
type GuestMixWarning struct {
	Title   string `json:"title"`
	Message string `json:"message"`
}

// TicketReissue mirrors the spec's `ticket_reissue` block: how many bookings
// a `delivery_method` change reissues tickets for, and the standing fact that
// none of those customers are told.
type TicketReissue struct {
	From              string `json:"delivery_method_from"`
	To                string `json:"delivery_method_to"`
	AffectedBookings  int64  `json:"affected_bookings"`
	CustomersNotified bool   `json:"customers_notified"`
}

// DiffPayload mirrors the spec's `diff` sub-object.
type DiffPayload struct {
	Before map[string]interface{} `json:"before"`
	After  map[string]interface{} `json:"after"`
}

// SideEffect mirrors the spec's `side_effects[]` sub-object.
type SideEffect struct {
	Type           string `json:"type"`
	Identifier     string `json:"identifier"`
	PayloadSummary string `json:"payload_summary"`
}

// FieldChange is the derived per-field change after diffing Before vs
// After. Created represents a field that was absent in Before; Removed
// represents a field that was absent in After.
type FieldChange struct {
	Path    string
	Before  interface{}
	After   interface{}
	Created bool // field was absent in Before
	Removed bool // field was absent in After
}

// renderOptions controls the formatting passes; the public Render APIs
// configure these from the writer + resource type.
type renderOptions struct {
	color           bool
	resourceType    string
	resourceID      string
	moneyFields     map[string]bool // field name → treat value as Money (minor units)
	timestampFields map[string]bool // field name → treat value as ISO date-time
	fieldOrder      []string        // preferred render order (tuned renderers)
	currency        string          // tenant currency hint (USD, EUR, …) when known
}

const (
	ansiReset  = "\x1b[0m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiDim    = "\x1b[2m"
)

// RenderDiff writes a generic dry-run diff. resourceType is used in the
// header (e.g. "Product", "ProductOption"). It performs no money or
// timestamp formatting beyond fmt.Sprintf.
func RenderDiff(w io.Writer, resourceType string, env DiffEnvelope) error {
	opts := renderOptions{
		color:        isWriterTTY(w),
		resourceType: resourceType,
		resourceID:   extractID(env.Diff),
	}
	return renderDiff(w, env, opts)
}

// diffFieldTuning is what makes a tuned renderer tuned: which fields carry
// Money (so they render as currency rather than as minor units), which carry an
// ISO instant (so they render as a readable date), and the order the reader
// wants them in.
//
// Kept as data rather than inline in each renderer so that there is ONE
// declaration of it. TestSpecDrift_TunedRendererFieldsExistInSpec reads this
// table and the vendored spec; a copy of these names in the test would be a
// second statement of the mapping, free to drift from the one the CLI renders
// with — which is the failure mode the whole drift suite exists to close.
type diffFieldTuning struct {
	money      map[string]bool // field name → treat value as Money (minor units)
	timestamps map[string]bool // field name → treat value as an ISO date-time
	order      []string        // render order; anything unlisted falls to the end
}

// tunedDiffFields is keyed by the resource type each Render*Diff declares,
// which is also the name of the response schema in api/inventory/cli-v1.yaml.
// That shared name is what lets the drift test resolve one against the other.
var tunedDiffFields = map[string]diffFieldTuning{
	"Product": {
		money:      set("from_price"),
		timestamps: set("created_at", "updated_at", "deleted_at"),
		// Not every property is listed — an unlisted one still renders, just
		// at the end — but every one listed is a property the API emits.
		// `slug` and `published_at` sat here until the response-side drift
		// test went in; neither has ever been in the Product schema.
		order: []string{
			"title", "status", "schedule_type", "from_price",
			"currency", "capacity", "cancellation_policy", "category_ids",
			"timezone", "description",
			"created_at", "updated_at", "deleted_at",
		},
	},
	"Booking": {
		money: set(
			"total_amount", "paid_amount", "refunded_amount",
			"discount_total",
		),
		timestamps: set(
			"starts_at", "ends_at", "held_until", "confirmed_at",
			"expires_at", "cancelled_at", "created_at", "updated_at",
			"deleted_at",
		),
		order: []string{
			"booking_status", "reference", "starts_at", "ends_at",
			"total_amount", "paid_amount", "refunded_amount",
			"discount_total", "applied_discount_ids",
			"confirmed_at", "cancelled_at", "expires_at", "held_until",
			"created_at", "updated_at", "deleted_at",
		},
	},
	"Discount": {
		money: set("discounted_price"),
		timestamps: set(
			"start_date", "end_date", "validity_start", "validity_end",
			"created_at", "updated_at", "deleted_at",
		),
		order: []string{
			"code", "product_option_id", "discount_pct",
			"discounted_price", "nb_offers", "auto_apply",
			"start_date", "end_date", "validity_start", "validity_end",
			"discount_text", "discount_image",
			"created_at", "updated_at", "deleted_at",
		},
	},
	"GiftCertificate": {
		money: set("amount", "remaining_amount"),
		// deliver_at and delivered_at are ISO instants like the rest (spec
		// 1.66.0). Left out of this set they would render raw beside four
		// formatted siblings, which reads as a different kind of value.
		timestamps: set(
			"valid_from", "expires_at", "deliver_at", "delivered_at",
			"issued_at", "deleted_at",
		),
		// Delivery sits with the dates it is read against: a scheduled cert is
		// judged by deliver_at against expires_at, and delivered_at is the
		// answer to "did it actually go". recipient_customer_id follows the
		// recipient it identifies.
		order: []string{
			"code", "status", "recipient_name", "recipient_email",
			"recipient_customer_id",
			"amount", "remaining_amount", "currency",
			"valid_from", "expires_at", "deliver_at", "delivered_at",
			"issued_at",
			"void_reason", "deleted_at",
		},
	},
	"PricingTier": {
		// `default_amount` is the catalogue price, present only on an
		// availability-scoped read — and it is the number `amount` is compared
		// AGAINST to spot an override, so rendering one as currency and the
		// other as minor units would make the comparison unreadable.
		money:      set("amount", "default_amount"),
		timestamps: set("deleted_at"),
		// `name`, `product_option_id` and `availability_id` were here and are
		// not in the response at all: the first two are request-side legacy
		// aliases the controller ignores (they belong to the parent
		// PricingCategory), and the third is a REQUEST scope, not a column.
		// A tier is a headcount band and a fare, so that is what it renders.
		order: []string{
			"pricing_category_id", "min", "max",
			"amount", "default_amount", "is_override", "currency",
			"deleted_at",
		},
	},
}

// tunedOptions builds the render options for one tuned resource. The caller
// adds the currency hint where its resource carries one.
func tunedOptions(w io.Writer, resourceType, resourceID string) renderOptions {
	tuning := tunedDiffFields[resourceType]
	return renderOptions{
		color:           isWriterTTY(w),
		resourceType:    resourceType,
		resourceID:      resourceID,
		moneyFields:     tuning.money,
		timestampFields: tuning.timestamps,
		fieldOrder:      tuning.order,
	}
}

// RenderProductDiff renders a Product dry-run with money/timestamp
// tuning and a deliberate field order.
func RenderProductDiff(w io.Writer, productID string, env DiffEnvelope) error {
	opts := tunedOptions(w, "Product", productID)
	opts.currency = extractStr(env.Diff, "currency")
	return renderDiff(w, env, opts)
}

// RenderBookingDiff renders a Booking dry-run with money/timestamp
// tuning.
func RenderBookingDiff(w io.Writer, bookingID string, env DiffEnvelope) error {
	opts := tunedOptions(w, "Booking", bookingID)
	opts.currency = extractStr(env.Diff, "currency")
	return renderDiff(w, env, opts)
}

// RenderDiscountDiff renders a Discount dry-run.
//
// No currency hint: the Discount schema has no currency field to read one from,
// so formatMoney falls back to the bare minor-unit amount.
func RenderDiscountDiff(w io.Writer, discountID string, env DiffEnvelope) error {
	return renderDiff(w, env, tunedOptions(w, "Discount", discountID))
}

// RenderGiftCertificateDiff renders a GiftCertificate dry-run.
func RenderGiftCertificateDiff(w io.Writer, giftCertID string, env DiffEnvelope) error {
	opts := tunedOptions(w, "GiftCertificate", giftCertID)
	opts.currency = extractStr(env.Diff, "currency")
	return renderDiff(w, env, opts)
}

// RenderPricingTierDiff renders a PricingTier dry-run.
func RenderPricingTierDiff(w io.Writer, tierID string, env DiffEnvelope) error {
	opts := tunedOptions(w, "PricingTier", tierID)
	opts.currency = extractStr(env.Diff, "currency")
	return renderDiff(w, env, opts)
}

// renderDiff is the shared implementation. All public Render*Diff funcs
// configure opts and dispatch here.
func renderDiff(w io.Writer, env DiffEnvelope, opts renderOptions) error {
	header := buildHeader(opts.resourceType, opts.resourceID, env.WouldApply)
	if _, err := io.WriteString(w, header); err != nil {
		return err
	}

	changes := diffMaps(env.Diff.Before, env.Diff.After)
	if len(changes) == 0 {
		// A bulk preview carries no per-row diff on every setting but pricing,
		// so "(no field changes)" there sat directly above would_update: 200.
		empty := "  (no field changes)"
		if !env.Totals.empty() {
			empty = "  (this preview lists no per-row changes; read the totals below)"
		}
		if _, err := fmt.Fprintln(w, empty); err != nil {
			return err
		}
	} else {
		ordered := orderChanges(changes, opts.fieldOrder)
		pathWidth := longestPath(ordered)
		for _, ch := range ordered {
			line := formatChange(ch, pathWidth, opts)
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}

	if !env.Totals.empty() {
		if err := renderBulkTotals(w, env.Totals); err != nil {
			return err
		}
	}

	// Before side effects: this is the one thing on a product diff that
	// destroys something the customer already holds, so it must not be read
	// as just another row.
	if tr := env.TicketReissue; tr != nil {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "Ticket reissue: %s -> %s, reissuing tickets for %d existing booking(s).\n",
			tr.From, tr.To, tr.AffectedBookings); err != nil {
			return err
		}
		if !tr.CustomersNotified {
			if _, err := fmt.Fprintln(w, "  Those customers' existing tickets or vouchers stop scanning, and they are NOT notified — you have to resend."); err != nil {
				return err
			}
		}
		if env.WouldApply && tr.AffectedBookings > 0 {
			if _, err := fmt.Fprintln(w, "  Applying this requires --confirm-ticket-reissue."); err != nil {
				return err
			}
		}
	}

	if len(env.GuestMixWarnings) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		// Named as a waiver, not a validation error: the booking IS allowed and
		// the operator has to decide whether to let it stand.
		if _, err := fmt.Fprintln(w, "Guest-mix warnings (the booking was allowed anyway):"); err != nil {
			return err
		}
		for _, gw := range env.GuestMixWarnings {
			if _, err := fmt.Fprintf(w, "  ! %s: %s\n", gw.Title, gw.Message); err != nil {
				return err
			}
		}
	}

	if len(env.AirbnbGuests) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		// Phrased as what the commit DOES, not as what the departure holds. A
		// heading reading "Airbnb bookings on this departure" is information;
		// this one is the decision the operator is about to take.
		//
		// Tense follows would_apply, as the side-effects label below does.
		// Today only the preview can reach this — the commit answers 204 with
		// no envelope at all — but "applying this cancels" on a cancellation
		// that already happened would be the one reading an operator must not
		// get, so the branch is written rather than assumed away.
		headline := "Airbnb: applying this cancels %d reservation(s) on Airbnb, messages every guest, and cannot be undone:\n"
		if !env.WouldApply {
			headline = "Airbnb: this cancelled %d reservation(s) on Airbnb and messaged every guest. It cannot be undone:\n"
		}
		if _, err := fmt.Fprintf(w, headline, len(env.AirbnbGuests)); err != nil {
			return err
		}
		for _, g := range env.AirbnbGuests {
			if _, err := fmt.Fprintf(w, "  ! %s\n", g.Line()); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w, "  Airbnb refunds these guests, no payment provider here does, and Airbnb may charge you under its host cancellation policy."); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(w, "  A guest shown as pending is an Airbnb hold Airbnb has not confirmed; it is cancelled too."); err != nil {
			return err
		}
	}

	if len(env.SideEffects) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		label := "Side effects (would run on apply):"
		if !env.WouldApply {
			label = "Side effects:"
		}
		if _, err := fmt.Fprintln(w, label); err != nil {
			return err
		}
		for _, se := range env.SideEffects {
			if _, err := fmt.Fprintf(w, "  - %s %s: %s\n", se.Type, se.Identifier, se.PayloadSummary); err != nil {
				return err
			}
		}
	}

	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}
	if env.WouldApply {
		_, err := fmt.Fprintln(w, "Run without --dry-run to apply.")
		return err
	}
	// would_apply is true for EVERY dry run (the server sets it unconditionally
	// on that path), so this branch is reachable only on a committed mutation —
	// where the server also ships an optional before/after diff. The old wording
	// read false as "the preview was refused" and told the user the change would
	// not be applied, which is exactly backwards on the one path that gets here:
	// it already was.
	_, err := fmt.Fprintln(w, "Committed (would_apply=false): this is the applied change, not a preview.")
	return err
}

// renderBulkTotals writes the count half of a bulk dry run.
//
// The heading says what the counts cover because the listing above them does
// not: on setting=pricing the diff is a sample cut to a byte budget (spec
// 1.76.0), so its length is a property of how many price tiers the payload
// writes, not of the range. total_changed is labelled as not refusal-aware
// because the spec is emphatic that it still counts a slot the write will
// refuse — "would change price" next to "would update" otherwise reads as one
// number said twice.
func renderBulkTotals(w io.Writer, t *BulkTotals) error {
	var b strings.Builder
	b.WriteString("\nTotals (the whole range, not just the rows listed above):\n")
	line := func(label string, v *int64) {
		if v != nil {
			fmt.Fprintf(&b, "  %-15s %d\n", label+":", *v)
		}
	}
	dict := func(label string, m map[string]int64) {
		if len(m) == 0 {
			return
		}
		fmt.Fprintf(&b, "  %s\n", label+":")
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "    %s: %d\n", k, m[k])
		}
	}
	line("matched", t.TotalMatched)
	line("would update", t.WouldUpdate)
	line("would create", t.WouldCreate)
	line("would skip", t.WouldSkip)
	dict("skip reasons", t.SkipReasons)
	dict("notes (changing anyway)", t.Notes)
	if t.TotalChanged != nil {
		fmt.Fprintf(&b, "  %-15s %d (not refusal-aware: may include slots counted under would skip)\n",
			"price changes:", *t.TotalChanged)
	}
	if t.PreviewTruncated != nil && *t.PreviewTruncated {
		listed := "only part of the range"
		if t.PreviewLimit != nil {
			listed = fmt.Sprintf("%d slot(s)", *t.PreviewLimit)
			if t.TotalMatched != nil {
				listed = fmt.Sprintf("%d of %d matched slot(s)", *t.PreviewLimit, *t.TotalMatched)
			}
		}
		fmt.Fprintf(&b, "  Listing cut: the rows above show %s. It is cut to a size budget, so the more price tiers you write the fewer it shows; never read the range from its length.\n", listed)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func buildHeader(resourceType, resourceID string, wouldApply bool) string {
	var b strings.Builder
	b.WriteString("Dry-run preview")
	if resourceType != "" {
		b.WriteString(" for ")
		b.WriteString(resourceType)
	}
	if resourceID != "" {
		b.WriteString(" ")
		b.WriteString(resourceID)
	}
	b.WriteString(" (would_apply: ")
	if wouldApply {
		b.WriteString("true")
	} else {
		b.WriteString("false")
	}
	b.WriteString("):\n\n")
	return b.String()
}

// diffMaps returns the set of FieldChange entries between before and
// after. Keys present in both with deeply-equal values are skipped, as
// are fields that are null in a unilateral create/remove (no point
// telling the user "X was created with value null").
func diffMaps(before, after map[string]interface{}) []FieldChange {
	keys := map[string]struct{}{}
	for k := range before {
		keys[k] = struct{}{}
	}
	for k := range after {
		keys[k] = struct{}{}
	}
	out := make([]FieldChange, 0, len(keys))
	for k := range keys {
		bv, bok := before[k]
		av, aok := after[k]
		switch {
		case bok && aok:
			if reflect.DeepEqual(bv, av) {
				continue
			}
			out = append(out, FieldChange{Path: k, Before: bv, After: av})
		case bok:
			if bv == nil {
				continue
			}
			out = append(out, FieldChange{Path: k, Before: bv, Removed: true})
		case aok:
			if av == nil {
				continue
			}
			out = append(out, FieldChange{Path: k, After: av, Created: true})
		}
	}
	return out
}

// orderChanges sorts changes by the configured fieldOrder; unlisted
// fields fall to the end in alphabetical order. With no order, the
// caller gets a stable alphabetical sort.
func orderChanges(changes []FieldChange, order []string) []FieldChange {
	if len(order) == 0 {
		sort.Slice(changes, func(i, j int) bool {
			return changes[i].Path < changes[j].Path
		})
		return changes
	}
	rank := make(map[string]int, len(order))
	for i, k := range order {
		rank[k] = i
	}
	sort.SliceStable(changes, func(i, j int) bool {
		ri, oki := rank[changes[i].Path]
		rj, okj := rank[changes[j].Path]
		switch {
		case oki && okj:
			return ri < rj
		case oki:
			return true
		case okj:
			return false
		default:
			return changes[i].Path < changes[j].Path
		}
	})
	return changes
}

func longestPath(changes []FieldChange) int {
	n := 0
	for _, c := range changes {
		if len(c.Path) > n {
			n = len(c.Path)
		}
	}
	return n
}

// formatChange renders a single FieldChange line.
func formatChange(c FieldChange, pathWidth int, opts renderOptions) string {
	pathField := c.Path + ":"
	// pad path to align values across rows
	if pathWidth+1 > len(pathField) {
		pathField = pathField + strings.Repeat(" ", pathWidth+1-len(pathField))
	}
	var pathRendered string
	if opts.color {
		pathRendered = ansiYellow + pathField + ansiReset
	} else {
		pathRendered = pathField
	}

	beforeStr := formatValue(c.Before, c.Path, opts)
	afterStr := formatValue(c.After, c.Path, opts)
	if c.Created {
		beforeStr = "(unset)"
	}
	if c.Removed {
		afterStr = "(unset)"
	}

	var beforeRendered, afterRendered, arrow string
	if opts.color {
		beforeRendered = ansiRed + beforeStr + ansiReset
		afterRendered = ansiGreen + afterStr + ansiReset
		arrow = ansiDim + "→" + ansiReset
	} else {
		beforeRendered = beforeStr
		afterRendered = afterStr
		arrow = "→"
	}

	return fmt.Sprintf("  - %s  %s  %s  %s", pathRendered, beforeRendered, arrow, afterRendered)
}

// formatValue renders one of {Before, After}. Money/timestamp formatting
// is opt-in via opts.
func formatValue(v interface{}, path string, opts renderOptions) string {
	if v == nil {
		return "(unset)"
	}
	if opts.moneyFields[path] {
		if s, ok := formatMoney(v, opts.currency); ok {
			return s
		}
	}
	if opts.timestampFields[path] {
		if s, ok := formatTimestamp(v); ok {
			return s
		}
	}
	switch t := v.(type) {
	case string:
		return strconv.Quote(t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		// json.Unmarshal puts all numbers in float64. Render integer
		// values without a trailing decimal.
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case []interface{}:
		parts := make([]string, len(t))
		for i, x := range t {
			parts[i] = formatValue(x, "", renderOptions{})
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]interface{}:
		// Inline rendering for nested objects: fall back to compact JSON
		// so we never surprise the user with a multi-line dump in the
		// middle of a flat field list.
		b, err := json.Marshal(t)
		if err == nil {
			return string(b)
		}
		return fmt.Sprintf("%v", t)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// formatMoney accepts a Money value (integer minor units, per spec) and
// renders it with a leading currency symbol when known. Returns ok=false
// when v is not a numeric type.
func formatMoney(v interface{}, currency string) (string, bool) {
	var minor int64
	switch t := v.(type) {
	case float64:
		if t != float64(int64(t)) {
			// non-integer money — render to 2 decimals as a generic
			// fallback rather than truncating.
			return formatMoneyDecimal(t, currency), true
		}
		minor = int64(t)
	case int:
		minor = int64(t)
	case int64:
		minor = t
	case json.Number:
		i, err := t.Int64()
		if err != nil {
			return "", false
		}
		minor = i
	default:
		return "", false
	}
	prefix := currencyPrefix(currency)
	if zeroDecimal(currency) {
		return fmt.Sprintf("%s%d", prefix, minor), true
	}
	// 2-decimal currency
	neg := minor < 0
	if neg {
		minor = -minor
	}
	major := minor / 100
	fract := minor % 100
	sign := ""
	if neg {
		sign = "-"
	}
	return fmt.Sprintf("%s%s%d.%02d", sign, prefix, major, fract), true
}

func formatMoneyDecimal(f float64, currency string) string {
	prefix := currencyPrefix(currency)
	return fmt.Sprintf("%s%.2f", prefix, f/100)
}

// currencyPrefix returns a short display prefix for a known ISO 4217
// currency code; an unknown code yields "<CODE> " and an empty code
// yields the empty string.
func currencyPrefix(code string) string {
	switch strings.ToUpper(code) {
	case "EUR":
		return "€ "
	case "USD":
		return "$ "
	case "GBP":
		return "£ "
	case "JPY":
		return "¥ "
	case "":
		return ""
	default:
		return strings.ToUpper(code) + " "
	}
}

// zeroDecimal lists Stripe-style zero-decimal currencies. The CLI v1 spec
// notes "whole units for JPY/HUF/etc"; we cover those plus a few others
// the upstream Stripe API treats the same way.
func zeroDecimal(code string) bool {
	switch strings.ToUpper(code) {
	case "JPY", "HUF", "KRW", "VND", "CLP", "ISK":
		return true
	default:
		return false
	}
}

// formatTimestamp renders an RFC3339 string as
// "YYYY-MM-DD HH:MM UTC". Returns ok=false on parse failure so the caller
// falls back to %v.
func formatTimestamp(v interface{}) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return "", false
	}
	return t.UTC().Format("2006-01-02 15:04 UTC"), true
}

// extractID looks for a likely identifier in env.Diff.After (preferred)
// or Before.
func extractID(d DiffPayload) string {
	for _, src := range []map[string]interface{}{d.After, d.Before} {
		if src == nil {
			continue
		}
		if v, ok := src["id"]; ok {
			return fmt.Sprintf("%v", v)
		}
	}
	return ""
}

// extractStr returns the string value at key from After or Before, "" if
// missing or non-string.
func extractStr(d DiffPayload, key string) string {
	for _, src := range []map[string]interface{}{d.After, d.Before} {
		if src == nil {
			continue
		}
		if v, ok := src[key]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func set(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// isWriterTTY returns true when w is an *os.File pointing at a terminal.
// Other writer types (bytes.Buffer, pipes, …) always yield false.
func isWriterTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}
