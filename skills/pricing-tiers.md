# Pricing Tiers

A `PricingTier` is a **headcount band** under a parent `PricingCategory` ("1–3 guests pay €120 each, 4+ pay €100 each"). Tiers describe the band (`min`, `max`) and the fare (`amount`); the named label ("Adults", "Children") and the `product_id` link live on the parent — see [pricing-categories.md](pricing-categories.md).

Soft-deletable. Bulk pricing changes go through `availabilities bulk-update pricing` (which references existing tier IDs, not categories).

`list` and `get` also take `--availability-id`, which overlays per-slot fares from the `availability_pricing_tier` pivot onto `amount` — see "Per-slot overrides" below.

## Endpoints

| Command | Method + path | Ability | Dry-run |
|---------|---------------|---------|---------|
| `inventory pricing-tiers list` | GET /pricing-tiers | `cli:read` | n/a |
| `inventory pricing-tiers get <id>` | GET /pricing-tiers/{id} | `cli:read` | n/a |
| `inventory pricing-tiers create` | POST /pricing-tiers | `cli:write` | body |
| `inventory pricing-tiers update <id>` | PATCH /pricing-tiers/{id} | `cli:write` | body |
| `inventory pricing-tiers delete <id>` | DELETE /pricing-tiers/{id} | `cli:write` | none |
| `inventory pricing-tiers restore <id>` | POST /pricing-tiers/{id}/restore | `cli:write` | body |

## Required prerequisites

A `PricingCategory` must exist on the target product **first** — tiers attach via `--pricing-category-id`. Without a category, you can't create a tier.

```bash
# 1. Make sure a category exists (one-time per product per audience)
ADULT=$(ceebee inventory pricing-categories create \
  --product-id 44 --name Adults --type ADULT \
  --format json | jq -r '.data.pricing_category.id')

# 2. Then create the tier(s) under it
ceebee inventory pricing-tiers create --pricing-category-id $ADULT --amount 12500 --min 1
```

## Per-slot overrides (`availability_pricing_tier`)

A tier's `amount` is the **catalogue** price. Individual slots can override it through the `availability_pricing_tier` pivot — that is how "same tour, +€20 on New Year's Eve" is stored. There is no command named after the pivot: it is **read** through availability-scoped tier queries and **written** through `availabilities update <id> --fares` (one slot) or `availabilities bulk-update pricing` (a date range). One other command touches the pivot without naming it: since spec 1.73.0 a `pricing-tiers update` RELEASES future overrides equal to the price it replaces (below).

### Read — scope a tier query to one slot

```bash
ceebee inventory pricing-tiers list --availability-id 4821
ceebee inventory pricing-tiers get 22 --availability-id 4821
```

Availability-scoped responses carry three fields that make an override detectable:

| Field | Meaning |
|-------|---------|
| `amount` | **Effective** price — the pivot `fare` when a row exists, catalogue price otherwise |
| `default_amount` | Catalogue price (`pricing_tiers.fare`), for diffing against `amount` |
| `is_override` | `true` iff an `availability_pricing_tier` row exists for this slot. Writing the catalogue price through the pivot does not clear it — only `"amount": null` does, or a `pricing-tiers update` whose replaced price the override equals (future departures only) |

Without `--availability-id`, `default_amount` and `is_override` are omitted entirely and `amount` is always the catalogue price. `--availability-id` and `--product-id` are mutually exclusive — the CLI rejects the pair before the round-trip, and the server returns 422. An availability with no product context (e.g. a Resource-backed slot) returns an empty page, not an error.

To scan a date range rather than a single slot, come at it from the availability side with `--include-pricing`:

```bash
# Which September slots have overridden fares, and by how much?
ceebee inventory availabilities list \
  --product-option-id 88 --from 2026-09-01 --to 2026-10-01 \
  --include-pricing --format json \
| jq '.data[] | select(.pricing_tiers[]?.is_override)
      | {id, date,
         fares: [.pricing_tiers[] | select(.is_override)
                 | {id, was: .default_amount, now: .amount}]}'
```

### Write — one path only

```bash
ceebee inventory availabilities bulk-update pricing \
  --product-option-id po_88 \
  --from 2026-12-31 --to 2027-01-01 \
  --fares '[{"pricing_tier_id":"22","amount":14500}]' \
  --dry-run
```

Drop `--dry-run` to commit. Three constraints to plan around:

- **Date-range scoped, so it writes every session on a matched date.** Bracketing with a one-day range still hits all of that day's sessions, including ones that had no override before. To reprice exactly one slot, use `availabilities update <id> --fares '[{"pricing_tier_id":"22","amount":14500}]'` — same JSON array, one row.
- **Additive, never subtractive by omission.** Tiers absent from `--fares` keep what they had. To *remove* an override, name the tier explicitly with `"amount": null`: that deletes the pivot row so the slot follows the catalogue price again. Re-setting it to the catalogue number by hand does NOT do this — the row survives and `is_override` stays `true`. Since spec 1.73.0 that row is no longer a trap on the NEXT tier reprice, though: an override equal to the price being replaced is released by `pricing-tiers update`, on future departures. So the hand-set number tracks the catalogue after all, and it is a *different* override — one that was never equal — that keeps its own fare and diverges.
- **Asynchronous.** Returns 202 plus `BULK_UPDATE_ACCEPTED bulk_update_id=<uuid>` on stderr. Exit 0 means *queued*; confirm by re-reading with `--include-pricing`. (The single-slot `availabilities update --fares` form is synchronous.)

`--dry-run` on `setting=pricing` is worth using: unlike the other bulk settings it returns `total_changed` plus a `diff` of the first `preview_limit` matched slots (a sample cut to a byte budget, so shorter the more tiers you write; the counts cover the whole range), so you can tell whether the write moves anything at all rather than just how many rows matched the dates. See [availabilities.md](availabilities.md) example 5.

## Worked examples

### 1. List tiers under one product

```bash
ceebee inventory pricing-tiers list --product-id 44
```

Returns `{id, pricing_category_id, min, max, amount, currency, deleted_at, ...}` — `amount` in minor units of tenant currency. `currency` has no per-row column; it reports the account currency (it used to report a hardcoded `EUR` regardless, which spec 1.4.0 fixed).

### 2. Single flat fare (one tier, all headcounts)

```bash
ceebee inventory pricing-tiers create \
  --pricing-category-id $ADULT \
  --amount 12500 --min 1
```

`--max` omitted → open-ended ("1 or more pay €125 each").

### 3. Volume discount: 1–3 pay €125, 4+ pay €100

```bash
# Band 1: 1–3 guests
ceebee inventory pricing-tiers create \
  --pricing-category-id $ADULT \
  --amount 12500 --min 1 --max 3

# Band 2: 4 and up
ceebee inventory pricing-tiers create \
  --pricing-category-id $ADULT \
  --amount 10000 --min 4
```

### 4. Reparent a tier under a different category

```bash
ceebee inventory pricing-tiers update 22 \
  --pricing-category-id $NEW_CATEGORY_ID
```

Sending `--pricing-category-id` on PATCH moves the tier (404 if the target category doesn't exist). Reparenting categories themselves is forbidden — see [pricing-categories.md](pricing-categories.md).

### 5. PREVIEW impact of a delete (data-loss-adjacent)

`pricing-tiers delete` does NOT support dry-run server-side — the CLI rejects `--dry-run`. Use the read-side check instead:

```bash
ceebee inventory availabilities list --product-option-id 88 \
  --include-pricing --format json \
  | jq '[.data[] | select(.pricing_tiers[]?.id == "22") | .id] | length'
```

`--include-pricing` is required — without it the response carries no `pricing_tiers[]` at all and the filter silently matches nothing, reporting a reassuring zero. Availability rows have no `pricing_tier_ids` field; the tiers are only reachable through the embedded array.

Then proceed with the real delete only after you've recorded the affected count.

### 6. Soft-delete + restore

```bash
ceebee inventory pricing-tiers delete 22
ceebee inventory pricing-tiers restore 22
```

## Pitfalls

- ⚠️ **Since spec 1.73.0 every write here ANNOUNCES the price change — and `update` moves departures you did not name.** `create`, `update`, `delete` and `restore` now push the channels, invalidate the channel-policy overlays for the product's future departures, and refresh the catalogue reads. Before 1.73.0 they dispatched *nothing*, so a price changed through the CLI reached the widget and left every channel on the old number indefinitely, while the same edit in the web UI pushed everywhere. `update` additionally releases any future availability still carrying a per-slot override **equal to the price being replaced**, so that slot follows the catalogue again; one carrying a *different* override keeps it. So the change reaches every departure that was following the catalogue, which is not the same as every departure — reprice the rest with `availabilities update <id> --fares` or `availabilities bulk-update pricing`.
- ⚠️ **No `--since`, and sending `since=` is a 422.** The `pricing_tiers` table carries no `created_at` / `updated_at` columns, so there is nothing for the filter to bound and `created_at` / `updated_at` are always null on the response. The 422 is deliberate — a silently-unfiltered page is what a polling client would misread as a delta. No incremental sync here: list in full and diff client-side.
- ⚠️ **DATA-LOSS-ADJACENT DELETE.** Soft-deleting a tier soft-deletes every `Availability` row rendered against that tier. Calendar data disappears from list endpoints. **Count affected availabilities first** (example 5) — and consider exporting them to JSON before delete.
- ⚠️ **No server-side dry-run on delete.** The CLI rejects `--dry-run` on `pricing-tiers delete` at parse time. Inspect `availabilities list` before pulling the trigger.
- ⚠️ **Restoring the tier does not restore cascaded availabilities.** Phase 1 has no "restore cascade" operation. If you delete and then realize the cascade was a mistake, the availabilities are stuck soft-deleted unless an engineer hand-clears `deleted_at` in DB.
- ⚠️ **Required: `--pricing-category-id` and `--amount`.** All other flags optional.
- ⚠️ **Legacy aliases ignored on write:** `create` / `update` accept `name`, `product_option_id` and `availability_id` in the request body (reachable via `--data`, since the CLI exposes no such flags) — all three are validated, recorded in the audit log, and then **silently dropped on persist**. The tier's name belongs on the parent `PricingCategory`. Do not confuse the ignored body field `availability_id` with the read-side `--availability-id` filter on `list` / `get`, which is real and does the pivot overlay described above.
- ⚠️ **`currency` in the body is dropped on persist but no longer ignored.** It has no per-row column, so it changes nothing — but since spec 1.4.0 it must equal the account currency or the whole request is refused with `422 VALIDATION_FAILED`. Sending a currency to *express intent* does not work and now costs you the write. Omit it.
- ⚠️ **Editing a tier's `amount` does not move slots whose override DIFFERS from the price it replaces.** `pricing-tiers update <id> --amount` changes the catalogue price; a future departure whose `availability_pricing_tier` fare equalled the replaced price is released and follows the new one (spec 1.73.0, above), but one carrying any other number keeps it and silently diverges. The release is future-only, so a PAST departure keeps whatever override it had, equal to the replaced price or not; a past departure with no override has nothing to keep and reads the new catalogue price like any other. What diverges, in other words, is an override that survived — not a date. Audit with `availabilities list --include-pricing` before assuming a price change took effect calendar-wide. To make the divergent slots track the catalogue again, clear their overrides with `"amount": null` rather than re-typing the new number into each one.
- ⚠️ **`amount` is minor units in tenant currency.** `12500` is €125.00 in EUR or ¥12,500 in JPY. The tier's `currency` follows the account; not per-row. There is exactly one account currency and no way to price a tier in another one.
- ⚠️ **`min` / `max` define inclusive headcount bounds.** `min=4 max=null` means "4 or more". Overlapping bands are not validated server-side — the booking flow picks the first match.
- ⚠️ **Known server bug:** `pricing-tiers restore` may return 404 even after a successful delete (the row IS soft-deleted but the restore handler can't find it). Filed with server team — workaround is delete only what you're prepared to keep deleted.

## See also

- [pricing-categories.md](pricing-categories.md) — required parent. Read this first.
- [product-options.md](product-options.md) — tiers belong to a category which belongs to a product, indirectly to options via product.
- [availabilities.md](availabilities.md) — both write paths for per-slot pivot fares: `availabilities update <id> --fares` for exactly one slot (synchronous) and `bulk-update pricing` for a date range (async, writes every session on a matched date). Also the `--include-pricing` overlay for scanning a range.
