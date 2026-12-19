package inventory

import (
	"context"
	"fmt"
	"time"

	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
	"github.com/captainbook/captainbook-cli/internal/inventory/gen"
)

// locationsDefs declares the locations resource: list, get, create, update,
// delete.
//
// Locations are start / end / meeting points referenced by products. Type
// enum (PRIMARY|START|END|VISITED|SECONDARY) lives on both list filter and
// create/update body.
//
// Per spec: deleteLocation has NO dry-run (Params carries only IdempotencyKey,
// no body). Returns 409 if the location is still referenced by published
// products — caller must detach first.
// locationPermissionNote is the 1.74.0 BREAKING change on all three location
// writes.
//
// The CLI cannot pre-empt it. `cli:write` is a TOKEN ability and the runner's
// ability gate is all it can check; `create_location` / `update_location` /
// `delete_location` are the web UI's per-USER role permissions, which this
// surface cannot read. So the note exists to make the 403 legible rather than
// to avoid it.
const locationPermissionNote = "\n\nPERMISSIONS (spec 1.74.0, breaking). This write now runs the web UI's own " +
	"location permission, not just the cli:write ability, and answers 403 FORBIDDEN " +
	"without it."

// locationPermissionPreviewNote is the half of the permission change that only
// create and update can observe: the check now runs on the dry run too, where it
// used to pass on the ability alone, so a preview is finally evidence the write
// is permitted and not only well-formed.
//
// It is separate because `locations delete` has NO dry run at all
// (DryRunNotSupported, below) — a --dry-run there is refused locally and never
// reaches a permission check, so appending this to its help would describe a
// preview the command cannot perform. The reorder sentence rides along for the
// same reason: --itinerary-position is a flag on create and update only.
const locationPermissionPreviewNote = " The check runs on --dry-run too, where it used to " +
	"succeed on the ability alone. A reorder (--itinerary-position) needs update_location on " +
	"EVERY location of the product, as dragging on the product screen does."

// locationItineraryNote describes what the four itinerary flags are for. It is
// one concept rather than four fields: a product's itinerary IS its locations
// that carry a duration, in itinerary_position order, and Airbnb sells each one
// as an agenda item.
const locationItineraryNote = "\n\nITINERARY. A location attached to a PRODUCT whose --duration-minutes is set " +
	"is a STEP of that experience. The itinerary is exactly those locations, read in " +
	"--itinerary-position order; `locations list --product-id <id>` reads one " +
	"product's in that order. --description, --duration-minutes, --step-photo-id and " +
	"--itinerary-position are a 422 on a location attached to anything else."

func locationsDefs() []CommandDef {
	return []CommandDef{
		{
			Use: "locations list", Short: "List locations (start, end, meeting points)",
			Kind: KindRead, Verb: "GET", Path: "/locations", Ability: invpkg.Read,
			Flags: []FlagDef{
				{Name: "limit", Type: "int", Min: 1, Max: 200, Description: "Page size"},
				{Name: "cursor", Type: "string", Description: "Pagination cursor"},
				{Name: "type", Type: "string", Description: "PRIMARY|START|END|VISITED|SECONDARY"},
				{Name: "product-id", Type: "int", Min: 1, Description: "Only the locations attached to this product. Its itinerary is the subset carrying a duration_minutes, read in itinerary_position order"},
				{Name: "since", Type: "string", Description: "ISO 8601 lower-bound on updated_at"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				p := &gen.ListLocationsParams{}
				if v := args.FlagInt("limit"); v != 0 {
					p.Limit = &v
				}
				if v := args.FlagString("cursor"); v != "" {
					p.Cursor = &v
				}
				if v := args.FlagString("type"); v != "" {
					t := gen.ListLocationsParamsType(v)
					p.Type = &t
				}
				if args.FlagSet("product-id") {
					// PositiveIntegerId is "an integer or a digit string", so
					// codegen makes it a union struct whose only field is an
					// unexported json.RawMessage. Same shape as `bookings list
					// --include`, and the same reason its wire form is pinned
					// by a test: nothing visible here says whether the
					// generated form-encoder sends 42, "42" or nothing at all.
					var pid gen.PositiveIntegerId
					if err := pid.FromPositiveIntegerId0(args.FlagInt("product-id")); err != nil {
						return nil, fmt.Errorf("--product-id: %w", err)
					}
					p.ProductId = &pid
				}
				if v := args.FlagString("since"); v != "" {
					t, err := time.Parse(time.RFC3339, v)
					if err != nil {
						return nil, fmt.Errorf("--since: invalid RFC3339 timestamp: %w", err)
					}
					p.Since = &t
				}
				resp, err := r.Client.ListLocationsWithResponse(ctx, p)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "Location", "")
			},
		},
		{
			Use: "locations get <id>", Short: "Show one location",
			Kind: KindRead, Verb: "GET", Path: "/locations/{id}", Ability: invpkg.Read,
			PositionalArgs: []string{"id"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.ShowLocationWithResponse(ctx, id)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "Location", id)
			},
		},
		{
			Use: "locations create", Short: "Create a location", Kind: KindMutation,
			Verb: "POST", Path: "/locations", Ability: invpkg.Write, DryRunMode: DryRunBody,
			Long: "Every location must be attached to an owning record. Specify --attach-to " +
				"(product|organisation|partner) and --attach-to-id (the owner row's id). The CLI " +
				"never exposes Eloquent FQCNs. --address is used as street_address when " +
				"--street-address isn't supplied." +
				locationItineraryNote + locationPermissionNote + locationPermissionPreviewNote,
			Flags: []FlagDef{
				{Name: "type", Type: "string", Required: true, Description: "PRIMARY|START|END|VISITED|SECONDARY"},
				{Name: "name", Type: "string", Required: true, Description: "Location name"},
				{Name: "address", Type: "string", Required: true, Description: "Postal address (used as street_address fallback)"},
				{Name: "attach-to", Type: "string", Required: true, Description: "product|organisation|partner"},
				{Name: "attach-to-id", Type: "string", Required: true, Description: "Id of the owning record"},
				{Name: "street-address", Type: "string", Description: "Preferred — persisted directly"},
				{Name: "city", Type: "string", Description: "City"},
				// 1.41.0 widened this and changed what comes BACK. The column is
				// alpha-3 everywhere else in the product, so a client that
				// followed the old "exactly two characters" wrote an alpha-2
				// into an alpha-3 column — and the Viator tour-list feed threw
				// on it, taking GET /viator/tourlist down for a whole account
				// until the row was corrected. The description has to say which
				// shape is STORED, not only which are accepted: a caller
				// asserting country_code == "CH" on its own create's response
				// is now wrong.
				{Name: "country-code", Type: "string", Description: "ISO 3166-1 alpha-2, alpha-3, or an English country name. NORMALISED TO ALPHA-3 before persisting (CH, CHE and Switzerland all store CHE), so the value you read back is not necessarily the one you sent. A value resolving to no country is a 422."},
				{Name: "postal-code", Type: "string", Description: "Postal code"},
				{Name: "region", Type: "string", Description: "Region / state / department"},
				{Name: "latitude", Type: "float", Description: "Latitude (decimal)"},
				{Name: "longitude", Type: "float", Description: "Longitude (decimal)"},
				{Name: "google-place-id", Type: "string", Description: "Google Maps place ID"},
				// Itinerary step fields (spec 1.74.0). A location attached to a
				// product whose duration_minutes is set IS a step of that
				// product's experience, which is what Airbnb sells as an
				// agenda item. All four are a 422 on a location attached to
				// anything other than a product.
				//
				// duration_minutes and step_photo_id are typed
				// `[integer, "null"]` upstream and null is the documented way
				// to take a location back OUT of the itinerary, or to drop its
				// photo. An int flag cannot express that, and the spec's own
				// `minimum: 1` rules out borrowing 0 as a sentinel, so the
				// clearing half of both fields is reachable only through
				// --data. Recorded in TODOS.md rather than worked around here.
				{Name: "description", Type: "string", Description: "The location's text: an itinerary step's own description, or a START location's directions to the meeting point. Product locations only"},
				{Name: "duration-minutes", Type: "int", Min: 1, Max: 1440, Description: "Makes this location a step of its product's itinerary, lasting this many minutes (1-1440). A channel may round it for display; the stored value is the one you send. Product locations only. To take a step back out, pass --data with duration_minutes set to null"},
				{Name: "step-photo-id", Type: "int", Min: 1, Description: "The step's photo: the id of one of the product's OWN media, from media list <product-id>. Any other id is a 422. Product locations only. To drop the photo, pass --data with step_photo_id set to null"},
				{Name: "itinerary-position", Type: "int", Min: 1, Description: "Move this location to this 1-based place among the product's locations, the reorder the product screen does by dragging. Only a VISITED or SECONDARY location moves, and only within the visited group; PRIMARY, START and END keep their place and are a 422 here. Product locations only"},
			},
			ForensicFields: []string{"type", "name", "attach-to", "attach-to-id", "duration-minutes", "itinerary-position"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"type":            "type",
					"name":            "name",
					"address":         "address",
					"attach-to":       "attach_to",
					"attach-to-id":    "attach_to_id",
					"street-address":  "street_address",
					"city":            "city",
					"country-code":    "country_code",
					"postal-code":     "postal_code",
					"region":          "region",
					"latitude":        "latitude",
					"longitude":       "longitude",
					"google-place-id": "google_place_id",

					"description":        "description",
					"duration-minutes":   "duration_minutes",
					"step-photo-id":      "step_photo_id",
					"itinerary-position": "itinerary_position",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.CreateLocationWithBodyWithResponse(ctx, &gen.CreateLocationParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "Location", "")
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "locations update <id>", Short: "Update a location", Kind: KindMutation,
			Verb: "PATCH", Path: "/locations/{id}", Ability: invpkg.Write, DryRunMode: DryRunBody,
			PositionalArgs: []string{"id"},
			// The spec's UpdateLocationRequest description names `region` and
			// `street_address` among the fields the controller persists, and
			// declares NEITHER as a property — so no TYPED field generated from
			// it can carry either, this CLI's flags included. 1.74.0 rewrote
			// that sentence and left the contradiction in place. Tracked in
			// TODOS.md (captainbook/captainbook#9469).
			//
			// What that does NOT settle is --data, which is not generated: the
			// overlay carries undeclared keys to the wire verbatim (see
			// JSONBodyFromArgs), so `--data '{"region":"VD"}'` IS sent and the
			// server decides. An earlier wording here said --data was "no
			// escape hatch either", which told an operator a path they have was
			// closed. The help below states what the CLI transmits and leaves
			// persistence to the server, since that half is exactly what the
			// contradiction makes unknowable from here.
			Long: "Updates a location. Flags are --type, --name, --address (persisted " +
				"as street_address), --latitude, --longitude, --google-place-id, --description " +
				"and the four itinerary fields below. The address COMPONENTS have no flags here: " +
				"--street-address, --city, --country-code, --postal-code and --region exist on " +
				"create and nowhere else, and UpdateLocationRequest declares no such properties. " +
				"--data still sends them unchanged, and the server decides whether they persist — " +
				"the spec's own prose says the controller persists region, which it never declares " +
				"(captainbook/captainbook#9469), while city, postal_code and country_code are in " +
				"neither list. timezone and notes are accepted and dropped " +
				"on persist by both verbs." +
				locationItineraryNote + locationPermissionNote + locationPermissionPreviewNote,
			Flags: []FlagDef{
				{Name: "type", Type: "string", Description: "PRIMARY|START|END|VISITED|SECONDARY"},
				{Name: "name", Type: "string", Description: "Location name"},
				{Name: "address", Type: "string", Description: "Postal address (persisted as street_address)"},
				{Name: "latitude", Type: "float", Description: "Latitude (decimal)"},
				{Name: "longitude", Type: "float", Description: "Longitude (decimal)"},
				{Name: "google-place-id", Type: "string", Description: "Google Maps place ID"},
				// Itinerary step fields (spec 1.74.0). A location attached to a
				// product whose duration_minutes is set IS a step of that
				// product's experience, which is what Airbnb sells as an
				// agenda item. All four are a 422 on a location attached to
				// anything other than a product.
				//
				// duration_minutes and step_photo_id are typed
				// `[integer, "null"]` upstream and null is the documented way
				// to take a location back OUT of the itinerary, or to drop its
				// photo. An int flag cannot express that, and the spec's own
				// `minimum: 1` rules out borrowing 0 as a sentinel, so the
				// clearing half of both fields is reachable only through
				// --data. Recorded in TODOS.md rather than worked around here.
				{Name: "description", Type: "string", Description: "The location's text: an itinerary step's own description, or a START location's directions to the meeting point. Product locations only"},
				{Name: "duration-minutes", Type: "int", Min: 1, Max: 1440, Description: "Makes this location a step of its product's itinerary, lasting this many minutes (1-1440). A channel may round it for display; the stored value is the one you send. Product locations only. To take a step back out, pass --data with duration_minutes set to null"},
				{Name: "step-photo-id", Type: "int", Min: 1, Description: "The step's photo: the id of one of the product's OWN media, from media list <product-id>. Any other id is a 422. Product locations only. To drop the photo, pass --data with step_photo_id set to null"},
				{Name: "itinerary-position", Type: "int", Min: 1, Description: "Move this location to this 1-based place among the product's locations, the reorder the product screen does by dragging. Only a VISITED or SECONDARY location moves, and only within the visited group; PRIMARY, START and END keep their place and are a 422 here. Product locations only"},
			},
			ForensicFields: []string{"type", "name", "duration-minutes", "itinerary-position"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"type":            "type",
					"name":            "name",
					"address":         "address",
					"latitude":        "latitude",
					"longitude":       "longitude",
					"google-place-id": "google_place_id",

					"description":        "description",
					"duration-minutes":   "duration_minutes",
					"step-photo-id":      "step_photo_id",
					"itinerary-position": "itinerary_position",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.UpdateLocationWithBodyWithResponse(ctx, id, &gen.UpdateLocationParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "Location", id)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "locations delete <id>", Short: "Hard-delete a location",
			Kind: KindMutation, Verb: "DELETE", Path: "/locations/{id}",
			Ability: invpkg.Write,
			// Spec: DELETE has no body and Params carries only IdempotencyKey
			// (no DryRun). 409 RESOURCE_IN_USE if the location is still
			// referenced by published products — detach first.
			DryRunMode:     DryRunNotSupported,
			PositionalArgs: []string{"id"},
			Long: "Hard-deletes the location. Returns 409 if the location is still " +
				"referenced by published products — detach those references first." +
				locationPermissionNote,
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.DeleteLocationWithResponse(ctx, id, &gen.DeleteLocationParams{IdempotencyKey: args.IdempotencyKeyUUID})
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "Location", id)
			},
		},
	}
}
