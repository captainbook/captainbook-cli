# Auth — `ceebee inventory whoami`

The Auth namespace is a single read-only identity probe. Use it as the first call in any session: it validates the bearer token, returns the actor + tenant context, and surfaces the abilities your token carries. Cheap, and saves you from a 403 ten commands later.

## Endpoints

| Command | Method + path | Ability | Dry-run |
|---------|---------------|---------|---------|
| `inventory whoami` | GET /whoami | `cli:read` (any token) | n/a (read) |

## Worked examples

### 1. Confirm auth before scripting

Intent: gate a long-running script on a working token.

```bash
ceebee inventory whoami --format json
```

Returns the envelope's `data.actor` (id, name, email), `data.tenant` (slug, currency, timezone), and `data.abilities` array. A refused `whoami` exits `1`, not `10` — codes `10`-`18` are the `stats` namespace's mapping, and every server-side `inventory` refusal renders its typed message to stderr and exits `1` (see [index.md](index.md#exit-codes)). So read stderr to tell a bad token from a refused one; the exit code alone cannot. Match on the sentence, not on the API's code name: a 401 prints ``token expired or revoked. Run `ceebee config use <profile>` to switch, or refresh your token.``, and a 403 prints the `Three states answer FORBIDDEN…` paragraph (the pitfall below). The literal `UNAUTHENTICATED` never reaches stderr — it lives in the developer-facing `Error()` the CLI does not print — and `whoami` is a read, so there is no audit row to fall back on either.

### 2. Check whether the token has `cli:cs`

Intent: detect whether the operator can run booking refunds before queueing them.

```bash
ceebee inventory whoami --format json | jq -r '.data.abilities | index("cli:cs") // empty'
```

Empty output → no `cli:cs`; the script should skip refund operations and emit a warning. Anything else (the index) → ability is present. The `cli:cs` set is `bookings cancel` / `refund` / `comp` / `reschedule`, `bookings resend-confirmation` (also reachable as `notifications resend`), and `gift-certificates void` — the last one is easy to miss, since every other gift-cert command is `cli:write`. `bookings reschedule` is in the set while `bookings create` and `bookings update` are ordinary `cli:write`, so a token that can take a booking cannot necessarily move one.

### 3. Print human-readable status

Intent: a quick visual check at the top of an interactive session.

```bash
ceebee inventory whoami
```

Default `--format table` prints actor, tenant, abilities, token expiry as four neat rows.

### 4. Check tenant + currency before a money-shaped operation

Intent: confirm you're talking to the right tenant before issuing a €500 gift cert.

```bash
ceebee inventory whoami --format json | jq '{slug: .data.tenant.slug, currency: .data.tenant.currency}'
```

Returns e.g. `{"slug":"demo","currency":"EUR"}`. If this prints `JPY` and you were planning EUR amounts, abort — money fields are minor units in the *tenant's* currency, so `15000` would be ¥15000 not €150.00.

## Pitfalls

- ⚠️ **A missing ability may not be re-issuable by whoever issued the token.** Since spec 1.3.0, minting a token carrying `cli:read` / `cli:write` / `cli:cs` requires the matching `issue_cli_read_token` / `issue_cli_write_token` / `issue_cli_cs_token` permission (the latter two admin-only by default), and attributing a token to another user requires `issue_api_token_for_other_users`. Existing tokens keep working — the check runs at issue time, not call time — so this surfaces on rotation: "just re-issue it with `cli:cs`" may need an admin. Say so explicitly when telling an operator to upgrade their token.
- ⚠️ **Mobile device-login tokens no longer carry a wildcard.** They used to hold Sanctum's `*`, which satisfied every ability gate including `cli:cs`. A script that worked against a device token may now 403.
- ⚠️ **An account on its free trial is no longer refused (spec 1.75.0).** From 1.58.0 to 1.74.0 every endpoint answered a trial `403 FORBIDDEN`, `whoami` included — the identity probe this cookbook tells you to run first was the call that failed, a valid token with every ability still got it, and no token or role change lifted it. That gate is gone on this API and on MCP, which no longer answers such an account `subscription_required`. So a 403 here is a permissions answer again: the three states are the token's abilities, the role permissions of the user it was issued to, and a cross-tenant request, and none of them is fixed by paying. **What a trial still has is a messaging cap** — a handful of customer emails, SMS and WhatsApp messages for the whole trial, applied where the message is sent rather than at this API, so a capped send is a `200` that never reaches the customer. See [notifications.md](notifications.md).
- ⚠️ **A 401 from `whoami` doesn't always mean a bad token** — it can also mean the token's `expires_at` has passed (Sanctum 4 enforces this framework-side). Check the issuance UI before re-issuing.
- ⚠️ **Token leakage:** the bearer token is the credential of record (no TLS pinning). Treat `CEEBEE_API_TOKEN` and `~/.ceebee/config.yaml` as secrets — both end up in the audit log if you `cat` them inside a piped command.
- ⚠️ **Cross-tenant tokens silently 401:** Sanctum scopes tokens to the issuing tenant. Pointing `CEEBEE_API_URL` at a different tenant's subdomain returns 401, not a clear "wrong tenant" error.

## See also

- [index.md](index.md#token-abilities) — full ability table.
- All other cookbooks — every command starts with the same auth context.
