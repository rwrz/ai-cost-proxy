# How ai-cost-proxy works

Part of the [ai-cost-proxy](../README.md) documentation.

## The problem

A product that uses several AI providers ends up with AI spend spread across
many invoices, and none of them can say **who** the money was spent on:

- **Text LLMs**: OpenAI (Chat Completions *and* the newer Responses API),
  Google Gemini, Anthropic (Messages API), OpenRouter.
- **Speech-to-text**: Deepgram (live WebSocket and pre-recorded), OpenAI
  Whisper / gpt-4o-transcribe, ElevenLabs Scribe.
- **Text-to-speech**: Inworld, ElevenLabs, Deepgram Aura.
- **Image generation**: Gemini image models, gpt-image-1.

Each provider bills in its own unit (tokens, characters, seconds of audio, image
tokens), reports usage in its own format, and invoices monthly per *account*.
None of that answers the questions a product team actually asks:

- *How much did **this user** cost us this month?*
- *Which **feature** is driving the bill: transcription or report generation?*
- *What does one **voice coaching session** cost end to end (STT + LLM + TTS)?*
- *Can we put a **budget** on a free-tier user?*

Before this project, the Go backend computed token usage on every call and threw
it away. The voice agent estimated per-session cost locally from SDK metrics,
which turned out to be wrong in the ways described below.

## The idea: measure, don't estimate

The core design choice is to put a **transparent relay** in the request path
instead of asking each service to report its own costs.

```
   service ──► provider            before: cost is whatever the service thinks it was
   service ──► relay ──► provider  after:  cost is read from the provider's own response
```

A relay sees the provider's own bytes: the `usage` object at the end of an
OpenAI stream, Gemini's `usageMetadata`, Deepgram's `metadata.duration`, and
the text actually sent to a TTS socket. That is the only way to *know* what a
call cost rather than *be told*. It also gives one choke point to hold the real
provider credentials, attribute spend, and (later) enforce budgets.

Three principles keep the relay small:

1. **Transparent relay, not a universal gateway.** Each provider's *native*
   protocol passes through untouched, and the relay only *observes* it. No
   translation into a unified schema. That is the LiteLLM/Portkey-scale
   problem this project deliberately avoids. It supports the providers that
   are actually used and adds new ones on demand.
2. **Metering is off the response path.** Extraction runs as a tee on the stream,
   pricing and persistence are asynchronous, and every metering failure degrades
   *metering*, never the call. A voice session must not stutter because a
   database is slow.
3. **Best-effort accuracy, honestly labelled.** Provider invoices stay the
   monthly ground truth. The system never treats an unknown price as free
   (`cost_known=false`), and it never mixes *measured* rows with *reported*
   ones (the `source` column).

## What is built, what is planned

| Capability | Status |
|---|---|
| HTTP + SSE relay for OpenAI, Gemini, Anthropic, OpenRouter, Deepgram, ElevenLabs, Inworld | ✅ Built |
| WebSocket relay with live usage metering (Deepgram STT/TTS, ElevenLabs, Inworld) | ✅ Built |
| Usage extraction: LLM tokens (incl. cached, reasoning), STT seconds, TTS characters, image tokens | ✅ Built |
| Pricing engine (`pricing.toml`): tokens, characters, audio seconds/minutes/hours, surcharges | ✅ Built |
| Attribution: tenant / user / feature / module / entity (e.g. a session) | ✅ Built |
| Caller authentication: per-consumer keys bound to a tenant, `shadow` → `enforce` rollout | ✅ Built |
| Append-only ledger in CockroachDB (async batched writer) | ✅ Built |
| Reported-usage ingest `POST /v1/usage/events` (idempotent) | ✅ Built |
| **Sidecar mode**: relay next to a latency-sensitive consumer, forwarding priced usage | ✅ Built |
| Zero-downtime deploys: `SO_REUSEPORT` + WebSocket draining | ✅ Built |
| Tenant-scoped spend API `GET /v1/usage/summary` | ✅ Built |
| Grafana dashboard over the ledger | ✅ Built |
| Embedded migrations (`server migrate`), run by CI before each deploy | ✅ Built |
| **Virtual keys**: short-lived, per-session credentials minted via `POST /v1/keys` | 🗺️ Planned |
| **Budgets & limits**: `CheckBudget`, limit CRUD, Redis/Dragonfly counters, `off → shadow → enforce` | 🗺️ Planned |
| Pre-aggregated `usage_rollups` table | 🗺️ Planned (covering indexes are enough so far) |
| Routing & fallback across providers | 🗺️ Planned |
| Exact-match response cache | 🗺️ Planned |
| Prometheus `/metrics` | 🗺️ Planned |
| Automatic `stream_options.include_usage` injection for Chat Completions streams | 🗺️ Planned (callers set it today) |

## Architecture

```mermaid
flowchart LR
    subgraph consumers["Consumers"]
        BE["Go backend<br/>(LLM, Chat + Responses)"]
        AG["Agents service<br/>(LLM + image gen)"]
    end

    subgraph voicehost["Voice host (separate cloud)"]
        VA["Voice agent<br/>(Python, LiveKit)"]
        SC["ai-cost-proxy<br/><b>sidecar</b><br/>(no database)"]
        VA -- "loopback<br/>HTTP + WebSocket" --> SC
    end

    subgraph cluster["Kubernetes cluster"]
        TR["Traefik<br/>TLS · host routing · WS/SSE"]
        CP["ai-cost-proxy<br/><b>centre</b>"]
        DB[("CockroachDB<br/>usage_events")]
        GF["Grafana"]
        TR --> CP
        CP -- "async batched writes" --> DB
        GF -- "read-only role" --> DB
    end

    P["AI providers<br/>OpenAI · Gemini · Anthropic · OpenRouter<br/>Deepgram · ElevenLabs · Inworld"]

    BE -- "base URL → relay<br/>X-Relay-Key + X-Usage-*" --> CP
    AG --> CP
    CP -- "native protocol,<br/>real provider key" --> P
    SC -- "native protocol" --> P
    SC -- "POST /v1/usage/events<br/>(quantities, not money)" --> TR
```

**One binary, three modes.** The usage sink is picked at boot from
configuration:

| Mode | Config | What it does with a metered call |
|---|---|---|
| **Centre** | `DB_URL` set | writes it to CockroachDB, serves the read API |
| **Sidecar** | `RELAY_REPORT_URL` set | forwards it to a centre over HTTPS |
| **Local** | neither | logs it (handy for development) |

Setting both is refused at boot. Neither choice is an obvious winner, and
silently picking one either strands the centre or abandons a database someone
configured on purpose.

**Zero new infrastructure.** It runs as one more Deployment behind the cluster's
existing Traefik, on the existing CockroachDB. Traefik does what it is good at
(TLS, host routing, WebSocket and SSE passthrough), and everything AI-aware
lives in this service.

## How the relay works

### The HTTP / SSE path

```mermaid
sequenceDiagram
    autonumber
    participant C as Consumer SDK
    participant R as Relay
    participant P as Provider
    participant S as Sink (ledger / forwarder)

    C->>R: POST /v1/relay/openai/v1/responses<br/>X-Relay-Key, X-Usage-User, X-Usage-Feature…
    R->>R: authenticate key → tenant<br/>read + strip attribution<br/>drop caller's Authorization & Accept-Encoding<br/>inject real provider key
    R->>P: POST /v1/responses (native body, untouched)
    P-->>R: 200 (JSON or text/event-stream)
    R-->>C: bytes streamed straight through
    Note over R: a tee reads the stream as it passes:<br/>terminal usage / usageMetadata / duration
    R--)S: Record(priced event), non-blocking
    S--)S: batch → INSERT usage_events
```

1. **Route.** `/v1/relay/<provider>/<upstream path>` selects a provider. The
   prefix is stripped, so the provider sees its own path.
2. **Authenticate.** The caller presents a relay key (`X-Relay-Key` header or
   `relay_key` query parameter). The key resolves to a **tenant**, which
   overrides any tenant the caller *claims*. See [Security](integration.md#security-model).
3. **Attribute.** `X-Usage-*` values are read and **stripped**. Nothing about
   attribution reaches the provider.
4. **Swap credentials.** The caller's `Authorization` / `x-goog-api-key` is
   dropped and the real key is injected in that provider's own scheme
   (`Bearer`, `x-goog-api-key`, `Token`, `xi-api-key`, `Basic`).
5. **Forward** with `httputil.ReverseProxy`, which flushes `text/event-stream`
   as it arrives, so streaming latency is unchanged.
6. **Extract.** A response wrapper tees the body through a per-provider
   **extractor**: a line scanner for SSE that never buffers the whole stream,
   and a bounded read for JSON. Extractors are selected **by path**, because one
   host bills several ways. On `api.openai.com`, `/v1/chat/completions` is LLM
   tokens, `/v1/audio/transcriptions` is STT seconds, and
   `/v1/images/generations` is image tokens.
7. **Price and record**, off the response path. `Sink.Record` never blocks. The
   ledger buffers events and drops (with a log line) rather than stall a
   response.

TTS is the one case metered from the **request**. The billable quantity is the
text submitted, so the body is read (bounded), restored for the upstream, and
the usage is held until the response shows the provider accepted the call.
Synthesis the provider rejected is never billed.

### The WebSocket path (real-time audio)

Real-time audio is where most of the money goes. A voice session streams
minutes of speech to Deepgram and text to a TTS provider, and none of it is an
HTTP request. `ReverseProxy` can forward a `101 Switching Protocols`, but it
just copies bytes and cannot read frames. So the relay handles WebSockets
itself:

```
 client ──frames──►┌──────────── relay ─────────────┐──frames──► provider
                   │ hijack both connections         │
                   │ parse RFC 6455 frame HEADERS    │
                   │ copy every byte through as-is   │
 client ◄─frames───│ hand payloads to a StreamMeter  │◄─frames── provider
                   └─────────────────────────────────┘
```

- **It observes the protocol and doesn't terminate it.** The relay does the
  upstream handshake for the caller, then copies frames through byte for byte
  while parsing just enough of each header to find the payload. Subprotocols,
  close codes, ping/pong and fragmentation stay the provider's business.
  Terminating the protocol would mean reimplementing every provider's
  expectations correctly forever.
- **A parser failure never drops a call.** If a frame can't be parsed, the
  relay falls back to **blind copying** for the rest of the conversation. The
  worst case becomes one lost metering row instead of a call cut off
  mid-sentence.
- **`permessage-deflate` is refused** in the handshake. Compressed frames are
  unreadable to the meter, and a relay that silently meters nothing is worse
  than one that uses a bit more bandwidth.
- **Per-provider stream meters** read the conversation: Deepgram's result
  durations, characters sent to ElevenLabs / Inworld / Aura, and so on.

### Attribution travels in one of three channels

Clients differ in what they can control, so the same names can travel in three
interchangeable ways:

| Channel | Example | Why it exists |
|---|---|---|
| **Headers** | `X-Relay-Key`, `X-Usage-User` | the default; nothing ends up in a URL log |
| **Query** | `?relay_key=…&usage_user=…` | most WebSocket clients can't set handshake headers |
| **Path segment** | `/v1/relay/deepgram/~<base64url(query)>/v1/listen` | some SDKs can't take a query either |

The path channel exists because of a real SDK. One LiveKit plugin builds its URL
as `f"{base_url}?{urlencode(opts)}"`, an unconditional `?`. A base URL that
already has a query becomes `…?a=b?model=nova-3`, and the upstream rejects it.
A path segment survives that concatenation, and every SDK relayed here treats
its base URL as an opaque prefix. The `~` marker can't collide with a real
upstream path, because those all start with an API version.

## Sidecar mode: why a second copy of the relay exists

Relaying is the point of the project, but relaying costs a network hop. For
most traffic that hop is negligible next to an LLM's own latency. In a
**real-time voice conversation** it isn't, because latency there is the
product.

In production the voice agent runs on a dedicated machine with a different
cloud provider than the Kubernetes cluster. Sending every audio frame across
that gap would put a cross-cloud round trip inside the conversation.

The bad fix would be to let the voice agent estimate its own cost. The fix used
here is to **move the relay instead**:

```
   voice agent ──loopback──► sidecar relay ──► providers        (audio path: no extra distance)
                                  │
                                  └──HTTPS, batched, async──► centre ──► CockroachDB
                                     (kilobytes per session, off the response path)
```

The sidecar is **the same binary** with `RELAY_REPORT_URL` set instead of
`DB_URL`. It still reads the provider's own bytes, so its rows stay labelled
`source=relayed` (measured). The voice agent's configuration differs by one
variable:

```
production   AI_RELAY_URL=http://127.0.0.1:8080        # sidecar, loopback
staging      AI_RELAY_URL=https://<centre-host>        # straight to the centre
```

Design rules that keep it honest:

- **Quantities cross the wire, never money.** The centre prices what it
  receives against its own `pricing.toml`, so there is exactly one rate table.
  Fixing a price means redeploying the centre, not a voice box someone has to
  SSH into. The one exception is a price the **provider itself** quoted for
  that call (ElevenLabs Scribe returns one). That figure is forwarded because
  no rate table can reproduce it.
- **The tenant comes from the key at both hops.** The centre books forwarded
  rows against the tenant bound to the sidecar's `RELAY_REPORT_KEY` and ignores
  any tenant in the payload.
- **Every failure is absorbed.** `Record` never blocks, the queue drops when
  full, and an unreachable centre is retried with bounded backoff and then
  given up on. The buffer lives in memory only. A sidecar killed mid-session
  loses seconds of metering, and that trade beats running a disk-spool
  durability system.
- **Idempotent ingest.** Each forwarded row carries a `client_event_id`, and the
  centre has a unique index on it, so a retry after a timeout can't double-bill.

### Zero-downtime deploys on plain Docker

The voice host has no orchestrator. Docker has no rolling update, and Compose
stops a container before starting its replacement, which leaves a gap on the
port. On a voice path, that gap is a failed session. The **service** makes
handover possible on its own:

1. **`SO_REUSEPORT`** (`LISTEN_REUSE_PORT=true`) lets the new container bind
   `127.0.0.1:8080` *while the old one is still serving*, so the port is never
   unbound.
2. **WebSocket draining.** `http.Server.Shutdown` waits for in-flight requests
   but explicitly **not** for hijacked connections, and every audio socket is
   hijacked. Without extra work, SIGTERM would cut every live conversation. So
   shutdown runs in a deliberate order: flag *draining* → stop accepting → wait
   up to `SHUTDOWN_GRACE` for live sockets to end → *then* flush the usage sink,
   because those sockets were still producing usage.
3. **A private health address per instance** (`HEALTH_ADDR`). On a shared port,
   a health check might be answered by either instance, so it can't tell you
   whether the *new* one is serving. While draining, an instance answers `503
   draining (2 websockets open)`, which is how you watch a deploy finish.

[`deploy/sidecar/deploy.sh`](../deploy/sidecar/deploy.sh) runs this sequence. In
testing it handled 500/500 polls during a handover without a single refused
connection.

