package inventory

import (
	"context"

	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
	"github.com/captainbook/captainbook-cli/internal/inventory/gen"
)

// questionsDefs declares the questions resource: list, get, create, update,
// delete, restore.
func questionsDefs() []CommandDef {
	return []CommandDef{
		{
			Use: "questions list", Short: "List questions", Kind: KindRead,
			Verb: "GET", Path: "/questions", Ability: invpkg.Read,
			// NOTE: no --since. The `questions` table carries no
			// created_at / updated_at columns at all, so there is nothing for
			// the filter to bound — `/questions` REMOVED the parameter and now
			// answers 422. That 422 is deliberate on the server's part: a
			// silently-unfiltered page is what a polling client would
			// misread as "nothing changed since last run". There is no
			// incremental-sync signal here; list in full and diff
			// client-side. Re-adding the flag would not compile —
			// gen.ListQuestionsParams has no Since field.
			Flags: []FlagDef{
				{Name: "limit", Type: "int", Min: 1, Max: 200}, {Name: "cursor", Type: "string"},
				{Name: "product-option-id", Type: "int", Min: 1, Description: "Filter by option"},
				{Name: "required", Type: "bool", Description: "Filter required-only"},
				{Name: "include-trashed", Type: "bool"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				p := &gen.ListQuestionsParams{}
				if v := args.FlagInt("limit"); v != 0 {
					p.Limit = &v
				}
				if v := args.FlagString("cursor"); v != "" {
					p.Cursor = &v
				}
				if args.FlagSet("product-option-id") {
					v := args.FlagInt("product-option-id")
					p.ProductOptionId = &v
				}
				if args.FlagSet("required") {
					b := args.FlagBool("required")
					p.Required = &b
				}
				if args.FlagBool("include-trashed") {
					t := true
					p.IncludeTrashed = &t
				}
				resp, err := r.Client.ListQuestionsWithResponse(ctx, p)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "Question", "")
			},
		},
		{
			Use: "questions get <id>", Short: "Show one question", Kind: KindRead,
			Verb: "GET", Path: "/questions/{id}", Ability: invpkg.Read,
			PositionalArgs: []string{"id"},
			Flags: []FlagDef{
				{Name: "include-trashed", Type: "bool", Description: "Include soft-deleted"},
			},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				p := &gen.ShowQuestionParams{}
				if args.FlagBool("include-trashed") {
					t := true
					p.IncludeTrashed = &t
				}
				resp, err := r.Client.ShowQuestionWithResponse(ctx, id, p)
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "Question", id)
			},
		},
		{
			Use: "questions create", Short: "Create a question", Kind: KindMutation,
			Verb: "POST", Path: "/questions", Ability: invpkg.Write, DryRunMode: DryRunBody,
			Flags: []FlagDef{
				{Name: "label", Type: "string", Required: true, Description: "Question text shown to customer"},
				{Name: "type", Type: "string", Required: true, Description: "text|textarea|select|date|number|boolean"},
				{Name: "product-option-id", Type: "string", Required: true, Description: "Owning product option"},
				{Name: "required", Type: "bool", Description: "Whether the answer is required"},
				{Name: "options", Type: "stringSlice", Description: "Options (for type=select)"},
			},
			ForensicFields: []string{"label", "type", "required", "options"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"label":             "label",
					"type":              "type",
					"product-option-id": "product_option_id",
					"required":          "required",
					"options":           "options",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.CreateQuestionWithBodyWithResponse(ctx, &gen.CreateQuestionParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "Question", "")
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "questions update <id>", Short: "Update a question", Kind: KindMutation,
			Verb: "PATCH", Path: "/questions/{id}", Ability: invpkg.Write,
			DryRunMode: DryRunBody, PositionalArgs: []string{"id"},
			Flags: []FlagDef{
				{Name: "label", Type: "string", Description: "Question text shown to customer"},
				{Name: "type", Type: "string", Description: "text|textarea|select|date|number|boolean"},
				{Name: "required", Type: "bool", Description: "Whether the answer is required"},
				{Name: "options", Type: "stringSlice", Description: "Options (for type=select)"},
			},
			ForensicFields: []string{"label", "type", "required", "options"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, map[string]string{
					"label":    "label",
					"type":     "type",
					"required": "required",
					"options":  "options",
				})
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.UpdateQuestionWithBodyWithResponse(ctx, id, &gen.UpdateQuestionParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "Question", id)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
		{
			Use: "questions delete <id>", Short: "Soft-delete a question", Kind: KindMutation,
			Verb: "DELETE", Path: "/questions/{id}", Ability: invpkg.Write,
			DryRunMode: DryRunNotSupported, PositionalArgs: []string{"id"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.DeleteQuestionWithResponse(ctx, id, &gen.DeleteQuestionParams{IdempotencyKey: args.IdempotencyKeyUUID})
				if err != nil {
					return nil, err
				}
				return ParseGenResponse(resp.Body, resp.HTTPResponse, "Question", id)
			},
		},
		{
			Use: "questions restore <id>", Short: "Restore a soft-deleted question",
			Kind: KindMutation, Verb: "POST", Path: "/questions/{id}/restore",
			Ability: invpkg.Write, DryRunMode: DryRunBody, PositionalArgs: []string{"id"},
			Run: func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error) {
				id, err := pathArg(args)
				if err != nil {
					return nil, err
				}
				body, err := JSONBodyFromArgs(args, args.DryRun, nil)
				if err != nil {
					return nil, err
				}
				resp, err := r.Client.RestoreQuestionWithBodyWithResponse(ctx, id, &gen.RestoreQuestionParams{IdempotencyKey: args.IdempotencyKeyUUID}, "application/json", asReader(body))
				if err != nil {
					return &RunResult{WireBody: body}, err
				}
				res, err := ParseGenResponse(resp.Body, resp.HTTPResponse, "Question", id)
				if res != nil {
					res.WireBody = body
				}
				return res, err
			},
		},
	}
}
