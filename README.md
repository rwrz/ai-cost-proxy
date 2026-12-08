<div[Website](https://rwrz.github.io/ai-cost-proxy/) |  align="center">

<img src="docs/images/logo.svg" alt="" width="72">

# ai-cost-proxy

#### Know what every AI call costs: per user, per feature, per anything you want.

[Quickstart](#quickstart) | [How it works](docs/how-it-works.md) | [Integration](docs/integration.md) | [Metering contract](docs/metering-contract.md) | [Design notes](docs/design-notes.md)

[![ci](https://github.com/rwrz/ai-cost-proxy/actions/workflows/ci.yml/badge.svg)](https://github.com/rwrz/ai-cost-proxy/actions/workflows/ci.yml)
[![license](https://img.shields.io/github/license/rwrz/ai-cost-proxy)](LICENSE)
[![go](https://img.shields.io/github/go-mod/go-version/rwrz/ai-cost-proxy)](go.mod)
[![image](https://img.shields.io/badge/image-ghcr.io%2Frwrz%2Fai--cost--proxy-blue)](https://github.com/rwrz/ai-cost-proxy/pkgs/container/ai-cost-proxy)

<picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png"><img src="docs/images/overview-light.png" alt="The console's overview: today's spend against yesterday and a typical day, and spend per day split by tenant"></picture>

</div>

ai-cost-proxy is a self-hosted Go relay that sits between your services and the
AI providers they call. It prices every call from what the provider itself
reported, and books it to whoever and whatever you say it was for.

- [x] **Measured, not estimated:** the cost comes from the provider's own usage
  numbers, read off the wire.
- [x] **Every kind of AI call:** text, speech and images, over HTTP, streaming
  and live WebSocket audio.
- [x] **Attribution you define:** tenant, user, feature and unit of work, plus
  up to ten attributes of your own.

> [!NOTE]
> **Running in production.** It meters LLM, speech-to-text, text-to-speech and
> image-generation traffic for three services: a Go backend, a Go agents
> service, and a Python real-time voice agent built on LiveKit. Budgets and
> enforcement are designed but not built yet
> ([what is built, what is planned](docs/how-it-works.md#what-is-built-what-is-planned)).

## Quickstart

### 1. Run the demo

```bash
git clone https://github.com/rwrz/ai-cost-proxy && cd ai-cost-proxy
docker compose -f demo/compose.yaml up --build
```

> Console: <http://localhost:8898> (user `admin`, password `demo`)<br>
> Relay: <http://localhost:8899> (caller key `demo-key`)

Postgres, the relay and its console start with 30 days of fictitious traffic,
and new calls keep arriving every few seconds.

### 2. Send a real call through it

Add a provider key to [demo/compose.yaml](demo/compose.yaml) (for example
`OPENAI_API_KEY`), apply it with
`docker compose -f demo/compose.yaml up -d relay`, and call the provider through
the relay. Say who the call is for in headers; the relay strips them before
the provider sees the request.

```bash
curl localhost:8899/v1/relay/openai/v1/responses \
  -H "X-Relay-Key: demo-key" \
  -H "X-Usage-User: user-42" -H "X-Usage-Feature: chat" \
  -H "X-Usage-Attrs: plan=pro,region=eu" \
  -H "Content-Type: application/json" \
  -d '{"model": "gpt-5-mini", "input": "Say hi"}'
```

The fictitious traffic stops once real calls are in the ledger, so the two never
mix.

### 3. Point your SDK at it

Change the base URL and add the headers; nothing else in your code moves.

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://localhost:8899/v1/relay/openai/v1",
    api_key="unused",  # the relay injects the real key
    default_headers={"X-Relay-Key": "demo-key", "X-Usage-Feature": "chat"},
)
```

Gemini, Anthropic, Deepgram over WebSocket, and reporting usage you can't relay
are in [Integration](docs/integration.md#consuming-it).

## Features

### Metering
- **Provider-reported usage:** the `usage` block at the end of a stream,
  Gemini's `usageMetadata`, the audio duration Deepgram measured, the
  characters actually sent to a TTS socket.
- **Streaming and live audio:** SSE streams are teed, not buffered; WebSocket
  sessions are metered frame by frame while the conversation runs.
- **Prompt caching counted:** cached input and cache writes are priced at their
  own rates, so the savings show up.
- **Unpriced, never free:** a model with no rate is booked with its usage and an
  unknown cost, and the console flags it.

### Attribution
- **Built-in dimensions:** tenant, user, feature, module, and a unit of work
  (a conversation, a session, a job) to sum calls end to end.
- **Your own attributes:** up to ten `key=value` pairs per call
  (`X-Usage-Attrs: plan=pro`), stored as JSONB and indexed.
- **Keys bound to tenants:** a caller key can only bill its own tenant, whatever
  its headers claim.

### Pricing
- **A plain `pricing.toml`:** per-token, per-character and per-second rates,
  dated so a price change never rewrites history.
- **Stated prices win:** when a provider quotes the price of a call, that figure
  is used instead of the rate table.

### Operations
- **One binary and Postgres** (or CockroachDB), with embedded migrations.
- **Sidecar mode:** run a copy next to a latency-sensitive service and forward
  its usage to the centre.
- **Zero-downtime deploys:** live WebSocket conversations are drained, not cut.
- **Read-only console:** spend now, by any dimension, per unit of work, per
  model, on desktop and phone.

## Supported providers

| Provider | Text | Speech-to-text | Text-to-speech | Images | Live WebSocket |
|---|:---:|:---:|:---:|:---:|:---:|
| OpenAI | ✅ | ✅ | | ✅ | |
| Anthropic | ✅ | | | | |
| Google Gemini | ✅ | | | ✅ | |
| OpenRouter | ✅ | | | | |
| Deepgram | | ✅ | ✅ | | ✅ |
| ElevenLabs | | ✅ | ✅ | | ✅ |
| Inworld | | | ✅ | | ✅ |

What each one reports, and how its quantity is read, is in the
[metering contract](docs/metering-contract.md).

## The console

| | |
|---|---|
| <picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/plan-dark.png"><img src="docs/images/plan-light.png" alt="Spend by a caller-defined attribute, plan: free, pro and team"></picture> | <picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/feature-dark.png"><img src="docs/images/feature-light.png" alt="Spend per feature over 30 days, with tokens, cache, audio and characters per row"></picture> |
| **By any attribute you send:** here, the caller's plan. | **By feature**, with tokens, cache hits, audio and characters. |
| <picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/entities-dark.png"><img src="docs/images/entities-light.png" alt="Units of work, such as one conversation, with what each cost end to end"></picture> | <picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/models-dark.png"><img src="docs/images/models-light.png" alt="Models in use and the prices they were billed at"></picture> |
| **Per unit of work:** what a session or a conversation costs, typical and worst case. | **Models and prices**, with calls that have no price flagged. |

<p align="center"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/phone-dark.png"><img src="docs/images/phone-light.png" alt="The overview on a phone" width="320"></picture><br><em>It works on a phone too.</em></p>

## Documentation

- [How it works](docs/how-it-works.md): the problem, measuring instead of
  estimating, the architecture, the relay's HTTP and WebSocket paths, sidecar
  mode.
- [Integration](docs/integration.md): SDK examples, reporting usage, reading
  spend, running locally, configuration, security.
- [Pricing and the data model](docs/pricing-and-data.md)
- [Design notes](docs/design-notes.md): repository layout, design decisions,
  the bugs that taught us the most, roadmap.
- [Architecture deep dive](docs/architecture.md): request lifecycle, shutdown
  ordering, the database layer.
- [Metering contract](docs/metering-contract.md): the consumer contract and
  billing hints, per provider.
- [Image generation](docs/image-generation.md), the
  [build-vs-buy survey](docs/landscape.md), the
  [sidecar](deploy/sidecar/README.md) and the
  [Grafana dashboard](deploy/grafana/README.md).

> This repository is a cleaned-up public snapshot of an internal project.
> Company-specific deployment details were removed and consumers renamed to
> generic roles. Everything else is the real code.

## License

[Apache License 2.0](LICENSE). Use it, run it, change it, ship it; keep the
[`NOTICE`](NOTICE) and say what you changed. Improvements that help more than
one deployment are welcome upstream.
