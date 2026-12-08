# Integrating and running ai-cost-proxy

Part of the [ai-cost-proxy](../README.md) documentation.

## Consuming it

Integrating a service takes three steps:

1. Point the provider SDK's **base URL** at `https://<relay>/v1/relay/<provider>`.
2. Send a **relay key** (`X-Relay-Key`). The SDK still needs *some* API key
   value, but the relay discards it.
3. Add **attribution** with the `X-Usage-*` headers. All of them are optional
   and all are stripped before the provider sees the request.

| Header | Meaning |
|---|---|
| `X-Usage-User` | the end user the call is on behalf of (opaque string) |
| `X-Usage-Module` | which service/module made the call (`dictionary`, `voice`) |
| `X-Usage-Feature` | finer label within the module (`term_generation`) |
| `X-Usage-Entity-Type` / `X-Usage-Entity-Id` | the unit of work to sum calls under, e.g. (`session`, `abc123`) |
| `X-Usage-Model` | model id, **only** when the response won't name one (Whisper `verbose_json`, image generation) |
| `X-Usage-Request` | the request's parameters as JSON, minus binary payloads ([why](metering-contract.md)) |
| `X-Usage-Tenant` | only honoured when auth is disabled. Otherwise the key decides the tenant |

Identity is **opaque**. The relay stores strings and never imports a consumer's
types. One service, one attribution contract, any language.

### OpenAI (Python)

```python
import os
from openai import OpenAI

client = OpenAI(
    base_url="https://relay.example.com/v1/relay/openai/v1",
    api_key="unused",  # the relay injects the real key
    default_headers={
        "X-Relay-Key": os.environ["AI_RELAY_KEY"],
        "X-Usage-Module": "dictionary",
    },
)

client.responses.create(
    model="gpt-5-mini",
    input="Define 'ephemeral'.",
    extra_headers={"X-Usage-User": user_id, "X-Usage-Feature": "term_generation"},
)
```

For **Chat Completions streaming**, set
`stream_options={"include_usage": True}`. OpenAI only puts usage in the final
chunk when you ask for it. The Responses API always reports usage.

### Gemini (Go, `google.golang.org/genai`)

```go
client, _ := genai.NewClient(ctx, &genai.ClientConfig{
    Backend: genai.BackendGeminiAPI,
    APIKey:  "unused",
    HTTPOptions: genai.HTTPOptions{
        BaseURL: relayURL + "/v1/relay/gemini", // the SDK appends /v1beta/models/…
        Headers: http.Header{
            "X-Relay-Key":     {relayKey},
            "X-Usage-Module":  {"agents"},
            "X-Usage-User":    {userID},
        },
    },
})
```

In the Go backend this lives in an `http.RoundTripper` that stamps `X-Usage-*`
from the request `context.Context`. Existing call sites stay unchanged, and an
unset `AI_RELAY_URL` keeps the old direct-to-provider behaviour, so rollout is
opt-in per environment.

### Anthropic (Go, `anthropic-sdk-go/v2`)

```go
client := anthropic.NewClient(
    option.WithBaseURL(relayURL + "/v1/relay/anthropic"), // the SDK appends /v1/messages
    option.WithAPIKey("unused"),                           // replaced by the relay's key
    option.WithHeader("X-Relay-Key", relayKey),
    option.WithHeader("X-Usage-Module", "reader"),
)
```

`anthropic-version` and `anthropic-beta` pass through as the SDK sets them.
Streaming and non-streaming calls are both metered; `count_tokens` is free and
is not recorded. A 429 or 529 (overloaded) reaches the caller as Anthropic sent
it, without `X-Relay-Error`, so the SDK's own retries still apply.

### Deepgram live transcription (WebSocket)

WebSocket clients that can't set headers put the same values in the URL:

```
wss://relay.example.com/v1/relay/deepgram/v1/listen?model=nova-3&relay_key=…&usage_user=u-42&usage_entity_type=session&usage_entity_id=s-9
```

or, for SDKs that append their own `?…`, as a path segment:

```python
segment = "~" + base64.urlsafe_b64encode(urlencode({
    "relay_key": key, "usage_user": "u-42",
    "usage_entity_type": "session", "usage_entity_id": "s-9",
}).encode()).rstrip(b"=").decode()

base_url = f"wss://relay.example.com/v1/relay/deepgram/{segment}"
```

> **Inworld** is the exception to the `/v1/relay/<provider>` prefix. Its SDK
> joins paths with a leading slash, which throws away any base-URL path, so the
> relay serves Inworld's own `/tts/…` paths at its root.

### Reporting usage that can't be relayed

Some spend never passes through the relay, for example a webhook-delivered
async transcription. For those, a consumer can **report quantities** (never
dollars):

```bash
curl -X POST https://relay.example.com/v1/usage/events \
  -H "X-Relay-Key: $AI_RELAY_KEY" -H "Content-Type: application/json" \
  -d '{"events":[{
        "client_event_id":"evt-1",
        "user":"user-42","feature":"live_transcription","module":"voice",
        "provider":"deepgram","model":"nova-3","modality":"stt",
        "audio_seconds":95.5,"occurred_at":"2026-11-13T12:01:00Z"}]}'
# → {"accepted":1,"rejected":0}
```

The centre prices the event. Reported rows are stored as `source=reported`, so
they can't be confused with measured rows when reconciling against an invoice.
A batch is never all-or-nothing: one malformed row is rejected, and the rest
are kept.

### Reading spend

```bash
curl "https://relay.example.com/v1/usage/summary?group_by=modality&from=2026-11-01T00:00:00Z" \
  -H "X-Relay-Key: $AI_RELAY_KEY"
```

```json
{
  "tenant": "demo",
  "group_by": "modality",
  "total":  { "calls": 2, "unpriced_calls": 0, "input_tokens": 1200, "output_tokens": 300, "cost_usd": 0.00805 },
  "groups": [
    { "key": "stt", "calls": 1, "cost_usd": 0.00769 },
    { "key": "llm", "calls": 1, "input_tokens": 1200, "output_tokens": 300, "cost_usd": 0.00036 }
  ]
}
```

`group_by` ∈ `user | feature | module | model | provider | modality`, with an
optional `user=` filter. **The key decides the tenant.** There is no way to ask
for another tenant's numbers. `unpriced_calls` is always reported, because a
non-zero count means `cost_usd` is an underestimate.

The full consumer contract, including `X-Usage-Request` billing hints and what
is measured vs. inferred per provider, is in
[`docs/metering-contract.md`](metering-contract.md).

### The operator console

The binary serves its own console for the people who run the relay: no Grafana,
no data-source agent, no second database credential. It opens on a separate
address (`CONSOLE_ADDR`), behind one operator password (`CONSOLE_PASSWORD`, HTTP
basic auth, user `admin`), so exposing it is a routing decision and never an
accident of the relay port. Tenants never see it: they are service accounts.

- **Overview.** Today's spend as a running meter, with its pace against yesterday
  and a typical day, the last hour, the month so far and where it is heading.
  Below: the chosen window, split by any dimension or attribute, what moved
  against the window before, the latest calls as they are metered, and the top
  tenants, modules, providers and models.
- **Explore.** Group by tenant, module, feature, provider, model, modality,
  entity type, user or any `attrs` key, with CSV export.
- **Entities.** Cost per conversation, session or document: mean, median, p90,
  and the most expensive ones.
- **Models and prices.** Unpriced models first, volume in each model's billing
  unit, and the price table with scheduled changes.
- **Status.** Version, schema, retention, providers with a credential, tenants
  with a key.

It refreshes itself (every 10 s to 5 min, or paused), stops while the tab is
hidden, and works on a phone. Days are cut in `CONSOLE_TIMEZONE`. Grafana keeps
working from `deploy/grafana/` for anyone who prefers it.

To look at it with fictitious data:

```bash
export SEED_DB_URL=postgresql://…@localhost/…   # an empty ledger, migrated
go run ./cmd/seed -days 45     # 45 days of made-up usage, source='seed'
go run ./cmd/seed -days 0 -follow &   # keep writing calls, so the meter moves
DB_URL=$SEED_DB_URL CONSOLE_ADDR=127.0.0.1:8898 CONSOLE_PASSWORD=dev go run ./cmd/server
```

The seed reads `-db` or `SEED_DB_URL`, never the relay's `DB_URL`, and refuses
a host other than localhost or a unix socket unless given `-not-production`.
It refuses a ledger that holds any real row, checks again before every batch
it writes with `-follow` (and stops when one appears), and `-wipe` removes only
what it wrote, whatever else is there.

The console reads through a pool of its own, at most 3 connections from the
same `DB_URL`, so a slow page or a tab left refreshing never holds a
connection the ledger writer needs. It refuses to start (and logs why) when
`CONSOLE_ADDR` shares a port with `LISTEN_ADDR` or `HEALTH_ADDR`, and
`CONSOLE_TIMEZONE` must name a zone (`Local` is refused, since the database
knows no zone by that name).

Migration 017 adds an index on `occurred_at` for the console. On Postgres it is
a plain `CREATE INDEX`, which blocks inserts into `usage_events` while it builds:
on a large ledger, run `server migrate up` in a quiet hour. CockroachDB builds the index
online.

## Security model

The relay holds every provider's real API key. Exposed without auth, it would
be an **open proxy to paid AI accounts**. So:

- **Callers authenticate with relay keys**: `RELAY_AUTH_KEYS="key:tenant,…"`.
  Comparison is constant-time. Each key is **bound to a tenant**, and the
  bound tenant overrides any tenant the caller claims. A leaked key can only
  ever book spend against its own tenant.
- **The relay's credential travels in its own channel** (`X-Relay-Key`), never
  in the provider's credential slot. Providers disagree about where a key
  lives, and borrowing their slot would need custom logic per provider, plus a
  scheme that might not work for the next provider at all.
- **Everything the relay understands is stripped** before forwarding: the relay
  key, `X-Usage-*`, and the caller's own provider credentials.
- **`shadow` mode for rollout.** Turning auth on is dangerous in a way that's
  easy to miss. The relay sits *in the request path*, so a consumer that hasn't
  been redeployed with a key doesn't just go unmetered; its AI calls fail. In
  shadow mode, keys are checked and every unauthenticated caller is logged by
  name, but nobody is rejected. You roll keys out, wait for the warnings to
  stop, and then switch to `enforce` (the default). This order exists because
  of a real incident in staging.
- **The read API fails closed.** `/v1/usage/summary` refuses to serve at all
  without a keyring, rather than defaulting to "everyone can read everything".
- **Errors are deliberately terse.** "No credential" and "wrong credential" look
  the same to the caller.

## Run it locally

Requirements: Go 1.26+, Docker.

```bash
make up         # single-node CockroachDB in Docker, creates the database
make migrate    # applies the embedded migrations (server migrate up)

export RELAY_AUTH_KEYS="dev-key:demo"
export OPENAI_API_KEY=sk-...        # any provider keys you have; others are refused, not forwarded empty
make run        # relay on :8899, ledger → local CockroachDB
```

Then:

```bash
curl localhost:8899/healthz                                    # ok

# a real relayed call (needs OPENAI_API_KEY)
curl localhost:8899/v1/relay/openai/v1/responses \
  -H "X-Relay-Key: dev-key" -H "X-Usage-User: user-42" -H "Content-Type: application/json" \
  -d '{"model":"gpt-5-mini","input":"Say hi"}'

# or report usage without any provider key at all
curl -X POST localhost:8899/v1/usage/events -H "X-Relay-Key: dev-key" \
  -d '{"events":[{"client_event_id":"e1","user":"user-42","provider":"openai","model":"gpt-4o-mini","modality":"llm","input_tokens":1200,"output_tokens":300,"occurred_at":"2026-11-13T12:00:00Z"}]}'

curl "localhost:8899/v1/usage/summary?group_by=user" -H "X-Relay-Key: dev-key"
make usage      # tail the ledger directly
```

> **Verify metering with a real SDK, not `curl`.** `curl` doesn't request gzip
> and doesn't reuse keep-alive connections. Two of the silent-metering bugs
> described [in the design notes](design-notes.md#lessons-learned-in-production) were invisible to `curl`
> and showed up immediately with the official SDKs.

Other targets: `make test`, `make build-linux` (cross-compiles to catch
platform-specific code such as `SO_REUSEPORT`), `make bobgen`, `make down`.

## Configuration

| Variable | Default | Mode | Purpose |
|---|---|---|---|
| `LISTEN_ADDR` | `:8080` | all | main listener. Sidecars **must** bind `127.0.0.1:…` |
| `PRICING_PATH` | `pricing.toml` | all | rate table |
| `RELAY_AUTH_KEYS` | — | all | `key:tenant,key:tenant`. Empty = unauthenticated (logged loudly) |
| `RELAY_AUTH_MODE` | `enforce` | all | `enforce` or `shadow` |
| `OPENAI_API_KEY`, `GOOGLE_API_KEY`, `ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY`, `DEEPGRAM_API_KEY`, `ELEVENLABS_API_KEY`, `INWORLD_API_KEY` | — | all | real provider credentials. An absent key means that provider refuses requests |
| `DB_URL` | — | centre | Postgres 16+ or CockroachDB DSN; `server migrate` asks the server which one it is and picks the matching driver. Or `DB_HOST`/`DB_PORT`/`DB_USER`/`DB_PASSWORD`/`DB_NAME`/`DB_SSLMODE` |
| `RELAY_REPORT_URL`, `RELAY_REPORT_KEY` | — | sidecar | centre to forward to, and the key to present there |
| `SHUTDOWN_GRACE` | `30s` | all | total time shutdown waits for in-flight HTTP requests and live WebSockets; keep the orchestrator's stop timeout above it |
| `LISTEN_REUSE_PORT` | `false` | sidecar | `SO_REUSEPORT` for zero-downtime handover |
| `HEALTH_ADDR` | — | sidecar | private per-instance health listener |
| `LEDGER_RETENTION_DAYS` | `0` (keep all) | centre | delete `usage_events` rows older than this many days, once at boot and daily, in batches of 1000 |
| `RELAY_TARGET_<PROVIDER>` | — | all | override a provider's base URL (`RELAY_TARGET_GEMINI=http://fake:8080`), for end-to-end tests against a fake provider. Logged loudly; an unknown provider name refuses to boot |
| `CONSOLE_ADDR` | — | centre | address of the operator console; empty disables it. Needs `DB_URL` |
| `CONSOLE_PASSWORD` | — | centre | the console's password (basic auth, user `admin`). The console does not start without one |
| `CONSOLE_TIMEZONE` | `UTC` | centre | zone the console cuts days and hours in, e.g. `America/Sao_Paulo` |

In Kubernetes, secrets arrive as mounted `.env` bundles
(`internal/config/secrets.go`), and real environment variables take precedence.

