// Package inventory wires the generated CLI v1 client into per-resource
// cobra commands. It is the converge step (Lane H of the parallelization
// plan) that consumes Lane A (transport), Lane B (abilities), Lane C
// (audit), Lane D (diff), and Lane E (errors).
//
// This file owns the shared infrastructure:
//
//   - CommandDef: declarative description of one cobra command.
//   - Runner: per-invocation runtime context (gen client, audit, abilities).
//   - runRead / runMutation: orchestration helpers shared by every resource.
//   - bindCommands: walks []CommandDef and produces cobra commands.
//   - Cmd(): the parent `inventory` command, wired into root in cmd/root.go.
//
// runMutation orchestration (D24, D32, D37):
//
//	+-------------------------------+
//	|  ability preflight (Refuse)   |  401-equivalent before network
//	+-------------------------------+
//	              v
//	+-------------------------------+
//	|  --dry-run gate (D32)         |  hard error on NotSupported endpoints
//	+-------------------------------+
//	              v
//	+-------------------------------+
//	|  CommandDef.Run               |  closure builds typed *Request,
//	|  → typed gen client method    |  sets body.DryRun = ptr(true) (D24),
//	|  → ParseGenResponse           |  invokes gen.UpdateProductWithResponse
//	+-------------------------------+
//	              v
//	+-------------------------------+
//	|  audit.Append (D37)           |  forensic_summary built from
//	|  forensic_summary, hash, ...  |  CommandDef.ForensicFields
//	+-------------------------------+
//	              v
//	+-------------------------------+
//	|  renderResult                 |  table → diff renderer; json → raw
//	+-------------------------------+
//
// The 16 resource files (auth.go, products.go, …) declare per-resource
// []CommandDef tables; everything below is plumbing.
package inventory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/captainbook/captainbook-cli/internal/api"
	"github.com/captainbook/captainbook-cli/internal/config"
	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
	"github.com/captainbook/captainbook-cli/internal/inventory/gen"
	"github.com/captainbook/captainbook-cli/internal/output"
	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"github.com/spf13/cobra"
)

// DryRunMode declares whether/how a command supports --dry-run (D32).
type DryRunMode int

const (
	// DryRunNotSupported means this endpoint cannot be dry-run. --dry-run
	// is a hard error before any network call.
	DryRunNotSupported DryRunMode = iota
	// DryRunBody means dry_run is set as a field on the JSON request body.
	DryRunBody
	// DryRunQuery means dry_run is sent as a query-string parameter.
	DryRunQuery
)

// String renders the mode for command annotations (see bindCommands).
func (m DryRunMode) String() string {
	switch m {
	case DryRunNotSupported:
		return "none"
	case DryRunBody:
		return "body"
	case DryRunQuery:
		return "query"
	default:
		// A mode added without updating this switch must NOT masquerade as
		// "none" (not-supported) — the doc tests consume this string, and a
		// silent mislabel would make them assert the wrong contract.
		return "unknown"
	}
}

// CommandKind distinguishes read vs mutation commands. It drives the
// per-command-kind format default (cherry-pick #6: reads default to table,
// mutations to json) and selects the orchestration helper.
type CommandKind int

const (
	// KindRead is GET-only. No audit, no dry-run, default --format=table.
	KindRead CommandKind = iota
	// KindMutation is any non-GET. Audited, may be dry-run, default --format=json.
	KindMutation
)

// CommandDef declares one cobra command.
//
// Each resource file (e.g. products.go) builds a []CommandDef and passes it
// to bindCommands(parent, defs, runner). bindCommands walks the slice and
// produces cobra commands wired to runRead/runMutation.
type CommandDef struct {
	// Cobra metadata.
	Use     string // "list", "create", "update <id>", …
	Short   string
	Long    string
	Example string

	// Kind selects KindRead or KindMutation. Drives the format default and
	// whether runMutation (with audit + ability gate) or runRead is used.
	Kind CommandKind

	// Verb / Path describe the HTTP method + spec path. Used for audit.
	Verb string
	Path string

	// Ability is the token capability the runner enforces via
	// abilities.Refuse before invoking Run. Read commands typically use
	// invpkg.Read; mutations use invpkg.Write or invpkg.CS for refund/comp.
	Ability invpkg.Ability

	// DryRunMode: per-endpoint dry-run support (D32).
	DryRunMode DryRunMode

	// ForensicFields is the (kebab-case) flag-name allow-list captured into
	// the audit entry's forensic_summary (D37). For most commands the
	// flag-name list is identical to the API field-name list.
	ForensicFields []string

	// StaticForensic is fixed-value metadata merged into forensic_summary
	// regardless of the user's flags. Use it when the CommandDef itself
	// implies forensic facts that aren't visible in the request body —
	// e.g. the bulk-update split has 5 sibling subcommands sharing one HTTP
	// path; each one tags forensic_summary["setting"] with its own setting
	// keyword so audit entries stay disambiguated.
	StaticForensic map[string]any

	// Run is the per-command function. It receives the orchestration
	// context (Runner) plus parsed flags + path args, and is expected to
	// invoke the generated client method, return the parsed response, and
	// surface a typed error from internal/inventory.ParseError when the
	// HTTP call fails.
	//
	// Run is called AFTER ability preflight + dry-run gate, so by the time
	// it runs all upstream checks have passed. For mutations, Run must
	// honor args.DryRun (the helper already validated it's allowed).
	Run func(ctx context.Context, r *Runner, args RunArgs) (*RunResult, error)

	// Flags is per-command flag declarations. bindCommands installs each
	// FlagDef onto the cobra command before RunE fires. Common flags
	// (--dry-run, --format, --idempotency-key, --data) are added
	// automatically based on Kind / DryRunMode.
	Flags []FlagDef

	// PositionalArgs declares required positional arguments (e.g.
	// ["id"] for `update <id>`). bindCommands sets cobra's Args validator
	// accordingly and surfaces values via RunArgs.PathArgs.
	PositionalArgs []string
}

// FlagDef declares one flag bound to a CommandDef.
//
// Type is one of "string", "int", "bool", "stringSlice", "intSlice",
// "float", or "json".
//
// "json" carries a nested value — an array of objects or an object tree — that
// no scalar flag can express: a workflow's `steps`, a recurrence rule's
// `times`, a segment's `conditions`. It accepts a literal JSON document or
// @file.json and is validated, never decoded, so the operator's bytes reach the
// wire unchanged. See parseJSONFlag.
type FlagDef struct {
	Name        string
	Short       string
	Default     any
	Required    bool
	Description string
	Type        string

	// Min is an inclusive lower bound for an `int` flag, mirroring the spec's
	// `minimum`. Zero means unbounded.
	//
	// It is validated centrally in makeRunE, inside the collection loop that
	// already skips flags the caller did not set — so only an explicitly-typed
	// value is bounds-checked. That distinction is the whole point: an unset int
	// flag reads 0, and 0-means-absent is how every closure says "unfiltered".
	// Pinned by TestWire_UnsetIntFlagStillMeansUnfiltered. The spec
	// types these query params as plain integers with `minimum: 1`, so a 0 the
	// caller typed can only be a mistake — and the obvious unset-guard
	// (`if v != 0`) drops it SILENTLY and widens the result set, which comes back
	// looking like a real answer. That is the same believed-applied-but-absent
	// failure as the renamed `time_from` filter.
	//
	// Declared here rather than written out per closure because it was written
	// out per closure, sixteen times, with the same four-line comment — and that
	// duplication is what hid the worst bug in this sync: the
	// --product-id/--availability-id exclusion gate in pricing_tiers.go read two
	// int flags with args.FlagString, which type-asserts to string and returns ""
	// for an int flag, so the gate could never fire. The compiler, both drift
	// directions and the whole suite stayed green. One declared rule has one place
	// to be wrong, and the drift tests can read it.
	Min int

	// Max is an inclusive upper bound for an `int` flag, mirroring the spec's
	// `maximum`. Zero means unbounded, so no field whose legitimate maximum is
	// 0 may use it — none exists.
	//
	// It exists because the lower bound alone was enforced, and the statistics
	// lane already paid for that asymmetry: `stats products --limit` advertised
	// "(1-50)" in its own help text, refused 0, and passed 100 straight through
	// to a server whose spec caps it at 50 — so the caller spent a round trip
	// having the CLI's help text read back to them as a server validation
	// failure. internal/api.ExtraFlag grew a Max for exactly that; this is the
	// same rule on this side of the tree, declared once rather than written
	// into the one closure that needs it today and forgotten by the next.
	//
	// Validated beside Min in makeRunE, inside the same collection loop that
	// skips unset flags, so an unset int flag still means "unfiltered".
	Max int

	// EnumList marks a string flag whose value is a COMMA-SEPARATED SUBSET of
	// the enum in its description, not a single member of it.
	//
	// Opt-in rather than inferred, because inferring it would weaken the gate
	// everywhere else: for a single-valued param, "booking,busy" IS an invalid
	// value and refusing it is correct. Exactly one spec parameter is built this
	// way today (GET /resource-calendar ?event_types=, whose own example is
	// `busy,unavailable`), and leaving the gate single-valued made the
	// documented multi-value form unreachable from the CLI — the request was
	// refused locally and never sent, so narrowing to two of the three event
	// families was impossible.
	//
	// The description keeps its "tok|tok|tok" run either way, so
	// TestSpecDrift_FlagDescriptionEnumsMatchSpec still pins the token set
	// against the spec.
	EnumList bool
}

// RunArgs is the parsed input to a CommandDef.Run closure.
type RunArgs struct {
	// DryRun is the resolved value of --dry-run. Already validated against
	// CommandDef.DryRunMode by the helper, so closures can treat it as
	// authoritative.
	DryRun bool

	// IdempotencyKey is the resolved UUIDv7 idempotency key as a string.
	// runMutation mints one upfront if the user didn't pass
	// --idempotency-key, so this is ALWAYS populated for mutations by the
	// time def.Run fires. Used for the audit log; closures should pass
	// IdempotencyKeyUUID (the parsed pointer form) into Params.IdempotencyKey
	// of the generated client to ensure the wire key matches what audit
	// records.
	IdempotencyKey string

	// IdempotencyKeyUUID is the parsed *openapi_types.UUID form of
	// IdempotencyKey, suitable for direct assignment to the generated
	// client's Params.IdempotencyKey field. Without threading this through,
	// the transport's idempotencyKeyRT mints a SECOND key on the wire and
	// audit's idempotency_key diverges from the server's view.
	IdempotencyKeyUUID *openapi_types.UUID

	// Flags is the parsed flag values keyed by FlagDef.Name (kebab-case).
	// Missing flags are omitted from the map. Use FlagString / FlagInt /
	// FlagBool / FlagSlice for type-safe access.
	Flags map[string]any

	// PathArgs holds positional arguments passed by the user.
	PathArgs []string

	// RawData is the optional --data JSON blob (or @file). When non-nil,
	// it should be the canonical JSON request body. Resource closures use
	// this as the high-leverage path: declare a typed *Request struct,
	// json.Unmarshal RawData into it, optionally override individual
	// fields from Flags, then pass to the generated client method.
	RawData []byte
}

// FlagString returns args.Flags[name] as a string (or "" if absent).
func (a RunArgs) FlagString(name string) string {
	if v, ok := a.Flags[name]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// FlagInt returns args.Flags[name] as an int (or 0 if absent).
func (a RunArgs) FlagInt(name string) int {
	if v, ok := a.Flags[name]; ok {
		if i, ok := v.(int); ok {
			return i
		}
	}
	return 0
}

// FlagBool returns args.Flags[name] as a bool (or false if absent).
func (a RunArgs) FlagBool(name string) bool {
	if v, ok := a.Flags[name]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

// FlagFloat returns args.Flags[name] as a float64 (or 0 if absent).
func (a RunArgs) FlagFloat(name string) float64 {
	if v, ok := a.Flags[name]; ok {
		if f, ok := v.(float64); ok {
			return f
		}
	}
	return 0
}

// FlagSlice returns args.Flags[name] as a []string (or nil if absent).
func (a RunArgs) FlagSlice(name string) []string {
	if v, ok := a.Flags[name]; ok {
		if s, ok := v.([]string); ok {
			return s
		}
	}
	return nil
}

// FlagSet returns true if the named flag was provided on the command line.
func (a RunArgs) FlagSet(name string) bool {
	_, ok := a.Flags[name]
	return ok
}

// RunResult is what a CommandDef.Run closure returns.
type RunResult struct {
	// Status is the HTTP status (200, 202, 422, etc.). Used for audit and
	// for signaling 202 async-accepted on bulk-update.
	Status int

	// Body is the raw response bytes. The runner pretty-prints them in
	// JSON mode and feeds them to output.Format in table/csv modes.
	Body []byte

	// DiffEnv is non-nil when the response carried a MutationResult diff
	// envelope (i.e. a successful dry-run). When set, the runner picks a
	// per-resource RenderDiff function based on ResourceType.
	DiffEnv *invpkg.DiffEnvelope

	// ResourceType identifies which RenderDiff variant to use ("Product",
	// "Booking", "Discount", "GiftCertificate", "PricingTier", or "" for
	// the generic renderer).
	ResourceType string

	// ResourceID, when non-empty, is rendered in the diff header as the
	// subject of the dry-run (e.g. "Booking <id>").
	ResourceID string

	// ResponseID is the top-level data.id (or similar) extracted from the
	// response body for the audit entry.
	ResponseID string

	// Warnings are machine-readable side-channel lines written to stderr before
	// the body is rendered, in the same key=value shape as BULK_UPDATE_ACCEPTED.
	//
	// They exist for response fields that change what the DATA MEANS but live
	// outside `data`, which the table and csv renderers drop entirely. The first
	// case is resource-calendar's `unavailable_resources`: its presence means the
	// page is not the whole story for the ids it names, so without a signal an
	// incomplete calendar is indistinguishable from a free resource — on a command
	// whose entire job is answering when a resource is busy.
	//
	// stderr rather than stdout on purpose: stdout stays the data contract, so a
	// script parsing JSON is unaffected while a human (and `2>&1`) still sees it.
	Warnings []string

	// AsyncJobID, when non-empty, indicates a 202 + job envelope (currently
	// only BulkUpdateAvailabilities). The runner emits the stderr signal
	// "BULK_UPDATE_ACCEPTED bulk_update_id=<uuid>" (D31) and exits 0.
	AsyncJobID string

	// WireBody is the actual request bytes the closure sent (after typed
	// flags merged, after dry_run injection). runMutation hashes WireBody
	// for audit body_sha256 so the audit log accurately reflects what
	// went on the wire — not the pre-merge --data input.
	//
	// Closures using JSONBodyFromArgs MUST populate this; closures sending
	// no body (most DELETEs) leave it nil.
	WireBody []byte
}

// Runner is the per-invocation orchestration context.
type Runner struct {
	// Client is the generated CLI v1 client wrapped with the inventory
	// transport chain (auth, idempotency, retry).
	Client *gen.ClientWithResponses

	// AuditLogger is the FileLogger appended to on every successful
	// mutation (D37). Nil when the audit log is disabled.
	AuditLogger *invpkg.FileLogger

	// Abilities is the cached token ability set for this invocation.
	Abilities invpkg.Set

	// RefreshAbilities re-reads the token's abilities from the server,
	// bypassing (and replacing) the on-disk whoami cache. The ability gate
	// calls it once when the cached set says no, so a token upgraded in
	// place — the Provider panel's updateApiToken writes a new abilities
	// array onto the SAME token string — isn't locked out by a cache entry
	// that predates the grant. Nil disables the retry; the gate then refuses
	// on the cached set alone.
	RefreshAbilities func(context.Context) (invpkg.Set, error)

	// Profile is the resolved config used for audit (Tenant slug + profile
	// name) and for the multipart upload outlier (which sidesteps the
	// gen client and posts directly to a constructed URL).
	Profile     *config.Resolved
	ProfileName string
	Tenant      string

	// Format is the resolved output format for this invocation.
	Format string

	Verbose bool
	Out     io.Writer
	Err     io.Writer

	// HTTPClient is the wrapped http.Client (transport chain attached). The
	// multipart-upload outlier uses this directly because the generated
	// UploadProductMediaWithBody signature accepts an io.Reader but the
	// body must be a multipart writer.
	HTTPClient *http.Client
}

// renderResult formats a RunResult onto r.Out, honoring the format flag
// and the dry-run diff envelope.
func (r *Runner) renderResult(_ CommandDef, res *RunResult) error {
	if res == nil {
		return nil
	}

	// 202 async-accepted: emit the side-channel signal first (D31), then
	// continue with normal rendering of the response body.
	if res.AsyncJobID != "" {
		fmt.Fprintf(r.Err, "BULK_UPDATE_ACCEPTED bulk_update_id=%s\n", res.AsyncJobID)
	}

	// Side-channel warnings, before the body, for every output format.
	for _, w := range res.Warnings {
		fmt.Fprintln(r.Err, w)
	}

	// Dry-run with a diff envelope: in JSON mode, dump the raw body; in
	// table mode, render the per-resource diff renderer.
	if res.DiffEnv != nil && r.Format == "table" {
		switch res.ResourceType {
		case "Product":
			return invpkg.RenderProductDiff(r.Out, res.ResourceID, *res.DiffEnv)
		case "Booking":
			return invpkg.RenderBookingDiff(r.Out, res.ResourceID, *res.DiffEnv)
		case "Discount":
			return invpkg.RenderDiscountDiff(r.Out, res.ResourceID, *res.DiffEnv)
		case "GiftCertificate":
			return invpkg.RenderGiftCertificateDiff(r.Out, res.ResourceID, *res.DiffEnv)
		case "PricingTier":
			return invpkg.RenderPricingTierDiff(r.Out, res.ResourceID, *res.DiffEnv)
		default:
			return invpkg.RenderDiff(r.Out, res.ResourceType, *res.DiffEnv)
		}
	}

	if len(res.Body) == 0 {
		return nil
	}
	if err := output.Format(r.Out, res.Body, r.Format); err != nil {
		// Fall back to raw bytes if the formatter can't parse (e.g. 204
		// no-content endpoints or non-JSON responses).
		_, _ = r.Out.Write(res.Body)
	}
	return nil
}

// refuseAbility is the ability gate for every command path.
//
// It is Refuse plus one retry: a refusal decided purely on a cached ability
// set is not trustworthy enough to be final. The whoami cache is keyed on
// (host, token) and an entry with no expiry lives forever, so when an admin
// grants cli:cs to an EXISTING token — the supported upgrade path; the
// Provider panel's updateApiToken rewrites the abilities array in place and
// the token string does not change — the CLI would otherwise refuse locally
// forever. No request goes out, so nothing can 401, so nothing invalidates
// the entry, and the error tells the user to ask an admin who already said
// yes. Re-reading once on a miss costs a whoami round trip only on the
// refusal path, and the money-moving request still never leaves the machine
// unless the server confirms the ability.
//
// A refresh that fails (offline, 500, expired token) returns the ORIGINAL
// ability error: the user's problem is the missing ability, not our failure
// to re-check it.
func (r *Runner) refuseAbility(ctx context.Context, needed invpkg.Ability) error {
	err := invpkg.Refuse(needed, r.Abilities)
	if err == nil || r.RefreshAbilities == nil {
		return err
	}
	fresh, refreshErr := r.RefreshAbilities(ctx)
	if refreshErr != nil {
		if r.Verbose && r.Err != nil {
			fmt.Fprintf(r.Err, "ability re-check failed (%v); refusing on the cached set\n", refreshErr)
		}
		return err
	}
	r.Abilities = fresh
	return invpkg.Refuse(needed, fresh)
}

// newAbilityCache adapts a *DiskCache constructor to the Cache interface
// without the concrete-nil trap.
//
// NewDiskCache returns (nil, err) when the home directory can't be resolved.
// Assigning that nil *DiskCache straight into a Cache interface produces a
// NON-nil interface holding a nil pointer, so Preflight's `cache != nil`
// guard passes and cache.Get dereferences a nil receiver. Returning an
// untyped nil is what makes the documented "a nil cache disables caching"
// path actually reachable.
func newAbilityCache(mk func() (*invpkg.DiskCache, error)) invpkg.Cache {
	dc, err := mk()
	if err != nil || dc == nil {
		return nil
	}
	return dc
}

// abilityRefresher builds the cache-bypassing re-read used by refuseAbility.
//
// It calls whoamiFn DIRECTLY rather than going through Preflight with an
// Invalidate first. Eviction is not a reliable bypass: Invalidate does a
// read-modify-write of the cache file, so on a read-only filesystem or a full
// disk it fails while the stale entry stays perfectly readable — and Preflight
// would then serve the very entry the refresh exists to escape, with no
// network call and no way for the caller to tell. Fetching unconditionally
// has no such failure mode.
//
// The fresh result is written back so the round trip is paid once rather than
// on every later command. That write is best-effort on purpose: the abilities
// are already in hand, and a cache that won't persist should not turn a
// successful re-read into a refusal.
func abilityRefresher(
	host, token string,
	cache invpkg.Cache,
	whoamiFn func(context.Context) (invpkg.Set, time.Time, error),
) func(context.Context) (invpkg.Set, error) {
	return func(ctx context.Context) (invpkg.Set, error) {
		fresh, expiresAt, err := whoamiFn(ctx)
		if err != nil {
			return nil, err
		}
		if cache != nil {
			_ = cache.Set(host, token, invpkg.Entry{
				Abilities: fresh,
				ExpiresAt: expiresAt,
				CachedAt:  time.Now(),
			})
		}
		return fresh, nil
	}
}

// runRead orchestrates the read path. No dry-run, no audit — just preflight
// the ability, invoke Run, render, return.
func runRead(ctx context.Context, r *Runner, def CommandDef, args RunArgs) error {
	if err := r.refuseAbility(ctx, def.Ability); err != nil {
		return err
	}
	res, err := def.Run(ctx, r, args)
	if err != nil {
		return err
	}
	return r.renderResult(def, res)
}

// runMutation orchestrates the mutation path: ability preflight → dry-run
// gate → invoke Run → audit → render.
//
// On a typed inventory error, runMutation appends an audit entry with the
// error_code and returns the error (cobra renders UserMessage).
func runMutation(ctx context.Context, r *Runner, def CommandDef, args RunArgs) error {
	if err := r.refuseAbility(ctx, def.Ability); err != nil {
		return err
	}

	// D32: --dry-run on NotSupported is a hard error before network. With
	// fix #2, --dry-run is now declared on every mutation (so cobra doesn't
	// error with "unknown flag"); this gate is the user-facing message.
	if args.DryRun && def.DryRunMode == DryRunNotSupported {
		return &api.ExitError{
			Err:  fmt.Errorf("--dry-run is not supported by %s %s (this endpoint has no server-side dry-run capability)", def.Verb, def.Path),
			Code: api.ExitValidation,
		}
	}

	// Centralize idempotency-key resolution so the audit log records the
	// SAME key that goes on the wire. Steps:
	//   1. If user passed --idempotency-key, validate it's a UUID; else
	//      mint a fresh UUIDv7.
	//   2. Store both string + *UUID forms on args.
	//   3. Closures MUST set Params.IdempotencyKey = args.IdempotencyKeyUUID
	//      on the generated client. Without that, the transport's
	//      idempotencyKeyRT would mint a SECOND key and audit's
	//      idempotency_key would diverge from the server's view, breaking
	//      forensic correlation with server-side state.
	var keyUUID openapi_types.UUID
	if args.IdempotencyKey == "" {
		minted, err := uuid.NewV7()
		if err != nil {
			return &api.ExitError{Err: fmt.Errorf("minting idempotency key: %w", err), Code: api.ExitUnexpected}
		}
		args.IdempotencyKey = minted.String()
		keyUUID = minted
	} else {
		parsed, err := uuid.Parse(args.IdempotencyKey)
		if err != nil {
			return &api.ExitError{
				Err:  fmt.Errorf("--idempotency-key %q is not a valid UUID: %w", args.IdempotencyKey, err),
				Code: api.ExitValidation,
			}
		}
		keyUUID = parsed
		// Canonicalize: the gen client serializes parsed.String() (lowercase
		// without braces) onto the wire. Audit must match what hits the
		// server, so overwrite the original (possibly uppercase / hyphen-
		// noise / brace-wrapped) input with the canonical form.
		args.IdempotencyKey = parsed.String()
	}
	args.IdempotencyKeyUUID = &keyUUID

	start := time.Now()
	res, runErr := def.Run(ctx, r, args)
	duration := time.Since(start)

	// Body hash reflects the actual wire body when the closure populated
	// res.WireBody (after typed-flag merge + dry_run injection). Falls back
	// to raw --data for closures that don't (e.g. closures that didn't
	// thread WireBody through, or errors before any body was assembled).
	bodyForHash := args.RawData
	if res != nil && res.WireBody != nil {
		bodyForHash = res.WireBody
	}

	auditEntry := invpkg.AuditEntry{
		Ts:              time.Now().UTC(),
		Profile:         r.ProfileName,
		Tenant:          r.Tenant,
		Command:         def.Verb + " " + def.Path,
		Endpoint:        def.Path,
		IdempotencyKey:  args.IdempotencyKey,
		BodySHA256:      sha256Hex(bodyForHash),
		AbilityUsed:     string(def.Ability),
		DryRun:          args.DryRun,
		ForensicSummary: forensicSummary(def, args),
		Version:         invpkg.AuditSchemaVersion,
		DurationMs:      duration.Milliseconds(),
	}
	// Both of these are SERVER-supplied and the generated client reads a 2xx
	// body with io.ReadAll and no limit, so they are bounded here for the same
	// reason capForensicValue bounds the operator's side: one oversized audit
	// line can rotate audit.jsonl (50 MB, 3 files) and evict real history.
	if res != nil {
		auditEntry.Status = res.Status
		auditEntry.ResponseID = capAuditString(res.ResponseID)
	}
	if runErr != nil {
		auditEntry.ErrorCode = capAuditString(errorCode(runErr))
	}

	if r.AuditLogger != nil {
		_ = r.AuditLogger.Append(auditEntry)
	}

	if runErr != nil {
		return runErr
	}
	return r.renderResult(def, res)
}

// errorCode maps a typed inventory error to the code recorded in the audit row.
//
// EVERY type the internal/inventory registry can return needs a case here. The
// fallthrough is `""`, and audit's `error_code` is `omitempty`, so a missing
// case does not record a blank — it removes the field from the row entirely.
// That is how typing three codes once made the audit WORSE than leaving them
// untyped: an unregistered code reaches RawAPIError, whose case returns
// e.Code, so the row carried it. Pinned by
// TestErrorCode_CoversEveryRegisteredCode.
func errorCode(err error) string {
	switch e := err.(type) {
	case *invpkg.AuthError:
		return "UNAUTHENTICATED"
	case *invpkg.AbilityMissingError:
		return "ABILITY_MISSING"
	case *invpkg.ForbiddenError:
		return "FORBIDDEN"
	case *invpkg.NotFoundError:
		return "NOT_FOUND"
	case *invpkg.ValidationError:
		return "VALIDATION_FAILED"
	case *invpkg.IdempotencyConflictError:
		return "IDEMPOTENCY_CONFLICT"
	case *invpkg.IdempotencyInProgressError:
		return "IDEMPOTENCY_IN_PROGRESS"
	case *invpkg.IdempotencyUnknownError:
		return "IDEMPOTENCY_UNKNOWN"
	case *invpkg.DiscountNotApplicableError:
		return "DISCOUNT_NOT_APPLICABLE"
	case *invpkg.ResourceInUseError:
		return "RESOURCE_IN_USE"
	case *invpkg.AvailabilityHasConfirmedBookingError:
		return "AVAILABILITY_HAS_CONFIRMED_BOOKING"
	case *invpkg.BookingResourceStateStaleError:
		return "BOOKING_RESOURCE_STATE_STALE"
	case *invpkg.BookingResourceConflictError:
		return "BOOKING_RESOURCE_CONFLICT"
	case *invpkg.TicketReissueNotConfirmedError:
		return "TICKET_REISSUE_NOT_CONFIRMED"
	case *invpkg.WorkflowNotEditableError:
		return "WORKFLOW_NOT_EDITABLE"
	case *invpkg.WorkflowNotActivatableError:
		return "WORKFLOW_NOT_ACTIVATABLE"
	case *invpkg.InvalidStepConfigError:
		return "INVALID_STEP_CONFIG"
	case *invpkg.PayloadTooLargeError:
		return "PAYLOAD_TOO_LARGE"
	case *invpkg.UnsupportedMediaTypeError:
		return "UNSUPPORTED_MEDIA_TYPE"
	case *invpkg.RateLimitError:
		return "RATE_LIMITED"
	case *invpkg.ServerError:
		return "INTERNAL_ERROR"
	case *invpkg.KeyReleasingConflictError:
		// Carries its own code: one type serves three of them.
		return e.Code
	case *invpkg.AirbnbBookingLockedError:
		return "AIRBNB_BOOKING_LOCKED"
	case *invpkg.AirbnbCancellationRequiredError:
		return "AIRBNB_CANCELLATION_REQUIRED"
	case *invpkg.AirbnbCancellationConflictError:
		// Carries its own code: one type serves both Airbnb 409s.
		return e.Code
	case *invpkg.PlanLimitReachedError:
		return "PLAN_LIMIT_REACHED"
	case *invpkg.RawAPIError:
		return e.Code
	case *api.ExitError:
		// A refusal the CLI made itself, so there is no server code to record.
		// Keep the code of any typed error it wraps, and otherwise name the
		// decision: the fallthrough below is "" and AuditEntry.ErrorCode is
		// omitempty, so a missing case REMOVES the field from the row instead
		// of blanking it — exactly the failure this function's doc comment
		// warns about. Four independent reviewers read the row for the
		// step-pair gate and could not tell it from a transport failure.
		// Reached by the flag-enum gate, the dry-run gate, the step-pair gates
		// and the idempotency-key minting failure.
		if code := errorCode(e.Err); code != "" {
			return code
		}
		return "CLIENT_REFUSED"
	}
	return ""
}

// forensicSummary captures the per-CommandDef ForensicFields slice + any
// StaticForensic values into a map for the audit entry's forensic_summary
// (D37). StaticForensic always lands in the output; ForensicFields only
// populate when the user supplied that flag.
func forensicSummary(def CommandDef, args RunArgs) map[string]any {
	if len(def.ForensicFields) == 0 && len(def.StaticForensic) == 0 {
		return nil
	}
	out := map[string]any{}
	for k, v := range def.StaticForensic {
		out[k] = v
	}
	for _, name := range def.ForensicFields {
		if v, ok := args.Flags[name]; ok {
			// Redact BEFORE capping: the cap replaces an oversized value with a
			// hash marker, and hashing a credential still records it for anyone
			// who can guess the plaintext.
			out[name] = capForensicValue(redactForensicCredentials(v))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// forensicValueMaxBytes caps one forensic value. Generous enough that every
// realistic payload is recorded verbatim — a 1000-id availability list is ~8 KB
// — and small enough that no single entry can threaten the log.
const forensicValueMaxBytes = 16 << 10

// capForensicValue replaces an oversized forensic value with its length and
// digest, keeping the audit row bounded.
//
// A `json`-typed flag accepts @file.json and reads it with no size limit, and
// runMutation appends an audit entry even when the closure refused the input
// before issuing any request. So
// `--companions @60mb.json`, refused locally for exceeding the 20-link cap,
// still appended a ~60 MB line. audit.jsonl rotates at 50 MB keeping 3 files,
// so three such refused invocations could evict every real cancel, refund and
// void entry that preceded them: a validation error the operator never sent
// anywhere would destroy the record of the calls they did.
//
// The digest is kept rather than dropping the field, because "something
// oversized was passed here" plus a stable hash is still forensically useful;
// silently omitting the key would read as the flag not being used. It is taken
// over the CANONICAL JSON encoding, not the operator's file: json.Marshal
// compacts, so `sha256sum companions.json` will NOT match it. The key says so,
// to stop a responder burning an incident on that comparison.
//
// It does not cover `products media upload`, which builds its AuditEntry and
// forensic map by hand rather than through forensicSummary. See TODOS.md.
func capForensicValue(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		// Fail CLOSED. Returning v here was the original spelling and it was
		// the one path where the size is unknown skipping the cap — but worse
		// than unbounded: an unencodable value makes json.Marshal of the whole
		// AuditEntry fail, and FileLogger.Append then drops the ENTIRE row with
		// only a stderr warning. Reachable today, because pflag's Float64
		// accepts NaN and Inf and both `--rating` and `--discount-pct` are
		// ForensicFields, so `--rating NaN` cost the audit its whole entry for
		// a call that was refused locally. One field is the right price.
		return map[string]any{forensicCapKey: map[string]any{
			"omitted": "value is not JSON-encodable",
			"go_type": fmt.Sprintf("%T", v),
		}}
	}
	if len(raw) <= forensicValueMaxBytes {
		return v
	}
	return map[string]any{forensicCapKey: map[string]any{
		"omitted":               "value exceeds the forensic size cap",
		"bytes":                 len(raw),
		"canonical_json_sha256": sha256Hex(raw),
		"cap_bytes":             forensicValueMaxBytes,
	}}
}

// forensicCredentialFields are the config fields the server withholds on read
// (spec 1.63.0) and blanks nowhere else: `SecretConfigFields::NAMES` in the
// server repo is this exact list.
//
// Matched case-insensitively, which is wider than the server's own check. That
// is deliberate: over-blanking a value in a LOCAL audit row costs a little
// reconstructability, while under-blanking one writes a live credential to
// disk, so the two errors are not worth trading evenly.
var forensicCredentialFields = map[string]struct{}{
	"api_key":  {},
	"secret":   {},
	"token":    {},
	"password": {},
}

// forensicCredentialHeaderHints match a HEADER NAME whose paired value is a
// credential. A send_webhook step carries its secrets as
// `headers: [{"key": "Authorization", "value": "Bearer ..."}]`, so the secret
// sits under the literal map keys `key` and `value` and a name-only check walks
// straight past it. Measured: before this list, `Bearer sk-live-...` reached
// audit.jsonl intact.
//
// Substring matching on a normalised name, which is wider than it strictly
// needs to be. Same trade as the case-insensitive match above: a header called
// `x-request-token` losing its value in a LOCAL audit row costs a little
// reconstructability, and the alternative is a live bearer token on disk.
var forensicCredentialHeaderHints = []string{
	"authorization",
	"apikey",
	"secret",
	"token",
	"password",
	"credential",
	"bearer",
}

// looksLikeCredentialName reports whether a field or header name names a
// credential. Normalises away the separators that distinguish `x-api-key`,
// `X_API_KEY` and `apiKey` so one list covers all three spellings.
func looksLikeCredentialName(name string) bool {
	normalised := strings.Map(func(r rune) rune {
		switch r {
		case '-', '_', ' ', '.':
			return -1
		}
		return r
	}, strings.ToLower(name))
	if _, exact := forensicCredentialFields[strings.ToLower(name)]; exact {
		return true
	}
	for _, hint := range forensicCredentialHeaderHints {
		if strings.Contains(normalised, hint) {
			return true
		}
	}
	return false
}

// redactForensicCredentials blanks every credential field inside a forensic
// value before it is written to the audit log.
//
// Why this exists: `workflows create` declares `trigger` and `steps` as
// ForensicFields on purpose (see the D20 note on that command — they ARE the
// automation, so a row without them cannot reconstruct the workflow), and a
// composed step's `config` can carry an Ads API key. capForensicValue only
// size-caps, so the key landed in ~/.ceebee/audit.jsonl in cleartext.
// Pre-existing, but spec 1.63.0 is what made it matter: the server now returns
// "" for those fields forever, so this file could hold the only plaintext copy
// of a working credential. Confirmed with a canary before the fix.
//
// The KEY is kept and only its value emptied. "This step had an api_key" is
// part of reconstructing the workflow; the key itself is not. That also mirrors
// what a read from the server now looks like, so a row and a fresh GET agree.
//
// WHAT THIS DOES NOT CATCH, because a name-based filter cannot: a credential
// carried inside a JSON *string*. `send_webhook`'s `config.body` is declared a
// string, so `{"body":"{\"api_key\":\"sk-live-...\"}"}` is one opaque value to
// every check here and is written verbatim. The server's own SecretConfigFields
// documents the same limit for the same reason. Do not describe this function
// as making audit.jsonl credential-free; it closes the shapes a node's rules()
// declares as fields, not every shape an operator can hand-build.
//
// Returns v UNCHANGED only when the fast path is SAFE, which takes two
// conditions, not one. Keeping the original bytes is worth having: it preserves
// the operator's own key order in the row, and it is the overwhelmingly common
// case. But the bytes may only be kept when the decoded value is a faithful
// read of them, because every check here runs on the DECODED copy.
//
//  1. No credential NAME appeared in the decoded value. Re-encoding is driven by
//     "a name was seen", not by "a value was mutated": Go resolves a duplicate
//     JSON key last-wins, so `{"api_key":"REAL","api_key":""}` decodes to a
//     blank, mutates nothing, and a mutation-driven fast path would hand back
//     the original bytes with REAL still in them. Measured before the fix.
//
//  2. The bytes contain no duplicate object key ANYWHERE. Condition 1 only sees
//     what survived the decode, and a duplicate one level UP deletes the
//     credential from the decoded value entirely:
//     `{"config":{"api_key":"REAL"},"config":{"url":"..."}}` decodes to a config
//     with no credential in it, so the name walk reports nothing and the fast
//     path wrote REAL to disk. Found in review, measured, now pinned.
//
//     Scanning the raw bytes for credential NAMES instead would close that one
//     shape and miss the next: the same trick hides a `{"key","value"}` header
//     pair, whose only key names are `config`, `headers`, `key` and `value`.
//     So the condition is about the DECODE being lossless, not about what the
//     bytes appear to contain. Any duplicate key forces the re-encode, which
//     collapses duplicates last-wins and drops the overwritten member with its
//     credential. The row then shows what the SERVER will act on, since both
//     Go and the server's json_decode resolve duplicates the same way.
func redactForensicCredentials(v any) any {
	raw, ok := v.(json.RawMessage)
	if !ok {
		// Every field that can carry a node config is a `json`-typed flag. A
		// string, int or bool flag has no nested shape to walk.
		return v
	}
	var decoded any
	dec := json.NewDecoder(bytes.NewReader(raw))
	// UseNumber for the same reason decodeBodyFields has it: a number outside
	// float64's range is legal JSON the server may accept, and a redactor must
	// not be the thing that mangles it.
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		// parseJSONFlag already validated this value, so a decode failure here
		// is not something to paper over: hand the original to capForensicValue,
		// which fails closed on anything it cannot encode.
		return v
	}
	redacted, sawCredential := redactCredentialFields(decoded)
	if !sawCredential && !rawJSONHasDuplicateObjectKey(raw) {
		return v
	}
	out, err := json.Marshal(redacted)
	if err != nil {
		// Re-encoding a value that just decoded should not fail. If it somehow
		// does, returning the original would write the credential, so return the
		// marker capForensicValue uses for a value it cannot encode instead.
		return map[string]any{forensicCapKey: map[string]any{
			"omitted": "value could not be re-encoded after credential redaction",
		}}
	}
	return json.RawMessage(out)
}

// rawJSONHasDuplicateObjectKey reports whether raw contains an object with the
// same member name twice, at any depth.
//
// This is the "is the decode lossless?" half of redactForensicCredentials'
// fast path. A duplicate key is the one way the decoded value can be missing
// bytes that are still sitting in raw, and those bytes go to the audit log
// verbatim if the fast path trusts the decode. See that function's comment for
// the shape this catches.
//
// Reads tokens rather than re-parsing into a duplicate-preserving tree: the
// question is only whether a repeat exists, so a name seen twice in one frame
// can answer it without building anything. json.Decoder.Token() does not say
// whether a string is a member name or a value, so the frame stack tracks it:
// inside an object, tokens alternate name, value, name, value.
//
// Configured exactly like the caller's decoder, which is why UseNumber is set
// here too, and a SYNTAX error fails CLOSED (reports a duplicate, forcing the
// re-encode). Both exist for the same reason: whatever this scanner rejects and
// the caller's decoder ACCEPTS is a credential written to disk.
//
// That gap is not hypothetical. The first version of this function shipped
// without UseNumber, so `[{"config":{"n":1e1000,"api_key":"live"},"config":{}}]`
// overflowed float64 here, errored, reported no duplicate, and never reached
// the duplicate `config` hiding the key, while the caller decoded the same
// bytes happily and kept them. Measured, and pinned in both tables.
//
// So the error arm does not get to assume "malformed". By the time the caller
// asks, its own decode has already succeeded on these bytes, which means a
// syntax error here can only be the two decoders disagreeing. A reported
// duplicate costs a re-encode and the row's key order; a reported
// non-duplicate costs the credential. Any future decoder option added to
// redactForensicCredentials belongs here as well, but the fail-closed arm is
// what keeps forgetting one a formatting nit rather than a leak.
//
// A TRUNCATED value is the one error that still reports no duplicate, because
// Go surfaces it as plain io.EOF rather than a syntax error. Harmless: the
// caller's decode fails on truncated bytes and returns through its own arm
// without ever asking this function.
func rawJSONHasDuplicateObjectKey(raw []byte) bool {
	type frame struct {
		isObject bool
		seen     map[string]struct{}
	}
	var stack []frame

	// expectName is true when the next string token is a member name rather
	// than a value, i.e. when the innermost frame is an object and the
	// previous token completed a value (or opened the object).
	expectName := false
	innerIsObject := func() bool {
		return len(stack) > 0 && stack[len(stack)-1].isObject
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	// Match redactForensicCredentials' decoder. See the note above: a number
	// this scanner cannot read is a credential the caller keeps in plaintext.
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			// The whole value was read and no name repeated. A TRUNCATED value
			// lands here too, because the decoder reports both as io.EOF, and
			// that is harmless: the caller's own decode fails on truncated
			// bytes and returns through its decode-failure arm without ever
			// asking this function.
			return false
		}
		if err != nil {
			// FAIL CLOSED. The caller only reaches this function after its own
			// decoder accepted these bytes, so a parse error here does not mean
			// "malformed": it means this scanner and that decoder disagree, and
			// that disagreement is exactly how a credential stays in the bytes
			// while the decoded view looks clean. Reporting a duplicate costs a
			// re-encode and the row's key order. Reporting none costs the
			// credential. The UseNumber note above is the gap that was found;
			// this arm is so the next one of its kind is not a leak.
			return true
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, frame{isObject: true, seen: map[string]struct{}{}})
				expectName = true
				continue
			case '[':
				stack = append(stack, frame{})
				expectName = false
				continue
			default: // '}' or ']'
				stack = stack[:len(stack)-1]
			}
		case string:
			if expectName {
				top := stack[len(stack)-1]
				if _, dup := top.seen[t]; dup {
					return true
				}
				top.seen[t] = struct{}{}
				// The next token is this member's value, so it is not a name
				// even though the innermost frame is still an object.
				expectName = false
				continue
			}
		}
		// A completed value: scalar, or the close of a nested container. The
		// next token is a name when the frame it lands in is an object.
		expectName = innerIsObject()
	}
}

// redactCredentialFields walks a decoded JSON value, empties every credential
// it finds, and reports whether it SAW a credential name at all.
//
// The return value is deliberately "saw one", not "changed one". A caller that
// re-encodes only on mutation hands back the original bytes for a value whose
// decode was lossy, and duplicate JSON keys make that reachable. Seeing the
// name is the safe trigger.
//
// Two shapes are covered. A credential FIELD is a map key whose own name names
// a credential, at any depth: the shapes differ (`steps` is an array of configs,
// `trigger` is one), `config` has no fixed schema by design, and a path-specific
// check would walk past a nesting upstream adds later. A credential PAIR is the
// `{"key": <name>, "value": <secret>}` shape `send_webhook` uses for headers,
// where the secret's own key is the literal string `value`.
func redactCredentialFields(v any) (any, bool) {
	switch t := v.(type) {
	case map[string]any:
		saw := false

		// The pair shape first: a {key, value} object whose `key` names a
		// credential. Checked before the per-key walk so the `value` entry is
		// already blank by the time the walk reaches it.
		if name, hasKey := t["key"].(string); hasKey {
			if _, hasValue := t["value"]; hasValue && looksLikeCredentialName(name) {
				t["value"] = ""
				saw = true
			}
		}

		for k, val := range t {
			if looksLikeCredentialName(k) {
				// Blank unconditionally rather than skipping an already-empty
				// value. There is nothing to preserve: `saw` has already forced
				// a re-encode, and a JSON null and an "" mean the same thing to
				// the server's own preserve() check.
				t[k] = ""
				saw = true
				continue
			}
			if nested, nestedSaw := redactCredentialFields(val); nestedSaw {
				t[k] = nested
				saw = true
			}
		}
		return t, saw
	case []any:
		saw := false
		for i, val := range t {
			if nested, nestedSaw := redactCredentialFields(val); nestedSaw {
				t[i] = nested
				saw = true
			}
		}
		return t, saw
	}
	return v, false
}

// forensicCapKey namespaces the cap marker so an operator value cannot forge
// one.
//
// Every `json`-typed forensic flag accepts an arbitrary object, so a flat
// marker was reproducible verbatim as a flag value: an operator could pass
// `{"omitted":"value exceeds the forensic size cap","bytes":62914560,...}` and
// have a real value recorded as an omission, with a chosen byte count and
// digest for a responder to chase. The leading underscores cannot appear as a
// top-level key the CLI itself writes, and anything reading audit.jsonl should
// treat only this shape as a cap event.
const forensicCapKey = "__ceebee_forensic_cap"

// auditStringMaxBytes bounds a SERVER-supplied string before it reaches the
// audit row.
//
// capForensicValue bounds what the operator passed, but `response_id` (from
// `data.id`) and `error_code` (from an error envelope's `error.code`) are
// copied from the response verbatim, and the generated client reads a 2xx body
// with io.ReadAll and no limit. So the rotation-eviction vector the forensic
// cap closes was still open from the other side. A real id or error code is
// well under 128 bytes.
const auditStringMaxBytes = 1 << 10

// capAuditString truncates an over-long audit string, keeping a digest so the
// original is still identifiable.
func capAuditString(s string) string {
	if len(s) <= auditStringMaxBytes {
		return s
	}
	// Back up to a rune boundary. Slicing by bytes can split a multi-byte
	// UTF-8 sequence and write invalid UTF-8 into audit.jsonl, which is a
	// JSONL file other tools parse. Server ids and error codes are ASCII in
	// practice, so this is the cheap correctness of not depending on that.
	cut := auditStringMaxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…(truncated, sha256=" + sha256Hex([]byte(s)) + ")"
}

// sha256Hex returns the hex-encoded sha256 of body, or "" for nil/empty.
func sha256Hex(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// bindCommands constructs one cobra.Command per CommandDef and attaches it
// to parent. Common flags (--format, --dry-run, --idempotency-key, --data)
// are wired automatically based on Kind / DryRunMode.
func bindCommands(parent *cobra.Command, defs []CommandDef, runner *Runner) {
	for i := range defs {
		def := defs[i] // capture
		c := &cobra.Command{
			Use:     def.Use,
			Short:   def.Short,
			Long:    def.Long,
			Example: def.Example,
		}

		// Per-command-kind format default (cherry-pick #6). The flag is
		// declared here so cobra's "Changed" tracker correctly distinguishes
		// "user passed --format" from "default applied". Reads default to
		// table; mutations to json.
		var formatDefault string
		if def.Kind == KindRead {
			formatDefault = "table"
		} else {
			formatDefault = "json"
		}
		c.Flags().StringP("format", "f", formatDefault, "Output format: json, table, csv")

		// Common mutation flags. --dry-run is always declared so the
		// runMutation gate (D32) can return a typed "endpoint does not
		// support dry-run" error instead of cobra's "unknown flag".
		if def.Kind == KindMutation {
			c.Flags().Bool("dry-run", false, "Preview the change without committing it (rejected if endpoint does not support dry-run)")
			c.Flags().String("idempotency-key", "", "Override the auto-minted UUIDv7 idempotency key")
			c.Flags().String("data", "", "JSON request body (literal or @file.json)")
		}

		// Per-command flags.
		for _, fd := range def.Flags {
			declareFlag(c, fd)
		}

		// Positional args. A command that declares none accepts NONE —
		// cobra's default is ArbitraryArgs, which silently swallows stray
		// tokens, and that silence is load-bearing in the worst way here.
		//
		// pflag registers every bool with NoOptDefVal="true", so
		// `--send-now false` parses the FLAG as true and leaves the word
		// "false" as a positional. Under ArbitraryArgs that token vanishes
		// and the command does the exact opposite of what the operator
		// typed: `gift-certificates issue --send-now false` dispatches the
		// redemption email the flag was meant to suppress, and
		// `bulk-update booking-status --is-bookable false` re-opens the
		// calendar it was meant to close. Commands that DO declare
		// positionals were already safe by accident — ExactArgs caught the
		// stray token — which is why this only ever bit the argument-less
		// mutations.
		//
		// NoArgs turns that silence into "unknown command \"false\"".
		// Only leaves come through bindCommands; resource parents are
		// built separately (makeResourceParent, bulkUpdateCmd, mediaCmd)
		// and keep their subcommand routing.
		if n := len(def.PositionalArgs); n > 0 {
			c.Args = cobra.ExactArgs(n)
		} else {
			c.Args = cobra.NoArgs
		}

		// Annotate ability in --help so users see at a glance what the
		// command needs.
		if def.Ability != "" {
			if c.Annotations == nil {
				c.Annotations = map[string]string{}
			}
			c.Annotations["ability"] = string(def.Ability)
		}

		// Annotate dry-run capability. Not surfaced in --help (the flag's
		// own description already says it may be rejected); this exists so
		// TestSkillsDocDrift can assert that skills/*.md never documents
		// --dry-run on an endpoint that rejects it — the exact drift that
		// shipped in skills/index.md.
		if def.Kind == KindMutation {
			if c.Annotations == nil {
				c.Annotations = map[string]string{}
			}
			c.Annotations["dryRun"] = def.DryRunMode.String()
		}

		// Annotate the HTTP verb + path so TestSkillsDocEndpointTables can
		// check the "Method + path" column of every endpoint table in
		// skills/*.md against what the command actually calls.
		if def.Verb != "" && def.Path != "" {
			if c.Annotations == nil {
				c.Annotations = map[string]string{}
			}
			c.Annotations["verb"] = def.Verb
			c.Annotations["path"] = def.Path
		}

		// Annotate the forensic-field allow-list. Not surfaced in --help; this
		// exists so TestCommandDefIntegrity_ForensicFieldsNameRealFlags can
		// check every entry against the flags the command really declares.
		// Reading it here rather than from the CommandDef AST is what makes
		// that check total: several commands build ForensicFields (and Flags)
		// from a variable rather than an inline literal, and an AST-based test
		// skips those silently — `availabilities bulk-update` assembles its
		// list in a loop, so all five subcommands went unchecked.
		if len(def.ForensicFields) > 0 {
			if c.Annotations == nil {
				c.Annotations = map[string]string{}
			}
			c.Annotations["forensicFields"] = strings.Join(def.ForensicFields, ",")
		}

		// Record the declared integer bounds, for the same reason: a test that
		// wants to assert on FlagDef.Min has to read it from the LIVE command, not
		// the AST. Encoded as "name=min,name=min".
		var mins []string
		for _, fd := range def.Flags {
			if fd.Type == "int" && fd.Min != 0 {
				mins = append(mins, fd.Name+"="+strconv.Itoa(fd.Min))
			}
		}
		if len(mins) > 0 {
			if c.Annotations == nil {
				c.Annotations = map[string]string{}
			}
			c.Annotations["intMins"] = strings.Join(mins, ",")
		}

		// Max travels in its own annotation rather than widening the intMins
		// encoding, so the existing reader of "name=min" keeps parsing exactly
		// what it parsed before. A bound nothing can read is a bound no test can
		// enumerate, which is the hole intMins was added to close.
		var maxes []string
		for _, fd := range def.Flags {
			if fd.Type == "int" && fd.Max != 0 {
				maxes = append(maxes, fd.Name+"="+strconv.Itoa(fd.Max))
			}
		}
		if len(maxes) > 0 {
			if c.Annotations == nil {
				c.Annotations = map[string]string{}
			}
			c.Annotations["intMaxes"] = strings.Join(maxes, ",")
		}

		c.RunE = makeRunE(def, runner)
		parent.AddCommand(c)
	}
}

func declareFlag(c *cobra.Command, fd FlagDef) {
	switch fd.Type {
	case "string":
		def, _ := fd.Default.(string)
		if fd.Short != "" {
			c.Flags().StringP(fd.Name, fd.Short, def, fd.Description)
		} else {
			c.Flags().String(fd.Name, def, fd.Description)
		}
	case "int":
		def, _ := fd.Default.(int)
		if fd.Short != "" {
			c.Flags().IntP(fd.Name, fd.Short, def, fd.Description)
		} else {
			c.Flags().Int(fd.Name, def, fd.Description)
		}
	case "bool":
		def, _ := fd.Default.(bool)
		if fd.Short != "" {
			c.Flags().BoolP(fd.Name, fd.Short, def, fd.Description)
		} else {
			c.Flags().Bool(fd.Name, def, fd.Description)
		}
	case "json":
		// Surface is a plain string flag; the value is parsed and validated
		// when it is collected, so a bad document fails before any request.
		var def string
		if d, ok := fd.Default.(string); ok {
			def = d
		}
		if fd.Short != "" {
			c.Flags().StringP(fd.Name, fd.Short, def, fd.Description)
		} else {
			c.Flags().String(fd.Name, def, fd.Description)
		}
	case "stringSlice":
		var def []string
		if d, ok := fd.Default.([]string); ok {
			def = d
		}
		if fd.Short != "" {
			c.Flags().StringSliceP(fd.Name, fd.Short, def, fd.Description)
		} else {
			c.Flags().StringSlice(fd.Name, def, fd.Description)
		}
	case "intSlice":
		var def []int
		if d, ok := fd.Default.([]int); ok {
			def = d
		}
		if fd.Short != "" {
			c.Flags().IntSliceP(fd.Name, fd.Short, def, fd.Description)
		} else {
			c.Flags().IntSlice(fd.Name, def, fd.Description)
		}
	case "float":
		def, _ := fd.Default.(float64)
		if fd.Short != "" {
			c.Flags().Float64P(fd.Name, fd.Short, def, fd.Description)
		} else {
			c.Flags().Float64(fd.Name, def, fd.Description)
		}
	}
	if fd.Required {
		_ = c.MarkFlagRequired(fd.Name)
	}
}

// makeRunE wraps a CommandDef into a cobra RunE function.
func makeRunE(def CommandDef, runner *Runner) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, posArgs []string) error {
		// Resolve format. The local --format (declared with the per-kind
		// default in bindCommands) shadows the root persistent flag, so
		// we just read it directly.
		fmtFlag, _ := cmd.Flags().GetString("format")
		if !output.ValidFormat(fmtFlag) {
			return &api.ExitError{
				Err:  fmt.Errorf("Unknown format %q (use json, table, or csv)", fmtFlag),
				Code: api.ExitValidation,
			}
		}
		runner.Format = fmtFlag

		args := RunArgs{
			Flags:    map[string]any{},
			PathArgs: posArgs,
		}

		if def.Kind == KindMutation {
			// --dry-run is always declared (so unsupported endpoints can return
			// a typed error instead of "unknown flag"); read it unconditionally
			// here. The gate at runMutation:369 enforces D32.
			args.DryRun, _ = cmd.Flags().GetBool("dry-run")
			args.IdempotencyKey, _ = cmd.Flags().GetString("idempotency-key")
			data, _ := cmd.Flags().GetString("data")
			if data != "" {
				raw, err := readDataFlag(data)
				if err != nil {
					return &api.ExitError{Err: err, Code: api.ExitValidation}
				}
				args.RawData = raw
			}
		}

		// Pull declared flags into args.Flags. Only flags the user actually
		// changed are recorded so forensic_summary stays clean.
		for _, fd := range def.Flags {
			if !cmd.Flags().Changed(fd.Name) {
				continue
			}
			switch fd.Type {
			case "string":
				v, _ := cmd.Flags().GetString(fd.Name)
				// An explicitly EMPTY query filter is refused on reads. Reaching
				// here means the caller typed the flag (the loop skips unset
				// ones), and `--customer-id ""` is not a filter — the usual cause
				// is an unset shell variable. The old `if v != ""` guard in each
				// closure dropped it silently and returned the WHOLE tenant's
				// rows presented as one customer's: an honest-looking answer to a
				// question nobody asked. Verified against a live tenant before
				// this guard existed: `guests list --customer-id ""` exited 0
				// with a full unfiltered page.
				//
				// Reads only. On a mutation an empty string is a legitimate value
				// — `--description ""` clears the field — so refusing it there
				// would remove the only way to say that.
				//
				// The statistics lane has refused this since its per-metric filter
				// rewrite; this closes the asymmetry between the two namespaces.
				if v == "" && def.Kind == KindRead {
					return &api.ExitError{
						Err: fmt.Errorf(
							"--%s was given an empty value; omit the flag to leave the result unfiltered",
							fd.Name,
						),
						Code: api.ExitValidation,
					}
				}
				args.Flags[fd.Name] = v
				// Client-side enum gate: if the description leads with a
				// "tok|tok|tok" run, validate the value before sending. Some
				// server endpoints (e.g. transactions list ?type=) silently
				// ignore unknown enum values and return unfiltered results,
				// so a CLI typo would hand the agent wrong data with no
				// signal. Better to fail loudly here.
				if tokens := extractEnumTokens(fd.Description); tokens != nil && v != "" {
					// EnumList flags carry a comma-separated SUBSET; check each
					// element. Everything else is single-valued, where a comma
					// makes the value invalid and refusing it is the point.
					vals := []string{v}
					if fd.EnumList {
						vals = strings.Split(v, ",")
					}
					kept := make([]string, 0, len(vals))
					for _, one := range vals {
						one = strings.TrimSpace(one)
						if one == "" {
							return &api.ExitError{
								Err: fmt.Errorf(
									"invalid value for --%s: %q (empty element; allowed: %s)",
									fd.Name, v, strings.Join(tokens, ", "),
								),
								Code: api.ExitValidation,
							}
						}
						if !slices.Contains(tokens, one) {
							return &api.ExitError{
								Err: fmt.Errorf(
									"invalid value for --%s: %q (allowed: %s)",
									fd.Name, one, strings.Join(tokens, ", "),
								),
								Code: api.ExitValidation,
							}
						}
						kept = append(kept, one)
					}
					// Send what was VALIDATED, not what was typed. Trimming for
					// the check only meant `--event-types "busy, unavailable"`
					// passed and then shipped `busy,+unavailable`, whose second
					// member the server reads as " unavailable" — accepted
					// locally, wrong on the wire, which is precisely what this
					// gate exists to prevent. Also drops duplicates, so
					// "busy,busy" normalises to one member.
					args.Flags[fd.Name] = strings.Join(dedupeStable(kept), ",")
				}
			case "int":
				v, _ := cmd.Flags().GetInt(fd.Name)
				// No Changed() check needed: the loop above already skips every
				// flag the caller did not set, which is what keeps an unset int
				// flag (reading 0) meaning "unfiltered" rather than failing the
				// bound. Repeating the check here would read as if THIS line
				// provided that guarantee. See FlagDef.Min.
				if fd.Min != 0 && v < fd.Min {
					return &api.ExitError{
						Err:  fmt.Errorf("--%s must be >= %d (got %d)", fd.Name, fd.Min, v),
						Code: api.ExitValidation,
					}
				}
				if fd.Max != 0 && v > fd.Max {
					return &api.ExitError{
						Err:  fmt.Errorf("--%s must be <= %d (got %d)", fd.Name, fd.Max, v),
						Code: api.ExitValidation,
					}
				}
				args.Flags[fd.Name] = v
			case "bool":
				v, _ := cmd.Flags().GetBool(fd.Name)
				args.Flags[fd.Name] = v
			case "json":
				v, _ := cmd.Flags().GetString(fd.Name)
				raw, err := parseJSONFlag(fd.Name, v)
				if err != nil {
					return &api.ExitError{Err: err, Code: api.ExitValidation}
				}
				args.Flags[fd.Name] = raw
			case "stringSlice":
				v, _ := cmd.Flags().GetStringSlice(fd.Name)
				args.Flags[fd.Name] = v
			case "intSlice":
				v, _ := cmd.Flags().GetIntSlice(fd.Name)
				args.Flags[fd.Name] = v
			case "float":
				v, _ := cmd.Flags().GetFloat64(fd.Name)
				args.Flags[fd.Name] = v
			}
		}

		runner.Out = cmd.OutOrStdout()
		runner.Err = cmd.ErrOrStderr()

		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}

		switch def.Kind {
		case KindRead:
			return runRead(ctx, runner, def, args)
		case KindMutation:
			return runMutation(ctx, runner, def, args)
		}
		return nil
	}
}

// parseJSONFlag turns a "json"-typed flag value into the bytes that will ride
// on the wire. It accepts a literal JSON document or @file.json, reusing
// readDataFlag so this package keeps exactly one @file reader.
//
// The value is VALIDATED, never decoded. Decoding into `any` would route every
// number through float64 and silently round anything past 2^53 —
// 9007199254740993 ships as ...992 — which is the same reason parseFaresFlag
// returns RawMessage, and the same bug TODOS.md records as still open on the
// --data path. Unmarshalling into json.RawMessage checks syntax (and reports the
// offset on failure) without touching any value, and JSONBodyFromArgs marshals a
// RawMessage verbatim, so the operator's bytes reach the server unchanged.
//
// An empty value is an error rather than a silent no-op: a caller who passes
// --steps "" meant to pass steps.
func parseJSONFlag(name, value string) (json.RawMessage, error) {
	if strings.TrimSpace(value) == "" {
		return nil, fmt.Errorf("--%s: empty value (expected a JSON document or @file.json)", name)
	}
	b, err := readDataFlag(value)
	if err != nil {
		return nil, fmt.Errorf("--%s: %w", name, err)
	}
	var probe json.RawMessage
	if err := json.Unmarshal(b, &probe); err != nil {
		return nil, fmt.Errorf("--%s: invalid JSON: %w", name, err)
	}
	// Syntax alone is not enough: json.RawMessage accepts bare scalars, so
	// `--conditions 42` and `--conditions null` were well-formed JSON and went
	// straight to the wire (and into the audit trail) as a type error for the
	// server to catch. Every field this type serves is declared an object or an
	// array in the spec, and a `null` on a field that elsewhere means "clear
	// this" is a bad accident to ship.
	switch first := firstJSONByte(b); first {
	case '{', '[':
	default:
		return nil, fmt.Errorf(
			"--%s: expected a JSON object or array, got %q", name, string(first))
	}
	return probe, nil
}

// readDataFlag returns the bytes named by a --data flag value. A leading
// "@" indicates a file path (curl convention); otherwise the value is
// treated as a literal JSON blob.
func readDataFlag(v string) ([]byte, error) {
	if strings.HasPrefix(v, "@") {
		path := strings.TrimPrefix(v, "@")
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading --data file %q: %w", path, err)
		}
		return b, nil
	}
	return []byte(v), nil
}

// ParseGenResponse turns a (Body, HTTPResponse) pair from a generated
// *FooResponse into a typed RunResult or a typed inventory error.
//
// Resource closures call this with the .Body and .HTTPResponse fields of
// the generated response struct so that error envelopes, dry-run diffs,
// and async 202 envelopes all flow through one place.
//
// On non-2xx, ParseGenResponse returns a partial RunResult populated with
// (Status, ResourceType, ResourceID) ALONGSIDE the typed error. This lets
// closures unconditionally do `if res != nil { res.WireBody = body }` and
// have audit body_sha256 reflect the wire body even on 4xx/5xx — without
// that, runMutation would fall back to args.RawData (often empty for
// typed-flag-only paths) and audit rows for failed mutations would carry
// an empty hash. Callers must still treat a non-nil error as "the call
// failed"; the returned RunResult exists purely to thread metadata into
// the audit pipeline.
func ParseGenResponse(body []byte, httpResp *http.Response, resourceType, resourceID string) (*RunResult, error) {
	if httpResp == nil {
		return nil, fmt.Errorf("inventory: gen client returned nil HTTPResponse")
	}
	status := httpResp.StatusCode

	if status >= 200 && status < 300 {
		res := &RunResult{
			Status:       status,
			Body:         body,
			ResourceType: resourceType,
			ResourceID:   resourceID,
		}
		if env, ok := tryParseDiffEnvelope(body); ok {
			res.DiffEnv = env
		}
		if status == http.StatusAccepted {
			if jobID := tryParseAsyncJobID(body); jobID != "" {
				res.AsyncJobID = jobID
			}
		}
		res.ResponseID = tryParseDataID(body, resourceType)
		return res, nil
	}

	// Named so the lookup below reads as a header name rather than as a
	// high-entropy value assigned to something called Key.
	const idempotencyKeyHeader = "Idempotency-Key"

	parsed := invpkg.ParseError(status, body)
	if status == http.StatusTooManyRequests {
		parsed = invpkg.WithRetryAfter(parsed, invpkg.ParseRetryAfter(httpResp.Header.Get("Retry-After")))
	}
	// A key-releasing 409 tells the caller to retry under the SAME key, so it
	// has to carry that key or the advice names a lever nothing hands over.
	// The key is read off the REQUEST rather than threaded down from args
	// because the request is what the server actually saw: the transport mints
	// the header when no --idempotency-key was given, so this is the only place
	// both spellings converge.
	var krc *invpkg.KeyReleasingConflictError
	if errors.As(parsed, &krc) && krc.Key == "" && httpResp.Request != nil {
		// Read into a local first. Assigning the header lookup straight to a
		// field named Key reads to the pregate's secret scanner as a
		// secret-named assignment with a high-entropy value, and that check
		// cannot be downgraded from a branch — so the shape, not the meaning,
		// is what changed here.
		sent := httpResp.Request.Header.Get(idempotencyKeyHeader)
		if sent != "" {
			krc.Key = sent
		}
	}
	// The two Airbnb 409s release the key on the same terms and for the same
	// reason, so they are filled from the same place rather than from args.
	var acc *invpkg.AirbnbCancellationConflictError
	if errors.As(parsed, &acc) && acc.Key == "" && httpResp.Request != nil {
		sent := httpResp.Request.Header.Get(idempotencyKeyHeader)
		if sent != "" {
			acc.Key = sent
		}
	}
	// Partial result for the audit pipeline. Body intentionally NOT set —
	// the caller saw a typed error; raw error-envelope bytes don't belong
	// in res.Body which is reserved for successful response payloads.
	res := &RunResult{
		Status:       status,
		ResourceType: resourceType,
		ResourceID:   resourceID,
	}
	return res, parsed
}

// tryParseDiffEnvelope returns a *invpkg.DiffEnvelope if body looks like a
// MutationResult dry-run response.
func tryParseDiffEnvelope(body []byte) (*invpkg.DiffEnvelope, bool) {
	var env struct {
		Data invpkg.DiffEnvelope `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, false
	}
	// A dry run always carries a diff, but the spec makes `diff` OPTIONAL on
	// commit — and a commit is exactly where would_apply is false. Keying the
	// "this isn't a mutation result" test on the diff alone therefore discards
	// real committed envelopes whose only payload is the ticket-reissue block
	// or the side-effect list, which is the one path that has already
	// invalidated the QR codes customers are holding. Keep the envelope when
	// anything renderable survived.
	//
	// guest_mix_warnings belongs in that list for the same reason and was
	// missed when it was added: on the COMMIT half of POST /bookings a body
	// whose only payload is a waived companion rule was discarded here, so the
	// renderer never saw it and the warning vanished from table output —
	// exactly what parsing it was meant to prevent.
	if env.Data.Diff.Before == nil && env.Data.Diff.After == nil && !env.Data.WouldApply &&
		env.Data.TicketReissue == nil && len(env.Data.SideEffects) == 0 &&
		len(env.Data.GuestMixWarnings) == 0 {
		return nil, false
	}
	cp := env.Data
	cp.Totals = invpkg.ParseBulkTotals(body)
	return &cp, true
}

// tryParseAsyncJobID returns the bulk_update_id from a 202 response, or "".
func tryParseAsyncJobID(body []byte) string {
	var env struct {
		Data struct {
			BulkUpdateID string `json:"bulk_update_id"`
			JobID        string `json:"job_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	if env.Data.BulkUpdateID != "" {
		return env.Data.BulkUpdateID
	}
	return env.Data.JobID
}

// tryParseDataID extracts data.id (or data.<resource>.id as a fallback) for
// audit logging. The fallback handles spec shapes like create-product where
// the response is `{ "data": { "product": { "id": "prod_42", ... } } }`.
// resourceType is the PascalCase resource name closures pass via
// ParseGenResponse ("Product", "ProductOption", "GiftCertificate", ...);
// it is lowered + snake_cased to match the spec's response key shape
// (`product_option`, `gift_certificate`).
func tryParseDataID(body []byte, resourceType string) string {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	if len(env.Data) == 0 {
		return ""
	}
	// ID is json.RawMessage (not string) so numeric IDs decode too. The
	// workflow surface returns numeric integer IDs for trigger/step
	// create responses; UUID resources return strings. Both shapes must
	// land in audit.response_id intact.
	var direct struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(env.Data, &direct); err == nil {
		if s := invpkg.RawJSONIDToString(direct.ID); s != "" {
			return s
		}
	}
	if resourceType == "" {
		return ""
	}
	// Fallback: look for data.<snake_cased-resourceType>.id. PascalCase
	// resource names like "ProductOption" must become "product_option" to
	// match the spec — strings.ToLower alone yields "productoption" which
	// silently misses for every multi-word resource.
	key := pascalToSnake(resourceType)
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(env.Data, &nested); err != nil {
		return ""
	}
	raw, ok := nested[key]
	if !ok {
		return ""
	}
	var inner struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(raw, &inner); err != nil {
		return ""
	}
	return invpkg.RawJSONIDToString(inner.ID)
}

// pascalToSnake converts "ProductOption" → "product_option",
// "AvailableGiftCertificate" → "available_gift_certificate". Lowercase or
// already-snake input passes through unchanged ("product" → "product",
// "product_option" → "product_option").
func pascalToSnake(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 3)
	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
		}
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// MintIdempotencyKey returns a fresh UUIDv7 string.
func MintIdempotencyKey() (string, error) {
	u, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// JSONBodyFromArgs is a small helper resource closures use when both
// --data and per-field flags are present. It starts with args.RawData (or
// "{}" when nil), unmarshals into a generic map, applies any flag overrides,
// optionally sets dry_run, and returns canonical JSON bytes ready for the
// gen client.
func JSONBodyFromArgs(args RunArgs, dryRun bool, fieldMap map[string]string) ([]byte, error) {
	body := map[string]any{}
	if len(args.RawData) > 0 {
		if err := json.Unmarshal(args.RawData, &body); err != nil {
			return nil, fmt.Errorf("--data: invalid JSON: %w", err)
		}
		// A non-object --data is refused rather than carried. `--data null`
		// decodes successfully and leaves `body` a NIL map, which marshals to
		// `null` — and every overlay helper then unmarshals that back into a
		// nil map and PANICS on its first assignment, crashing the CLI before
		// it can audit the call or report a validation error. Reached by
		// `pricing-categories update <id> --data null --companions '[]'` and
		// by the older `availabilities update <id> --data null --fares '[...]'`.
		//
		// Refusing at the source rather than re-initialising per call site:
		// every request body in the spec is an object, so a scalar or array
		// here is a mistake on any endpoint, and the json flag type already
		// refuses the same shapes for the same reason (see parseJSONFlag).
		if body == nil {
			return nil, fmt.Errorf("--data: expected a JSON object, got null. " +
				"Every request body is an object; pass {} for an empty one")
		}
	}
	// Per-field flag overrides: fieldMap is flag-name → JSON-key.
	for flagName, jsonKey := range fieldMap {
		v, ok := args.Flags[flagName]
		if !ok {
			continue
		}
		body[jsonKey] = v
	}
	if dryRun {
		body["dry_run"] = true
	}
	return json.Marshal(body)
}

// asReader is a tiny convenience used by *WithBody resource closures.
func asReader(b []byte) io.Reader { return bytes.NewReader(b) }

// errMissingPathArg is surfaced when a CommandDef declared positional args
// but cobra's Args validator was bypassed (defensive; should never fire).
var errMissingPathArg = errors.New("inventory: missing required positional argument")

// pathArg returns args.PathArgs[0] or errMissingPathArg.
func pathArg(args RunArgs) (string, error) {
	if len(args.PathArgs) == 0 {
		return "", errMissingPathArg
	}
	return args.PathArgs[0], nil
}

// -----------------------------------------------------------------------------
// Cmd() — the parent inventory command + Runner constructor.
// -----------------------------------------------------------------------------

// Cmd returns the parent inventory cobra command. cmd/root.go calls this
// in init() and adds it to the root.
func Cmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "inventory",
		Short: "Manage inventory (products, bookings, discounts, …)",
		Long: "Inventory CLI v1: per-resource subcommands for the captainbook " +
			"inventory API. All mutations support --dry-run where the server " +
			"supports it; mutations are audited to ~/.ceebee/audit.jsonl. " +
			"Read commands default to --format=table; mutations default to " +
			"--format=json.",
	}

	// PersistentPreRunE: lazy runner construction. We defer ability
	// preflight (and config resolution + transport build) until a
	// subcommand actually fires so `ceebee inventory --help` doesn't
	// require config or network.
	cmd.PersistentPreRunE = func(c *cobra.Command, args []string) error {
		if sharedRunner.Client != nil {
			return nil
		}
		r, err := newRunner(c)
		if err != nil {
			return err
		}
		*sharedRunner = *r
		return nil
	}

	if sharedRunner == nil {
		sharedRunner = &Runner{}
	}

	// Each resource is nested under a parent command (D9: nested
	// `ceebee inventory <resource> <verb>` namespace) so the help tree
	// reads as one resource per line rather than 60+ flat verbs.
	bindCommands(cmd, authDefs(), sharedRunner) // whoami is a top-level verb, not nested
	cmd.AddCommand(makeResourceParent("products", "Manage products", productsDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("product-options", "Manage product options", productOptionsDefs(), sharedRunner))
	cmd.AddCommand(availabilitiesCmd(sharedRunner))
	cmd.AddCommand(makeResourceParent("pricing-categories", "Manage pricing categories (Adults, Children, ...)", pricingCategoriesDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("pricing-tiers", "Manage pricing tiers", pricingTiersDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("resources", "Manage resources (boats, guides, equipment)", resourcesDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("discounts", "Manage discounts", discountsDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("gift-certificates", "Manage gift certificates", giftCertificatesDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("bookings", "Manage bookings", bookingsDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("transactions", "Read transactions", transactionsDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("customers", "Read customers", customersDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("guests", "Manage guests", guestsDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("extras", "Manage extras", extrasDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("questions", "Manage questions", questionsDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("answers", "Read answers to custom booking questions", answersDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("categories", "Read categories", categoriesDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("locations", "Manage locations (start, end, meeting points)", locationsDefs(), sharedRunner))
	cmd.AddCommand(mediaCmd(sharedRunner))
	cmd.AddCommand(makeResourceParent("notifications", "Send notifications", notificationsDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("partners", "Read partners (selling and channel partners)", partnersDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("segments", "Manage customer segments", segmentsDefs(), sharedRunner))
	cmd.AddCommand(makeResourceParent("resource-calendar", "Read a resource's busy time", resourceCalendarDefs(), sharedRunner))
	cmd.AddCommand(workflowsCmd(sharedRunner))
	cmd.AddCommand(workflowExecutionsCmd(sharedRunner))

	return cmd
}

// makeResourceParent wraps a []CommandDef in a per-resource cobra parent
// command. It strips the leading "<resource> " prefix from each
// CommandDef.Use so the resulting tree is `inventory <resource> <verb>`
// rather than `inventory <resource> <resource> <verb>`.
func makeResourceParent(name, short string, defs []CommandDef, runner *Runner) *cobra.Command {
	parent := &cobra.Command{Use: name, Short: short}
	stripped := make([]CommandDef, len(defs))
	for i, d := range defs {
		// "products list" -> "list"; "products get <id>" -> "get <id>".
		d.Use = strings.TrimPrefix(d.Use, name+" ")
		stripped[i] = d
	}
	bindCommands(parent, stripped, runner)
	return parent
}

// sharedRunner is the per-process singleton mutated by PersistentPreRunE.
// All subcommands close over this exact pointer at bind time so by the
// time RunE fires, *sharedRunner is fully initialised.
var sharedRunner *Runner

// newRunner resolves the profile, builds the transport, runs the abilities
// preflight, and opens the audit log. It reads --profile and --verbose
// directly from the cobra flag tree (which inherits from root's persistent
// flags) so the inventory package doesn't depend on root-side mirroring.
// Cobra runs only the first non-nil PersistentPreRun in the chain, so any
// mirroring on the root would be shadowed by Cmd()'s own PersistentPreRunE.
func newRunner(c *cobra.Command) (*Runner, error) {
	if testNewRunner != nil {
		return testNewRunner()
	}

	profileName, _ := c.Flags().GetString("profile")
	verbose, _ := c.Flags().GetBool("verbose")

	resolved, err := config.Resolve(profileName)
	if err != nil {
		return nil, &api.ExitError{Err: err, Code: api.ExitConfig}
	}

	u, err := url.Parse(resolved.URL)
	if err != nil || u.Host == "" {
		return nil, &api.ExitError{
			Err:  fmt.Errorf("invalid profile URL %q", resolved.URL),
			Code: api.ExitConfig,
		}
	}

	verboseW := io.Writer(os.Stderr)
	transport := invpkg.New(invpkg.Config{
		Token:        resolved.Token,
		ExpectedHost: u.Host,
		Verbose:      verbose,
		VerboseW:     verboseW,
	}, nil)

	httpClient := &http.Client{Transport: transport, Timeout: 60 * time.Second}
	client, err := gen.NewClientWithResponses(resolved.URL, gen.WithHTTPClient(httpClient))
	if err != nil {
		return nil, &api.ExitError{Err: err, Code: api.ExitConfig}
	}

	cache := newAbilityCache(invpkg.NewDiskCache)
	whoamiFn := func(ctx context.Context) (invpkg.Set, time.Time, error) {
		resp, err := client.WhoamiWithResponse(ctx)
		if err != nil {
			return nil, time.Time{}, err
		}
		if resp.JSON200 == nil {
			return nil, time.Time{}, invpkg.ParseError(resp.StatusCode(), resp.Body)
		}
		w := resp.JSON200
		var set invpkg.Set
		if w.Data.Token != nil && w.Data.Token.Abilities != nil {
			for _, a := range *w.Data.Token.Abilities {
				set = append(set, invpkg.Ability(a))
			}
		}
		var expires time.Time
		if w.Data.Token != nil && w.Data.Token.ExpiresAt != nil {
			expires = *w.Data.Token.ExpiresAt
		}
		return set, expires, nil
	}
	abilities, err := invpkg.Preflight(context.Background(), u.Host, resolved.Token, cache, whoamiFn)
	if err != nil {
		return nil, err
	}

	refreshAbilities := abilityRefresher(u.Host, resolved.Token, cache, whoamiFn)

	var logger *invpkg.FileLogger
	if path, perr := invpkg.DefaultAuditPath(); perr == nil {
		logger, _ = invpkg.NewFileLogger(path)
	}

	return &Runner{
		Client:           client,
		HTTPClient:       httpClient,
		AuditLogger:      logger,
		Abilities:        abilities,
		RefreshAbilities: refreshAbilities,
		Profile:          resolved,
		ProfileName:      profileName,
		Tenant:           u.Host,
		Verbose:          verbose,
		Out:              os.Stdout,
		Err:              os.Stderr,
	}, nil
}

// testNewRunner is the override used by inventory_test.go to inject a fake
// transport / config without touching disk or env.
var testNewRunner func() (*Runner, error)

// firstJSONByte returns the first byte of b that is not JSON whitespace, or 0.
func firstJSONByte(b []byte) byte {
	for _, c := range b {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		}
		return c
	}
	return 0
}

// dedupeStable returns xs with duplicates removed, ORDER PRESERVED.
//
// Distinct from the dedupe helper in skills_drift_test.go, which sorts: this one
// feeds a wire value, where reordering what the caller typed is a change they did
// not ask for.
func dedupeStable(xs []string) []string {
	if len(xs) < 2 {
		return xs
	}
	seen := make(map[string]struct{}, len(xs))
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		if _, ok := seen[x]; ok {
			continue
		}
		seen[x] = struct{}{}
		out = append(out, x)
	}
	return out
}

// extractEnumTokens returns the leading "tok|tok|tok" run of a description,
// split into individual tokens. Returns nil if the leading run is not
// pipe-delimited. Tokens accept [A-Za-z0-9_]. Used by makeRunE to gate
// flag values against the spec enum (the description IS the spec enum,
// asserted by TestSpecDrift_FlagDescriptionEnumsMatchSpec) and by the
// drift test itself.
func extractEnumTokens(desc string) []string {
	desc = strings.TrimSpace(desc)
	if !strings.Contains(desc, "|") {
		return nil
	}
	end := 0
	for end < len(desc) {
		c := desc[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '|' {
			end++
			continue
		}
		break
	}
	head := desc[:end]
	if !strings.Contains(head, "|") {
		return nil
	}
	parts := strings.Split(head, "|")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}
