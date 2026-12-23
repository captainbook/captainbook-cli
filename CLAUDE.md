# captainbook-cli

`ceebee` — the CaptainBook CLI. Two namespaces over two HTTP APIs owned by the
`captainbook/captainbook` server repo: `stats` (read-only analytics) and
`inventory` (read + write).

## Testing

```bash
go test ./... -race -count=1   # the gate CI runs
go vet ./...                   # second CI lane
```

`make test` exists but omits `-race`, so it is weaker than CI. Verify against the
commands above.

Expectations:

- Every changed behaviour gets a test that would catch a real regression. A test
  with no regression it would catch is not worth keeping.
- Both branches of a new conditional, and the error path, not just the happy one.
- A bug fix lands with the regression test that proves it.
- Never commit code that makes an existing test fail.

### The two spec contracts

Both APIs are described by OpenAPI specs owned upstream and vendored here
byte-identical. **Never edit a vendored spec** — a local fix forks the contract.
Upstream problems go through a ticket on `captainbook/captainbook`.

| Spec | Vendored at | Pinned by |
|---|---|---|
| Inventory CLI v1 | `api/inventory/cli-v1.yaml` | codegen + `cmd/inventory/spec_{drift,coverage}_test.go` |
| Statistics | `api/statistics/statistics-openapi.yml` | `internal/api/statistics_drift_test.go` (test-only; no generated client) |

Each spec is pinned in **both** directions, and that pairing is the point: one
direction proves every flag the CLI has exists in the spec, the other proves
every operation and field the spec has is reachable from the CLI. Neither alone
can see absence.

Nine things those tests deliberately do NOT prove, each with its own guard:

- **That a value reaches the wire.** A flag can be declared and never wired, and
  both drift directions stay green. `cmd/inventory/wire_capture_test.go` (plus
  the per-sync `wire_capture_134_test.go`, `wire_capture_156_test.go`,
  `wire_capture_160_test.go`, `wire_capture_163_test.go`,
  `wire_capture_166_test.go`, `wire_capture_168_test.go`,
  `wire_capture_174_test.go`, `wire_capture_176_test.go` and
  `wire_capture_177_test.go`) and
  `cmd/stats_wire_test.go` assert on the request
  the server actually receives. `wire_capture_160_test.go`,
  `wire_capture_163_test.go`, `wire_capture_166_test.go` and
  `wire_capture_174_test.go` also cover the other
  thing a drift test cannot see: a gate that refuses BEFORE the request, so each
  LOCAL-refusal case asserts the server received nothing and each legal pair
  asserts it did. Their server-refusal cases are the mirror image, asserting the
  request DID arrive, since an assertion on a response the CLI never fetched
  would pass for the wrong reason.
  A documentation-only bump upstream can be a whole new surface here, and this
  is the guard it needs: the CLI exposes one flag per DOCUMENTED parameter, so
  1.72.0 declaring `include_trashed` on twelve by-id reads that already honoured
  it added twelve flags at once — twelve chances to declare one and never assign
  it to the generated Params, all green in both directions. Assert absence too
  where the closure sends a parameter only when true; otherwise a closure
  sending an unconditional `false` is indistinguishable from a correct one.
- **That a REQUEST SHAPE and a RESPONSE STATUS pair as the spec says.** The
  1.68.0 sync changed nothing a caller sends and left the whole suite green: the
  server moved one refusal from the commit to the preview, so what became newly
  reachable is `dry_run: true` answered `409`, a pairing no declaration
  anywhere describes. `wire_capture_168_test.go` pins it — the preview reports
  the refusal rather than rendering a diff, and the server's message survives,
  because on `DEPARTURE_NOT_BOOKABLE` that sentence is the only thing naming
  which of the five causes fired. Expect a documentation-only spec bump to need
  a test of this shape rather than none.
- **That a flag's TYPE matches the spec.** See
  `TestSpecDrift_FlagTypesMatchSpecTypes`; it reads the LIVE cobra tree, not the
  AST, because an AST walker reads a non-literal field as empty and skips the
  entity in silence.
- **That abilities are right for operations the spec does not annotate.**
  `TestSpecDrift_AbilitiesMatchSpec` scrapes prose and is silent on operations
  lacking it. Verify those against `routes/api_cli_v1.php` in the server repo.
- **That every numeric bound in the spec is enforced.**
  `TestSpecDrift_FlagMaxMatchesSpecMaximum` and
  `TestSpecDrift_FlagMinMatchesSpecMinimum` assert both directions, and
  `TestSpecDrift_NestedItemBoundsMatchSpec` covers the array-`items` bounds that
  live in hand-copied Go constants. Two bounds are still structurally out of
  reach and are logged, not failed: a spec `minimum: 0` (`FlagDef.Min`'s zero
  value *means* unbounded, so "no floor" and "a floor of zero" are one
  declaration — 41 flags sit here, so a negative value reaches the wire), and a
  maximum on a float flag (`FlagDef.Max` is an int). Read each field's OWN spec
  bound before rolling a bound out across sibling flags; `--day-count`'s
  minimum is 0 where its `--limit` siblings' is 1.
- **Anything about a RESPONSE BODY.** Every drift direction above reads the
  request side, and the pairing guard above it reads only a status.
  `internal/inventory/diff_spec_drift_test.go` covers the one piece of code
  that reads responses — the tuned diff renderers — in both directions: every
  field they format or order is a property of that response schema, and every
  `date-time` and `Money` property of that schema is formatted. The tuning
  lives in ONE place (`tunedDiffFields` in `diff.go`) precisely so the test is
  not a second copy of it. Both allow-lists fail on an entry that matched
  nothing, since a stale exemption pre-approves a name that may come back for a
  different reason.
  It does NOT claim `order` is complete: an unlisted field still renders, just
  last and alphabetically. So a new response field of a plain type is still
  invisible to the suite — read the response schemas by hand on every sync.
  A golden fixture is a CLAIM about what the server returns: two of them
  asserted fields (`published_at`, `name`/`product_option_id`/`availability_id`)
  that no schema or resource has ever carried.
  It also says nothing about a SIBLING of `diff`. Three response keys sit
  beside it rather than inside it — `ticket_reissue`, `guest_mix_warnings` and
  (1.74.0) `airbnb_guests` — and a render that walks only the diff drops each
  one in silence, which is why all three are fields on `DiffEnvelope` with their
  own block in `renderDiff`. On a dry-run response, check whether `data` carries
  anything outside `would_apply`, `diff` and `side_effects` before deciding the
  renderer needs no change. The bulk counts (`total_matched`, `would_*`,
  `skip_reasons`, `notes`, and on pricing `total_changed` / `preview_limit` /
  `preview_truncated`) were missed the longest: a capacity preview rendered
  "(no field changes)" over `would_update: 200` until 1.76.0 made the pricing
  listing a byte-budgeted sample and the gap was found. They are `Totals` on
  `DiffEnvelope`, decoded by `ParseBulkTotals` SEPARATELY so a mis-shaped count
  drops the block rather than the diff, and attached PER COMMAND
  (`attachRangeTotals`), never in the shared parser: `data.notes` is also one
  departure's `departure_spans_days` and a product's readiness codes, and a
  generic parse printed those under "the whole range". A new range command
  must opt in, or it renders "(no field changes)" again.
- **That a refusal the spec DELETED is gone from the client.** Every direction
  above reads what the spec HAS. 1.75.0 removed one — the trial `403` that
  1.58.0 had put on every endpoint — and the whole suite stayed green, because
  nothing a caller sends changed and the client renders whatever sentence
  arrives. Two things carry a removal and neither fails on its own: a golden
  fixture of the dropped body, which keeps passing for the wrong reason (the
  test that drove that refusal, in `wire_capture_160_test.go`, was one), and
  remediation prose that still names the dead cause — worse than silence, since
  it sent a 403 to the billing page. So a removal needs an ABSENCE assertion,
  which is what `internal/inventory/errors_test.go`,
  `internal/api/errors_test.go` and `wire_capture_160_test.go` now make. A
  positive-only test cannot see a stale cause: every substring it knows about is
  still there.
- **Anything in `error.details`.** Nothing reads the spec's error catalogue
  against the registry in `internal/inventory/errors.go`, and
  `TestErrorCode_CoversEveryRegisteredCode` only asserts that SOME code reaches
  the audit row — an unregistered code passes it through `RawAPIError`, which
  carries `code` and `message` and drops `details` entirely. So the test is green
  exactly when the actionable half of a refusal is being thrown away. 1.74.0's
  four Airbnb codes are the case to copy: `airbnb_url` IS the fix for
  `AIRBNB_BOOKING_LOCKED`, and `airbnb_guests` is the blast radius for
  `AIRBNB_CANCELLATION_REQUIRED`. On every sync, read the new codes' `details`
  keys and ask whether the message without them still names a way out. Raise the
  catalogue floor in that test when the spec grows; a stale floor is how four
  unmapped codes would still have reported "verified".
- **That the server SPELLS a field the way the spec declares it.** Every
  direction above reads the spec; none reads a byte the server sent. PHP has one
  type for a list and a dictionary, so an empty associative array serialises as
  `[]`, and `[]` fails the generated decode for anything the spec declares
  `type: object` — at which point `Parse…Response` returns `(nil, err)` and the
  WHOLE response is discarded, status and body with it. Both drift directions
  stayed green through this for every release: `skip_reasons` is declared, typed
  and reachable, and `bulk-update … --dry-run` could not preview a bulk change on
  any setting, on any version, because the only thing it printed was
  `json: cannot unmarshal array into Go struct field .data.skip_reasons of type
  map[string]int`. Three properties make the class nastier than it looks. The
  COMMIT path was unaffected (the 202 schema declares no dictionary), so the
  broken half was the safe half. `error.details` is `additionalProperties: true`
  on every refusal the spec declares, so one `[]` there replaces the server's
  sentence with a type error on any endpoint at all. And `diff.before` fails
  SILENTLY — `tryParseDiffEnvelope` returns `(nil, false)`, so the preview
  renders nothing, exits 0 and gives the operator no reason to distrust it.
  `emptyObjectNormalizerRT` in `internal/inventory/transport.go` rewrites `[]`
  to `{}` by key name, pinned in both directions by
  `internal/inventory/empty_object_spec_drift_test.go` — the spec→list direction
  is the one a sync trips, because a new `additionalProperties` field is a
  latent undecodable response and every fixture in this repo spells an empty
  dictionary the way the spec says rather than the way the server does. The
  rewrite keys on a NAME, which only holds because no response field shares a
  name with an array: `guests` and `answers` are dictionaries on
  `StoreBookingRequest` and arrays on `Booking`, so the walk reads responses
  ONLY. Widening it to `components/schemas` — the obvious simplification — would
  rewrite an empty guest list into `{}`. A struct-shaped object sent empty is
  still out of reach and is documented as such, not guarded.

### Regenerating the inventory client

```bash
make codegen         # speccompat → oapi-codegen
make codegen-check   # regenerate, BUILD, then assert no drift
```

`make codegen` can exit 0 while emitting Go that does not compile, which is why
`codegen-check` builds. When a spec bump breaks codegen, the fix belongs in
`tools/speccompat` (a rewrite over a temp copy), never in the vendored spec.

## Versioning

No `VERSION` file and no `CHANGELOG.md`, deliberately. The version comes from git
tags: `release.yml` fires on a pushed `v*` tag and `Makefile` derives it from
`git describe --tags`. Adding a version file would create a second source of
truth that drifts from `git describe`.
