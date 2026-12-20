# Notifications

V1 ships a single notification command: **resend the booking confirmation** (email or SMS) for a given booking. Used when customers report missing emails or want a fresh copy. CS-sensitive (`cli:cs`) because it contacts customers directly.

## Endpoints

| Command | Method + path | Ability | Dry-run |
|---------|---------------|---------|---------|
| `inventory notifications resend <booking-id>` | POST /bookings/{id}/notifications/resend-confirmation | `cli:cs` | body |

`ceebee inventory notifications resend <id>` is the top-level **alias**; the canonical spelling is `ceebee inventory bookings resend-confirmation <id>`. The spec defines only one operation, and both commands share a flag list and closure, so either spelling runs the same call and writes the same audit row (`command` there is the verb and path, not the CLI words you typed). Use whichever reads better in context; prefer the booking form when you are naming the operation in writing, since that is the one the endpoint belongs to.

## Worked examples

### 1. Resend the confirmation email to the booking's primary contact

```bash
ceebee inventory notifications resend bk_42
```

Default channel is `email`; default recipient is the booking's primary contact. Default `--format json` returns `{notification_id, channel, sent_at}`.

### 2. Send via SMS instead

Intent: customer can't access email; send the confirmation as an SMS.

```bash
ceebee inventory notifications resend bk_42 \
  --channel sms
```

Server uses the booking's primary phone. SMS provider fires.

### 3. Override the recipient (email)

Intent: customer's spouse needs a copy of the confirmation.

```bash
ceebee inventory notifications resend bk_42 \
  --recipient spouse@example.com
```

`--recipient` overrides email when `--channel email`, or phone when `--channel sms`.

### 4. Dry-run before triggering

Intent: confirm what the server WOULD send before clicking the trigger.

```bash
ceebee inventory notifications resend bk_42 \
  --channel email \
  --recipient customer@example.com \
  --dry-run
```

Dry-run returns the would-be `notification_id` and recipient — no email sent, no Stripe call (there is none for this op anyway). Drop `--dry-run` to commit.

## Pitfalls

- ⚠️ **`cli:cs` ability required.** Operator tokens (`cli:write` only) get `ABILITY_MISSING`: the resend itself never leaves the machine, though the CLI does spend one `whoami` re-checking the cached ability set before refusing (see [index.md](index.md#token-abilities)). The server spells its own version of that refusal `403 FORBIDDEN`. Customer-contact operations are deliberately CS-gated.
- ⚠️ **External side effect.** Mailer (or SMS provider) fires for real on success. There is no "unsend". Dry-run before any production resend.
- ⚠️ **No localized render preview in V1.** The confirmation email is rendered in the booking's locale on the server; the CLI does not return the rendered HTML/text. Phase 2 will add a `preview` mode.
- ⚠️ **On an unpaid free trial the send can be capped, and `sent_at` comes back anyway.** Inventory CLI spec 1.75.0 opened this API to trial accounts, and says in the same breath that a trial's "customer emails, SMS and WhatsApp messages are still capped, whichever surface triggers them" — a handful of each for the whole trial. The cap is applied where the message is sent, below this endpoint, so a resend past the allowance answers `200` with a `notification_id` and a `sent_at` exactly like one that went out. `sent_at` has always meant "handed to the mailer", never "delivered"; past the cap it does not mean even that. No error code reports it and a dry run cannot show it, so on a trial account confirm the first sends out of band rather than reading `200` as proof.
- ⚠️ **`forensic_summary` captures the recipient.** Audit log entry includes the resolved recipient (PII). Treat `~/.ceebee/audit.jsonl` as PII-bearing.

## See also

- [bookings.md](bookings.md) — same `bk_*` id; CS-sensitive cancel/refund/comp flows.
- [index.md](index.md#audit-log) — audit log location and querying.
