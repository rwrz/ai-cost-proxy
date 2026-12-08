# Pricing and the data model

Part of the [ai-cost-proxy](../README.md) documentation.

## Pricing

[`pricing.toml`](../pricing.toml) is baked into the image and can be overridden
with `PRICING_PATH`. Each model is priced in the unit its provider bills:

```toml
[models."gpt-5.6-terra"]          # LLM: USD per million tokens
input_per_mtok        = 2.00
cached_input_per_mtok = 0.20
output_per_mtok       = 12.00

[models."nova-3"]                 # STT: whichever unit the provider publishes
per_audio_minute = 0.0077         # (per_audio_second / _minute / _hour, normalised on load)

[models."inworld-tts-2-flash"]    # TTS
per_1k_characters = 0.005
```

```
cost = (input − cached_input − cache_write) · input_rate
     +  cached_input           · cached_input_rate
     +  cache_write (5 min)    · cache_write_rate
     +  cache_write (1 h)      · cache_write_1h_rate
     +  output                 · output_rate                      (LLM, image)
cost = audio_seconds · per_second · surcharge_multiplier          (STT)
cost = characters    · per_character                              (TTS)
```

Rules:

- **Unpriced is not free.** A model with no entry is recorded as `cost_usd=0,
  cost_known=false`, with a warning logged and the row flagged in Grafana.
- **Version-pinned model ids.** Dated snapshots in responses are normalised
  before lookup, but an alias like `-latest` is never priced. A provider moving
  an alias must not silently change what you pay.
- **Surcharges are kept separately** (`surcharge_multiplier`), for example
  ElevenLabs' +20% for keyterms. Quantities then stay the real measured values,
  and a row can be re-priced later.
- **A provider-quoted price wins** over the table when the provider gives one.

## Data model

One append-only table is the source of truth: **`usage_events`**.

| Column | Notes |
|---|---|
| `id` | UUID |
| `tenant` | from the authenticated key |
| `subject_user`, `feature`, `module` | opaque attribution strings |
| `entity_type`, `entity_id` | the unit of work calls are summed under (`session`, `channel`, …) |
| `provider`, `model`, `modality`, `unit` | `modality ∈ {llm, stt, tts, image}`, `unit ∈ {tokens, seconds, characters}` |
| `input_tokens`, `cached_input_tokens`, `output_tokens` | LLM / image. `input_tokens` is the whole prompt; the cached part is within it |
| `cache_write_input_tokens`, `cache_write_1h_input_tokens` | the part of `input_tokens` written to a prompt cache, and the part of that kept for an hour (Anthropic) |
| `audio_seconds`, `characters` | audio |
| `cost_usd`, `cost_known` | computed at ingest. `cost_known=false` means *unknown*, not free |
| `source` | `relayed` (read from provider bytes) or `reported` (asserted by a consumer) |
| `client_event_id` | idempotency key for reported/forwarded rows (unique) |
| `metadata` | JSONB: billing hints the caller declared, kept for audit |
| `attrs` | JSONB: the caller's own dimensions from `X-Usage-Attrs` (`{"location": "…"}`), GIN-indexed |
| `occurred_at` | when the usage happened, not when it was reported |

Covering indexes on `(tenant, occurred_at)` and `(tenant, subject_user,
occurred_at)` keep the summary API and the dashboard fast without a rollup
table so far. Rollups and a columnar store are deliberately deferred until
volume proves they're needed.

