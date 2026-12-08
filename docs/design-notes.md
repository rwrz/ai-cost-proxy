# Design notes

Part of the [ai-cost-proxy](../README.md) documentation.

## Repository layout

```
cmd/server/            entrypoint: sink selection, routes, ordered graceful shutdown, `migrate` subcommand
internal/meter/        what a metered call is: Event, attribution (Meta, attrs), the Sink port, pricing a quantity
internal/auth/         caller keys bound to tenants, enforce/shadow modes, credential stripping
internal/relay/        the relay: per-provider ReverseProxy, attribution channels,
                       WebSocket hijack + RFC 6455 frame pump, socket draining, rewindable bodies
internal/extract/      usage extractors: SSE/JSON LLM, image, STT/TTS (HTTP and stream meters), billing hints
internal/pricing/      pricing.toml loader + cost math
internal/ledger/       meter.Sink → Postgres/CockroachDB (async, batched, failure-collapsing logs)
internal/forward/      meter.Sink → HTTP forwarder (sidecar mode)
internal/usage/        POST /v1/usage/events ingest, GET /v1/usage/summary
internal/console/      the operator console: server-rendered pages, SVG charts, live refresh
cmd/seed/              fictitious usage for a local console (never against a real ledger)
internal/infra/        pgx pool, schema-version check, SO_REUSEPORT listener, generated Bob models
db/migrations/         golang-migrate SQL, one operation per file, embedded in the binary
deploy/sidecar/        zero-downtime Docker deploy script + env template for the sidecar
deploy/grafana/        dashboard JSON + read-only DB role
docs/                  architecture deep dive, metering contract, image-gen notes, build-vs-buy survey
```

## Design decisions

**Build vs. buy.** I compared eleven gateways and observability products
([`docs/landscape.md`](landscape.md)). Each one failed at least one of two
hard requirements:

1. **Meter *our own* audio provider accounts over native WebSocket, per user.**
   No product did this. The closest option routed Deepgram to *its own* hosted
   instance, which means a new billing relationship rather than our account.
2. **Add no heavy infrastructure.** The products with a real per-user dashboard
   bring ClickHouse + Kafka with them.

What actually got built is small: usage extraction, a pricing engine, an
attribution contract and an audio WebSocket relay. Everything else is existing
infrastructure plus ideas borrowed from the field: Helicone's limit matrix,
Cloudflare's metadata-scoped spend limits, and LiteLLM's public price map as a
sync source.

**Go with the standard library.** The service uses `net/http` and `ServeMux`
with Go 1.22 routing, and no framework. A relay isn't RPC-shaped, and
`httputil.ReverseProxy` gives streaming for free.

**Bob on CockroachDB, generated from Postgres.** The ORM is Bob (typed query
DSL, no raw SQL in repositories). Bob's generator can't introspect CockroachDB
(`max(string[])` is rejected). The fix is to keep migrations in **portable DDL**,
generate the models from a throwaway Postgres (`make bobgen`), and run them on
CockroachDB. The bob library is pinned to the generator version.

**Migrations ship inside the binary.** `server migrate` runs in CI before each
deploy, with the same secrets as the service. At boot, the service compares the
schema version against what it expects and logs a loud error on mismatch. A
schema that lags behind the binary doesn't crash anything; it silently drops
every usage event, so the check has to say so out loud.

**Tenant scoping in the app, not Postgres RLS.** With a handful of tenants, RLS
would add complexity and CockroachDB-specific risk for little benefit.

## Lessons learned in production

Each of these bugs let the caller get a perfectly valid response **while
metering recorded nothing (or $0)**. That is the worst failure mode a cost
system can have, and each fix is pinned by a test.

- **Gzip.** Every real SDK sends `Accept-Encoding: gzip`. If the relay forwarded
  it, the provider gzipped the response, Go's transport didn't decompress it
  (Go only does that for a header *it* added), and the extractor tried to parse
  gzip as JSON. The relay now deletes `Accept-Encoding`, so its own transport
  owns compression. `curl` never sends that header, which is how the bug stayed
  hidden. (`TestMetersGzippedResponse`)
- **Responses API vs. Chat Completions.** The two APIs name the same counts
  differently (`input_tokens` vs `prompt_tokens`). Unmarshalling a Responses
  payload into the Chat struct *succeeds* with every field zero, which records
  a phantom free call. Counts are now read through pointers, so an unrecognised
  shape is **rejected rather than zeroed**.
- **Non-rewindable request bodies.** `ReverseProxy` builds its outbound request
  from the server request, whose `GetBody` is always nil, so Go can't retry it.
  Deepgram's long pre-recorded calls exposed both failure modes: an HTTP/2
  `GOAWAY` mid-request, and on HTTP/1.1 a stale keep-alive connection. Forcing
  HTTP/1.1 made it about 100× worse. Setting `GetBody` fixed the actual cause,
  and Go's transport now retries both transparently.
- **WebSockets ignored by graceful shutdown.** `Server.Shutdown` doesn't wait
  for hijacked connections, so every deploy cut every live conversation. The
  fix is the ordered drain [in How it works](how-it-works.md#zero-downtime-deploys-on-plain-docker).
- **Context dropped in consumer code.** A service that calls the AI with
  `context.Background()`, or keeps a long-lived context in a struct, silently
  loses per-user attribution. When onboarding a new module, check for this
  first.
- **The client-side estimate was wrong.** The voice agent's local cost
  calculator and the relay disagreed on exactly the sessions where TTS failed
  over to a backup voice. The estimate priced a voice that never spoke, and
  that's why principle #5 is *cost comes from what flows through the relay*.

## Roadmap

- **Phase 1 — LLM metering.** ✅ Relay, extraction, ledger, Go backend wired in.
- **Phase 2 — Audio over WebSocket.** ✅ Deepgram, ElevenLabs, Inworld meters,
  the sidecar, and the voice agent wired in.
- **Phase 2b — Image generation.** ✅ Token-billed image models with their own
  modality ([notes](image-generation.md)).
- **Phase 3 — Dashboard.** ✅ Grafana over the ledger, plus the tenant-scoped
  summary API for anything customer-facing.
- **Phase 4 — Limits.** 🗺️ A limit matrix `(tenant, subject, window, unit,
  threshold, mode)` budgeted in **USD** (tokens, characters and seconds aren't
  comparable), with Redis-wire counters on the hot path, and rolled out `off →
  shadow → enforce`. Voice is gated at **session start** in the app: refusing to
  *start* an over-budget call is better than cutting one off mid-sentence.
  Counters fail **open** on a cache outage, but events keep being written.
- **Phase 4b — Virtual keys.** 🗺️ Short-lived credentials minted per unit of
  work, encoding `(tenant, user, feature, module, entity)`. One credential then
  covers identity, upstream auth, budget subject and routing selector, and
  revoking it ends a session's access immediately. The path-segment channel is
  the seam: it would carry an opaque minted id the relay *resolves* instead of
  values it decodes, without any client changing where it puts the token.
- **Phase 5 — Routing, fallback, caching.** 🗺️ Rule-based LLM failover
  (straightforward before the first token, resend-and-discard mid-stream), and
  an exact-match cache for deterministic `temperature=0` calls. Mid-session
  WebSocket audio failover is deliberately *not* promised.
- **Observability.** 🗺️ Prometheus `/metrics`.

