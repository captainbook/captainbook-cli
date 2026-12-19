# Gift Certificates

Two distinct resources live under `gift-certificates`:

- **AvailableGiftCertificate** ("available") — a sellable SKU. The thing a tenant lists for sale. CRUD with **hard-delete** (FK-protected against issued certs).
- **GiftCertificate** ("issued") — a real instance handed to a recipient, with a redemption code, balance, expiry, status. Issued via `issue`, voided via `void`, redemption email re-sent via `resend`.

Since spec 1.65.0 a voucher is modelled as **two people** — the buyer who paid and the recipient who turns up — and this API surfaces the recipient half. `recipient_email` and `recipient_name` are the recipient's, and the new `recipient_customer_id` links them to a customer record of their own. It is the RECIPIENT's customer id, never the buyer's; the buyer (the certificate's issuer) is not in this response at all.

The same release added a **delivery lifecycle**: `deliver_at` (when the recipient's copy was asked to go out), `delivered_at` (when it first did), and a `scheduled` status for the gap between them. 1.66.0 then tightened the request half — `deliver_at` requires `send_now` — and 1.67.0 corrected the two field descriptions this page's reading guidance already followed.

## Endpoints

| Command | Method + path | Ability | Dry-run |
|---------|---------------|---------|---------|
| `inventory gift-certificates list-available` | GET /gift-certs/available | `cli:read` | n/a |
| `inventory gift-certificates get-available <id>` | GET /gift-certs/available/{id} | `cli:read` | n/a |
| `inventory gift-certificates create-available` | POST /gift-certs/available | `cli:write` | body |
| `inventory gift-certificates update-available <id>` | PATCH /gift-certs/available/{id} | `cli:write` | body |
| `inventory gift-certificates delete-available <id>` | DELETE /gift-certs/available/{id} | `cli:write` | none |
| `inventory gift-certificates list-issued` | GET /gift-certs/issued | `cli:read` | n/a |
| `inventory gift-certificates get-issued <id>` | GET /gift-certs/issued/{id} | `cli:read` | n/a |
| `inventory gift-certificates issue` | POST /gift-certs/issued | `cli:write` | body |
| `inventory gift-certificates void <id>` | POST /gift-certs/issued/{id}/void | `cli:cs` | body |
| `inventory gift-certificates resend <id>` | POST /gift-certs/issued/{id}/resend | `cli:write` | body |

## Worked examples

### 1. List active issued certs for one recipient

```bash
ceebee inventory gift-certificates list-issued \
  --status active \
  --recipient-email customer@example.com
```

Status enum, as READ off a response: `active`, `redeemed`, `partial`, `void`, `expired`, `scheduled`.

`--status` filters only the first five. `scheduled` is derived in the response and is not in the query parameter's enum, so `--status scheduled` is refused locally (the CLI checks the value before sending; the server answers it with a 422). **`--status active` is the way to reach those rows** — it is a superset, not a filter, and every scheduled cert comes back inside it reading `status: "scheduled"`. Since spec 1.67.0 the parameter says so itself, and says to split the rows on the `status` each one carries rather than on `deliver_at`.

Status is derived, not stored, and the order matters: void → expired → redeemed → partial → scheduled → active. A cert that has been spent reads `redeemed` whatever its delivery columns say, so `scheduled` never hides a money state.

`void` is the odd one, because it is not a status at all underneath: **voiding soft-deletes the certificate**, and `void` means `deleted_at IS NOT NULL`. So voided certs are absent from an unfiltered `list-issued` — the soft-delete scope removes them before any status is derived. Two consequences worth knowing before you count anything:

- `--status void` works on its own. The server lifts the soft-delete scope for that one value, because the filter's own predicate would otherwise contradict the scope and return zero rows to the CS engineer who just voided a cert.
- **Any other listing hides them until you pass `--include-trashed`.** A total taken from an unfiltered list is a total over live certs only, and `issued - redeemed - expired` does not recover the voided ones.
- **`get-issued <id>` answers `404` for a voided cert, one call after your own `void` returned `200`.** Spec 1.72.0 declared `include_trashed` on this read, so `ceebee inventory gift-certificates get-issued gc_42 --include-trashed` is the documented remedy; before that the flag did not exist here at all and the sequence this document describes end to end could not be completed.

**That precedence is why `status` is the wrong key for "what is waiting to be delivered".** `scheduled` means `deliver_at` is set and `delivered_at` is still null — but only on a cert that is in none of the states above it, so a part-spent voucher awaiting delivery reads `partial` and a lapsed one reads `expired`. Ask the delivery columns directly.

Collect the rows once, across **every page**. `list-issued` pages at 50 by default (200 max) and **the CLI does not follow the cursor for you**, so a bare `list-issued | jq` answers a delivery question from the first 50 certificates and looks complete doing it:

```bash
# All issued certs, every page, as one JSON object per line in a temp file.
# Add --include-trashed to the list-issued call to include voided ones.
set -u
CERTS=$(mktemp) || { echo "mktemp failed" >&2; return 1 2>/dev/null || exit 1; }
trap 'rm -f "$CERTS"' EXIT
CURSOR=""
while : ; do
  # Build the cursor argument positionally. Do NOT write ${CURSOR:+--cursor "$CURSOR"}:
  # bash splits that into two words but zsh keeps it as one, so the same line
  # works in one shell and fails with an unknown flag in the other.
  set --
  if [ -n "$CURSOR" ]; then set -- --cursor "$CURSOR"; fi

  PAGE=$(ceebee inventory gift-certificates list-issued \
    --limit 200 "$@" --format json) || { echo "list failed; the set is PARTIAL" >&2; return 1 2>/dev/null || exit 1; }

  # Append through a PIPE. Never hold the growing set in a shell variable and
  # pass it with --argjson: one argument is capped at 32 pages (128 KiB on a
  # 4 KiB-page Linux), and past that jq cannot start, the command substitution
  # silently yields "", every later page merges into nothing, and the filters
  # print no rows. An empty report is precisely what "nothing is undelivered"
  # looks like, which is the failure this whole section exists to avoid.
  printf '%s' "$PAGE" | jq -c '.data[]' >> "$CERTS" \
    || { echo "jq failed; the set is PARTIAL" >&2; return 1 2>/dev/null || exit 1; }

  CURSOR=$(printf '%s' "$PAGE" | jq -r '.pagination.cursor_next // empty')
  [ -n "$CURSOR" ] || break
done
```

Every step bails rather than carrying on, the `jq` included, because the whole point of these queries is a claim about what is NOT there and a short set reads identically to a complete one. Then each question is a filter over the file:

```bash
# Waiting to be delivered: a date was chosen and the send has not happened.
jq 'select(.deliver_at != null and .delivered_at == null)' "$CERTS"
```

`scheduled` also does not mean "the date is in the future". A cert whose delivery date has already passed and whose send failed still reads `scheduled`, so one with a past `deliver_at` is a delivery to chase, not one to wait for — which is the other reason to read `deliver_at` rather than the status.

**That recipe finds scheduled deliveries and nothing else, which is a narrower question than "who has not got their voucher".** A cert issued with neither flag — the default, since `send_now` is `false` — was emailed to nobody and reads `deliver_at: null, delivered_at: null`, so it is in none of the above: not `scheduled`, and not caught by the `select` above. `delivered_at` is the only field that answers delivery (spec 1.67.0 corrected the two descriptions that said otherwise), so ask it, and **pass no `--status` at all**:

```bash
# LIVE certs owed a delivery — scheduled sends AND the ones nobody ever sent.
jq 'select(.delivered_at == null)
  | {id, code, recipient_email, deliver_at, status}' "$CERTS"
```

The omitted filter is the point, and it is the same precedence trap as above one level out: an undelivered cert that has been part-spent reads `partial` and a lapsed one reads `expired`, so **every** `--status` value drops undelivered rows — `active` included, which holds only the ones in no money state. No status answers this question.

Read `deliver_at` on each row to tell the two apart: a date means a sweep owes the recipient an email, null means a human does (`gift-certificates resend`). Neither is `status`'s to answer. `id` is in the projection because that is what `resend` takes — the path is `/gift-certs/issued/{id}/resend`, so the `code` identifies the voucher to a human and not to the command.

**That list is every LIVE cert owed a delivery, not every cert that was never delivered — voiding soft-deletes.** `void` sets `deleted_at`, so a voided cert leaves the default scope and no amount of `jq` brings it back. That is the right default for this question, because the one action the list leads to is a resend and a voided voucher must never be resent.

For the audit question — "did this one ever go out before it was killed?" — add `--include-trashed` to the `list-issued` call in the paging loop and collect again. The scope is lifted on the REQUEST, so re-collecting is the only way to reach those rows; the filter is otherwise identical, and `void` rows now in it must not be acted on:

```bash
# Re-collect with the soft-delete scope lifted, then the same question.
jq 'select(.delivered_at == null)
  | {id, code, recipient_email, deliver_at, status, void_reason}' "$CERTS"
```

`void_reason` is in the projection because it is what separates the two populations once they are mixed: a row carrying one is a killed voucher to leave alone, not a delivery to chase.

### 2. Issue a €100 gift cert and DO NOT email yet

Intent: stage a gift cert for manual verification, send later.

```bash
ceebee inventory gift-certificates issue \
  --available-gift-certificate-id agc_basic \
  --recipient-email gift-recipient@example.com \
  --recipient-name "Alex Doe" \
  --amount 10000 \
  --send-now=false \
  --sender-message "Happy birthday!"
```

`10000` = €100.00. `--send-now=false` (the default) keeps the redemption code from going out. To deliver later, run `gift-certificates resend` when you are ready — that is the manual route, and it sends the moment it is called. If the send date is already known at issue time, prefer `--send-now=true --deliver-at <date>` (example 3b): the server holds it, and the cert says so in its status instead of looking like one nobody ever sent.

### 3. Issue + send in one call (preview first)

```bash
ceebee inventory gift-certificates issue \
  --available-gift-certificate-id agc_premium \
  --recipient-email recipient@example.com \
  --recipient-name "Alex Doe" \
  --amount 25000 \
  --send-now=true \
  --dry-run
```

Dry-run shows the would-be `GiftCertificate` row and confirms the mailer would fire — without sending. Drop `--dry-run` to commit + email.

### 3b. Issue now, deliver on the day (spec 1.65.0, tightened in 1.66.0)

Intent: buy the voucher today, put it in the recipient's inbox on Christmas Eve.

```bash
ceebee inventory gift-certificates issue \
  --available-gift-certificate-id agc_premium \
  --recipient-email recipient@example.com \
  --recipient-name "Alex Doe" \
  --amount 25000 \
  --send-now=true \
  --deliver-at 2026-12-24 \
  --expires-at 2027-12-24T00:00:00Z
```

The two flags answer different questions and are **not alternatives**: `--send-now` is WHETHER the recipient is emailed, `--deliver-at` is WHEN. Both set, with a future date, sends nothing now — the cert reads `scheduled`, is spendable from `valid_from`, and a server-side sweep mails it on the day.

`--deliver-at` without `--send-now=true` is refused **locally**, before the request: a scheduled send on a request that never enabled sending would email a recipient the caller never opted in for.

### 4. Void an issued cert with reason

Intent: customer disputes the purchase; void the certificate, notify them.

```bash
ceebee inventory gift-certificates void gc_42 \
  --reason "purchase disputed by buyer" \
  --notify-recipient=true
```

`--reason` is required (max 500 chars). `--notify-recipient` defaults `false`.

`void` needs a `cli:cs` token — it is the one gift-cert operation that isn't `cli:write`.

**Then read it back with `--include-trashed`, or you get a `404`:**

```bash
ceebee inventory gift-certificates get-issued gc_42 --include-trashed --format json
# status: "void", void_reason: "purchase disputed by buyer", deleted_at: set
```

Without the flag that same id is a `404` — `void` sets `deleted_at` and the read's default scope excludes it.

### 5. Resend the redemption email to a new address

```bash
ceebee inventory gift-certificates resend gc_42 \
  --recipient-email new-recipient@example.com
```

Without `--recipient-email`, resends to the original recipient. External side effect: mailer.

## Pitfalls

- ⚠️ **`void` requires `cli:cs`, the rest of this resource requires `cli:write`.** A `cli:write`-only token is refused on void alone, and refused **locally** — the CLI checks the ability before it sends (one live `whoami` re-check, then `ABILITY_MISSING` and exit `1`), so the request never leaves the machine. `403 FORBIDDEN` is the server's own spelling of that refusal, and it is what a `cli:cs` token whose user lacks `delete_gift_certificate` gets instead. Check with `ceebee inventory whoami --format json | jq '.data.abilities'` before planning a void; remediation is a checkbox on the token in Settings → API tokens (which an admin has to tick, since `issue_cli_cs_token` is admin-only by default).
- ⚠️ **`void` is a SOFT delete, so a voided certificate leaves the default scope on BOTH the list and the by-id read.** `--include-trashed` reaches it on either (`--status void` also lifts the scope on `list-issued`, by itself). The spec used to make this worse rather than better: its `include_trashed` description claimed the parameter "only applies to" products, product options, pricing tiers, extras and questions, while 19 operations `$ref`'d it, and this read did not declare the parameter at all although it honoured it. Spec 1.71.0 fixed the description (captainbook/captainbook#9490) and 1.72.0 declared the parameter on the twelve by-id reads that honour it (#9515), which is what gave `get-issued` its `--include-trashed`. If you are reading an older copy of the contract, or running an older `ceebee`, both gaps are still there. The practical rule has not changed: any count off an unfiltered `list-issued` is a count over LIVE certs.
- ⚠️ **`delete-available` is HARD delete** (not soft). Returns `409 RESOURCE_IN_USE` if any issued `GiftCertificate` still references the SKU. Either void all issued certs first — which needs that `cli:cs` token, not the `cli:write` `delete-available` itself runs on — or accept the orphaning. There is no `restore-available` — once deleted, the SKU is gone.
- ⚠️ **No server-side dry-run on `delete-available`.** CLI rejects `--dry-run`, so the reference check is yours to run — and `--code` is NOT it. `code` is an exact match on the certificate's own redemption code, not the SKU's name, so `list-issued --code <SKU-name>` matches nothing and reports zero references for a SKU with hundreds. **This endpoint has no SKU filter at all** (`limit`, `cursor`, `include_trashed`, `status`, `recipient_email`, `code`, `since` is the whole list), so the check has to be client-side over every page — collect `$CERTS` with the loop above, then:

    ```bash
    jq -s --arg sku "$SKU_ID" '[.[] | select(.available_gift_certificate_id == $sku)] | length' "$CERTS"
    ```

    `$SKU_ID` is the id from `list-available`, not the name. Leave `--include-trashed` OFF here: voiding clears the block, so the rows that can 409 you are exactly the live ones.
- ⚠️ **`issue --send-now=true` is a one-way email trigger.** There is no "unsend"; voiding the cert with `--notify-recipient=true` is the closest you get. Default is `false` deliberately so an LLM doesn't accidentally dispatch a redemption email mid-experimentation.
- ⚠️ **`--deliver-at` needs `--send-now=true`, which reads like a contradiction and is not.** The CLI refuses the pair locally with exit `12` (validation) and writes a `CLIENT_REFUSED` audit row; the request never leaves. The server's own refusal is a 422 keyed on `send_now`, a field you never typed.
- ⚠️ **`--deliver-at` must be on or before `--expires-at`, and the CLI does NOT pre-empt that one.** The server compares the two as instants in its own timezone, which the CLI cannot reproduce, so a local check could refuse a legal pair. Expect a `422 VALIDATION_FAILED` on `deliver_at` rather than a local refusal. Note what "no expiry" means here: omitting `--expires-at` on this endpoint means the cert **never expires** — the SKU's `expiration_period` is not applied here — so an unbounded cert cannot be scheduled past its expiry at all.
- ⚠️ **`recipient_customer_id: null` means UNKNOWN, not "no recipient".** Every cert issued before the link existed has null, as does any row whose recipient email could not be parsed — and a **`--dry-run` preview always shows null**, because the customer is resolved on the real insert. `recipient_email` is always populated; read that, not this, to answer "who is this for".
- ⚠️ **Money is in tenant currency minor units.** `--amount 5000` is €50.00 EUR or ¥5000 JPY — confirm `meta.currency` first via `whoami`.
- ⚠️ **`--currency` on `create-available` must equal the account currency.** `available_gift_certificates` has no currency column, so the value is dropped on persist — but since spec 1.4.0 a mismatch is refused with `422 VALIDATION_FAILED` rather than silently accepted. There is no such thing as a gift cert denominated in another currency.

## See also

- [bookings.md](bookings.md) — gift certs can be redeemed against bookings (server-side flow, not in this CLI).
- [transactions.md](transactions.md) — gift-cert redemptions appear as transactions on the redeeming booking.
