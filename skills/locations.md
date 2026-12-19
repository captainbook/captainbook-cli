# Locations

A `Location` is a physical place attached to a tenant, product, or business unit — start points, end points, stops along a tour, primary venue. Used by widgets and customer confirmation emails.

Since spec 1.74.0 they are also a product's **itinerary**: a location attached to a product and carrying a `duration_minutes` IS a step of the experience, and Airbnb sells each step as an agenda item.

## Endpoints

| Command | Method + path | Ability | Dry-run |
|---------|---------------|---------|---------|
| `inventory locations list` | GET /locations | `cli:read` | n/a |
| `inventory locations get <id>` | GET /locations/{id} | `cli:read` | n/a |
| `inventory locations create` | POST /locations | `cli:write` | body |
| `inventory locations update <id>` | PATCH /locations/{id} | `cli:write` | body |
| `inventory locations delete <id>` | DELETE /locations/{id} | `cli:write` | none |

## Type vocabulary

`PRIMARY | START | END | VISITED | SECONDARY` — same enum on list-filter, create, update, and read response. (`MEETING` was removed; if you see it in older docs, treat as `PRIMARY` or `START`.)

## Worked examples

### 1. Attach a START location to a sailing product

```bash
ceebee inventory locations create \
  --type START --name "Pont des Arts pontoon" \
  --address "Pont des Arts, 75001 Paris, France" \
  --attach-to product --attach-to-id 44 \
  --city Paris --country-code FR --postal-code 75001 \
  --latitude 48.8580 --longitude 2.3373
```

`--attach-to` is the polymorphic owner kind — one of `product | organisation | partner`. `--attach-to-id` is the owner row id. The CLI never exposes Eloquent FQCNs; the controller resolves the enum to the right relation.

### 2. Add an END + two SECONDARY waypoints

```bash
# End point
ceebee inventory locations create \
  --type END --name "Place du Trocadéro" \
  --address "Place du Trocadéro, 75016 Paris" \
  --attach-to product --attach-to-id 44 \
  --city Paris --country-code FR --postal-code 75016

# Side stops along the way
ceebee inventory locations create \
  --type SECONDARY --name "Musée d'Orsay quay" \
  --address "1 Rue de la Légion d'Honneur, 75007 Paris" \
  --attach-to product --attach-to-id 44 \
  --city Paris --country-code FR --postal-code 75007

ceebee inventory locations create \
  --type SECONDARY --name "Café de Flore" \
  --address "172 Boulevard Saint-Germain, 75006 Paris" \
  --attach-to product --attach-to-id 44 \
  --city Paris --country-code FR --postal-code 75006
```

Two side stops rather than one, because a position is 1-based **within the visited group** and a product with a single `SECONDARY` location has exactly one legal position. Example 3a reorders against these two.

### 3. Update a location

```bash
ceebee inventory locations update 12 \
  --type PRIMARY --name "Pont des Arts (renamed)" \
  --address "Pont des Arts, 75001 Paris, France"
```

Update takes a narrower set than create: `--type`, `--name`, `--address`, `--latitude`, `--longitude`, `--google-place-id`, plus the four fields spec 1.74.0 added to BOTH verbs — `--description`, `--duration-minutes`, `--step-photo-id`, `--itinerary-position`. That is the whole flag list; the address components are still create-only (below).

**The address components are write-once.** `--street-address`, `--city`, `--country-code`, `--postal-code` and `--region` exist on `create` only — `update` has neither the flags nor declared body fields for them. `--data` is not a filter, so it *transmits* any key you put in it; what it cannot do is make the update controller persist one. The one documented exception is `region`, which `UpdateLocationRequest`'s own prose lists among the fields the controller persists while declaring no such property ([#9469](https://github.com/captainbook/captainbook/issues/9469)) — worth a `--dry-run` and a read-back rather than a flat assumption either way. `city`, `postal_code` and `country_code` are in neither list. Get them right the first time; changing a location's city means deleting the row and recreating it (and `delete` is hard, see example 5).

Since spec 1.41.0 they **are** readable: the response now carries `city`, `region`, `postal_code` and `country_code` alongside the derived `address` accessor. Before that all four were writable and none were readable, which is why a wrong one could sit there indefinitely — the only trace was the composed `address` string, which does not even include the country code. So a wrong `--city` is now directly observable, and still not fixable in place.

`timezone` and `notes` are not flags on either verb. They exist as request-body fields (reachable via `--data`) and are accepted, but the columns don't exist, so they are dropped on persist and always read back null. Sending them is a no-op, not an error.

### 3a. Build a product's itinerary (spec 1.74.0)

A product's itinerary is exactly its locations that carry a `--duration-minutes`, read in `--itinerary-position` order. There is no separate itinerary resource.

```bash
# Read one product's locations in itinerary order
ceebee inventory locations list --product-id 44 --format json

# Make the SECONDARY "Café de Flore" stop (location 17) a 45-minute step,
# second of the product's two side stops, with one of the product's own photos
ceebee inventory locations update 17 \
  --description "Coffee on the terrace; the boat waits at the quay." \
  --duration-minutes 45 \
  --itinerary-position 2 \
  --step-photo-id 9001
```

Two things about that command come straight from the rules below. The id is a `SECONDARY` location, not `12`, which example 3 leaves at `PRIMARY` — `--itinerary-position` on a `PRIMARY`, `START` or `END` location is a `422`. And the position is `2` because product 44 has two visited-group locations after example 2; `3` would be outside the range and a `422` as well. Read the current range with `locations list --product-id 44` rather than guessing it.

Four fields, and each has its own trap:

- **`--duration-minutes` (1-1440) is what makes a location a step.** A channel may round it for display; the value stored is the one you sent, never the rounded one.
- **`--step-photo-id` must be one of the PRODUCT's own media** (`ceebee inventory media list 44`). Any other id is a `422`.
- **`--itinerary-position` only moves a `VISITED` or `SECONDARY` location, and only within the visited group.** `PRIMARY`, `START` and `END` keep their place — naming one is a `422`, as is a position outside the visited range. It is the same reorder the product screen does by dragging, which is why it needs `update_location` on *every* location of the product, not just this one.
- **All four, and `--description`, are a `422` on a location attached to anything but a product.** Organisation and partner locations have no itinerary.

**Taking a step back out needs `--data`.** `duration_minutes: null` removes a location from the itinerary and `step_photo_id: null` drops its photo, and an int flag cannot express null — the spec's own `minimum: 1` rules out borrowing `0` as a sentinel:

```bash
ceebee inventory locations update 17 --data '{"duration_minutes": null}'
```

### 4. List by type

```bash
ceebee inventory locations list --type START --format json
```

### 5. Hard-delete (with the obvious trap)

```bash
ceebee inventory locations delete 12
```

Returns 409 if any published product still references the location — detach those products first (or unpublish them) before deleting.

## Pitfalls

- ⚠️ **BREAKING in spec 1.74.0: `create`, `update` and `delete` now run the web UI's own location permissions** (`create_location`, `update_location`, `delete_location`), not just the `cli:write` ability — and for `create` and `update`, **on `--dry-run` too**, where they used to succeed on the ability alone. (`delete` has no dry run at all, server-side or here, so there is nothing for that half to change.) A token whose user lacks the permission gets `403 FORBIDDEN`. The CLI cannot pre-empt this: abilities are a property of the TOKEN and these are per-USER role permissions it cannot read, so the local ability gate passes and the server refuses. The upside is that a clean dry run is now evidence the write is *permitted*, not only well-formed. A reorder (`--itinerary-position`) needs `update_location` on every location of the product.
- ⚠️ **Locations are NOT soft-deletable.** Delete is hard. There's no `restore` command. Use list-filter + `--type` to find the right row before deletion.
- ⚠️ **No server-side dry-run on delete.** CLI rejects `--dry-run` on this endpoint with a typed error.
- ⚠️ **`--attach-to-id` is enforced** — you'll get 422 if the id doesn't resolve to a record of the requested kind.
- ⚠️ **Update enum is the same as create** — older drafts had a narrower update set; that's gone. Both accept `PRIMARY|START|END|VISITED|SECONDARY`.
- ⚠️ **`address` vs `street_address`** — when both are sent, `street_address` wins; `address` falls back if street is omitted. The read response surfaces a derived `address` accessor (`street_address` + city + country) — don't expect to round-trip the literal string you wrote.
- ⚠️ **Address components are create-only.** `--street-address`, `--city`, `--country-code`, `--postal-code`, `--region` are on `create` and nowhere else: `update` has no such flags and `UpdateLocationRequest` declares no such properties. `--data` does put them on the wire — it carries undeclared keys verbatim — but nothing documents the update controller storing any of them except `region`, which the schema's prose claims and its properties deny ([#9469](https://github.com/captainbook/captainbook/issues/9469)). Treat a typo'd city as unfixable in place — delete and recreate — and verify with a read-back if you try `--data`. (They *are* readable since spec 1.41.0; it is the write side that is one-shot.)
- ⚠️ **`--country-code` does not round-trip.** It accepts alpha-2, alpha-3 or an English country name and **normalises to alpha-3 before persisting**: `CH`, `CHE` and `Switzerland` all store `CHE`, and the dry-run preview shows the normalised value so a preview and its commit agree. A script asserting `country_code == "CH"` on the response of its own create is wrong. Before 1.41.0 the spec declared exactly two characters and the value was stored verbatim into a column every other reader treats as alpha-3 — one such row threw in the Viator tour-list conversion and took `GET /viator/tourlist` down for an entire account, every product in it, until the row was corrected. A value resolving to no country is now a `422` rather than being stored as-is.
- ⚠️ **`timezone` and `notes` are body-only, and go nowhere.** There is no flag for either on `create` or `update`; they exist solely as request-body fields you can reach through `--data`. The server accepts them and drops them — no columns — so the write returns 200 with no error and the field reads back null forever. Don't store anything you need in them.

## See also

- [products.md](products.md) — products carry their attached locations on the read response.
- [resources.md](resources.md) — for physical inventory (boats, guides) bound to a product option, use Resources, not Locations.
