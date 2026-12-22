package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
	"github.com/captainbook/captainbook-cli/internal/inventory/gen"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"github.com/spf13/cobra"
)

// Shared date-range flag descriptions. The Availability list / bulk-delete
// / bulk-update endpoints all use a half-open `[from, to)` window per the
// CLI v1 spec — `from` inclusive, `to` exclusive. Operators have shipped
// duplicate boundary-day slots by reading `--to` as inclusive, so every
// flag that takes one of these dates points at the same string.
const (
	availFromDesc = "Date range start, inclusive (YYYY-MM-DD). Range is half-open [from, to)."
	availToDesc   = "Date range end, exclusive (YYYY-MM-DD). Range is half-open [from, to)."
)

// availabilityIDsDesc is the `--availability-ids` flag description shared by
// bulk-update and bulk-delete. Both endpoints mean the same thing by it, and
// the sentence operators actually need — reach for ids whenever the request
// contains an exception — is the one the spec repeats on both.
// availabilityIDsMaxItems mirrors the spec's `maxItems` on the
// `availability_ids` array of both bulk endpoints. Named for the same reason
// companionsMaxItems is: the cap appears in the gate, in the refusal message
// and in the flag description, and a spec bump must not be able to move one
// without the others — so every one of those three reads it from here.
const availabilityIDsMaxItems = 1000

// availabilityIDsDesc is the `--availability-ids` flag description shared by
// bulk-update and bulk-delete. Both endpoints mean the same thing by it, and
// the sentence operators actually need — reach for ids whenever the request
// contains an exception — is the one the spec repeats on both.
var availabilityIDsDesc = fmt.Sprintf("The exact departures to act on, comma-separated (max %d; may span product options, ",
	availabilityIDsMaxItems) +
	"except on bulk-update pricing, which refuses a list spanning more than one option). " +
	"Mutually exclusive with --product-option-id/--from/--to. Use this whenever the request has an " +
	"exception in it: \"delete the duplicates that rule just created, keep the ones that were already " +
	"there\" cannot be written as a date range, because old and new sit on the same option inside the " +
	"same dates"

// productOptionScopeDesc is the `--product-option-id` description for the two
// bulk endpoints, where the flag is one third of the range scope rather than a
// standalone filter.
const productOptionScopeDesc = "Target product option ID (with --from/--to)"

// availabilityScopeFlags are the scoping flags shared by
// /availabilities/bulk-update and /availabilities/bulk-delete. Neither
// endpoint can mark any of them Required at the cobra level: the spec
// requires exactly ONE of the two scopes, which cobra cannot express.
// resolveAvailabilityScope enforces it instead.
//
// Takes no parameters on purpose. An earlier spelling passed the
// product-option description in, and both call sites filled it with the same
// literal — which is the duplicated string the extraction existed to remove,
// reintroduced one level up, where the next edit to one endpoint's help text
// would silently diverge the two.
func availabilityScopeFlags() []FlagDef {
	return []FlagDef{
		{Name: "from", Type: "string", Description: availFromDesc},
		{Name: "to", Type: "string", Description: availToDesc},
		{Name: "product-option-id", Type: "string", Description: productOptionScopeDesc},
		{Name: "availability-ids", Type: "intSlice", Description: availabilityIDsDesc},
	}
}

// parseAvailabilityRange parses and validates the date-range scope shared by
// /availabilities/bulk-update and /availabilities/bulk-delete.
//
// `to` is EXCLUSIVE and must be strictly after `from` on BOTH endpoints. The
// schemas say so only for bulk-update, which is how an earlier version of this
// file came to apply the gate on one endpoint and argue, in a comment, that
// the other deliberately had no such rule. The spec's changelog is explicit
// that it does — cli-v1.yaml, the 1.22.0 entry:
//
//	POST /availabilities/bulk-delete also refuses `from` equal to `to` with a
//	422, matching /availabilities/bulk-update. `to` is EXCLUSIVE on both, so
//	that range matched nothing and the delete answered 200 with
//	total_deleted: 0 — success, having removed nothing.
//
// So the equal-dates call was never "a request the server accepts": it is a
// 422, and the reason it is refused there is the reason it must be refused
// here — on a destructive endpoint, a typo that answers 200 having deleted
// nothing is the worst available outcome. One shared parser means the two
// endpoints cannot drift on it again.
func parseAvailabilityRange(args RunArgs) (from, to openapi_types.Date, err error) {
	from, err = parseDate(args.FlagString("from"))
	if err != nil {
		return from, to, fmt.Errorf("--from: %w", err)
	}
	to, err = parseDate(args.FlagString("to"))
	if err != nil {
		return from, to, fmt.Errorf("--to: %w", err)
	}
	if !to.Time.After(from.Time) {
		return from, to, fmt.Errorf("--to must be strictly after --from (the range is half-open, so one day means --to = the NEXT day)")
	}
	return from, to, nil
}

// resolveAvailabilityScope enforces the "exactly one scope" rule that
// /availabilities/bulk-update (since spec 1.19.0) and
// /availabilities/bulk-delete (since 1.32.0) share: either
// `availability_ids`, or `product_option_id` + `from` + `to`. Sending both
// is a 422 server-side and sending neither is a 422; these gates mirror
// those refusals rather than spending a round trip to discover them.
//
// It returns the validated id list and whether the id scope is in force; the
// range branch is parsed by parseAvailabilityRange, which both endpoints share
// because both document the same half-open rule.
//
// Extracted rather than copied because the copy is where this kind of gate
// goes wrong: the --product-id/--availability-id exclusion in
// pricing_tiers.go read two int flags with FlagString and could never fire,
// with the compiler, both drift directions and the whole suite green.
func resolveAvailabilityScope(args RunArgs) (ids []int, useIDs bool, err error) {
	idsSet := args.FlagSet("availability-ids")
	rangeFlags := []string{"product-option-id", "from", "to"}
	var rangeGiven []string
	for _, f := range rangeFlags {
		if args.FlagSet(f) {
			rangeGiven = append(rangeGiven, "--"+f)
		}
	}
	switch {
	case idsSet && len(rangeGiven) > 0:
		return nil, false, fmt.Errorf("--availability-ids is mutually exclusive with %s: pass one scope or the other, not both",
			strings.Join(rangeGiven, ", "))
	case !idsSet && len(rangeGiven) == 0:
		return nil, false, fmt.Errorf("one scope is required: either --availability-ids, or all of --product-option-id, --from and --to")
	case !idsSet && len(rangeGiven) < len(rangeFlags):
		return nil, false, fmt.Errorf("the date-range scope needs all of --product-option-id, --from and --to (got %s)",
			strings.Join(rangeGiven, ", "))
	}
	if !idsSet {
		return nil, false, nil
	}
	ids, ok := args.Flags["availability-ids"].([]int)
	if !ok {
		// The flag is declared intSlice, so this cannot happen today. Without
		// the check a future type change would leave ids nil and surface as
		// "at least one id is required", sending the reader at the operator's
		// input instead of the declaration that changed.
		return nil, false, fmt.Errorf("--availability-ids: internal type error: "+
			"expected []int from the intSlice flag, got %T", args.Flags["availability-ids"])
	}
	// The cap matches the job's chunk size; the server answers 422 above it.
	// An id that does not resolve is also a 422 naming it rather than a
	// silently narrowed list, so there is nothing to filter here.
	if len(ids) == 0 {
		return nil, false, fmt.Errorf("--availability-ids: at least one id is required")
	}
	if len(ids) > availabilityIDsMaxItems {
		return nil, false, fmt.Errorf("--availability-ids: %d ids exceeds the %d cap; a longer list is a date range wearing the wrong shape",
			len(ids), availabilityIDsMaxItems)
	}
	for _, id := range ids {
		if id < 1 {
			return nil, false, fmt.Errorf("--availability-ids: %d is not a valid availability id (must be >= 1)", id)
		}
	}
	return ids, true, nil
}

// availabilitiesCmd builds the `inventory availabilities` subtree. Most
// resources are bound via bindCommands(); availabilities is special
// because of D38: bulk-update is split into 5 per-setting subcommands
// (capacity, booking-status, pricing, start-time, end-time), each typed
// cleanly. We hand-build the parent here and nest list/get/update + the
// `bulk-update` sub-tree under it.
func availabilitiesCmd(runner *Runner) *cobra.Command {
	parent := &cobra.Command{
		Use:   "availabilities",
		Short: "Manage availabilities (slots / sessions)",
	}
	bindCommands(parent, availabilitiesDefs(), runner)
	parent.AddCommand(bulkUpdateCmd(runner))
	bindCommands(parent, []CommandDef{bulkDeleteDef()}, runner)
	return parent
}

// bulkDeleteDef is the synchronous `availabilities bulk-delete` command.
// Mirrors the bulk-update filter shape — as of spec 1.32.0 that includes
// BOTH of its scopes, `availability_ids` as well as product_option_id +
// half-open [from, to) — but the response carries `total_deleted` directly:
// there's no async job, no stderr signal, no polling. 409
// AVAILABILITY_HAS_CONFIRMED_BOOKING aborts the entire request before any
// row is touched.
func bulkDeleteDef() CommandDef {
	return CommandDef{
		Use: "bulk-delete", Short: "Bulk soft-delete availabilities, by id or across a date range (synchronous)",
		Kind: KindMutation, Verb: "POST", Path: "/availabilities/bulk-delete",
		Ability: invpkg.Write, DryRunMode: DryRunBody,
		Long: "Soft-deletes departures, either the exact rows named by --availability-ids " +
			fmt.Sprintf("(up to %d, which may span product options) or every availability of one ", availabilityIDsMaxItems) +
			"product option in [from, to). Exactly one scope; sending both is a 422. " +
			"Synchronous — response carries `total_deleted`. 409 " +
			"AVAILABILITY_HAS_CONFIRMED_BOOKING is returned if any matched row has " +
			"a confirmed Booking attached (entire request rejected, no rows touched); " +
			"`error.details.total_blocked` + `sample_availability_ids` (up to 20) " +
			"identify the blockers. The confirmed-booking precheck runs even on " +
			"--dry-run.\n\n" +
			"Replacing a schedule? Delete BEFORE you create, never after. " +
			"`availabilities create-rule` is asynchronous (202, then a worker writes the " +
			"rows) while this is synchronous, so a range-scoped delete issued after the " +
			"rule takes the corrected departures too if the worker has already run — a " +
			"coin toss on queue latency with an empty season as one outcome. The id scope " +
			"is immune: ids name rows that exist now, so they cannot reach a departure the " +
			"worker has not written yet.\n\n" +
			"AIRBNB. Refused 422 AIRBNB_CANCELLATION_REQUIRED while ANY matched departure " +
			"holds an Airbnb booking (a pending Airbnb hold counts), and no rows are " +
			"deleted. Airbnb cancellations go through Airbnb first and this endpoint never " +
			"calls it in bulk: delete those departures one at a time with `availabilities " +
			"delete <id> --airbnb-reason <reason> --airbnb-message <text>`, or send the list " +
			"again without them. `error.details.airbnb_guests` names each guest and the " +
			"departure they are on.",
		Flags: availabilityScopeFlags(),
		// D20: the scope decides exactly how many departures one call
		// destroys, which is the largest blast radius in this command tree.
		// The audit keeps only body_sha256, so omitting --availability-ids
		// would leave an incident responder unable to tell which departures
		// were deleted.
		ForensicFields: []string{"product-option-id", "from", "to", "availability-ids"},
		Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
			ids, useIDs, err := resolveAvailabilityScope(args)
			if err != nil {
				return nil, err
			}
			// Mirror bulk-update: start with --data (if any) as the base,
			// then overlay typed fields. Typed flags always WIN so the
			// body shape stays correct even if --data tries to override
			// them.
			body := map[string]any{}
			if len(args.RawData) > 0 {
				if err := json.Unmarshal(args.RawData, &body); err != nil {
					return nil, fmt.Errorf("--data: invalid JSON: %w", err)
				}
			}
			if useIDs {
				body["availability_ids"] = ids
				// The scopes are mutually exclusive on the wire, so a --data
				// blob carrying the other one would turn an id-scoped call
				// into a 422. Typed flags win: drop it.
				delete(body, "product_option_id")
				delete(body, "from")
				delete(body, "to")
			} else {
				from, to, rerr := parseAvailabilityRange(args)
				if rerr != nil {
					return nil, rerr
				}
				body["product_option_id"] = args.FlagString("product-option-id")
				body["from"] = from.Format("2006-01-02")
				body["to"] = to.Format("2006-01-02")
				delete(body, "availability_ids")
			}
			if args.DryRun {
				body["dry_run"] = true
			}
			raw, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			resp, err := r.Client.BulkDeleteAvailabilitiesWithBodyWithResponse(ctx, &gen.BulkDeleteAvailabilitiesParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(raw))
			if err != nil {
				return &RunResult{WireBody: raw}, err
			}
			res, perr := ParseGenResponse(resp.Body, resp.HTTPResponse, "Availability", "")
			attachRangeTotals(res, resp.Body)
			if res != nil {
				res.WireBody = raw
				// A delete that matched nothing answers 200, and on a
				// destructive command "success" and "did nothing" must not
				// look the same.
				//
				// This covers a WELL-FORMED scope that found nothing left to
				// delete — rows already removed, or a correct range that is
				// not the one the operator meant. The empty-range typo cannot
				// reach here: parseAvailabilityRange refuses `from >= to`
				// before the request, because the server 422s it too (see that
				// function for the spec citation). stdout stays the data
				// contract, so the line goes to stderr.
				// dry-run comes off the assembled body, not args.DryRun —
				// see bulkDeleteNoOpWarnings for why.
				res.Warnings = append(res.Warnings, bulkDeleteNoOpWarnings(resp.Body, isDryRunBody(body))...)
			}
			return res, perr
		},
	}
}

// attachRangeTotals puts a range operation's counts on its diff envelope so the
// table render can show them.
//
// Called by the three commands whose dry run returns RANGE aggregates
// (bulk-update, bulk-delete, create-rule) and by nothing else, on purpose. The
// same key names mean other things elsewhere: `data.notes` on a single
// departure create is `departure_spans_days`, the length of ONE departure, and
// on products create-bookable it is the readiness codes of one product. Parsing
// totals generically in tryParseDiffEnvelope printed both under a heading that
// calls them "the whole range".
func attachRangeTotals(res *RunResult, body []byte) {
	if res != nil && res.DiffEnv != nil {
		res.DiffEnv.Totals = invpkg.ParseBulkTotals(body)
	}
}

// isDryRunBody reports whether an assembled request body asks for a preview.
//
// `body["dry_run"] == true` would only match a Go bool. The value can come
// from --data, where json.Unmarshal produces float64 for `1` and string for
// `"1"` — both of which the server's boolean validator accepts — so the strict
// comparison read a preview as a commit and fired the destructive no-op
// warning on it, the one thing the suppression exists to prevent. Out of
// contract (the spec types dry_run as boolean), which is why it is tolerated
// here rather than refused: this function's job is to stay quiet on a
// preview, not to validate the payload.
func isDryRunBody(body map[string]any) bool {
	switch v := body["dry_run"].(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v == "1" || strings.EqualFold(v, "true")
	default:
		return false
	}
}

// bulkDeleteNoOpWarnings returns one stderr line when a bulk-delete reports
// that it removed nothing, naming the likeliest cause the payload can show.
//
// Fires when: a non-dry-run response reports `status: no_op`, or
// `total_deleted: 0`.
//
// Stays quiet when: the request body set `dry_run`, the response labels itself
// `preview`, the body does not parse (an error envelope included), or neither
// counter is present. A delete that removed rows says nothing extra.
func bulkDeleteNoOpWarnings(body []byte, dryRun bool) []string {
	// dryRun comes from the REQUEST body rather than the response because the
	// response cannot be trusted to distinguish them: `status` is not required
	// on the 200, and the spec's no-op paragraph carries no dry-run exception,
	// so a preview that matched nothing may well answer `status: "no_op"`. A
	// warning that fires on a preview — which deletes nothing by design — is a
	// warning operators learn to ignore. The body rather than the --dry-run
	// flag because `--data` can set `dry_run` on its own.
	if dryRun {
		return nil
	}
	var env struct {
		Data struct {
			Status       string `json:"status"`
			TotalDeleted *int   `json:"total_deleted"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil
	}
	// Redundant with the dry-run check above, for a server that DOES label its
	// previews — not the primary test, which is why the request body decides.
	if env.Data.Status == "preview" {
		return nil
	}
	noOp := env.Data.Status == "no_op" ||
		(env.Data.TotalDeleted != nil && *env.Data.TotalDeleted == 0)
	if !noOp {
		return nil
	}
	// The hint names a cause that can actually produce this 200. It used to
	// blame the half-open range, but the server refuses `from == to` with a
	// 422 (cli-v1.yaml, 1.22.0) and parseAvailabilityRange now refuses it
	// locally, so that typo never reaches here. What does reach here is a
	// well-formed range, or a set of ids, that genuinely had nothing left to
	// delete — which is worth saying out loud on a destructive command.
	return []string{"BULK_DELETE_NO_OP deleted=0 hint=the scope matched no live departure; " +
		"it may already have been deleted, or the range may not be the one you meant — " +
		"confirm with `availabilities list --include-trashed` before re-running"}
}

// parseFaresFlag decodes and validates the `--fares` JSON array shared by
// `availabilities update` and `availabilities bulk-update pricing`. Both
// write `availability_pricing_tier` rows through the spec's
// AvailabilityFare shape, so they share one parser: a fix to the amount
// rules can't drift between the single-slot and date-range write paths.
//
// It returns the entries as RawMessage so the operator's bytes reach the
// wire VERBATIM. Decoding into `any` would route every amount through
// float64 and silently round anything past 2^53 — 9007199254740993 ships as
// ...992. Out of range for minor units, but the exact bytes are already in
// hand, so there is no reason to lose them.
//
// The client-side gates all mirror a server 422 that is expensive to
// discover the hard way:
//
//   - Empty array. The server used to accept it and would write an audit
//     row, queue a job per chunk of matched ids and fire PriceScheduleUpdated
//     at the channel managers, all for zero data change.
//   - Missing `amount` key. The spec requires `amount` to be PRESENT but
//     allows it to be null, precisely so a client that forgets to serialise
//     an amount gets an error instead of silently wiping the operator's
//     price. A Go marshaller that omitempty's a zero amount is exactly that
//     bug, so we check for the KEY, not for a non-null value.
//   - Wrong `amount` type. `Money` is an integer or null; a quoted "4500"
//     or a nested object would 422 server-side.
//   - Missing, non-string, or blank `pricing_tier_id`.
//
// `amount: null` is explicitly legal and means "delete the override so the
// slot follows the catalogue price again" — it is passed straight through.
//
// NOTE: this gates the --fares FLAG only. Every mutation also accepts
// --data, and `--data '{"fares":[...]}'` bypasses every check here. For a
// malformed shape that is fine — the server rejects it. For a large amount
// it is NOT: JSONBodyFromArgs decodes --data through map[string]any, so
// 9007199254740993 is rounded to ...992 before it is sent and the server
// never sees the value the operator typed. The verbatim guarantee above
// covers the flag path only. Tracked in TODOS.md.
func parseFaresFlag(raw string) ([]map[string]json.RawMessage, error) {
	var fares []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fares); err != nil {
		return nil, fmt.Errorf("--fares: invalid JSON: %w", err)
	}
	// `--fares null` decodes into a nil slice without error, which is not
	// the same input as `--fares '[]'` and deserves its own message.
	if fares == nil {
		return nil, fmt.Errorf("--fares: expected a JSON array, got null")
	}
	if len(fares) == 0 {
		return nil, fmt.Errorf("--fares: empty array is rejected by the server (422). " +
			"Omit --fares entirely to leave pricing untouched, or send " +
			`[{"pricing_tier_id":"...","amount":null}] to delete an override`)
	}
	for i, entry := range fares {
		// Only a JSON `null` element reaches here as a nil map — every other
		// non-object element (a number, string, array, bool) fails the decode
		// above and never enters this loop. Without this guard a `null`
		// element would be reported as a missing "amount" key, which reads
		// like a field problem rather than a shape problem.
		if entry == nil {
			return nil, fmt.Errorf("--fares[%d]: expected an object, got null", i)
		}
		amount, ok := entry["amount"]
		if !ok {
			return nil, fmt.Errorf(`--fares[%d]: missing "amount" key. `+
				`It is required to be present but may be null; null DELETES the `+
				`override so the slot follows the catalogue price again`, i)
		}
		if err := validateFareAmount(amount); err != nil {
			return nil, fmt.Errorf("--fares[%d]: %w", i, err)
		}
		// Distinguish absent from present-but-wrong-type. The spec types
		// pricing_tier_id as a string, but ids appear unquoted in enough
		// examples that an operator hand-writing the JSON will reach for
		// {"pricing_tier_id": 7}. Reporting that as "missing" sends them
		// hunting for a key that is right there in front of them.
		rawTier, present := entry["pricing_tier_id"]
		if !present {
			return nil, fmt.Errorf(`--fares[%d]: missing "pricing_tier_id"`, i)
		}
		var tier string
		if err := json.Unmarshal(rawTier, &tier); err != nil {
			return nil, fmt.Errorf(`--fares[%d]: "pricing_tier_id" must be a JSON string, got %s`, i, rawTier)
		}
		if strings.TrimSpace(tier) == "" {
			return nil, fmt.Errorf(`--fares[%d]: "pricing_tier_id" is empty`, i)
		}
	}
	return fares, nil
}

// validateFareAmount enforces the spec's AvailabilityFare.amount shape: an
// integer in minor units, or null to delete the override. A quoted "4500"
// or a nested object 422s server-side; catching it here names the field.
func validateFareAmount(raw json.RawMessage) error {
	if string(raw) == "null" {
		return nil // the documented "delete this override" spelling
	}
	// Decode through UseNumber and type-assert rather than unmarshalling
	// straight into json.Number: json.Number is a string type, so a QUOTED
	// "4500" unmarshals into it without error and would sail through.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf(`"amount" must be an integer in minor units, or null, got %s`, raw)
	}
	n, ok := v.(json.Number)
	if !ok {
		return fmt.Errorf(`"amount" must be an integer in minor units, or null, got %s`, raw)
	}
	if _, err := n.Int64(); err != nil {
		return fmt.Errorf(`"amount" must be a whole number of minor units, got %s`, raw)
	}
	return nil
}

// overlayJSONField sets one key on an already-marshalled JSON object body.
// Used for fields whose value is structured (an array, an object) and so
// cannot travel through JSONBodyFromArgs's flag→key map, which copies the
// flag's Go value verbatim and would put a quoted string on the wire.
func overlayJSONField(body []byte, key string, value any) ([]byte, error) {
	m := map[string]any{}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	// `null` unmarshals into a NIL map without error, and assigning to one
	// panics. JSONBodyFromArgs now refuses a non-object --data so this cannot
	// be reached from a flag, but the guard stays: a panic here crashes the
	// CLI before the call can be audited or reported, which is a far worse
	// failure than the error, and every caller passes bytes from somewhere
	// else.
	if m == nil {
		return nil, fmt.Errorf("cannot set %q on a non-object body (%s)", key, body)
	}
	m[key] = value
	return json.Marshal(m)
}

// availabilitiesDefs returns the regular (non-bulk-update) command tree.
// Bulk-update lives in bulkUpdateCmd because it splits into 5 per-setting
// subcommands constructed dynamically via bulkUpdateDef. The split is
// expressed at the cobra layer; the per-setting CommandDefs share the
// same HTTP path and only differ in their typed flags + StaticForensic.
func availabilitiesDefs() []CommandDef {
	return []CommandDef{
		{
			Use: "list", Short: "List availabilities", Kind: KindRead,
			Verb: "GET", Path: "/availabilities", Ability: invpkg.Read,
			Flags: []FlagDef{
				{Name: "limit", Type: "int", Min: 1, Max: 200},
				{Name: "cursor", Type: "string"},
				// An integer here, unlike the string-typed flag of the same
				// name on the two bulk endpoints. Both carry the spec's
				// PositiveIntegerId on the wire; the difference is only which
				// layer refuses a non-numeric id, so the description says the
				// part an operator can act on.
				{Name: "product-option-id", Type: "int", Min: 1, Description: "Filter by product option (numeric id)"},
				{Name: "product-id", Type: "string", Description: "Filter to availabilities of this product (accepts the id in either spelling the API takes)"},
				{Name: "include-trashed", Type: "bool", Description: "Include soft-deleted rows"},
				{Name: "from", Type: "string", Description: availFromDesc},
				{Name: "to", Type: "string", Description: availToDesc},
				{Name: "has-capacity", Type: "bool", Description: "Only slots with remaining capacity"},
				{Name: "since", Type: "string", Description: "ISO 8601 lower-bound on updated_at"},
				{Name: "include-pricing", Type: "bool", Description: "Embed pricing_tiers[] with effective amount overlay (default false)"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				p := &gen.ListAvailabilitiesParams{}
				if v := args.FlagInt("limit"); v != 0 {
					p.Limit = &v
				}
				if v := args.FlagString("cursor"); v != "" {
					p.Cursor = &v
				}
				if v := args.FlagString("product-id"); v != "" {
					p.ProductId = &v
				}
				if args.FlagBool("include-trashed") {
					t := true
					p.IncludeTrashed = &t
				}
				if args.FlagSet("product-option-id") {
					v := args.FlagInt("product-option-id")
					p.ProductOptionId = &v
				}
				if v := args.FlagString("from"); v != "" {
					d, err := parseDate(v)
					if err != nil {
						return nil, fmt.Errorf("--from: %w", err)
					}
					p.From = &d
				}
				if v := args.FlagString("to"); v != "" {
					d, err := parseDate(v)
					if err != nil {
						return nil, fmt.Errorf("--to: %w", err)
					}
					p.To = &d
				}
				if args.FlagSet("has-capacity") {
					b := args.FlagBool("has-capacity")
					p.HasCapacity = &b
				}
				if v := args.FlagString("since"); v != "" {
					t, err := time.Parse(time.RFC3339, v)
					if err != nil {
						return nil, fmt.Errorf("--since: invalid RFC3339 timestamp: %w", err)
					}
					p.Since = &t
				}
				if args.FlagSet("include-pricing") {
					b := args.FlagBool("include-pricing")
					p.IncludePricing = &b
				}
				resp, err := r.Client.ListAvailabilitiesWithResponse(ctx, p)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "Availability", "")
			},
		},
		{
			Use: "get <id>", Short: "Show one availability", Kind: KindRead,
			Verb: "GET", Path: "/availabilities/{id}", Ability: invpkg.Read,
			PositionalArgs: []string{"id"},
			Flags: []FlagDef{
				{Name: "include-pricing", Type: "bool", Description: "Embed pricing_tiers[] with effective amount overlay (default false)"},
				{Name: "include-trashed", Type: "bool", Description: "Include soft-deleted rows"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				p := &gen.ShowAvailabilityParams{}
				if args.FlagSet("include-pricing") {
					b := args.FlagBool("include-pricing")
					p.IncludePricing = &b
				}
				if args.FlagBool("include-trashed") {
					t := true
					p.IncludeTrashed = &t
				}
				resp, err := r.Client.ShowAvailabilityWithResponse(ctx, id, p)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "Availability", id)
			},
		},
		{
			Use: "update <id>", Short: "Update one availability", Kind: KindMutation,
			Verb: "PATCH", Path: "/availabilities/{id}", Ability: invpkg.Write,
			DryRunMode: DryRunBody, PositionalArgs: []string{"id"},
			Long: "Updates capacity, status and/or per-slot pricing overrides on ONE " +
				"availability.\n\n" +
				"--fares is the only way to reprice exactly one slot. `bulk-update pricing` " +
				"is date-range scoped, so on a date carrying several sessions it writes " +
				"every one of them.\n\n" +
				"Each --fares entry writes an availability_pricing_tier row for this slot " +
				"only; tiers not listed are left alone. An entry with \"amount\": null " +
				"DELETES the override so the slot follows the catalogue price again. " +
				"Writing the catalogue value is NOT a substitute — the pivot row survives, " +
				"is_override stays true, and the slot silently keeps the old number the " +
				"next time the tier is repriced.\n\n" +
				"422 when a pricing_tier_id belongs to another product's ladder, when the " +
				"availability is not attached to a ProductOption (Resource availabilities " +
				"have no pricing tiers), or when --fares is an empty array. The CLI catches " +
				"the empty-array case before the request goes out; --data '{\"fares\":[]}' " +
				"bypasses that gate and is rejected server-side instead.\n\n" +
				"Field and fare changes commit in ONE transaction, so a failure cannot " +
				"leave the capacity change applied and the pricing write missing. A " +
				"committed fare change then dispatches PriceScheduleUpdated to the channel " +
				"managers best-effort AFTER the commit: a 200 means the fare is stored, " +
				"not that the channels have been told.",
			Example: "  # Close one slot\n" +
				"  ceebee inventory availabilities update av_42 --status blocked\n\n" +
				"  # Reprice one slot's adult tier to 4500 minor units\n" +
				"  ceebee inventory availabilities update av_42 --fares '[{\"pricing_tier_id\":\"pt_7\",\"amount\":4500}]'\n\n" +
				"  # Drop the override so the slot follows the catalogue price again\n" +
				"  ceebee inventory availabilities update av_42 --fares '[{\"pricing_tier_id\":\"pt_7\",\"amount\":null}]'",
			Flags: []FlagDef{
				{Name: "capacity", Type: "int", Description: "Slot capacity"},
				{Name: "status", Type: "string", Description: "available|blocked"},
				{Name: "is-bookable", Type: "bool", Description: "Bulk-close state, tracked independently of --status. Reads false after a bulk-update booking-status close"},
				{Name: "fares", Type: "string", Description: "JSON array of per-slot pricing overrides: [{pricing_tier_id, amount}, ...]. amount null deletes the override"},
				{Name: "day-count", Type: "int", Max: 365, Description: "Multi-day events: number of days this departure spans. 0 (the default) is an ordinary same-day session, so this flag has no lower bound to declare."},
				{Name: "start-time", Type: "string", Description: "HH:MM, product-local wall clock (datetime products only)"},
				{Name: "end-time", Type: "string", Description: "HH:MM, product-local wall clock (datetime products only)"},
			},
			ForensicFields: []string{"capacity", "status", "is-bookable", "fares", "day-count", "start-time", "end-time"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"capacity":    "capacity",
					"status":      "status",
					"is-bookable": "is_bookable",
					"day-count":   "day_count",
					"start-time":  "start_time",
					"end-time":    "end_time",
				})
				if err != nil {
					return nil, err
				}
				// --fares is a JSON array, so it can't go through the
				// flag→key map (which copies the flag's Go value verbatim
				// and would send the array as a quoted string). Parse and
				// overlay it onto the body the helper built.
				if args.FlagSet("fares") {
					fares, ferr := parseFaresFlag(args.FlagString("fares"))
					if ferr != nil {
						return nil, ferr
					}
					body, err = overlayJSONField(body, "fares", fares)
					if err != nil {
						return nil, err
					}
				}
				resp, err := r.Client.UpdateAvailabilityWithBodyWithResponse(ctx, id, &gen.UpdateAvailabilityParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "Availability", id)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "create", Short: "Create one availability (departure)", Kind: KindMutation,
			Verb: "POST", Path: "/availabilities", Ability: invpkg.Write, DryRunMode: DryRunBody,
			Long: "Creates a single departure. Use `create-rule` instead to generate a " +
				"recurring series; this is the one-off.",
			Flags: []FlagDef{
				{Name: "product-option-id", Type: "string", Required: true, Description: "Target product option ID"},
				{Name: "date", Type: "string", Required: true, Description: "Departure date (YYYY-MM-DD)"},
				{Name: "start-time", Type: "string", Required: true, Description: "HH:MM, product-local wall clock"},
				{Name: "end-time", Type: "string", Required: true, Description: "HH:MM, product-local wall clock"},
				{Name: "capacity", Type: "int", Required: true, Description: "Slot capacity"},
				{Name: "day-count", Type: "int", Max: 365, Description: "Multi-day events: number of days this departure spans. 0 (the default) is an ordinary same-day session, so this flag has no lower bound to declare."},
				{Name: "end-date", Type: "string", Description: "Multi-day events: explicit end date (YYYY-MM-DD)"},
				{Name: "is-bookable", Type: "bool", Description: "Whether the departure is open for booking"},
			},
			ForensicFields: []string{"product-option-id", "date", "start-time", "end-time", "capacity", "day-count", "end-date", "is-bookable"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"product-option-id": "product_option_id",
					"date":              "date",
					"start-time":        "start_time",
					"end-time":          "end_time",
					"capacity":          "capacity",
					"day-count":         "day_count",
					"end-date":          "end_date",
					"is-bookable":       "is_bookable",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.CreateAvailabilityWithBodyWithResponse(ctx, &gen.CreateAvailabilityParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, perr := ParseGenResponse(resp.Body, resp.HTTPResponse, "Availability", "")
				if res != nil {
					res.WireBody = body
				}
				return res, perr
			},
		},
		{
			Use: "create-rule", Short: "Generate availabilities from a recurrence rule",
			Kind: KindMutation, Verb: "POST", Path: "/availability-rules",
			Ability: invpkg.Write, DryRunMode: DryRunBody,
			Long: "One-shot generator: takes a weekday-based recurrence rule and dispatches " +
				"CreateBatchAvailabilityJob (the same job the dashboard uses) to materialize " +
				"Availability rows. The rule itself is NOT stored; once the job runs, query " +
				"materialized rows via `availabilities list`. " +
				"--weekdays uses PHP's format('w'): Sunday=0, Saturday=6. " +
				"For datetime products --start-time and --end-time are required; for date " +
				"products both are ignored. If the date " +
				"range × weekdays matches zero days, returns 200 status=no_op (no dispatch).\n\n" +
				"Reading a dry run: would_create is the number that will be materialized — " +
				"NOT total_matched, which counts occurrences the rule generated before skips. " +
				"skip_reasons.already_exists matches the exact (from, to) pair, so this " +
				"endpoint only ever ADDS: a rule aimed at a season that already runs at " +
				"another time skips nothing and every day ends up selling twice. Spec 1.31.0 " +
				"reports that collision on the dry run as notes.other_departures_exist (a " +
				"count) and rule.other_departures_sample (up to three of the days, with the " +
				"times already on them). Read both before approving. Nothing is refused — " +
				"which schedule you want is not the server's call. With more than one " +
				"departure time, also read rule.times[]: would_create and total_matched are " +
				"SUMS across times, so a time that would create nothing is invisible in them. " +
				"A dry run carries no `status` field at all (would_apply marks a preview; the " +
				"only 200 status is no_op), so do not gate on status==preview. Replacing a " +
				"season is two calls and bulk-delete must come FIRST; see that command.",
			Flags: []FlagDef{
				{Name: "product-option-id", Type: "string", Required: true, Description: "Target product option"},
				{Name: "start-date", Type: "string", Required: true, Description: "Recurrence window start (YYYY-MM-DD)"},
				{Name: "end-date", Type: "string", Required: true, Description: "Recurrence window end (YYYY-MM-DD)"},
				{Name: "weekdays", Type: "intSlice", Required: true, Description: "Days of week (0=Sun .. 6=Sat); comma-separated"},
				{Name: "start-time", Type: "string", Description: "HH:MM (datetime products only)"},
				{Name: "end-time", Type: "string", Description: "HH:MM (datetime products only)"},
				{Name: "add-days-count", Type: "int", Description: "Multi-day events: extra days added to the end timestamp"},
				{Name: "capacity", Type: "int", Description: "Capacity for every departure the rule creates"},
				{Name: "times", Type: "json", Description: "Departure times as JSON, or @file.json: [{start_time, end_time, add_days_count?}, ...]"},
			},
			// D20: `times` and `capacity` decide how many departures the rule creates
			// and how large each one is. The audit keeps only body_sha256, so a
			// value absent from this list cannot be reconstructed afterwards.
			// add-days-count belongs here by this list's own stated criterion:
			// it decides how LARGE each generated departure is (a multi-day
			// event spanning N extra days). It is wired into the body and was
			// missing from the audit, so an incident responder could see which
			// option and which dates were touched but not that each departure
			// spanned four days — the one value that explains the resulting
			// overlapping inventory.
			ForensicFields: []string{"product-option-id", "start-date", "end-date", "weekdays", "start-time", "end-time", "capacity", "times", "add-days-count"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				// Client-side range gate. The server rejects out-of-range
				// weekdays with 422, but EU operators (Monday-first muscle
				// memory) routinely pass `7` for Sunday — fail loudly here
				// before the request hits the wire.
				if wd, ok := args.Flags["weekdays"].([]int); ok {
					for _, d := range wd {
						if d < 0 || d > 6 {
							return nil, fmt.Errorf("--weekdays: %d out of range (must be 0..6, where Sunday=0 and Saturday=6)", d)
						}
					}
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"product-option-id": "product_option_id",
					"start-date":        "start_date",
					"end-date":          "end_date",
					"weekdays":          "weekdays",
					"start-time":        "start_time",
					"end-time":          "end_time",
					"add-days-count":    "add_days_count",
					"capacity":          "capacity",
					"times":             "times",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.CreateAvailabilityRuleWithBodyWithResponse(ctx, &gen.CreateAvailabilityRuleParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "Availability", "")
				attachRangeTotals(res, resp.Body)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "delete <id>", Short: "Soft-delete one availability", Kind: KindMutation,
			Verb: "DELETE", Path: "/availabilities/{id}", Ability: invpkg.Write,
			DryRunMode: DryRunBody, PositionalArgs: []string{"id"},
			Long: "Soft-deletes the availability (sets deleted_at). 409 " +
				"AVAILABILITY_HAS_CONFIRMED_BOOKING is returned if any confirmed " +
				"Booking from a channel other than Airbnb is attached — cancel or " +
				"move those bookings first. The confirmed-booking precheck runs even " +
				"on --dry-run. For multi-row deletes spanning a date range, use " +
				"`bulk-delete`.\n\n" +
				"AIRBNB. Airbnb cancels a whole departure or nothing, so an Airbnb " +
				"booking is never cancelled on its own and this is the only command " +
				"that can clear one. A departure holding Airbnb bookings (a pending " +
				"hold counts) is refused 422 AIRBNB_CANCELLATION_REQUIRED until you " +
				"pass BOTH --airbnb-reason and --airbnb-message; the refusal names " +
				"the guests under error.details.airbnb_guests, and --dry-run lists " +
				"them under data.airbnb_guests without calling Airbnb at all. With " +
				"the pair, Airbnb is cancelled FIRST and may charge you under its " +
				"host cancellation policy, every guest on the departure is cancelled " +
				"and messaged, and none of it can be undone — Airbnb refunds those " +
				"guests, no payment provider here does. Then the Airbnb bookings are " +
				"cancelled in CaptainBook and the row is deleted.\n\n" +
				"Two 409s interrupt a cancellation already in flight. " +
				"AIRBNB_CANCELLATION_INCOMPLETE means Airbnb cancelled and finishing " +
				"here did not, or a departure sold through several Airbnb accounts was " +
				"only partly cancelled: the bookings Airbnb cancelled ARE cancelled " +
				"here, the rest and the row are untouched, and it is always retriable. " +
				"AIRBNB_CANCELLATION_FAILED means Airbnb refused or failed and NOTHING " +
				"here changed; it is retriable only when error.retriable is true, " +
				"because a refusal under Airbnb's host policy will answer the same way " +
				"forever. Where it is retriable the server released the idempotency " +
				"key, so re-run the IDENTICAL call under the same key — it skips the " +
				"guests Airbnb already cancelled.",
			Flags: []FlagDef{
				// Both or neither, gated locally below on the assembled body
				// (flags and --data together). The server ignores
				// them on a departure holding no Airbnb bookings, so one
				// without the other is not a 422 everywhere — which is
				// exactly why the CLI refuses it: on a departure that DOES
				// hold Airbnb bookings it buys a round trip, and on one that
				// does not it succeeds while the operator believes a reason
				// and a guest message were recorded. Unlike the pairings this
				// repo deliberately leaves to the server (--deliver-at against
				// --expires-at, steps create --parent-step-id), nothing here
				// depends on server-side state: both halves are flags on this
				// invocation.
				//
				// The pipe run has to OPEN the description: extractEnumTokens
				// reads the token run at the START and nothing else, so an
				// enum stated mid-sentence reads as prose, the local gate
				// never fires, and TestSpecDrift_FlagDescriptionEnumsMatchSpec
				// skips the flag in silence. Same trap as `bookings list
				// --include`, and here it would send Airbnb a reason it does
				// not accept on a call that cancels every guest.
				{Name: "airbnb-reason", Type: "string",
					Description: "EMERGENCY|GUEST_ALTER|GUEST_REQUIREMENTS|BAD_GUEST|WEATHER|OTHER — Airbnb's own cancellation reason, required together with --airbnb-message"},
				{Name: "airbnb-message", Type: "string",
					Description: "Message Airbnb sends to every guest on the departure, required with --airbnb-reason (max 1000 characters, enforced by the server)"},
			},
			ForensicFields: []string{"airbnb-reason", "airbnb-message"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				// Spec 1.74.0 declares the requestBody this DELETE had always
				// read, so the body goes through the generated *WithBody
				// variant and dryRunBodyEditor — the reqEditor that stood in
				// for the missing variant — is gone with it.
				//
				// Every call now carries a body, `{}` on a plain commit where
				// it used to carry none. The alternative, a nil reader, is
				// worse than it looks: the generated builder adds
				// Content-Type unconditionally, so omitting the body puts an
				// EMPTY Content-Type on the wire. `{}` is a legal request for
				// a `required: false` body whose three fields are all
				// optional, it reads identically server-side, and it makes
				// audit's body_sha256 mean the same thing on every delete
				// instead of being absent on the commits.
				//
				// --data is overlaid so users can push debug fields onto the
				// wire, matching every other mutation closure.
				body := map[string]any{}
				if len(args.RawData) > 0 {
					if err := json.Unmarshal(args.RawData, &body); err != nil {
						return nil, fmt.Errorf("--data: invalid JSON: %w", err)
					}
					if body == nil {
						return nil, fmt.Errorf("--data: expected a JSON object, got null. " +
							"Every request body is an object; pass {} for an empty one")
					}
				}
				// Each half is overlaid on its own, and the pairing is then
				// checked on the ASSEMBLED body rather than on the two flags.
				// Both readings of "together" are legal that way: the pair
				// split across a flag and a --data key is no longer refused for
				// a body that carries both, and `--data
				// '{"airbnb_reason":"WEATHER"}'` with no message no longer
				// SKIPS the gate, which it did while the check ran on the flags
				// alone — the half-pair the gate exists for, arriving by the
				// one route that bypassed it.
				if reason := args.FlagString("airbnb-reason"); reason != "" {
					body["airbnb_reason"] = reason
				}
				if message := args.FlagString("airbnb-message"); message != "" {
					body["airbnb_message"] = message
				}
				// A key explicitly set to null or "" counts as absent: both are
				// what the server reads as "not sent", so a gate that counted
				// them as given would pass exactly the request it exists to
				// refuse.
				given := func(key string) bool {
					v, ok := body[key]
					if !ok || v == nil {
						return false
					}
					if str, isStr := v.(string); isStr {
						return str != ""
					}
					return true
				}
				if given("airbnb_reason") != given("airbnb_message") {
					// Refused BEFORE the request, so the wire-capture test
					// for this case asserts the server received nothing.
					return nil, fmt.Errorf("--airbnb-reason and --airbnb-message must be passed together " +
						"(counting airbnb_reason / airbnb_message in --data): " +
						"Airbnb requires a reason and a message it sends to every guest, and the server " +
						"ignores one without the other on a departure holding no Airbnb bookings")
				}
				if args.DryRun {
					body["dry_run"] = true
				}
				wireBody, mErr := json.Marshal(body)
				if mErr != nil {
					return nil, mErr
				}
				resp, err := r.Client.DeleteAvailabilityWithBodyWithResponse(ctx, id,
					&gen.DeleteAvailabilityParams{IdempotencyKey: args.IdempotencyKeyUUID},
					"application/json", asReader(wireBody))
				if err != nil {
					return &RunResult{WireBody: wireBody}, err
				}
				res, perr := ParseGenResponse(resp.Body, resp.HTTPResponse, "Availability", id)
				if res != nil {
					res.WireBody = wireBody
				}
				return res, perr
			},
		},
		// NOTE: no restore command. The spec exposes DELETE (soft-delete via
		// `deleted_at`) and `bulk-delete`, but there is no
		// /availabilities/{id}/restore operation, so a soft-delete cannot be
		// undone from the CLI.
		//
		// It CAN be enumerated, though, and an earlier version of this note
		// denied it: `Availability.deleted_at` is a real response field (see
		// the generated Availability struct) and GET /availabilities takes
		// `include_trashed`, which `availabilities list` exposes. That
		// distinction is the whole of incident response after a bad
		// bulk-delete — list the deleted rows to learn exactly what went,
		// then re-create them — so the inaccurate version pointed operators
		// at ops for a question they could answer themselves.
	}
}

// bulkUpdateCmd builds the `availabilities bulk-update` parent + 5
// per-setting subcommands. Each typed subcommand constructs the
// BulkUpdateAvailabilityRequest body with the right `setting` discriminator
// + `new_value` shape.
//
// On 202, the runner emits "BULK_UPDATE_ACCEPTED bulk_update_id=<uuid>"
// to stderr (D31) and exits 0. Forensic fields capture (setting, from, to,
// product_option_id, new_value).
func bulkUpdateCmd(runner *Runner) *cobra.Command {
	parent := &cobra.Command{
		Use:   "bulk-update",
		Short: "Bulk-update availabilities (5 per-setting subcommands)",
		Long: "Each subcommand corresponds to one setting in the spec's BulkUpdateAvailabilityRequest " +
			"discriminator. The server returns 202 + bulk_update_id; the CLI emits the stderr signal " +
			"BULK_UPDATE_ACCEPTED bulk_update_id=<uuid> (D31) and exits 0.",
	}

	bindCommands(parent, []CommandDef{
		bulkUpdateDef("capacity",
			"Bulk update slot capacity", "",
			[]FlagDef{
				{Name: "operator", Type: "string", Required: true, Description: "set_to|increase_by|decrease_by"},
				{Name: "value", Type: "int", Required: true, Description: "Capacity value (or delta)"},
			},
			func(args RunArgs) (any, error) {
				return map[string]any{
					"operator": args.FlagString("operator"),
					"value":    args.FlagInt("value"),
				}, nil
			},
		),
		bulkUpdateDef("booking-status",
			"Bulk update bookable flag (open / close slots)", "",
			[]FlagDef{
				{Name: "is-bookable", Type: "bool", Required: true, Description: "true to open, false to close"},
			},
			func(args RunArgs) (any, error) {
				// Defensive: even though Required:true means cobra will reject
				// invocations without --is-bookable, we still gate on FlagSet
				// before reading the value. If Required is ever relaxed,
				// FlagBool would silently return false (cobra default) and
				// quietly close every slot in range.
				if !args.FlagSet("is-bookable") {
					return nil, fmt.Errorf("--is-bookable is required")
				}
				return map[string]any{
					"is_bookable": args.FlagBool("is-bookable"),
				}, nil
			},
		),
		bulkUpdateDef("pricing",
			"Bulk update pricing fares (replace specified tiers)",
			"Replaces the fares for the listed tiers across [from, to). Tiers omitted "+
				"are left alone. An amount of null DELETES the override for that tier "+
				"across the matched range, so those slots follow the catalogue price "+
				"again. An empty --fares array is a 422.\n\n"+
				"Beware the range scope: every session on a matched DATE is written, "+
				"including ones that had no override before. Use `availabilities update "+
				"<id> --fares` when a date carries more than one session and you only "+
				"mean to touch one of them.\n\n"+
				"--dry-run on this setting alone carries a real diff. total_matched is "+
				"just the date-range row count — identical whether the proposed amount "+
				"matches the current fare or is wildly different — so it cannot answer "+
				"\"will this change anything?\". The preview adds total_changed (matched "+
				"slots whose effective price or pinned/unpinned state would move, counted "+
				"over the WHOLE range) plus diff.before / diff.after listing the first "+
				"preview_limit matched slots with their current and proposed fares. "+
				"That listing is cut to a byte budget, not a row count, so preview_limit "+
				"falls as --fares names more tiers (100 slots at one tier, 85 at two, 40 "+
				"at six); preview_truncated is true when the range is longer than the "+
				"listing. Read total_matched / total_changed for the range, never the "+
				"length of diff. A slot with no override today that is "+
				"being written to the catalogue value still counts as changed — the write "+
				"pins it.",
			[]FlagDef{
				{Name: "fares", Type: "string", Required: true, Description: "JSON array: [{pricing_tier_id, amount}, ...]. amount null deletes the override"},
			},
			func(args RunArgs) (any, error) {
				fares, err := parseFaresFlag(args.FlagString("fares"))
				if err != nil {
					return nil, err
				}
				return map[string]any{"fares": fares}, nil
			},
		),
		// start-time and end-time share spec's TimeValue shape (start_time +
		// end_time + optional day_count) — only the `setting` discriminator
		// differs. Build both from the same flag list and closure so a fix
		// to one path can't drift from the other.
		bulkUpdateDef("start-time", "Bulk update slot start time (and optional day-count for multi-day)", "", timeValueFlags, timeValueNewValue),
		bulkUpdateDef("end-time", "Bulk update slot end time", "", timeValueFlags, timeValueNewValue),
	}, runner)

	return parent
}

// timeValueFlags / timeValueNewValue back both the start-time and end-time
// bulk-update subcommands. The spec's TimeValue shape is identical for
// `setting=start_time` and `setting=end_time` (start_time + end_time +
// optional day_count); only the discriminator differs, so we share the
// flag list and the body-builder closure.
var timeValueFlags = []FlagDef{
	{Name: "start-time", Type: "string", Required: true, Description: "HH:MM"},
	{Name: "end-time", Type: "string", Required: true, Description: "HH:MM"},
	// No Min and no Max: TimeValue.day_count declares neither in the
	// spec (only `default: 0`), unlike the create/update schemas which
	// declare minimum 0 and maximum 365. A bound invented here would be a
	// CLI-only refusal, and 0 is the documented same-day value.
	{Name: "day-count", Type: "int", Description: "Days the activity spans"},
}

func timeValueNewValue(args RunArgs) (any, error) {
	v := map[string]any{
		"start_time": args.FlagString("start-time"),
		"end_time":   args.FlagString("end-time"),
	}
	if args.FlagSet("day-count") {
		v["day_count"] = args.FlagInt("day-count")
	}
	return v, nil
}

// bulkUpdateDef returns one CommandDef for an `availabilities bulk-update
// <setting>` subcommand. settingName is the kebab-case CLI form; the
// underlying spec setting is the same with `-` → `_`.
func bulkUpdateDef(settingName, short, long string, perSettingFlags []FlagDef, newValueFn func(RunArgs) (any, error)) CommandDef {
	// Common to every bulk-update setting: the scoping fields. Shared with
	// bulk-delete, which takes the same two scopes as of spec 1.32.0.
	flags := availabilityScopeFlags()
	flags = append(flags, perSettingFlags...)

	// Forensic fields per D37 + plan §"async bulk-update": capture
	// setting, from, to, product_option_id, plus the per-setting
	// new_value fields.
	//
	// D20: `availability-ids` decides exactly how many departures one call
	// changes, which is the largest blast radius in this command tree. The audit
	// keeps only body_sha256, so omitting it would leave an incident responder
	// unable to tell which departures were touched.
	forensic := []string{"from", "to", "product-option-id", "availability-ids"}
	for _, f := range perSettingFlags {
		forensic = append(forensic, f.Name)
	}

	specSetting := strings.ReplaceAll(settingName, "-", "_")

	return CommandDef{
		Use: settingName, Short: short, Long: long,
		Kind: KindMutation, Verb: "POST", Path: "/availabilities/bulk-update",
		Ability: invpkg.Write, DryRunMode: DryRunBody,
		Flags:          flags,
		ForensicFields: forensic,
		// All 5 bulk-update subcommands hit the same HTTP path; the
		// `setting` discriminator is what distinguishes them. Static
		// forensic ensures audit_summary records which one ran.
		StaticForensic: map[string]any{"setting": specSetting},
		Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
			ids, idsSet, err := resolveAvailabilityScope(args)
			if err != nil {
				return nil, err
			}

			newValue, err := newValueFn(args)
			if err != nil {
				return nil, err
			}
			// Start with --data (if any) as the base, then overlay typed
			// fields. Matches JSONBodyFromArgs ordering used by every other
			// mutation. Typed flags + the static `setting` discriminator
			// always WIN so the subcommand's body shape stays correct even
			// if --data tries to override them.
			body := map[string]any{}
			if len(args.RawData) > 0 {
				if err := json.Unmarshal(args.RawData, &body); err != nil {
					return nil, fmt.Errorf("--data: invalid JSON: %w", err)
				}
			}
			body["setting"] = specSetting
			if idsSet {
				body["availability_ids"] = ids
				// Same eviction bulk-delete does, and for the same reason: the
				// scopes are mutually exclusive ON THE WIRE, so a --data blob
				// carrying the other one turns a valid call into a 422. Typed
				// flags win by DELETING the other scope, not merely by
				// overwriting their own keys — overwriting leaves the orphan
				// keys in place and the server reads "both scopes present".
				delete(body, "product_option_id")
				delete(body, "from")
				delete(body, "to")
			} else {
				from, to, rerr := parseAvailabilityRange(args)
				if rerr != nil {
					return nil, rerr
				}
				body["from"] = from.Format("2006-01-02")
				body["to"] = to.Format("2006-01-02")
				body["product_option_id"] = args.FlagString("product-option-id")
				delete(body, "availability_ids")
			}
			body["new_value"] = newValue
			if args.DryRun {
				body["dry_run"] = true
			}
			raw, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			resp, err := r.Client.BulkUpdateAvailabilitiesWithBodyWithResponse(ctx, &gen.BulkUpdateAvailabilitiesParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(raw))
			if err != nil {
				return &RunResult{WireBody: raw}, err
			}
			res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "Availability", "")
			attachRangeTotals(res, resp.Body)
			if res != nil {
				res.WireBody = raw
			}
			return res, err
		},
	}
}
