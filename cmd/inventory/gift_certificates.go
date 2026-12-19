package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/captainbook/captainbook-cli/internal/api"
	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
	"github.com/captainbook/captainbook-cli/internal/inventory/gen"
	openapi_types "github.com/oapi-codegen/runtime/types"
)

// giftCertificatesDefs declares gift certificates: list-available,
// list-issued, get-issued, create-available, issue, void, resend.
//
// Tuned diff renderer: "GiftCertificate" — fired on dry-runs of issue / void.
//
// Note: the spec separates "available" (templates) from "issued" (an
// instance with a code). The CLI mirrors that split:
//   - list-available / create-available work on /gift-certs/available.
//   - list-issued / get-issued work on /gift-certs/issued.
//   - issue posts to /gift-certs/issue.
//   - void / resend operate on /gift-certs/{id}/...
//
// Spec abilities: gift-certs available CRUD, issue and resend require
// cli:write. void is the exception — spec 1.1.0 moved it to cli:cs,
// alongside booking cancel/comp/refund/confirmation-resend.
func giftCertificatesDefs() []CommandDef {
	return []CommandDef{
		{
			Use: "gift-certificates list-available", Short: "List available (template) gift certs",
			Kind: KindRead, Verb: "GET", Path: "/gift-certs/available", Ability: invpkg.Read,
			Flags: []FlagDef{
				{Name: "limit", Type: "int", Min: 1, Max: 200}, {Name: "cursor", Type: "string"},
				{Name: "since", Type: "string", Description: "ISO 8601 lower-bound on updated_at"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				p := &gen.ListAvailableGiftCertsParams{}
				if v := args.FlagInt("limit"); v != 0 {
					p.Limit = &v
				}
				if v := args.FlagString("cursor"); v != "" {
					p.Cursor = &v
				}
				if v := args.FlagString("since"); v != "" {
					t, err := time.Parse(time.RFC3339, v)
					if err != nil {
						return nil, fmt.Errorf("--since: invalid RFC3339 timestamp: %w", err)
					}
					p.Since = &t
				}
				resp, err := r.Client.ListAvailableGiftCertsWithResponse(ctx, p)
				if err != nil {
					return nil, err
				}
				// Spec nests the SKU shape under data.available_gift_certificate
				// (NOT gift_certificate). The pascalToSnake fallback in
				// tryParseDataID needs the full PascalCase name to land on the
				// right response key.
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "AvailableGiftCertificate", "")
			},
		},
		{
			Use: "gift-certificates create-available", Short: "Create a gift cert template",
			Kind: KindMutation, Verb: "POST", Path: "/gift-certs/available",
			Ability: invpkg.Write, DryRunMode: DryRunBody,
			Flags: []FlagDef{
				{Name: "name", Type: "string", Required: true, Description: "Template name"},
				{Name: "currency", Type: "string", Required: true, Description: "ISO currency code — must equal the account currency from whoami; not stored, but a mismatch is refused with 422"},
				{Name: "amounts", Type: "intSlice", Required: true, Description: "Allowed denominations (minor units, comma-separated)"},
				{Name: "expiration-period-months", Type: "int", Description: "Months until expiry; -1 = never expires"},
			},
			ForensicFields: []string{"amounts", "expiration-period-months"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"name":                     "name",
					"currency":                 "currency",
					"amounts":                  "amounts",
					"expiration-period-months": "expiration_period_months",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.CreateAvailableGiftCertWithBodyWithResponse(ctx, &gen.CreateAvailableGiftCertParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				// Spec response: data.available_gift_certificate.id —
				// pascalToSnake("AvailableGiftCertificate") yields the right key.
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "AvailableGiftCertificate", "")
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "gift-certificates get-available <id>", Short: "Show one gift cert template",
			Kind: KindRead, Verb: "GET", Path: "/gift-certs/available/{id}",
			Ability: invpkg.Read, PositionalArgs: []string{"id"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.ShowAvailableGiftCertWithResponse(ctx, id)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "AvailableGiftCertificate", id)
			},
		},
		{
			Use: "gift-certificates update-available <id>", Short: "Update a gift cert template",
			Kind: KindMutation, Verb: "PATCH", Path: "/gift-certs/available/{id}",
			Ability: invpkg.Write, DryRunMode: DryRunBody,
			PositionalArgs: []string{"id"},
			Flags: []FlagDef{
				{Name: "name", Type: "string", Description: "Template name"},
				{Name: "amounts", Type: "intSlice", Description: "Allowed denominations (minor units, comma-separated)"},
				{Name: "expiration-period-months", Type: "int", Description: "Months until expiry; -1 = never expires"},
			},
			ForensicFields: []string{"amounts", "expiration-period-months"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"name":                     "name",
					"amounts":                  "amounts",
					"expiration-period-months": "expiration_period_months",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.UpdateAvailableGiftCertWithBodyWithResponse(ctx, id, &gen.UpdateAvailableGiftCertParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "AvailableGiftCertificate", id)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "gift-certificates delete-available <id>", Short: "Hard-delete a gift cert template",
			Kind: KindMutation, Verb: "DELETE", Path: "/gift-certs/available/{id}",
			Ability: invpkg.Write,
			// Spec: DELETE has no body and Params carries only IdempotencyKey
			// (no DryRun). 409 IDEMPOTENCY_CONFLICT if any issued GiftCertificate
			// references this SKU — caller must void all issued first.
			DryRunMode:     DryRunNotSupported,
			PositionalArgs: []string{"id"},
			Long: "Hard-deletes the SKU template. Returns 409 if any issued gift " +
				"certificate references this template — void those first or accept " +
				"that the lookup will be orphaned.",
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.DeleteAvailableGiftCertificateWithResponse(ctx, id, &gen.DeleteAvailableGiftCertificateParams{IdempotencyKey: args.IdempotencyKeyUUID})
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "AvailableGiftCertificate", id)
			},
		},
		{
			Use: "gift-certificates list-issued", Short: "List issued gift certs",
			Kind: KindRead, Verb: "GET", Path: "/gift-certs/issued", Ability: invpkg.Read,
			Flags: []FlagDef{
				{Name: "limit", Type: "int", Min: 1, Max: 200}, {Name: "cursor", Type: "string"},
				// The five FILTERABLE states, which since 1.65.0 are a strict
				// subset of the states a cert can READ. `scheduled` is derived
				// in the response and absent from the query parameter's own
				// enum, so the server answers --status scheduled with a 422. The
				// enum gate that reads the leading run of this description
				// refuses it locally instead; the sentence is here so an agent
				// that just read "status": "scheduled" off a list knows why.
				//
				// It points at --status active rather than at deliver_at, which
				// is the correction spec 1.67.0 made on the parameter itself:
				// active is the SUPERSET that returns these rows, and a
				// delivered cert KEEPS the deliver_at the buyer chose, so that
				// date is present on both states and classifies neither.
				{Name: "status", Type: "string", Description: "active|redeemed|partial|void|expired — the filterable states. A cert may also READ as scheduled (spec 1.65.0: deliver_at set, delivered_at still null); that state has no filter, and --status active is the superset returning those rows — split them on the status each row carries, not on deliver_at"},
				{Name: "recipient-email", Type: "string", Description: "Filter by recipient email"},
				{Name: "code", Type: "string", Description: "Filter by code"},
				{Name: "since", Type: "string", Description: "ISO 8601 lower-bound on updated_at"},
				{Name: "include-trashed", Type: "bool", Description: "Include soft-deleted rows"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				p := &gen.ListIssuedGiftCertsParams{}
				if v := args.FlagInt("limit"); v != 0 {
					p.Limit = &v
				}
				if v := args.FlagString("cursor"); v != "" {
					p.Cursor = &v
				}
				if v := args.FlagString("status"); v != "" {
					s := gen.ListIssuedGiftCertsParamsStatus(v)
					p.Status = &s
				}
				if v := args.FlagString("recipient-email"); v != "" {
					e := openapi_types.Email(v)
					p.RecipientEmail = &e
				}
				if v := args.FlagString("code"); v != "" {
					p.Code = &v
				}
				if v := args.FlagString("since"); v != "" {
					t, err := time.Parse(time.RFC3339, v)
					if err != nil {
						return nil, fmt.Errorf("--since: invalid RFC3339 timestamp: %w", err)
					}
					p.Since = &t
				}
				if args.FlagBool("include-trashed") {
					t := true
					p.IncludeTrashed = &t
				}
				resp, err := r.Client.ListIssuedGiftCertsWithResponse(ctx, p)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "GiftCertificate", "")
			},
		},
		{
			Use: "gift-certificates get-issued <id>", Short: "Show one issued gift cert",
			Kind: KindRead, Verb: "GET", Path: "/gift-certs/issued/{id}",
			Ability: invpkg.Read, PositionalArgs: []string{"id"},
			Flags: []FlagDef{
				{Name: "include-trashed", Type: "bool", Description: "Include soft-deleted rows, which is the only way to read a certificate back after voiding it"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				p := &gen.ShowIssuedGiftCertParams{}
				if args.FlagBool("include-trashed") {
					t := true
					p.IncludeTrashed = &t
				}
				resp, err := r.Client.ShowIssuedGiftCertWithResponse(ctx, id, p)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "GiftCertificate", id)
			},
		},
		{
			Use: "gift-certificates issue", Short: "Issue a gift cert from a template",
			Kind: KindMutation, Verb: "POST", Path: "/gift-certs/issued",
			Ability: invpkg.Write, DryRunMode: DryRunBody,
			Long: "Issues one certificate from a SKU template.\n\n" +
				"--send-now and --deliver-at answer different questions, and the names " +
				"invite the wrong reading: --send-now decides WHETHER the recipient is " +
				"emailed at all, --deliver-at decides WHEN. They are not alternatives. " +
				"A deferred delivery is --send-now=true AND --deliver-at <date>: the " +
				"mail is not dispatched now, the sweep sends it on the day, and the " +
				"cert reads status \"scheduled\" until it is delivered. --deliver-at on " +
				"its own is " +
				"refused locally, before the request, because a scheduled send the " +
				"caller never enabled sending for would email the recipient anyway.\n\n" +
				"Omitting --expires-at means the certificate NEVER expires on this " +
				"endpoint — the SKU's expiration period is not applied here — so a " +
				"deferred delivery cannot arrive after an expiry that does not exist.",
			Flags: []FlagDef{
				{Name: "available-gift-certificate-id", Type: "string", Required: true, Description: "Source SKU template"},
				{Name: "recipient-email", Type: "string", Required: true, Description: "Recipient email address"},
				{Name: "recipient-name", Type: "string", Required: true, Description: "Recipient full name"},
				{Name: "amount", Type: "int", Required: true, Description: "Issued amount (minor units)"},
				{Name: "send-now", Type: "bool", Description: "Email the redemption code to the recipient (spec field: send_now). WHETHER, not when — with --deliver-at the send is deferred to that date instead of firing on issue"},
				{Name: "sender-message", Type: "string", Description: "Optional personal message included in the recipient email (max 1000 chars)"},
				{Name: "expires-at", Type: "string", Description: "Override expiry (ISO date). Omitted means never expires on this endpoint, not the SKU's expiration period"},
				// WHEN, against --send-now's WHETHER. Spec 1.66.0.
				{Name: "deliver-at", Type: "string", Description: "Hold the recipient's copy until this date (YYYY-MM-DD, today or later; today sends immediately). Requires --send-now=true, which the CLI enforces locally. Must be no later than --expires-at, which the server enforces"},
			},
			ForensicFields: []string{"available-gift-certificate-id", "recipient-email", "amount", "send-now", "deliver-at"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"available-gift-certificate-id": "available_gift_certificate_id",
					"recipient-email":               "recipient_email",
					"recipient-name":                "recipient_name",
					"amount":                        "amount",
					"send-now":                      "send_now",
					"sender-message":                "sender_message",
					"expires-at":                    "expires_at",
					"deliver-at":                    "deliver_at",
				})
				if err != nil {
					return nil, err
				}
				if err := assertDeliverAtRequiresSendNow(body); err != nil {
					// WireBody so the audit row hashes what the gate judged,
					// not the raw --data fallback runMutation uses when a
					// closure returns no result. Same reason as the composed
					// workflow gates.
					return &RunResult{WireBody: body}, err
				}
				resp, err := r.Client.IssueGiftCertWithBodyWithResponse(ctx, &gen.IssueGiftCertParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "GiftCertificate", "")
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "gift-certificates void <id>", Short: "Void an issued gift cert (CS only)",
			Kind: KindMutation, Verb: "POST", Path: "/gift-certs/issued/{id}/void",
			// Spec 1.1.0 moved void from cli:write to cli:cs — voiding kills an
			// instrument the customer paid for, which puts it with the booking
			// mutations rather than with the rest of gift-cert editing. The
			// server also runs GiftCertificatePolicy::delete on top, so a CS
			// token whose user lacks delete_gift_certificate still gets a 403.
			Ability:        invpkg.CS,
			DryRunMode:     DryRunBody,
			PositionalArgs: []string{"id"},
			// Spec 1.72.0 documents the sequence this surface could describe
			// end to end and then not complete: void SOFT-DELETES the
			// certificate, so the obvious next call — read the row back to
			// confirm — answers 404 for the id this command just returned 200
			// for. That read is `get-issued <id> --include-trashed`, a flag
			// that did not exist on get-issued until this sync.
			Long: "Voids an issued certificate, killing an instrument the customer paid for. " +
				"Requires the cli:cs ability, and the server runs the gift-certificate " +
				"delete policy on top, so a CS token whose user lacks " +
				"delete_gift_certificate is still a 403.\n\n" +
				"IT SOFT-DELETES THE ROW. `gift-certificates get-issued <id>` answers 404 " +
				"for this same id one call later — read it back with " +
				"`get-issued <id> --include-trashed`, and count voided certificates with " +
				"`list-issued --include-trashed` or `list-issued --status void`. A total " +
				"taken with neither silently omits every voided instrument.",
			Flags: []FlagDef{
				{Name: "reason", Type: "string", Required: true, Description: "Void reason (required)"},
				{Name: "notify-recipient", Type: "bool", Description: "Notify recipient of void"},
			},
			ForensicFields: []string{"reason", "notify-recipient"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"reason":           "reason",
					"notify-recipient": "notify_recipient",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.VoidGiftCertWithBodyWithResponse(ctx, id, &gen.VoidGiftCertParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "GiftCertificate", id)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "gift-certificates resend <id>", Short: "Resend a gift cert email",
			Kind: KindMutation, Verb: "POST", Path: "/gift-certs/issued/{id}/resend",
			Ability: invpkg.Write, DryRunMode: DryRunBody,
			PositionalArgs: []string{"id"},
			Flags: []FlagDef{
				{Name: "recipient-email", Type: "string", Description: "Override original recipient"},
			},
			ForensicFields: []string{"recipient-email"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"recipient-email": "recipient_email",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.ResendGiftCertWithBodyWithResponse(ctx, id, &gen.ResendGiftCertParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "GiftCertificate", id)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
	}
}

// -----------------------------------------------------------------------------
// 1.66.0 — the deferred-delivery gate
// -----------------------------------------------------------------------------

// assertDeliverAtRequiresSendNow refuses, before the request leaves, a
// scheduled delivery on a request that never enabled sending.
//
// The two flags read as alternatives and are not: --send-now decides WHETHER
// the recipient is emailed, --deliver-at decides WHEN. "Schedule it for the
// 24th" is --send-now=true plus --deliver-at, which looks like a contradiction
// and is the request the operator meant. The row does not persist send_now, so
// the server refuses the pair outright (422) rather than let the sweep email a
// recipient the caller never enabled sending for.
//
// Worth a local gate for the reason the message is: no amount of reading the
// server's 422 makes the pairing intuitive, and the refusal here can name the
// flags the operator actually typed. It is the one half of 1.66.0 the request
// settles on its own — both fields are in the same body, so nothing has to be
// fetched or assumed.
//
// Deliberately NOT gated: deliver_at against expires_at. The server compares
// the two as INSTANTS, parsed in the app timezone, and the CLI knows neither
// that timezone nor how Carbon reads a bare date — so a local comparison could
// refuse a pair hours apart that the server would have taken, and a gate that
// makes a legal request unreachable is worse than no gate. That half stays the
// server's 422 and is documented on --deliver-at, mirroring the choice made for
// `workflows steps create --parent-step-id`.
func assertDeliverAtRequiresSendNow(body []byte) error {
	m, err := decodeBodyFields(body)
	if err != nil {
		return err
	}

	// Only a non-empty string schedules anything. Absent, null and "" all reach
	// the server's own `empty($deliverAt)` early return, which refuses nothing,
	// and a non-string reaches its `date` rule, which names the malformed value
	// better than this gate could.
	deliverAt, ok := m["deliver_at"].(string)
	if !ok || deliverAt == "" {
		return nil
	}

	if !sendNowIsProvablyFalse(m["send_now"]) {
		return nil
	}

	return &api.ExitError{
		Err: fmt.Errorf(
			"--deliver-at schedules the recipient's email, so it requires --send-now=true "+
				"(got %s). The two are not alternatives: --send-now says whether the "+
				"recipient is emailed at all, --deliver-at says when. Pass both to defer "+
				"the send to %s, or drop --deliver-at to keep the cert unsent",
			describeSendNow(m["send_now"]), deliverAt,
		),
		Code: api.ExitValidation,
	}
}

// sendNowIsProvablyFalse answers only for the spellings the server's own
// `boolean` rule accepts: true, false, 1, 0, "1", "0". Those are the only
// values that reach `$this->boolean('send_now')` at all — anything else is a
// 422 on the rule itself, with a better message than a gate could give — so
// everything outside that set returns false here and travels to the server.
//
// Erring that way is the point: this gate may only refuse a request the server
// would certainly have refused.
func sendNowIsProvablyFalse(v any) bool {
	switch t := v.(type) {
	case nil:
		// Absent or an explicit JSON null. `sometimes` skips the rule and
		// `$this->boolean()` reads a missing key as false.
		return true
	case bool:
		return !t
	case json.Number:
		return t.String() == "0"
	case string:
		return t == "0"
	}
	return false
}

// describeSendNow names what the body carried, so the refusal distinguishes
// "you omitted it" from "you set it to false".
func describeSendNow(v any) string {
	if v == nil {
		return "no --send-now"
	}
	return fmt.Sprintf("send_now: %v", v)
}
