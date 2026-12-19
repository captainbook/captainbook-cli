# Product Options

A `ProductOption` is a variant of a `Product` — "Half-day tour" vs "Full-day tour", "Group A" vs "Group B". Pricing tiers, availabilities, and questions hang off ProductOptions; extras attach to `Product`. Soft-deletable.

## Endpoints

| Command | Method + path | Ability | Dry-run |
|---------|---------------|---------|---------|
| `inventory product-options list` | GET /product-options | `cli:read` | n/a |
| `inventory product-options get <id>` | GET /product-options/{id} | `cli:read` | n/a |
| `inventory product-options create` | POST /product-options | `cli:write` | body |
| `inventory product-options update <id>` | PATCH /product-options/{id} | `cli:write` | body |
| `inventory product-options delete <id>` | DELETE /product-options/{id} | `cli:write` | none |
| `inventory product-options restore <id>` | POST /product-options/{id}/restore | `cli:write` | body |

## Worked examples

### 1. List all options under a product

Intent: enumerate the variants of `prod_42` to choose one for an availability bulk-update.

```bash
ceebee inventory product-options list --product-id 42
```

Returns table of `{id, product_id, title, option_code, capacity, updated_at}`. There is no `status` field — see the pitfall below.

### 2. Show one option

Intent: confirm capacity before bulk-updating availabilities under it.

```bash
ceebee inventory product-options get po_88 --format json
```

### 3. Create a new variant with a dry-run preview

Intent: add a "Sunset" variant under product 42.

```bash
ceebee inventory product-options create \
  --product-id 42 \
  --title "Sunset" \
  --capacity 8 \
  --dry-run
```

Drop `--dry-run` to commit. Idempotency-key auto-minted, printed to stderr. `--option-code` is auto-generated from the title slug if omitted (e.g. `SUNSET-AB12CD`); pass explicitly to control the SKU.

### 4. Update capacity / age limits

```bash
ceebee inventory product-options update 88 \
  --capacity 12 --min-age 14 --max-age 65
```

Note: ProductOption has no `description` or `status` of its own — those live on the parent Product. The `--title` flag is mapped to the underlying `name` column server-side.

### 5. Soft-delete + restore round-trip

```bash
ceebee inventory product-options delete 88                       # 204
ceebee inventory product-options list --product-id 42 --include-trashed
ceebee inventory product-options restore 88                      # 200
```

## Pitfalls

- ⚠️ **A delete is refused `422 AIRBNB_CANCELLATION_REQUIRED` while any departure still to come holds an Airbnb booking** (spec 1.74.0; a pending Airbnb hold counts). This endpoint never calls Airbnb. `error.details.airbnb_guests` names the guests, each line carrying the `availability_id` of its departure — clear each of those departures with `availabilities delete <id> --airbnb-reason --airbnb-message` (see [availabilities.md](availabilities.md)), one at a time, then retry. Nothing changed.
- ⚠️ **Cascade on delete:** `ProductOption::$cascadeDeletes` propagates the soft-delete to `virtualProductOption` and `discount`. **`PricingTier`s and `Availability` rows owned by the option are NOT cascaded** — they remain soft-readable but referenced rows may surprise you on restore.
- ⚠️ **No server-side dry-run on delete.** Same shape as products — the CLI rejects `--dry-run` on `delete` at parse time. Inspect references first via `ceebee inventory availabilities list --product-option-id 88`. Tiers are **not** scopable by option — `pricing-tiers list` accepts `--product-id` (or `--availability-id`), because `pricing_categories.product_option_id` was renamed to `product_id` in 2022 and tiers hang off the product, not the option.
- ⚠️ **Capacity on the option vs. on availabilities:** `ProductOption.capacity` is the default. Per-date `Availability.capacity` overrides it. Don't `update --capacity` and assume it backfills existing availability rows — it doesn't. Use `availabilities bulk-update capacity` instead.
- ⚠️ **`min_travelers` / `max_travelers` are READ-ONLY (spec 1.48.0), and `max_travelers` bounds a booking.** They are the operator's party-size bounds for a schedule, and `max_travelers` is one of the caps a slot's capacity is narrowed by — so sizing a booking off `capacity` alone can propose a party the slot then refuses at reserve time. Read both before `bookings create`. Neither is accepted on write: set them from the dashboard. Both are stored as a nullable integer where `0` means unset — the same reading the schedule chooser and the widget give it — and are published as `null` in that case rather than as a real bound of zero, so do not treat a null as "no travellers allowed".
- ⚠️ **ProductOption has no `status` at all — soft-delete is the only state.** There is no `status` field on the resource, no `--status` flag, and no archived state: the resource returns `{id, product_id, title, option_code, capacity, min_age, max_age, min_travelers, max_travelers, deleted_at, created_at, updated_at}` and `list` filters only on `--product-id` and `--include-trashed`. Status lives on the parent Product (as `ceebee inventory product-options create --help` says). Soft-deleted rows are hidden from `list` unless you pass `--include-trashed`.

## See also

- [products.md](products.md) — parent resource.
- [pricing-tiers.md](pricing-tiers.md) — tiers hang off the *product* (via `PricingCategory`), not off the option.
- [availabilities.md](availabilities.md) — per-date capacity tied to an option.
- [extras.md](extras.md) — child catalog filtered by `--product-id` (Product-scoped).
- [questions.md](questions.md) — child catalog filtered by `--product-option-id`.
