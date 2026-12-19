package inventory

import (
	"context"
	"fmt"

	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
	"github.com/captainbook/captainbook-cli/internal/inventory/gen"
)

// pricingTierPushNote is the 1.73.0 change, stated once and appended to all
// four writes.
//
// Before 1.73.0 these four dispatched NOTHING. A price an agent changed here
// reached the widget and left every channel on the old number indefinitely,
// while the identical edit made in the web UI pushed everywhere — so the CLI
// was the one surface on which a repricing silently half-landed. It is in the
// help text rather than only in a comment because the operator-visible fact
// changed in both directions: the write now has reach it did not have, and
// PATCH now moves departures already on the calendar.
const pricingTierPushNote = "\n\nSince spec 1.73.0 this write ANNOUNCES the price change: the channels are " +
	"pushed, the channel-policy overlays for the product's future departures are " +
	"invalidated, and the catalogue reads are refreshed. Before 1.73.0 it dispatched " +
	"nothing, so a price changed here stayed on the widget alone."

// pricingTierPatchNote is the half of 1.73.0 that only PATCH carries, and the
// half with a blast radius: it edits rows the caller did not name.
const pricingTierPatchNote = "\n\nA new --amount also reaches the departures ALREADY on the calendar. Any " +
	"future availability still carrying a per-slot override EQUAL to the price being " +
	"replaced is released and follows the catalogue again; one carrying a DIFFERENT " +
	"override keeps it. So the change reaches every departure that was following the " +
	"catalogue, which is not the same as every departure — reprice the rest with " +
	"`availabilities update <id> --fares` or `availabilities bulk-update pricing`."

// pricingTiersDefs declares pricing tiers: list, get, create, update,
// delete, restore.
//
// Per brief: deletePricingTier docs say "always --dry-run first" but the
// spec defines no dry_run input on the delete endpoint — treat as
// NotSupported. The user-facing recommendation lives in the long help.
//
// Tuned diff renderer: "PricingTier".
func pricingTiersDefs() []CommandDef {
	return []CommandDef{
		{
			Use: "pricing-tiers list", Short: "List pricing tiers", Kind: KindRead,
			Verb: "GET", Path: "/pricing-tiers", Ability: invpkg.Read,
			// NOTE: no --since. The `pricing_tiers` table carries no
			// created_at / updated_at columns at all, so there is nothing for
			// the filter to bound — `/pricing-tiers` REMOVED the parameter and now
			// answers 422. That 422 is deliberate on the server's part: a
			// silently-unfiltered page is what a polling client would
			// misread as "nothing changed since last run". There is no
			// incremental-sync signal here; list in full and diff
			// client-side. Re-adding the flag would not compile —
			// gen.ListPricingTiersParams has no Since field.
			Flags: []FlagDef{
				{Name: "limit", Type: "int", Min: 1, Max: 200, Description: "Page size"},
				{Name: "cursor", Type: "string", Description: "Pagination cursor"},
				{Name: "product-id", Type: "int", Min: 1, Description: "Filter by parent product (via the pricing_category relation). Mutually exclusive with --availability-id."},
				{Name: "availability-id", Type: "int", Min: 1, Description: "Scope to tiers reachable from this availability's product; overlays per-slot pivot fares onto the tier's amount and adds default_amount/is_override. Mutually exclusive with --product-id (combining the two returns 422)."},
				{Name: "include-trashed", Type: "bool", Description: "Include soft-deleted"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				// Client-side gate for the documented 422: `product_id` and
				// `availability_id` describe overlapping scopes and the
				// server rejects them together. Catching it here saves a
				// round-trip and surfaces a friendlier message.
				// Read through FlagSet, not FlagString: both flags are typed
				// `int`, and RunArgs.FlagString type-asserts to string, so it
				// returns "" for an int-valued flag however it was set. Asking
				// FlagString here made this gate permanently false — the two
				// params went to the wire together and the server answered the
				// 422 this exists to pre-empt. Nothing caught it: the suite
				// passed, both drift directions passed, and the gate still read
				// correctly.
				if args.FlagSet("product-id") && args.FlagSet("availability-id") {
					return nil, fmt.Errorf("--product-id and --availability-id are mutually exclusive")
				}
				p := &gen.ListPricingTiersParams{}
				if v := args.FlagInt("limit"); v != 0 {
					p.Limit = &v
				}
				if v := args.FlagString("cursor"); v != "" {
					p.Cursor = &v
				}
				if args.FlagSet("product-id") {
					v := args.FlagInt("product-id")
					p.ProductId = &v
				}
				if args.FlagSet("availability-id") {
					v := args.FlagInt("availability-id")
					p.AvailabilityId = &v
				}
				if args.FlagBool("include-trashed") {
					t := true
					p.IncludeTrashed = &t
				}
				resp, err := r.Client.ListPricingTiersWithResponse(ctx, p)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "PricingTier", "")
			},
		},
		{
			Use: "pricing-tiers get <id>", Short: "Show one pricing tier", Kind: KindRead,
			Verb: "GET", Path: "/pricing-tiers/{id}", Ability: invpkg.Read,
			PositionalArgs: []string{"id"},
			Flags: []FlagDef{
				{Name: "availability-id", Type: "int", Min: 1, Description: "Overlay the per-slot override for this availability onto the tier's amount and surface default_amount/is_override. Returns 404 if the tier isn't reachable from the availability's product."},
				{Name: "include-trashed", Type: "bool", Description: "Include soft-deleted rows"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				p := &gen.ShowPricingTierParams{}
				if args.FlagBool("include-trashed") {
					t := true
					p.IncludeTrashed = &t
				}
				if args.FlagSet("availability-id") {
					v := args.FlagInt("availability-id")
					p.AvailabilityId = &v
				}
				resp, err := r.Client.ShowPricingTierWithResponse(ctx, id, p)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "PricingTier", id)
			},
		},
		{
			Use: "pricing-tiers create", Short: "Create a pricing tier", Kind: KindMutation,
			Verb: "POST", Path: "/pricing-tiers", Ability: invpkg.Write,
			DryRunMode: DryRunBody,
			Long: "Pricing tier = headcount band on a parent PricingCategory (the named bucket like " +
				"Adults/Children). --pricing-category-id and --amount are required; --min/--max " +
				"describe the inclusive headcount band (--max omitted = open-ended)." +
				pricingTierPushNote,
			Flags: []FlagDef{
				{Name: "pricing-category-id", Type: "string", Required: true, Description: "Owning PricingCategory row"},
				{Name: "amount", Type: "int", Required: true, Description: "Price (minor units, persisted as the fare column)"},
				{Name: "min", Type: "int", Description: "Inclusive lower bound of the headcount band"},
				{Name: "max", Type: "int", Description: "Inclusive upper bound; omit for open-ended"},
			},
			ForensicFields: []string{"pricing-category-id", "amount", "min", "max"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"pricing-category-id": "pricing_category_id",
					"amount":              "amount",
					"min":                 "min",
					"max":                 "max",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.CreatePricingTierWithBodyWithResponse(ctx, &gen.CreatePricingTierParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "PricingTier", "")
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "pricing-tiers update <id>", Short: "Update a pricing tier", Kind: KindMutation,
			Verb: "PATCH", Path: "/pricing-tiers/{id}", Ability: invpkg.Write,
			DryRunMode:     DryRunBody,
			PositionalArgs: []string{"id"},
			Long: "Update a tier. Sending --pricing-category-id reparents the tier under a " +
				"different PricingCategory (404 if the target category doesn't exist)." +
				pricingTierPushNote + pricingTierPatchNote,
			Flags: []FlagDef{
				{Name: "pricing-category-id", Type: "string", Description: "Reparent under a different PricingCategory"},
				{Name: "amount", Type: "int", Description: "Price (minor units, persisted as the fare column)"},
				{Name: "min", Type: "int", Description: "Inclusive lower bound of the headcount band"},
				{Name: "max", Type: "int", Description: "Inclusive upper bound; omit for open-ended"},
			},
			ForensicFields: []string{"pricing-category-id", "amount", "min", "max"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"pricing-category-id": "pricing_category_id",
					"amount":              "amount",
					"min":                 "min",
					"max":                 "max",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.UpdatePricingTierWithBodyWithResponse(ctx, id, &gen.UpdatePricingTierParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "PricingTier", id)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "pricing-tiers delete <id>", Short: "Soft-delete a pricing tier", Kind: KindMutation,
			Verb: "DELETE", Path: "/pricing-tiers/{id}", Ability: invpkg.Write,
			// D32: spec defines no dry-run input. Treat as NotSupported.
			DryRunMode: DryRunNotSupported,
			Long: "Soft-deletes a pricing tier. This endpoint does NOT support --dry-run; " +
				"docs recommend running `pricing-tiers get <id>` first to inspect downstream " +
				"impact (availabilities + bookings referencing this tier)." +
				pricingTierPushNote,
			PositionalArgs: []string{"id"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.DeletePricingTierWithResponse(ctx, id, &gen.DeletePricingTierParams{IdempotencyKey: args.IdempotencyKeyUUID})
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "PricingTier", id)
			},
		},
		{
			Use: "pricing-tiers restore <id>", Short: "Restore a soft-deleted pricing tier",
			Kind: KindMutation, Verb: "POST", Path: "/pricing-tiers/{id}/restore",
			Ability: invpkg.Write, DryRunMode: DryRunBody,
			PositionalArgs: []string{"id"},
			Long:           "Restores a soft-deleted pricing tier." + pricingTierPushNote,
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, nil)
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.RestorePricingTierWithBodyWithResponse(ctx, id, &gen.RestorePricingTierParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "PricingTier", id)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
	}
}
