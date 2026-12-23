# `ceebee` Agent Skill Guide — Index

You have access to `ceebee`, the CaptainBook CLI. It is the agent-shaped surface for driving a tenant's CaptainBook account: read statistics, edit inventory, run customer-success operations.

This index is the global tour. Each per-resource cookbook (linked at the bottom) carries the worked examples and the resource-specific pitfalls. Read this file once; cherry-pick the rest.

## Overview

`ceebee` ships two namespaces:

- **`ceebee stats …`** — read-only analytics over revenue, bookings, customers, channels, locations, browsing and more. Fourteen metrics; see [statistics.md](statistics.md) for the filter vocabulary and the date-basis rules, which decide what each number actually counts.
- **`ceebee inventory …`** — read+write inventory, bookings, transactions, gift certificates, customer notifications. This is the new v1 namespace and the focus of these cookbooks.

Both namespaces share authentication, configuration, idempotency, dry-run, audit, exit-code, and error-code conventions, all documented below.

## Setup

### Install

```bash
curl -fsSL https://captainbook.github.io/captainbook-cli/install.sh | sh
```

### Authenticate

The CLI talks to `https://{tenant_slug}.captainbook.io/api/v1/cli/*` over a Sanctum bearer token. Configure either via env vars (preferred for agents) or a profile.

```bash
# Env-var path
export CEEBEE_API_URL=https://demo.captainbook.io/api/v1/cli
export CEEBEE_API_TOKEN=sk-xxxxxxxxxxxx

# Profile path (persists in ~/.ceebee/config.yaml)
ceebee config add demo --url https://demo.captainbook.io/api/v1/cli --token sk-xxxxxxxxxxxx
ceebee --profile demo inventory products list
```

The URL must include the `/api/v1/cli` base. Both `stats` and `inventory` commands resolve their endpoint paths against it (e.g. `…/cli/statistics/revenue`, `…/cli/products`).

When both are set, `--profile` wins over env vars.

### Token abilities

Tokens carry one or more abilities. The CLI checks them against the token's cached `whoami` set before it sends anything, so a missing ability is normally a LOCAL refusal carrying `ABILITY_MISSING`: **the command you ran never reaches the server.** It is not fully offline, though — `refuseAbility` is Refuse plus one retry, so a refusal decided on the cached set issues one live `whoami` before it is final. That exists because an admin can grant `cli:cs` to an existing token without the token string changing, and a cached entry would otherwise refuse forever. The server enforces the same gate at the route layer for whatever gets past that, and its answer is `403 FORBIDDEN` with the ability named in the message. `ABILITY_MISSING` is the CLI's own code: it appears nowhere in the vendored spec's `Error.code` catalogue. The CLI still decodes an `ABILITY_MISSING` envelope if one ever arrives, which is tolerance for a code the contract does not promise, not evidence that the API sends it.

| Ability     | Required for |
|-------------|--------------|
| `cli:read`  | All read endpoints. Implicit alongside `cli:write` / `cli:cs`. |
| `cli:write` | Inventory mutations: products, options, availabilities (incl. bulk), pricing tiers, discounts (incl. apply), gift certs (issue/resend), guests, extras, questions, media. NOT categories — those are platform-managed and read-only. |
| `cli:cs`    | CS-only sensitive operations: `bookings cancel`, `bookings refund`, `bookings comp`, `bookings reschedule`, `bookings resend-confirmation` (also reachable as `notifications resend`), and `gift-certificates void`. `bookings reschedule` is in it because it moves a live booking a customer is already travelling on — `bookings create` and `bookings update` are ordinary `cli:write`. `bookings cancel` is in this set for **every** `--refund-policy` value — the whole V1 enum (`none|full|partial`) overrides the product's cancellation policy, and the server 403s operator tokens on overrides. `gift-certificates void` is in it because voiding kills an instrument the customer paid for. |

Recommended issuance: a `cli:read` token for reporting bots, a `cli:read + cli:write` token for inventory editors, and a `cli:read + cli:write + cli:cs` token for Customer Success engineers.

Who may *issue* each tier is itself gated. `cli:read`, `cli:write` and `cli:cs` need the `issue_cli_read_token`, `issue_cli_write_token` and `issue_cli_cs_token` permissions respectively (the latter two admin-only by default), checked when the token is created or edited in Settings → API tokens. Issuing a token attributed to another user additionally needs `issue_api_token_for_other_users`, and such a token is capped at what the *issuer* may issue, not at what the colleague holds. This bites on rotation rather than on use: an existing token keeps working, but whoever minted it may no longer be able to re-issue it. Device-login tokens from the mobile app no longer carry Sanctum's `*` wildcard, which used to satisfy every ability gate including `cli:cs`.

### Abilities are not permissions

Two gates run on every call, and they answer different questions:

- **The token's abilities** (`cli:read` / `cli:write` / `cli:cs`) decide which *endpoints* you can reach.
- **The permissions of the user the token was issued to** decide which *data* comes back. Every endpoint runs the same policy the web UI runs for that resource — a caller without `view_any_booking` gets `403 FORBIDDEN` on `bookings list` even with a valid `cli:read` token.

Two consequences worth designing around:

- **A restricted caller gets a smaller page, not a 403.** `view_own_booking` (declared `exclusive_of` `view_any_booking`) scopes list endpoints to the bookings the caller's linked resource is assigned to. A short result is not evidence of a small calendar.
- **Field-level redaction is silent — keys stay present, values go null.** A script testing for key presence concludes the data doesn't exist rather than that it can't see it.

| Missing permission | What goes null/empty on `Booking` |
|--------------------|-----------------------------------|
| `view_booker_of_booking` | `customer.name` / `.email` / `.phone`, and inline `guests[]`. `customer.id` survives so the payload stays joinable. |
| `see_money_of_booking` | `total_amount`, `paid_amount`, `refunded_amount` (null); `transactions[]` (empty); `unit_amount` / `total_amount` on each `extras[]` row (null). The `extras[]` array itself **survives**, keeping `extra_id`, `name` and `quantity` — what the customer bought and how many is an operational fact, not an amount. See [bookings.md](bookings.md). |
| `view_answers_of_booking` | `answers` (null — distinct from `[]`, which means "none exist"). |

The dedicated child endpoints agree with those gates rather than letting a caller walk around them: `transactions list` also requires `see_money_of_booking`, `guests list` also requires `view_booker_of_booking`, and `answers list` requires `view_answers_of_booking`. A guest or answer outside the caller's business unit or assigned trips reads as **404**, not 403, so the id space is not enumerable.

### TLS

`ceebee` uses the operating-system trust store and Sanctum bearer-token auth. **There is no certificate pinning** — this is a deliberate choice, not an oversight. Pinning would make tenant onboarding painful (subdomains rotate; corporate proxies inject MITM certs). The bearer token is the credential of record.

## Common conventions

### Money is integer minor units

Every money field — `amount`, `from_price`, `discounted_price`, `refund_amount`, etc. — is an integer in the tenant's currency's smallest unit. `15000` = €150.00 in a EUR tenant, ¥15000 in a JPY tenant. Currency is surfaced via `meta.currency` on every response. Resource cookbooks repeat this on each money example without further explanation; if a number looks weirdly large, you are in minor units.

### Dates and times

- **Dates you send** (`--from` / `--to` on list and bulk endpoints) are interpreted in the tenant timezone (`Organisation.timezone`), matching against fields like `Booking.starts_at` and `Availability.date`. One exception: `answers list` reads them in the *product's* timezone once `--product-option-id` narrows the query to a single product, because the departure column it matches stores product-local wall clock. See [answers.md](answers.md).
- **Date ranges** on list endpoints are half-open `[from, to)`. To match April 2026 in full, pass `?from=2026-04-01&to=2026-05-01`.
- **Date-times** (`*_at`) are UTC unless the supplied value carries an explicit `±HH:MM` offset.
- **Trip times come back in the PRODUCT's timezone, not UTC.** `Availability.starts_at` / `ends_at` and `Booking.starts_at` / `ends_at` (read from the linked availability) are emitted with the product's UTC offset: `2026-08-04T10:00:00+01:00` is a 10:00 *local* departure for a product in `Europe/London`. Every other timestamp — `created_at`, `updated_at`, `confirmed_at`, `cancelled_at`, `expires_at`, `deleted_at` — is a genuine UTC instant emitted as `+00:00`. Availabilities with no product option behind them (e.g. resource-backed rows) have no product to attribute and fall back to `+00:00`. Normalising a whole object to UTC with one rule shifts every departure by the product's offset.

### Incremental sync (`--since`) is not universal

`--since` is an ISO 8601 lower bound on `updated_at`, and roughly half the list endpoints have it. Never assume it: check `ceebee inventory <resource> list --help` before building a sync loop. `bookings list`, `product-options list`, `gift-certificates list-available` / `list-issued` and `workflow-executions list` have never carried one.

Five endpoints are a sharper case — they **used to** take `--since` and the latest spec sync **removed** it, because their tables carry no timestamp columns at all:

| Resource | Why |
|----------|-----|
| `questions` | `questions` has no `created_at` / `updated_at` (`$timestamps = false`) |
| `guests` | no timestamp columns |
| `pricing-categories` | no timestamp columns |
| `pricing-tiers` | no timestamp columns |
| `categories` | no timestamp columns (and no `updated_at` field at all) |

On those five the CLI declares no `--since` flag, and the server answers `422` if you reach the parameter by other means. **That 422 is deliberate and worth understanding:** the alternative — accepting the parameter and returning an unfiltered page — is what a nightly poller would silently misread as "nothing changed since last run". Failing loudly beats a delta that is quietly the whole table.

There is no incremental-sync signal for those resources. List them in full and diff client-side, or narrow the set from a related resource before diffing (e.g. reconcile guests by windowing `bookings list --from` / `--to` on the booking start date and reading the inline `guests[]` off `bookings get` — a smaller diff, still a diff).

One resource takes `--since` with different semantics: `media list --since` bounds `media_updated_at`, the column that endpoint publishes as `created_at`. See [media.md](media.md).

### Soft deletes and `--include-trashed`

`--include-trashed` lifts the `SoftDeletes` scope, and since spec 1.72.0 it is on **every by-id read as well as the lists** — twelve single-object reads always honoured the parameter and simply did not document it, so the flag did not exist. If you hold an older copy of the contract, or an older `ceebee`, expect the flag to be missing on `get` and present on `list`.

The rule now is simply: **it applies wherever it is declared.** Read `--help`; do not infer it from the model. `gift-certificates list-available` and `segments list` refuse the key with `422 VALIDATION_FAILED` even though both models soft-delete.

What makes this load-bearing rather than diagnostic is that a soft delete is not always an operator pressing delete:

- **Voiding a gift certificate sets `deleted_at`.** `gift-certificates get-issued <id>` answers `404` for a certificate you voided one call earlier — read it back with `--include-trashed`. A count taken from `list-issued` without `--include-trashed` or `--status void` silently omits every voided instrument.
- **Retiring a question cascade-soft-deletes its answers.** On `bookings get <id>` the flag reaches the answers relation, not just the booking row, so a booking's historical answers to a retired question are invisible without it.

It never moves a number: a booking's purchased extras are read `withTrashed` unconditionally, because retiring an add-on does not unsell it.

One sharp edge, and the operation tells you which kind it is. A **list** refuses an unrecognised value (`?include_trashed=maybe`) with a `422`. Most **by-id** reads validate nothing, read that value as `false`, and answer `404` for the soft-deleted row you asked for, with nothing saying why. Only `pricing-tiers get` and `partners get` document the `422`. From the CLI this is hard to hit — `--include-trashed` is a bool flag, so a bad value is refused locally — but it matters the moment you build a request by hand.

### Boolean flags need `=`, not a space

Write `--send-now=false`, never `--send-now false`.

This is not style. Every bool flag is registered with an implicit "true" default, so `--send-now false` sets the flag to **true** and leaves the bare word `false` as a stray argument. Commands that take an id catch the stray and error — as long as you actually supplied the id. Omit it and the stray fills the slot instead: `bookings cancel --dry-run false` builds a request against booking id `"false"` with `dry_run: true`, which 404s rather than mis-writing, but tells you nothing about the real mistake. Commands that take no positional at all used to swallow the stray silently and do the opposite of what you typed — `issue --send-now false` dispatched the redemption email it was meant to suppress, and `bulk-update booking-status --is-bookable false` re-opened the calendar it was meant to close.

Those commands now reject the stray argument with `unknown command "false"` instead of acting on the inverted value, so the mistake is loud rather than silent. The `=` form has always been correct and still is:

```bash
ceebee inventory gift-certificates issue --send-now=false
```

The space form now errors instead of silently inverting:

```text
$ ceebee inventory gift-certificates issue --send-now false
unknown command "false" for "ceebee inventory gift-certificates issue"
```

Passing a bool bare still means true (`--dry-run`, `--include-trashed`), which is the common case and unaffected.

### Idempotency keys

Every mutation sends `Idempotency-Key: <UUIDv7>` (header). The CLI auto-mints one per invocation and reuses it on every retry within that invocation, which is what makes retrying a mutation safe — the server dedupes by key.

The key is **not printed to stdout or stderr.** To recover it, read the audit log, which records the key the request actually carried:

```bash
ceebee inventory bookings refund bk_88 --amount 5000 --reason "duplicate charge"
ceebee audit list --limit 1 --format json | jq -r '.[0].idempotency_key'
```

To replay deliberately (e.g. resume a script that crashed mid-flight):

```bash
ceebee inventory bookings refund bk_88 \
  --amount 5000 --reason "duplicate charge" \
  --idempotency-key 018f5e2c-6c4a-7c5a-9d2c-83a1b1f6e4cd
```

**One key per operation.** Since spec 1.2.0 the server matches on (`Idempotency-Key`, HTTP method, path including query string, canonical-JSON SHA-256 of the body excluding `dry_run`) — not on the body alone. Reuse a key across two different operations and you get `409 IDEMPOTENCY_CONFLICT`, not a replay. This matters most where the resource id lives in the path and the bodies are identical: without the binding, `gift-certificates void gc_A` and `gift-certificates void gc_B` share a body, and the second would replay the first — a `200` and a success envelope for a void that never happened. The CLI's auto-minting already gives you one key per invocation; the rule only binds you when you pass `--idempotency-key` by hand.

On replay of the same operation with the same body, you get the original response. On a different body, or the same key aimed at a different endpoint or resource, `409 IDEMPOTENCY_CONFLICT`. On a key currently in flight, `409 IDEMPOTENCY_IN_PROGRESS`. On a swept key (server crashed), `409 IDEMPOTENCY_UNKNOWN` — retry with a fresh key.

**Refusals release the key.** A request rejected at the gate — `401`, `403`, `422 VALIDATION_FAILED`, `429`, and the `404` from the workflows plan gate — records no outcome, because nothing ran. The key is free to reuse, including with a different body. So "fix the token and retry with the same key" and "fix the invalid field and retry with the same key" are both safe. A `404` from a handler (the row genuinely does not exist) is a real outcome and does replay.

**Three `409`s release it too, and they are the exception to the rule above.** Most other `409`s describe something that will answer the same way forever — a cancelled booking stays cancelled, a departed slot stays departed — so replaying the stored response is correct. On the booking writes, `CAPACITY_UNAVAILABLE`, `DEPARTURE_NOT_BOOKABLE` and `NO_RESOURCE_AVAILABLE` each describe a **passing** state (a full departure, a slot that filled or closed, a guide already assigned), so nothing is stored under the key. **Retry the identical call under the SAME key** once the cause clears; minting a new one for it is how a retry becomes a double booking. Persisting one used to make a card approved during a busy minute un-approvable even after a cancellation freed the seat. The CLI surfaces all three with that instruction in the error message.

Two more `409`s are not final either, so read `error.retriable` and the code rather than assuming a `409` is settled. `IDEMPOTENCY_IN_PROGRESS` is transient, and the transport already auto-retries it once at 250 ms before surfacing it. `PRODUCT_BEING_DUPLICATED` — on the product and product-option writes, while a copy job reads the source for a couple of minutes — is transient *and* releases its key (`error.retriable` is `true`), so the identical request under the same key once the copy finishes is the intended recovery.

`BOOKING_RESOURCE_REQUEST_INVALID` (`422`, on `set-resources`) releases its key for the ordinary reason: nothing was applied.

Dry-runs do NOT consume an idempotency row, so you can preview with the same key you intend to use for the real call.

### Dry-run

Most mutations support `--dry-run`. The server runs validation, authorization, and computes the diff, then rolls back the DB transaction and skips Stripe/mailers/jobs. The CLI renders a colored unified diff against the current resource. Reads forbid `--dry-run` (the flag is rejected at parse time). A few delete operations don't accept dry-run server-side — see the capability table below.

```bash
ceebee inventory availabilities delete av_2026_05_05_po88 --dry-run
# 200 + would_apply: true + diff.before for the row; nothing deleted
```

`pricing-tiers delete` is one of the operations that does **not** accept it — `--dry-run` there fails before any request is sent. Preview its blast radius with `availabilities list --include-pricing` instead (see [pricing-tiers.md](pricing-tiers.md)).

### Output format defaults

| Command kind | Default `--format` |
|--------------|--------------------|
| Reads (`list`, `get`, `whoami`) | `table` (human) |
| Mutations (`create`, `update`, `delete`, `cancel`, `refund`, `comp`, `apply`, `issue`, `void`, `resend`, `restore`, upload) | `json` (machine) |

Override either way with `--format json|table|csv`. JSON is always the full envelope (`meta`, `data`, plus `pagination` on list endpoints).

### Async bulk update

`ceebee inventory availabilities bulk-update …` returns `202 Accepted`. The CLI prints the response to stdout (when `--format json`) and emits one stable signal to stderr that scripts can grep:

```text
BULK_UPDATE_ACCEPTED bulk_update_id=018f5e2d-9a14-7c12-bb03-77a8c7c2e5ab
```

Exit code is `0`. The body carries `bulk_update_id`, `total_matched`, and `status: queued`. There is no in-band completion signal in V1 — confirm by polling `ceebee inventory availabilities list` with the relevant filter, or by reading the `BulkAvailabilityUpdate` audit row server-side.

```bash
# Capture the bulk-update id from a script:
bulk_id=$(
  ceebee inventory availabilities bulk-update capacity \
    --product-option-id po_42 --from 2026-05-01 --to 2026-06-01 \
    --value 12 --operator set_to 2>&1 1>/dev/null \
  | grep '^BULK_UPDATE_ACCEPTED' \
  | sed 's/.*bulk_update_id=//'
)
```

### Audit log

Every successful mutation logs to `~/.ceebee/audit.jsonl` — one JSON object per call: timestamp, profile, tenant, command, endpoint, idempotency key, request body hash (SHA-256, never the body itself — PII-safe), ability used, dry-run flag, response status, response ID, duration, error code (if any), and a `forensic_summary` field. That last one is NOT limited to `cli:cs` operations: it is written for every command that declares forensic fields — **50** of them, 43 `cli:write` and 7 `cli:cs`, including `workflows create`, whose `trigger` and `steps` values are recorded in full so a created workflow can be reconstructed from the row. (Counted off the live command tree, not by grepping `ForensicFields:`: that total includes test fixtures and counts `bulkUpdateDef()` once where it is a factory called five times.)

**Every value in that row is size-bounded, and the marker that says so is worth recognising.** A `json`-typed flag accepts `@file.json` with no size limit, and the row is appended even when the CLI refused the input locally, so without a cap one 60 MB value could rotate the log out from under three real refunds. A `forensic_summary` value over **16 KiB** is therefore replaced by a `__ceebee_forensic_cap` object carrying `omitted`, `bytes`, `cap_bytes` and `canonical_json_sha256`; a value that is not JSON-encodable at all (pflag accepts `--rating NaN`) gets the same marker with `go_type`, rather than costing the entry its whole row. Two things follow for anyone reading the log: the digest is taken over the **canonical JSON** encoding, so `sha256sum yourfile.json` will not match it, and only that exact double-underscored key is a cap event — it is namespaced so an operator-supplied object cannot forge one. The server-supplied response ID and error code are truncated at 1 KiB with `…(truncated, sha256=…)` appended. One gap: `media upload` assembles its row by hand and is not covered.

**Credentials in that row are blanked, but it is a filter, not a guarantee, and it is not workflow-specific.** The trigger for adding it was `workflows create`, which records `trigger` and `steps` verbatim, so a step's `config` could put a live key on disk — and since spec 1.63.0 the server returns `""` for those fields forever, this file can be the only plaintext copy. But the blanking runs over EVERY forensic value, so it reaches all 12 JSON-typed forensic flags, only two of which are workflow fields. The other ten are `products create-bookable --options` and `--pricing-categories`, `availabilities create-rule --times`, `pricing-categories create` / `update --companions`, `bookings create --guests` / `--customer` / `--extras`, `bookings update --custom-attributes` and `segments create --conditions`. **`bookings update --custom-attributes` is the one to know about:** its keys are the tenant's own attribute slugs, so `--custom-attributes '{"locker_secret":"4821"}'` is recorded as `"locker_secret":""`. An empty value in a row does not mean the operator sent one. The CLI empties the value before the row is written, keeping the key so the shape still reconstructs: `api_key`, `secret`, `token`, `password` and any name that normalises to contain `authorization`, `apikey`, `secret`, `token`, `password`, `credential` or `bearer`, at any depth, plus the `headers: [{key, value}]` pair shape `send_webhook` uses. Redaction runs BEFORE the size cap, so an oversized value's digest is taken over the blanked JSON. A forensic value with no credential in it is written byte-for-byte, preserving the operator's own key order, with one exception: a value containing a DUPLICATE object key is always re-encoded, because the duplicate is the one way a credential can sit in the bytes while being absent from the decoded value the redactor reads (`{"config":{"api_key":"live"},"config":{}}`). Re-encoding collapses duplicates last-wins, dropping the overwritten member, so such a row shows what the server acted on rather than what was typed. What it cannot see is a credential inside a JSON *string*: `send_webhook`'s `config.body` is declared a string, so a key embedded in it is one opaque value and is written as-is. Do not treat `audit.jsonl` as credential-free.

```bash
ceebee audit list                                   # most recent first; --limit N
ceebee audit show 018f5e2c-6c4a-7c5a-9d2c-83a1b1f6e4cd
```

Use this to reconstruct what an agent did, or to find an idempotency key for a deliberate replay. The file is rotated at 50 MB; the last 3 rotations are kept (`audit.jsonl.1` … `audit.jsonl.3`). Cross-process safety is guaranteed by an advisory lockfile (`~/.ceebee/.audit.lock`) that serializes appends and rotation across concurrent ceebee invocations.

### Exit codes

| Code | Meaning |
|------|---------|
| 0    | Success (or async-accepted; see stderr signal) |
| 1    | CLI usage error, before any HTTP call: unknown flag (`--since` on the five resources that dropped it), unknown command (a bare `false` left behind by the space form of a bool flag), or a missing subcommand |
| 10   | Authentication failed (401) |
| 11   | Access denied (403) — `stats` only; see the note below the table |
| 12   | Validation error (422) |
| 13   | Network / timeout |
| 14   | JSON parse error |
| 15   | Configuration error |
| 16   | Server error (5xx) |
| 17   | Rate limited (429) |
| 18   | Unexpected status |

**Codes 10-18 are the `stats` namespace's mapping.** In `inventory`, only a
client-side refusal carries one, because only those return an `api.ExitError`:
a bad flag value, a `(step_type, action_type)` pair the CLI rejects before
sending, and `--dry-run` on an operation the server cannot preview are all
`12`, a config problem is `15`, and a failure to mint an idempotency
key is `18`. **Every other `inventory` FAILURE exits `1`** — every server-side
refusal whatever its status (403, 409, 422 alike) and the local
`ABILITY_MISSING` refusal too, because each renders through its typed
`UserMessage`, which the error handler prints to stderr before exiting 1. So
rows 10, 11, 13, 14, 16 and 17 describe `stats`, not `inventory`: a dropped
connection or an unparseable body on an `inventory` call exits `1` too. Read
that as "every other failure", not "every other outcome" — a successful call
exits 0, and the workflow reads that bypass the typed parse can print a body
the formatter could not read and still exit 0.

To tell inventory refusals apart, read **stderr**, or the audit row's
`error_code` via `ceebee audit list --format json`. A refusal the CLI decided
itself (a rejected flag value or step-type pair, or a `--dry-run` it cannot
preview) records `CLIENT_REFUSED` there — the CLI's own code, not one the API
sends. Do not look for an error
envelope on stdout: a non-2xx never reaches it (`res.Body` is reserved for
successful payloads), so `--format json` only ever formats a success.

### Error codes

The server emits a stable `code` string in every error envelope. The CLI maps each to a typed error with a crisp `UserMessage`. Common codes you will see:

| Code | When |
|------|------|
| `UNAUTHENTICATED` | Token missing, invalid, or expired. |
| `ABILITY_MISSING` | Token valid, but lacks the required ability (`cli:write` / `cli:cs`). Raised by the CLI's own preflight, before the request; the server spells the same refusal `FORBIDDEN`, and this code is absent from the spec's catalogue. |
| `FORBIDDEN` | 403, and THREE states produce it, each with a different fix: the token is not scoped to the ability the route needs (the message names it), the user the token was issued to lacks the role permission the web UI requires, or the request crossed tenants. Read the message before touching token scopes. A fourth state — an account on its unpaid free trial — was added in spec 1.58.0 and **removed in 1.75.0**: a trial is no longer refused anywhere on this API, so nothing here is lifted by subscribing, and a 403 is a permissions answer again. `PLAN_LIMIT_REACHED` is the only 403 that is about the account rather than the caller. |
| `VALIDATION_FAILED` | Request body violates schema; `errors[]` lists field paths. |
| `IDEMPOTENCY_CONFLICT` | Same key, different body. |
| `IDEMPOTENCY_IN_PROGRESS` | Same key still executing on the server. |
| `IDEMPOTENCY_UNKNOWN` | Key was swept (server crashed mid-flight); retry with a fresh key. |
| `DISCOUNT_NOT_APPLICABLE` | Booking state, validity window, scope, or `nb_offers` blocks the apply. |
| `RESOURCE_IN_USE` | Hard-delete blocked by FK references (categories, gift-cert SKUs). |
| `BOOKING_RESOURCE_STATE_STALE` | `bookings set-resources`: the booking's resources changed since your read. Re-read, re-decide, re-send with the fresh token — never blind-retry. |
| `BOOKING_RESOURCE_CONFLICT` | `bookings set-resources`: the selection itself is illegal. `details.rejections[]` names every refused id with a `<FIELD>_RESOURCE_<PROBLEM>` code. Re-run the `bookings available-*` lists. |
| `TICKET_REISSUE_NOT_CONFIRMED` | `products update`: changing `--delivery-method` would reissue existing bookings' tickets, invalidating the QR codes customers already hold (un-notified). Preview with `--dry-run`, then resend with `--confirm-ticket-reissue`. |
| `PLAN_LIMIT_REACHED` | 403 on `products create` / `duplicate` / `restore` and `resources create` / `restore`: the ACCOUNT has run out, not the token. `details` carry `plan_item`, `limit`, `current`. No change to the request helps — the operator upgrades the plan or removes a row. Checked BEFORE the permission, so it binds an account owner too, and it is rolled out per account: an account over its limit may still be answered `201`. |
| `CAPACITY_UNAVAILABLE` | 409 on `bookings create` and `bookings reschedule`: the departure filled, or the destination cannot hold the party. **Releases its idempotency key** — retry the identical call under the SAME key. |
| `DEPARTURE_NOT_BOOKABLE` | 409 on `bookings create`: the slot is closed, past its cut-off window, or no pricing tier covers the party size. **Releases its key.** The last two are the only causes the dry run cannot predict. |
| `NO_RESOURCE_AVAILABLE` | 409 on `bookings create` and `bookings reschedule`: no guide or asset free for the departure. **Releases its key.** |
| `DEPOSIT_EXCEEDS_TOTAL` | 422 on `bookings create`: the deposit is above the booking's computed total, which the server can only check after composing fares against the locked availability. |
| `PRODUCT_OPTION_CHANGE_NOT_SUPPORTED` | 422 on `bookings reschedule`: the destination departure belongs to another product option. That move cancels and replaces on the dashboard; it is not an in-place reschedule. |
| `POOL_BACKED_ATTRIBUTE_NOT_EDITABLE` | 422 on `bookings update`: the custom attribute is backed by a code pool, which changes only through the atomic claim/release action — writing it directly would leave the same code drawable for a second customer. |
| `BOOKING_RESOURCE_REQUEST_INVALID` | 422 on `bookings set-resources` when every rejection is request-shape (`MAIN_RESOURCE_REPLACEMENT_AMBIGUOUS` / `REPLACED_RESOURCE_WITHOUT_MAIN`). Same `details.rejections[]` as the 409. Nothing was applied, so the key is released. |
| `INVALID_STEP_CONFIG` | 422 on the workflow trigger and step writes: either a config field the action's own `rules()` rejected, or — since spec 1.60.0 — a type that does not fit the step holding it (a misspelt `sendEmail`, a `delay` step carrying `send_email`, an `action` step carrying `delay`). `details.errors` is Laravel-shaped field => messages and is where the explanation lives; the top-level message is a fixed sentence. The CLI refuses the delay mismatches locally, before the request. Since spec 1.61.0 the same code also covers a parent that cannot hold children: `parent_step_id` / `parent_ref` must name a CONDITION or a LOOP, because those are the only step types that run their children, and a step parented to anything else used to be written and then silently never run. The composed `workflows create --steps` form is refused locally (the whole tree is in one body, so the CLI can resolve the ref); `workflows steps create --parent-step-id` names a server-side row whose type is not in the request, so that one is the server's 422. |
| `AIRBNB_BOOKING_LOCKED` | 409 on `bookings cancel` / `comp` / `reschedule` / `refund`: the booking is Airbnb's. Airbnb cancels a whole departure or nothing, and only the guest can ask Airbnb for a change, so none of the four is available here. `details.airbnb_url` opens the reservation in the Airbnb host portal. On `refund` the cause is different — Airbnb holds the guest's payment, so a refund recorded here would refund nobody — and the check runs **before** the dry run, so no clean preview exists. To clear the whole departure instead, see `availabilities delete`. |
| `AIRBNB_CANCELLATION_REQUIRED` | 422 on `availabilities delete`, `availabilities bulk-delete`, `products delete` and `product-options delete`: a departure in scope holds an Airbnb booking (a **pending** Airbnb hold counts). Nothing changed. `details.airbnb_guests` names every guest, `details.airbnb_reasons` the vocabulary for the flag you need. Only `availabilities delete <id> --airbnb-reason --airbnb-message` calls Airbnb; the other three never do, so clear those departures one at a time first. |
| `AIRBNB_CANCELLATION_FAILED` | 409 on `availabilities delete`: Airbnb refused, failed, or another cancellation of the same departure is running. **Nothing changed in CaptainBook.** `retriable` says whether the same call may succeed later — when it is true the refusal **released your idempotency key**, so re-run the identical call under the SAME key. When it is false the cause is on Airbnb's side (a host cancellation policy window, say) and retrying buys nothing. The message carries Airbnb's own reason and is the only thing that does. |
| `AIRBNB_CANCELLATION_INCOMPLETE` | 409 on `availabilities delete`, always retriable: Airbnb cancelled the departure and finishing in CaptainBook did not, or a departure sold through several Airbnb accounts was only partly cancelled. The bookings Airbnb cancelled ARE cancelled here; the rest and the departure row are untouched. **Releases its key** — re-run the identical call, which skips the guests Airbnb already cancelled. |
| `RATE_LIMITED` | 429; respect `Retry-After`. |

## Capability table

Which mutations support `--dry-run`, where it lives in the request, and any caveats. **body** = `{ "dry_run": true }` in the JSON body. **query** = `?dry_run=true` query parameter. **none** = server does not support dry-run for this op (the CLI errors locally at parse time).

| Command | Method + path | Ability | Dry-run |
|---------|---------------|---------|---------|
| `inventory products create` | POST /products | `cli:write` | body |
| `inventory products update <id>` | PATCH /products/{id} | `cli:write` | body |
| `inventory products delete <id>` | DELETE /products/{id} | `cli:write` | none |
| `inventory products restore <id>` | POST /products/{id}/restore | `cli:write` | body |
| `inventory product-options create` | POST /product-options | `cli:write` | body |
| `inventory product-options update <id>` | PATCH /product-options/{id} | `cli:write` | body |
| `inventory product-options delete <id>` | DELETE /product-options/{id} | `cli:write` | none |
| `inventory product-options restore <id>` | POST /product-options/{id}/restore | `cli:write` | body |
| `inventory availabilities update <id>` | PATCH /availabilities/{id} | `cli:write` | body |
| `inventory availabilities delete <id>` | DELETE /availabilities/{id} | `cli:write` | body |
| `inventory availabilities bulk-update capacity` | POST /availabilities/bulk-update | `cli:write` | body |
| `inventory availabilities bulk-update booking-status` | POST /availabilities/bulk-update | `cli:write` | body |
| `inventory availabilities bulk-update pricing` | POST /availabilities/bulk-update | `cli:write` | body |
| `inventory availabilities bulk-update start-time` | POST /availabilities/bulk-update | `cli:write` | body |
| `inventory availabilities bulk-update end-time` | POST /availabilities/bulk-update | `cli:write` | body |
| `inventory availabilities bulk-delete` | POST /availabilities/bulk-delete | `cli:write` | body |
| `inventory pricing-tiers create` | POST /pricing-tiers | `cli:write` | body |
| `inventory pricing-tiers update <id>` | PATCH /pricing-tiers/{id} | `cli:write` | body |
| `inventory pricing-tiers delete <id>` | DELETE /pricing-tiers/{id} | `cli:write` | none |
| `inventory pricing-tiers restore <id>` | POST /pricing-tiers/{id}/restore | `cli:write` | body |
| `inventory discounts create` | POST /discounts | `cli:write` | body |
| `inventory discounts delete <id>` | DELETE /discounts/{id} | `cli:write` | query |
| `inventory discounts restore <id>` | POST /discounts/{id}/restore | `cli:write` | body |
| `inventory discounts apply <id>` | POST /discounts/{id}/apply | `cli:write` | body |
| `inventory gift-certificates create-available` | POST /gift-certs/available | `cli:write` | body |
| `inventory gift-certificates update-available <id>` | PATCH /gift-certs/available/{id} | `cli:write` | body |
| `inventory gift-certificates delete-available <id>` | DELETE /gift-certs/available/{id} | `cli:write` | none |
| `inventory gift-certificates issue` | POST /gift-certs/issued | `cli:write` | body |
| `inventory gift-certificates void <id>` | POST /gift-certs/issued/{id}/void | `cli:cs` | body |
| `inventory gift-certificates resend <id>` | POST /gift-certs/issued/{id}/resend | `cli:write` | body |
| `inventory bookings cancel <id>` | POST /bookings/{id}/cancel | `cli:cs` | body |
| `inventory bookings refund <id>` | POST /bookings/{id}/refund | `cli:cs` | body |
| `inventory bookings comp <id>` | POST /bookings/{id}/comp | `cli:cs` | body |
| `inventory bookings set-resources <id>` | POST /bookings/{id}/resources | `cli:write` | body |
| `inventory guests update <id>` | PATCH /guests/{id} | `cli:write` | body |
| `inventory extras create` | POST /extras | `cli:write` | body |
| `inventory extras update <id>` | PATCH /extras/{id} | `cli:write` | body |
| `inventory extras delete <id>` | DELETE /extras/{id} | `cli:write` | none |
| `inventory extras restore <id>` | POST /extras/{id}/restore | `cli:write` | body |
| `inventory questions create` | POST /questions | `cli:write` | body |
| `inventory questions update <id>` | PATCH /questions/{id} | `cli:write` | body |
| `inventory questions delete <id>` | DELETE /questions/{id} | `cli:write` | none |
| `inventory questions restore <id>` | POST /questions/{id}/restore | `cli:write` | body |
| `inventory media upload <product-id>` | POST /products/{id}/media | `cli:write` | none (multipart) |
| `inventory media delete <id>` | DELETE /media/{id} | `cli:write` | none |
| `inventory notifications resend <booking-id>` | POST /bookings/{id}/notifications/resend-confirmation | `cli:cs` | body |
| `inventory partners list` | GET /partners | `cli:read` | n/a |
| `inventory partners get <id>` | GET /partners/{id} | `cli:read` | n/a |
| `inventory segments list` | GET /segments | `cli:read` | n/a |
| `inventory segments get <id>` | GET /segments/{id} | `cli:read` | n/a |
| `inventory segments members <id>` | GET /segments/{id}/members | `cli:read` | n/a |
| `inventory segments fields` | GET /segment-fields | `cli:read` | n/a |
| `inventory segments create` | POST /segments | `cli:write` | body |
| `inventory resource-calendar list` | GET /resource-calendar | `cli:read` | n/a |
| `inventory workflows nodes` | GET /workflow-nodes | `cli:read` | n/a |
| `inventory availabilities create` | POST /availabilities | `cli:write` | body |
| `inventory products duplicate <id>` | POST /products/{id}/duplicate | `cli:write` | body |
| `inventory products create-bookable` | POST /products/bookable | `cli:write` | body |
| `inventory bookings create` | POST /bookings | `cli:write` | body |
| `inventory bookings update <id>` | PATCH /bookings/{id} | `cli:write` | body |
| `inventory bookings reschedule <id>` | POST /bookings/{id}/reschedule | `cli:cs` | body |

When the dry-run column says **none**, sending `--dry-run` from the CLI errors locally and the mutation request is never sent. (Not necessarily before any HTTP at all: the gate runs inside the command, so a cold ability cache can spend one `whoami` in the preflight first.) The message names the operation it refused — `--dry-run is not supported by DELETE /products/{id} (this endpoint has no server-side dry-run capability)` — and the exit code is `12`, not `1`: the refusal is a client-side `api.ExitError`, so it is one of the few inventory outcomes that carries a code at all (see [Exit codes](#exit-codes)).

**Not every dry-run tells you the same amount.** Most return `total_matched` — the number of rows the filter hit — which cannot answer *"will this change anything?"*, because it is identical whether your proposed value matches the current one or not. `availabilities bulk-update pricing` is the exception: its dry-run also returns `total_changed` plus a `diff` of the first `preview_limit` matched slots (a sample cut to a byte budget, so shorter the more tiers you write; the counts cover the whole range). See [availabilities.md](availabilities.md) example 5.

## Resource directory

- [statistics.md](statistics.md) — The whole `ceebee stats` namespace: 14 metrics, the per-metric filter vocabulary the server enforces, and the timezone/date-basis rules that decide what a number means.
- [auth.md](auth.md) — `whoami`, token / ability probing.
- [products.md](products.md) — Products CRUD + restore, `create-bookable` (product + options + prices in one call), `allocation_mode`. Private vs shared, rich text, cancellation policy.
- [product-options.md](product-options.md) — Product Options CRUD + restore. Auto-generated option codes.
- [availabilities.md](availabilities.md) — Per-date capacity + 5 bulk-update subcommands + delete / bulk-delete + recurrence rule generator (`create-rule`).
- [pricing-categories.md](pricing-categories.md) — Adult/Child/Senior buckets (parent of tiers). REQUIRED before creating tiers.
- [pricing-tiers.md](pricing-tiers.md) — Pricing tiers under a category (data-loss-adjacent delete).
- [resources.md](resources.md) — Physical inventory (boats, guides, equipment) bound to a product option via attach/detach. Assigning one to a specific booking lives in [bookings.md](bookings.md).
- [locations.md](locations.md) — Start / end / primary / secondary points attached to products.
- [discounts.md](discounts.md) — Discount catalog, apply, soft-delete-as-cancel.
- [gift-certificates.md](gift-certificates.md) — Sellable SKUs + issued instances.
- [bookings.md](bookings.md) — Read, create, update, reschedule, cancel, refund, comp, transactions, resend-confirmation, plus per-booking resource assignment (token-guarded).
- [transactions.md](transactions.md) — Read-only ledger.
- [customers.md](customers.md) — Customer catalog.
- [guests.md](guests.md) — Per-booking guest reads + edits (Greek passport workflow).
- [extras.md](extras.md) — Add-ons CRUD + restore.
- [questions.md](questions.md) — Booking questions CRUD + restore.
- [answers.md](answers.md) — Read-only cross-booking reads of what customers answered (manifests, dietary rollups). Guest PII; needs `view_answers_of_booking`.
- [categories.md](categories.md) — Read-only product category catalog (platform-managed).
- [media.md](media.md) — Product images + documents.
- [notifications.md](notifications.md) — Booking confirmation resend.
- [partners.md](partners.md) — Read-only selling partners and channel partners. Where `bookings list --partner-id` gets its id.
- [segments.md](segments.md) — Customer segments: list, members, the per-tenant filterable-field vocabulary, and smart-segment creation.
- [resource-calendar.md](resource-calendar.md) — When one resource is occupied, across bookings and explicit unavailability.

## Tips for agents

1. **Run `ceebee inventory whoami` first.** It costs nothing, validates auth, and reports your tenant + abilities. Bail early if you're missing `cli:cs` for an op that needs it.
2. **Always `--dry-run` before destructive writes** — especially anything in the capability table flagged `cli:cs` or marked as cascade-deleting.
3. **Reads default to `table`, mutations default to `json`.** If you're piping to `jq`, force `--format json` on reads.
4. **Errors go to stderr, data to stdout.** Pipe stdout into your parser. For the idempotency-key trail read `~/.ceebee/audit.jsonl` (via `ceebee audit list`), not stderr — the key is not printed.
5. **For async bulk-update**, grep stderr for `BULK_UPDATE_ACCEPTED bulk_update_id=` to capture the audit-row id.
6. **Exit code 0 + stderr signal = async accepted, not synchronously done.** Treat it as "queued".
7. **A workflow step's credentials read back blank.** Since spec 1.63.0 `api_key`, `secret`, `token` and `password` inside a step's `config` always come back as an empty string, whatever is stored — a read is governed by `view_any_workflow`, which is not authority over a stored credential. Do not treat the blank as "unset" and do not report it as missing configuration. `workflows steps update` replaces the whole `config`, but an empty or omitted credential field means "leave the stored value alone", so a get/edit/put loop is safe **on the steps route only**. `workflows trigger update` does NOT preserve: the same loop there writes the withheld blank over a live value, returns 200, and reports the same empty string back. Send a real value to replace one; the API cannot clear one. The CLI also blanks credentials in `~/.ceebee/audit.jsonl`, keeping the key with an empty value. It blanks more than these four names: any name that normalises to contain `authorization`, `apikey`, `secret`, `token`, `password`, `credential` or `bearer` goes blank at any depth, so `x-api-key`, `webhook_secret` and `access_token` do too, as does the `headers: [{key, value}]` pair shape. Expect a reconstructed workflow to be missing those values. It is a name-based filter, not a guarantee: a credential inside a JSON *string* — `send_webhook`'s `config.body`, for instance — is one opaque value to it and is written verbatim. Do not treat that file as credential-free.
8. **A declined notification now FAILS its step.** Since spec 1.62.0 a `send_notification` the server declined to send fails the step, where it used to complete with `sent: false` and a `reason`. Read the step STATUS in `workflow-executions logs`, not just `sent`: a run whose notification never went out is no longer reported as successful, so runs you previously scored green may now read as failures. Four reasons fail — `no_whatsapp_sender`, `whatsapp_not_in_plan`, `no_booking_in_context`, `empty_message`. Three still complete: `not_delivered` (the catch-all DELIVERY outcome) plus the wallet skips `throttled` and `no_installed_passes`. **This is not only a WhatsApp and wallet change:** `empty_message` is judged before the channel branch, so a mail, SMS or push step whose body resolves to nothing (an unresolved `{variable}`, or only invisible characters) fails the step and stops the run too — the likeliest way an existing mail workflow starts failing. The spec's 1.62.0 entry still calls `not_delivered` the only code those three produce; the CLI follows the server here and the gap is tracked in TODOS.md. `config.continue_on_error` restores the old behaviour for one step.
9. **A guest-message rule belongs on `inbound_message_received`.** Spec 1.77.0 added it for every inbox channel (WhatsApp and Airbnb today) and superseded `whatsapp_message_received`, which `workflows nodes` no longer lists but the server still accepts and still runs, so leave existing workflows alone. `--config '{"channels":["airbnb"]}'` narrows a rule; omitting `channels` hears every channel, including ones added later; an empty list is a `422 INVALID_STEP_CONFIG`, not "all". `workflows activate` answers `NODE_NOT_PERMITTED` when the caller lacks the inbox permission of a channel the rule hears and the account offers, so narrow `channels` or ask an admin. More generally (spec 1.78.0), an `action_type` missing from `workflows nodes` does not make a workflow invalid: the list is what a new one can be built from. An action whose app is not connected is missing too, is accepted on write, and passes `activate`, then is skipped or fails when it runs.
10. **`redacted: true` in a workflow run means withheld, not empty.** Since spec 1.77.0, `workflow-executions list`, `get` and `logs` reduce a run started by an Airbnb guest message to ids when the caller could not open that thread in the inbox. `error_message` is then `null` even on a FAILED step: do not report "no error recorded". `status`, timings, step ids and `fail_reason` are still real. Reading the rest takes a token whose user can see that thread; retrying does not help.
