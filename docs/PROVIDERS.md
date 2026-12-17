# Provider Notes

## Authentication Policy

`token-burn` must not manage separate provider authentication.

Providers should read the same local credentials that the official coding tool
uses after the user has logged in normally. Missing or expired credentials should
produce clear errors that point back to the vendor login command, not a custom
token setup flow.

The implementation should stay cross-platform where the credential source is
cross-platform. Platform-specific credential lookup, such as macOS Keychain, must
be optional and isolated behind small source files.

## Usage Source Policy

Only provider-owned live usage APIs count as quota usage sources.

Do not infer subscription usage from transcripts, JSONL session files, local
token logs, pricing estimates, hooks, or statusline payloads. Those may be useful
for other tools, but they cannot reliably show account-level quota state across
multiple machines.

## Codex

### Endpoint

```text
GET https://chatgpt.com/backend-api/wham/usage
```

### Headers

```text
Authorization: Bearer <access_token>
ChatGPT-Account-Id: <account_id>   # optional but important for multi-account users
Accept: application/json
User-Agent: token-burn
```

### Credential Sources

An explicit configured `auth_file` takes precedence and is auto-detected as
native Codex or Pi format. Without one, native Codex credentials are preferred:

- `$CODEX_HOME/auth.json`
- `~/.codex/auth.json`

If none is usable, the provider reads Pi's `openai-codex` OAuth entry from
`${PI_CODING_AGENT_DIR:-~/.pi/agent}/auth.json`.
Native Codex `auth.json` is read-only. Only the Pi `openai-codex` entry is
refreshed, using Pi's OpenAI OAuth client and the shared Pi lock while
preserving unrelated and unknown fields.

OpenAI currently mints Codex access JWTs with about a 10-day `expires_in`.
Pi credentials are refreshed at 50% of that access-token lifetime, and again
inside a five-minute expiry skew or after an HTTP 401/403. A failed refresh
with `invalid_state` or `invalid_grant` is reported as auth-expired and tells
the operator to run `/login openai-codex` in Pi. The same dead refresh token is
not POSTed again for 30 minutes. Refresh after the access token's 10-day TTL
is not guaranteed; a new browser login may be required.

### Response Shape

Relevant fields:

```json
{
  "plan_type": "plus",
  "rate_limit": {
    "primary_window": {
      "used_percent": 12,
      "limit_window_seconds": 18000,
      "reset_at": 1776111121
    },
    "secondary_window": {
      "used_percent": 2,
      "limit_window_seconds": 604800,
      "reset_at": 1776672455
    }
  },
  "code_review_rate_limit": null,
  "additional_rate_limits": [],
  "credits": {
    "has_credits": true,
    "unlimited": false,
    "balance": 50
  }
}
```

### Notes

- `18000` seconds means 5 hours.
- `604800` seconds means 7 days.
- The endpoint is not a public OpenAI Platform API and may change.
- Different OpenAI UI surfaces may disagree during reset propagation windows.

### Overage credits

The existing `wham/usage` response's `credits` object is normalized into a
separate `OverageCredits` snapshot field:

- `has_credits`, `unlimited`, and `overage_limit_reached`
- `balance`, retained as the API's exact decimal string
- `approx_local_messages` and `approx_cloud_messages`, retained as range arrays

The nested `rate_limit_status.credits` shape is supported as a fallback. No
additional endpoint is called for overage credits. They are stored per successful
usage observation, exported as balance and limit-reached gauges, and shown in
the local TUI and `forecast` capacity output. Reset counts and burn-rate forecasts
remain independent. The balance uses the provider's credit units; token-burn does
not convert it to currency, tokens, or exact message counts. API expiry is unknown.
Manual expiry metadata can be configured in the XDG config:

```toml
[credit_grants]
codex = [{ label = "Pro promo", amount = 62500, expires_at = "2026-12-31" }]
```

Each provider has its own list. Amounts must be positive and finite; expiry must
be RFC3339 or a quoted date-only string, normalized to UTC. Date-only means
23:59:59 local time on that day. Grants are never added automatically or stored as API
observations. TUI, forecast capacity, and the `resets` CLI mark them `configured`,
ignore expired entries, and show the nearest expiry and amount expiring.
Grants sharing that exact timestamp are grouped. Each grant's displayed amount
and the nearest-expiry total are independently capped at the nonnegative live
balance. No consumption order or remaining amount per grant is inferred; do not
sum these independent caps. Without a numeric balance, capped amounts are unknown.
Provider grants apply independently to every configured account for that provider.

[OpenAI's credits help](https://help.openai.com/en/articles/12642688-using-credits-for-flexible-usage-in-chatgpt-personal-plans)
states that purchased credits expire 12 months after purchase. Promotional grants
can have different terms: the 62,500-credit Pro promo reported in
[openai/codex #50931](https://github.com/openai/codex/issues/50931) expires December
31, 2026. The example is manual metadata; users must check their own grant terms.

### Banked resets and weekly plan history

The usage response's `rate_limit_reset_credits` summary provides the owned and
plan-applicable counts on each poll. When that field is present, token-burn also
reads these endpoints with the same bearer token and account header:

```text
GET /wham/rate-limit-reset-credits
GET /wham/rate-limit-reset-credits/history[?cursor=...]
GET /wham/usage/plan_limit_history?days=7
```

Detail requests run at most once per 15 minutes per account in the daemon. The
attempt deadline is stored in SQLite, so restarts and failed requests preserve
the cadence. A standalone `once` command reads an existing deadline; use
`once --store` to persist new observations and deadlines. Optional detail errors
are stored and exposed by `resets`, while current usage remains available.

Credits retain scope, plan support, status, grant/expiry/redemption times, title,
and description. History follows `next_cursor` until exhausted (bounded to 100
pages and the request context deadline), storing granted/used events by API ID.
An incomplete history traversal is reported as a detail warning; fetched events
remain useful and are upserted on the next traversal.

Plan periods retain basis points (100 basis points = 1%), completeness, plan,
start/end times, and all breakdown dimensions/rows, plus coverage and approximate
accounting metadata. Historical periods accumulate through upserts.

Reset discovery is read-only: token-burn never calls
`/wham/rate-limit-reset-credits/consume` or any redemption endpoint.

## Claude Code

### Endpoint

```text
GET https://api.anthropic.com/api/oauth/usage?at_wall=1&skip_spend=1
```

### Headers

```text
Authorization: Bearer <oauth_access_token>
anthropic-beta: oauth-2025-04-20
Content-Type: application/json
User-Agent: claude-cli/<version> (external, cli)
```

### Reset programs

`cedar_ember` grants provide reset totals/remaining counts, start/end times,
limit scope, pause/usability flags, and program eligibility/cooldown metadata.
`juniper_tide` is a separate weekly reset program; its eligibility, arm,
availability, next availability, weekly reset time, and resets-per-week fields
are retained as metadata and visible with `resets --json`. It is not added to the
owned grant count, because availability in that program is not a banked credit.

Set `claude_cli_version = "2.1.280"` in a Claude `[[accounts]]` entry to override
the default `2.1.280` User-Agent version. No Claude executable is launched to
obtain the version. The CLI surface header matters: other surfaces can return
`ineligible_reason: "surface"` and empty grants. Such responses do not clear
previously stored grants or infer a use.

Claude exposes no redemption timestamp. A drop in `resets_left` for the same
grant across consecutive stored observations records a `used` event at the new
observation's UTC time, with `source=inferred` and the number of resets consumed.
The grant start time supplies the `granted` event with `source=api`. Poll gaps
limit the precision of observed use times; uses before the first observation
cannot be reconstructed. Missing grants change availability without implying use.

The provider only reads usage; it never calls
`/api/organizations/{org}/reset_rate_limits`.

### Credential Sources

Collected and evaluated as candidates:

1. `CLAUDE_CODE_OAUTH_TOKEN` — an explicit override that short-circuits
   every other source; when it is rejected, the poll fails instead of
   silently switching to the regular sources
2. configured credentials file
3. `~/.claude/.credentials.json`
4. macOS Keychain entry `Claude Code-credentials`

The file logins are tried freshest `expiresAt` first, so a live login
outranks a stale copy of it in another file. A login is only skipped when
it is actually rejected — an expired access token whose refresh succeeds,
or a valid access token, wins its poll. When every file login is dead, the
Keychain is consulted last: it may hold a newer login that a running
Claude Code keeps rotating, which is exactly the setup where a stale
`~/.claude/.credentials.json` used to shadow it. Reading the Keychain is
lazy for the same reason: the happy path should not spawn `security` or
risk a keychain prompt on every poll.

Only auth failures disqualify a single credential. Rate limits, outages
and malformed responses describe the endpoint, so they fail the whole poll
(the daemon needs those backoff signals) instead of rotating through every
stored login. When all sources are expired, the error names every source
that was tried, without token material. Unreadable or unparsable sources
are skipped; if nothing is readable at all, the poll reports
`auth_missing`.

A known residual race: Anthropic rotates the refresh token on every
exchange, and a running Claude Code session competes for the same Keychain
login. Each side re-reads the current login before refreshing, so the
window is small, but an exact-simultaneous refresh can leave one side with
a 400 `invalid_grant` for one poll. The next poll re-reads and recovers.

The stored credential is a JSON container whose Claude login lives under
`claudeAiOauth`:

```json
{
  "claudeAiOauth": {
    "accessToken": "sk-ant-oat...",
    "refreshToken": "sk-ant-ort...",
    "expiresAt": 1787165038813,
    "subscriptionType": "max"
  },
  "mcpOAuth": {
    "<server>|<hash>": { "accessToken": "...", "refreshToken": "..." }
  }
}
```

The `accessToken` field is read by exact key from `claudeAiOauth` only. This is
load-bearing: Claude Code stores every OAuth-authenticated MCP server login in
the same container under `mcpOAuth`, each with its own `accessToken`. Searching
the container recursively for "some key named accessToken" returns an unrelated
MCP token, which the usage endpoint rejects with HTTP 401 — and because Go
randomizes map iteration, it does so intermittently rather than consistently.

### Token Refresh

```text
POST https://platform.claude.com/v1/oauth/token
grant_type=refresh_token&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e&refresh_token=<token>
```

The endpoint and client ID were confirmed against the live service: an unknown
`client_id` answers `400 invalid_request_error` with "Client with id ... not
found", while this one gets past client validation. Both are undocumented and
may change.

A `400` is only treated as a dead login when the body says `invalid_grant` or
names the refresh token. Any other `400` - an unrecognised `client_id`, a
malformed request - is token-burn's problem, not the user's, and is reported as
a transient failure so nobody is sent to re-authenticate for a bug on this side.
The endpoint also rate-limits: a `429` is surfaced as `rate_limited` so the
daemon backs off.

The access token lives roughly twelve hours. Claude Code renews it while it is
running, so token-burn only needs to refresh when Claude Code has been idle
longer than that. A refresh is attempted five minutes ahead of `expiresAt`, and
once more if a poll is rejected with 401.

Rotations are written back to the source they came from. This is mandatory, not
an optimisation: Anthropic rotates the refresh token on every exchange and
invalidates the previous one, so a refresh that is not persisted would leave
Claude Code holding a dead refresh token. Two constraints follow:

- The write must preserve every sibling key, `mcpOAuth` included. Re-serialising
  only the fields token-burn models would sign the user out of every MCP server.
- The source is re-read and compared immediately before the write, and the write
  is abandoned if Claude Code changed it in the meantime. Neither backend offers
  a compare-and-swap, so this narrows the race rather than closing it. Losing it
  costs one redundant refresh, not a broken login.

On macOS the secret is passed to `security add-generic-password -U` through the
`-w` argument, not stdin: a stdin-prompted password is truncated at 128 bytes,
which would replace the multi-kilobyte container with a fragment. Every write is
read back and verified, and a failed write restores the previous content.

### Response Shape

Relevant fields:

```json
{
  "five_hour": {
    "utilization": 37.0,
    "resets_at": "2026-02-08T04:59:59.000000+00:00"
  },
  "seven_day": {
    "utilization": 26.0,
    "resets_at": "2026-02-12T14:59:59.771647+00:00"
  },
  "seven_day_opus": null,
  "seven_day_sonnet": {
    "utilization": 1.0,
    "resets_at": "2026-02-13T20:59:59.771655+00:00"
  },
  "extra_usage": {
    "is_enabled": false,
    "monthly_limit": null,
    "used_credits": null,
    "utilization": null
  }
}
```

### Notes

- `utilization` is already a percent.
- `resets_at` is a timestamp string.
- `extra_usage` is additional/overage usage, not a normal reset quota bucket.
  It is only mapped when Claude reports it as enabled or returns concrete
  extra usage accounting fields.
- Claude Code statusline/hook payloads have had inconsistent availability for
  rate limit data, so the direct OAuth usage endpoint is preferred.

## GitHub Copilot

### Endpoints

```text
gh api /copilot_internal/user
gh api /users/<login>/settings/billing/ai_credit/usage?year=<yyyy>&month=<m>
```

The provider prefers `gh api`, keeping normal authentication delegated to
GitHub CLI. If the user request fails, it reads Pi's `github-copilot` OAuth
entry and calls the same GitHub REST endpoints directly.

### Credential Sources

- logged-in GitHub CLI session from `gh auth login` (preferred)
- configured Pi `auth_file`
- `${PI_CODING_AGENT_DIR:-~/.pi/agent}/auth.json`

Pi stores both a short-lived Copilot inference proxy token in `access` and the
GitHub OAuth token in `refresh`. Quota polling intentionally uses `refresh` for
GitHub REST; it does not use or refresh the inference proxy token. Pi credentials
with `enterpriseUrl` are never sent to public `api.github.com`; GitHub Enterprise
accounts require the preferred `gh` path so host routing remains delegated to
GitHub CLI.

### Response Shape

Relevant fields from `/copilot_internal/user`:

```json
{
  "login": "octocat",
  "access_type_sku": "max_monthly_subscriber_quota",
  "copilot_plan": "individual_max",
  "quota_reset_date_utc": "2026-07-01T00:00:00.000Z",
  "token_based_billing": true,
  "quota_snapshots": {
    "premium_interactions": {
      "has_quota": true,
      "entitlement": 20000,
      "remaining": 15000,
      "percent_remaining": 75,
      "unlimited": false
    },
    "chat": {
      "has_quota": true,
      "unlimited": true
    }
  }
}
```

Relevant fields from GitHub AI Credits usage:

```json
{
  "usageItems": [
    {
      "product": "Copilot AI Credits",
      "sku": "AI Credit",
      "model": "GPT-5",
      "unitType": "ai-credits",
      "grossQuantity": 2000,
      "grossAmount": 20,
      "discountQuantity": 2000,
      "discountAmount": 20,
      "netQuantity": 0,
      "netAmount": 0
    }
  ]
}
```

### Notes

- `/copilot_internal/user` is not a stable public REST API and may change.
- GitHub's AI Credits usage endpoint is documented, but access still depends on
  the logged-in GitHub account and permissions.
- `token-burn` maps known individual plan allowances to a normalized monthly
  `ai_credits` window: Pro 1500, Pro+ 7000, Max 20000.
- The provider also preserves locally returned subscription/quota metadata such
  as `copilot_plan`, `access_type_sku`, and per-window `entitlement`,
  `remaining`, `percent_remaining`, and `unlimited` flags. These are stored as
  raw diagnostic metadata when raw storage/output is enabled; they are not
  guessed from pricing pages.
- The `ai_credits` window tracks included credit consumption from
  `grossQuantity`. `netQuantity` and `netAmount` represent additional billable
  usage after included credits or discounts.
- Chat and completions may be reported as unlimited. Those windows are kept at
  `0%` used when no finite entitlement is available.
- `has_quota: false` on a quota snapshot is GitHub's own "blocked, no quota
  left" signal. It is surfaced as a 100%-used, `limit_reached` window rather
  than dropped, and it caps the `ai_credits` window at 100% used even when the
  hardcoded allowance table would otherwise compute lower usage.
- Billing usage failures are recorded as provider raw metadata, but do not block
  live quota windows from `/copilot_internal/user`.
- Pi per-request and session token counters are not read. They describe local
  inference calls, not provider-reported account subscription quota.

## xAI/Grok Subscription (Experimental)

### Endpoints

```text
GET https://cli-chat-proxy.grok.com/v1/user
GET https://cli-chat-proxy.grok.com/v1/billing?format=credits
```

These are undocumented Grok CLI proxy endpoints, not supported xAI public APIs.
The provider requests identity first, uses the returned `userId` only as a
transient header for billing, and never stores it.

### Headers

```text
Authorization: Bearer <pi_xai_oauth_access_token>
X-XAI-Token-Auth: xai-grok-cli
x-grok-client-version: <reviewed_semver>
x-grok-client-mode: headless
x-userid: <transient_user_id> # billing request only
```

Redirects are rejected and response bodies are bounded. Contract changes may
break this provider without notice.

### Credential Source and Refresh

- configured `auth_file`
- `${PI_CODING_AGENT_DIR}/auth.json`
- `~/.pi/agent/auth.json`

Only Pi's `xai` credential with `type = "oauth"` is accepted. Run `/login xai`
in Pi and choose **Use a subscription**. API-key credentials and `XAI_API_KEY`
are intentionally rejected because xAI API billing is separate from Grok/X
subscription usage.

Access tokens are refreshed proactively at Pi's stored expiry and once after an
HTTP 401/403. Refresh uses Pi's xAI OAuth client and existing refresh token.
`invalid_state` and `invalid_grant` are reported as auth-expired and tell the
operator to run `/login xai`; other `400` responses stay transient so a bad
client id is not diagnosed as a dead login.

```text
POST https://auth.x.ai/oauth2/token
Content-Type: application/x-www-form-urlencoded

grant_type=refresh_token
client_id=b1a00492-073a-47ea-816f-4c329264a828
refresh_token=<pi_refresh_token>
```

The refreshed credential replaces only the `xai` fields in Pi's `auth.json`.
Existing auth symlinks are canonicalized before locking. Writes preserve
unrelated providers and unknown fields, use mode `0600`, and share Pi's
`auth.json.lock` proper-lockfile convention. Lock acquisition is bounded;
heartbeats use the owned directory descriptor, and detected ownership loss
cancels refresh before persistence. A refresh
token omitted by xAI is preserved, matching Pi.

### Response Shape

Relevant current fields:

```json
{
  "subscriptionTier": "supergrok",
  "onDemandEnabled": true,
  "config": {
    "creditUsagePercent": 25,
    "currentPeriod": {
      "type": "USAGE_PERIOD_TYPE_WEEKLY",
      "start": "2026-07-29T13:00:00Z",
      "end": "2026-08-05T13:00:00Z"
    },
    "isUnifiedBillingUser": true,
    "onDemandCap": { "val": 1000 },
    "onDemandUsed": { "val": 250 },
    "prepaidBalance": { "val": 500 }
  }
}
```

An explicitly weekly current period maps to `weekly`; an explicitly monthly
period maps to `monthly`. Modern responses with an absent or unknown period type
use neutral `quota`. Only verified legacy responses with `used`, `monthlyLimit`,
and `billingPeriodEnd` default to `monthly`. After a period reset the proxy may
omit `creditUsagePercent` until the account spends; that is mapped as 0% when
`currentPeriod` is present, not as an invalid response. Currency wrappers are
integer cents and are kept only as whitelisted diagnostic metadata.

## Z.AI (GLM Coding Plan)

### Endpoints

```text
GET https://api.z.ai/api/monitor/usage/quota/limit        # global region
GET https://open.bigmodel.cn/api/monitor/usage/quota/limit # China region
```

This monitor endpoint is undocumented and community reverse-engineered (it is
the same call the Z.AI console dashboard makes). Contract changes may break
this provider without notice. The `zai` provider id targets the global region
and Pi's `zai` credential; the `zai-coding-cn` provider id (aliases `zhipuai`,
`zai-cn`) targets `open.bigmodel.cn` and Pi's `zai-coding-cn` credential. The
regional keys are not interchangeable.

### Headers

```text
Authorization: <pi_zai_api_key> # raw key, no Bearer prefix
Accept: application/json
```

The dashboard XHR sends the raw key without a `Bearer` prefix; the endpoint
also accepts `Bearer`. `token-burn` sends the raw form. Redirects are rejected
and response bodies are bounded to 64 KiB.

### Credential Source

- configured `auth_file`
- `${PI_CODING_AGENT_DIR}/auth.json`
- `~/.pi/agent/auth.json`

Only Pi's `zai` (or `zai-coding-cn`) credential with `type = "api_key"` and a
non-empty `key` is accepted. Run `/login zai` in Pi to save the key.
`token-burn` never writes to Pi's `auth.json` for this provider; API keys do
not refresh.

### Response Shape

Observed current shape (undocumented; unknown fields are tolerated):

```json
{
  "code": 200,
  "msg": "Operation successful",
  "success": true,
  "data": {
    "level": "lite",
    "limits": [
      {"type":"CREDIT_LIMIT","unit":3,"number":5,"usage":2000,"currentValue":3,"remaining":1996,"percentage":1,"nextResetTime":1789339283092},
      {"type":"CREDIT_LIMIT","unit":6,"number":1,"usage":10000,"currentValue":3,"remaining":9996,"percentage":1,"nextResetTime":1789925840983}
    ]
  }
}
```

- `(unit=3, number=5)` is the rolling 5-hour window; `(unit=6, number=1)` is
  the weekly window. Z.AI anchors these to subscription start, so
  `nextResetTime` (unix milliseconds) is the authoritative reset instant.
- Older deployments report token buckets as `type: "TOKENS_LIMIT"` with
  `percentage` and `total`; newer deployments report credit buckets as
  `type: "CREDIT_LIMIT"` with a credit cap (`usage`), consumed credits
  (`currentValue`), and `remaining`. Both are supported.
- `CREDIT_LIMIT` `percentage` values are rounded up to integers
  (`3/2000` reports as `1`). When the cap and consumed credits are present,
  `token-burn` computes the exact ratio instead and keeps the reported value
  only as diagnostic metadata.
- `type: "TIME_LIMIT"` is the monthly MCP-tool bucket and is surfaced as an
  additional `mcp_monthly` window when present.
- `data.level` becomes the plan label (`lite`, `pro`, ...). `success: false`
  means no active coding package and is reported as an invalid response, not
  as empty usage.
- Per-bucket diagnostics (type, unit, credit cap/used/remaining, reported
  percentage, reset time) are stored as raw metadata. The API key itself is
  never stored.

## Subscription Metadata

`token-burn` only records plan labels that are present in provider-owned live
responses or vendor-owned local state:

- Codex currently exposes `plan_type` through `wham/usage`.
- GitHub Copilot exposes `copilot_plan`, `access_type_sku`, and quota
  entitlements through `/copilot_internal/user`.
- Claude Code's OAuth usage endpoint currently exposes usage buckets and reset
  times, but no verified plan label.
- Google Antigravity exposes a verified subscription label (`paidTier.name`,
  e.g. `Google AI Pro`) through `loadCodeAssist`.
- xAI/Grok exposes `subscriptionTier` when present in its experimental billing
  response.
- Z.AI exposes `data.level` (`lite`, `pro`, ...) from the monitor quota
  response.

## Google Antigravity

### Endpoint

```text
POST https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist
POST https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist
POST https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary
POST https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary
POST https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels
POST https://cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels
```

`token-burn` first calls `loadCodeAssist` to resolve the account's Cloud
project ID (`cloudaicompanionProject`) and plan (`paidTier.name`), then calls
`retrieveUserQuotaSummary` with that project ID for the real per-tier
five-hour and weekly windows. `fetchAvailableModels` is kept only as a
fallback for accounts/builds where the quota-summary endpoint isn't
available — see Notes below for why it isn't trusted as the primary source.

### Headers

```text
Authorization: Bearer <google_oauth_access_token>
Content-Type: application/json
Accept: application/json
User-Agent: antigravity/cli/<version>
X-Aicode-Account-Track: consumer   # sent for consumer / unified consumer logins
```

Set `antigravity_cli_version = "1.5.32"` in an Antigravity `[[accounts]]` entry
to override the default `1.5.32` CLI version in `User-Agent`. The CLI surface
prefix (`antigravity/cli/<version>`) is required: bare `antigravity` or IDE
version strings omit the Gemini 4 `Gemini Models` quota group from
`retrieveUserQuotaSummary` and return only `Claude and GPT models`.

### Credential Sources

- Antigravity VS Code-compatible state database:
  `~/Library/Application Support/Antigravity IDE/User/globalStorage/state.vscdb`
- Antigravity app state database:
  `~/Library/Application Support/Antigravity/User/globalStorage/state.vscdb`
- Antigravity CLI token file:
  `~/.gemini/antigravity-cli/antigravity-oauth-token`
- macOS Keychain items used by `agy`: service `gemini`, account
  `antigravity-unified` (current unified login) and account `antigravity`
  (legacy login)

`token-burn` does not start a Google OAuth login flow and does not write back to
Antigravity's state database or Keychain item. If the stored access token has
expired and OAuth client credentials are supplied via environment, it uses the
existing vendor refresh token to mint a short-lived access token through
Google's OAuth token endpoint, then stores only that access token in
token-burn's own XDG cache.

### State Database Token Shape

Antigravity stores OAuth state in `ItemTable` under key
`antigravityUnifiedStateSync.oauthToken`. The value is a double-wrapped base64
protobuf envelope with a sentinel string:

```text
oauthTokenInfoSentinelKey
```

The final `OAuthTokenInfo` protobuf includes an access token, refresh token, and
expiry timestamp. `token-burn` uses the refresh token only reactively when the
access token is expired or rejected.

### Token Refresh

```text
POST https://oauth2.googleapis.com/token
Content-Type: application/x-www-form-urlencoded

client_id=${TOKEN_BURN_ANTIGRAVITY_OAUTH_CLIENT_ID}
client_secret=${TOKEN_BURN_ANTIGRAVITY_OAUTH_CLIENT_SECRET}
refresh_token=<refresh_token>
grant_type=refresh_token
```

The refreshed access token is cached at:

```text
${XDG_CACHE_HOME:-~/.cache}/token-burn/antigravity-auth.json
```

#### Configuring refresh credentials

Google does not publish the Antigravity OAuth client, but it is a public
CLI client whose ID and secret ship inside every `agy` binary and are
widely mirrored in community tooling. They are not user credentials.

To extract them from a local `agy` install (values below are yours to
keep out of commits and logs):

```sh
strings ~/.local/bin/agy | grep -oE '[0-9]{8,}-[a-z0-9]+\.apps\.googleusercontent\.com'
strings ~/.local/bin/agy | grep -oE 'GOCSPX-[A-Za-z0-9_-]+'
```

Two caveats: the binary contains more than one client ID — unified logins
(`account="antigravity-unified"`, `"unified": true`) use a different OAuth
client ID than older legacy logins (`account="antigravity"`), matching the
`aud` claim of the `id_token` — and Go binaries concatenate adjacent string
constants, so the secret must be cut to its real length (35 `GOCSPX-…`
characters in current builds) before use. A one-off
`grant_type=refresh_token` round-trip against
`https://oauth2.googleapis.com/token` confirms the pair; Google does not
rotate the vendor refresh token on use. When transitioning between legacy and
unified logins, `TOKEN_BURN_ANTIGRAVITY_UNIFIED_OAUTH_CLIENT_ID` and
`TOKEN_BURN_ANTIGRAVITY_UNIFIED_OAUTH_CLIENT_SECRET` can also be set alongside
`TOKEN_BURN_ANTIGRAVITY_OAUTH_CLIENT_ID` / `_SECRET`.

Note on SSH sessions: `agy` disables macOS Keychain access whenever
`SSH_CONNECTION` is set and falls back to file storage, and SSH background
sessions typically cannot read a locked macOS login Keychain (`security` exit
code 36). Run interactive `agy` logins in the local macOS session (where the
LaunchAgent daemon also runs).

Put the values in `config.toml`. The daemon and runtime commands read
`[service.env]` at startup, before building providers. Existing process
environment variables take precedence, including empty values. The service
unit no longer carries these values; keep the config file mode 0600:

```toml
[service.env]
TOKEN_BURN_ANTIGRAVITY_OAUTH_CLIENT_ID = "…"
TOKEN_BURN_ANTIGRAVITY_OAUTH_CLIENT_SECRET = "…"
```

Restart the service after changing the config — a running daemon does not
reload these values. Re-run `token-burn install` once to remove any values
embedded by older versions; install rewrites the whole plist/unit and keeps
it mode 0600. At startup the daemon warns, without printing values, if a
config containing `[service.env]` is group/world readable. With credentials
in place, token-burn bridges the gaps in which neither the IDE nor `agy`
refreshes the shared token file. These endpoints and the embedded client
are undocumented and may break without notice.

### Response Shape

Relevant fields from `loadCodeAssist`:

```json
{
  "cloudaicompanionProject": "round-yew-rtd9f",
  "currentTier": { "id": "free-tier" },
  "paidTier": { "id": "g1-pro-tier", "name": "Google AI Pro" }
}
```

Relevant fields from `retrieveUserQuotaSummary` (request body
`{"project": "<cloudaicompanionProject>"}`):

```json
{
  "groups": [
    {
      "displayName": "Gemini Models",
      "description": "Models within this group: Gemini Flash, Gemini Pro",
      "buckets": [
        {
          "bucketId": "gemini-weekly",
          "window": "weekly",
          "resetTime": "2026-08-29T13:49:38Z",
          "description": "You have hit your 5-hour limit, so the weekly limit does not currently apply.",
          "remainingFraction": 0.5140309
        },
        {
          "bucketId": "gemini-5h",
          "window": "5h",
          "resetTime": "2026-08-23T12:06:27Z",
          "description": "You have hit your 5-hour limit, it will refresh in 2 hours, 22 minutes.",
          "remainingFraction": 0
        }
      ]
    },
    {
      "displayName": "Claude and GPT models",
      "description": "Models within this group: Claude Opus, Claude Sonnet, GPT-OSS",
      "buckets": [
        { "bucketId": "3p-weekly", "window": "weekly", "resetTime": "2026-08-30T09:44:05Z", "remainingFraction": 1 },
        { "bucketId": "3p-5h", "window": "5h", "resetTime": "2026-08-23T14:44:05Z", "remainingFraction": 1 }
      ]
    }
  ]
}
```

Relevant fields from the legacy `fetchAvailableModels` fallback:

```json
{
  "models": {
    "gemini-3-pro": {
      "displayName": "Gemini 3 Pro",
      "model": "gemini-3-pro",
      "quotaInfo": {
        "remainingFraction": 0.8,
        "resetTime": "2026-06-26T10:00:00Z"
      }
    }
  }
}
```

### Notes

- Antigravity quota is fraction-based. `used_percent = 100 -
  remainingFraction * 100`.
- `token-burn` maps each `retrieveUserQuotaSummary` group to a pool
  (`gemini` or `claude_and_gpt` — matched by `displayName`) and each bucket to
  a window: the `5h` bucket keeps the bare pool name (`gemini`,
  `claude_and_gpt`) for continuity with prior history, and the `weekly`
  bucket gets a `_weekly` suffix (`gemini_weekly`, `claude_and_gpt_weekly`).
  Each bucket's human-readable `description` is stored as
  `<window>_status` raw diagnostic metadata.
- **Why not `fetchAvailableModels` alone**: it only reports a coarse
  per-model fraction with no weekly data, and once a pool is actually
  blocked it tends to stop reporting real fractions for that pool's models
  (`remainingFraction: null`) rather than reporting them as exhausted —
  confirmed against a real "Individual quota reached" block, where every
  model in the blocked pool went to `null` except a few untouched/preview
  models that reported a flat, misleadingly full `1.0` with a `resetTime`
  that kept sliding to "now + 5h" on every poll instead of counting down to
  a fixed point. `retrieveUserQuotaSummary` reported the same block
  correctly: `gemini-5h` at `remainingFraction: 0` with a real, fixed
  `resetTime` and the exact human-readable reason. Two independent
  reference implementations ([OpenUsage](https://github.com/robinebers/openusage/blob/main/docs/providers/antigravity.md),
  [CodexBar](https://github.com/steipete/CodexBar/blob/main/docs/antigravity.md))
  document this exact "all-100%, sliding reset" pattern as a known,
  named failure mode of the legacy endpoint.
- Internal, hidden, and known legacy Gemini 2.5/placeholder model rows are
  ignored in the `fetchAvailableModels` fallback path.
- The local Antigravity/`agy` language-server exposes the same
  `RetrieveUserQuotaSummary` payload over a local HTTPS port while the app or
  CLI process is running. `token-burn` intentionally stays process-free and
  calls the remote Cloud Code copy of the same endpoint instead, so no local
  process discovery or port scanning is required.

## Claude Platform (Console prepaid credits)

Opt-in provider `claude-platform`, separate from the `claude` subscription provider.
Authentication is a manually imported Console `sessionKey` cookie, stored in
macOS Keychain or a configured private credentials file. No API-key fallback is
used: organization cost-report access does not confer Console billing access.

GET-only endpoints on `https://platform.claude.com`:

- `/api/organizations`: choose the only organization with capability `api`; if
  several exist, require an explicit `provider_account_id`.
- `/api/organizations/{uuid}/prepaid/credits`: total and grant balances. With an
  explicit organization ID, organization discovery is skipped.

The Console expects a browser-style User-Agent. Redirects are never followed,
response bodies are bounded to 1 MiB, and neither HTTP bodies nor JSON decoder
errors are included in diagnostics. HTTP 401/403 asks for a new Console session
and billing access; 429 uses normal daemon rate-limit handling. Attempts are
spaced by at least 15 minutes in the daemon, including failed attempts/restarts.

The total uses `balance.credits.amount_minor` and `balance.credits.exponent`,
falling back to top-level `amount` and exponent 2 for older payloads. Currency,
integer amounts, and exponent (0–4) are validated. `tranches` and `promo_tranches`
retain remaining/granted amounts, program, name, scope, and UTC expiry. Invalid
optional expiry dates remain unknown. Totals are not recomputed from grants;
expired/exhausted grants do not contribute to the displayed next expiry.

Reference implementation and endpoint notes:
https://github.com/steipete/CodexBar/blob/main/docs/claudeplatform.md

Verified live on 2026-10-21: organization discovery and prepaid balance are
accessible with a Console session. The same balance endpoint rejects API-key
and bearer authentication, even for a key that reads the Admin cost-report API.
