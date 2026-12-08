// Package meter is what one metered call is: who it is billed to (Meta), what
// it consumed and cost (Event), where it goes (Sink), and how a quantity
// becomes a price. The relay produces events; the ledger, the sidecar
// forwarder and the ingest API move them. None of them needs the proxy to
// speak about a call, so this lives below all of them.
package meter

import (
	"context"
	"time"

	"github.com/rwrz/ai-cost-proxy/internal/extract"
	"github.com/rwrz/ai-cost-proxy/internal/pricing"
)

// Meta is the attribution carried per request. For Phase 1 (HTTP/SSE) it rides
// in X-Usage-* headers; Phase 2 (WS audio) introduces virtual keys.
type Meta struct {
	Tenant  string
	User    string
	Feature string
	Module  string
	// EntityType and EntityID name the unit of work whose calls are summed
	// together — a coaching session, a call, an agent conversation. Both or
	// neither: an id without a type cannot be grouped with anything.
	EntityType string
	EntityID   string
	Provider   string
	// ModelHint is the caller-declared model, used ONLY when the response does
	// not name one. Whisper's verbose_json and every TTS response (raw audio)
	// are silent about the model, so without a hint those calls can be measured
	// but not priced. Where the provider does report a model, it wins — a hint
	// is a fallback, never an override.
	ModelHint string
	// Hints are the caller's request parameters minus any binary payload, from
	// X-Usage-Request. They supply billable facts no response reports — Scribe's
	// real audio duration, ElevenLabs' keyterms surcharge — and can only fill
	// gaps, never overwrite a provider-measured quantity. See extract.Hints.
	Hints *extract.Hints
	// Attrs are the caller's own dimensions, already validated. See attrs.go.
	Attrs Attrs
}

// Usage sources. How a row was obtained decides how much it can be trusted,
// and the two must stay distinguishable rather than being silently mixed:
// "what we measured" and "what someone told us" answer different questions,
// and only the first can be reconciled against a provider invoice.
const (
	// SourceRelayed: the control plane proxied the call and read the quantity
	// out of the provider's own bytes.
	SourceRelayed = "relayed"
	// SourceReported: a consumer asserted it from its own accounting, because
	// proxying it would have cost more than the measurement is worth — a
	// real-time voice path where an extra network hop lands on the user.
	SourceReported = "reported"
)

// Event is one priced usage record handed to a Sink.
type Event struct {
	Meta
	// Source is SourceRelayed or SourceReported. Empty is treated as relayed,
	// so the relay's own call sites need not set it.
	Source string
	// ClientEventID is a reporting consumer's idempotency key, empty for
	// relayed events, which are measured exactly once by construction.
	ClientEventID     string
	Modality          string
	Model             string
	InputTokens       int64
	CachedInputTokens int64
	// Parts of InputTokens written to a prompt cache; see extract.Usage.
	CacheWriteTokens   int64
	CacheWrite1hTokens int64
	OutputTokens       int64
	TotalTokens        int64
	AudioSeconds       float64 // stt: audio processed
	Characters         int64   // tts: characters synthesised
	// SurchargeMultiplier scales cost for provider options that bill above the
	// base rate. Kept beside the cost it produced so a row can be re-priced
	// elsewhere — a sidecar forwards quantities, and the multiplier is the one
	// part of the price that is not derivable from them.
	SurchargeMultiplier float64
	// ProviderCostUSD is the price the provider stated for this call, when it
	// stated one — see extract.Usage.ProviderCostUSD. Carried on the Event so a
	// SIDECAR can forward it: the centre re-prices from quantities by design, and
	// without this the provider's own figure would be recomputed away on the hop.
	ProviderCostUSD *float64
	CostUSD         float64
	CostKnown       bool
	OccurredAt      time.Time
}

// SourceOf resolves an event's source, defaulting an unset one to relayed.
//
// The relay's own call sites predate the column and leave it empty, so empty
// must mean measured here. Note that the WIRE format defaults the opposite way
// (see usage.ReportedEvent.Source): a sender that says nothing has measured
// nothing. The two defaults are deliberately opposed and must not be confused —
// this one is for events produced in-process, that one for events arriving from
// outside.
func SourceOf(ev Event) string {
	if ev.Source == "" {
		return SourceRelayed
	}
	return ev.Source
}

// Sink persists usage events. Implementations must be non-blocking / fast — the
// relay calls Record off the response path.
type Sink interface {
	Record(context.Context, Event)
}

// PriceUsage turns a measured or reported quantity into a cost.
//
// Exported and standalone because there are now two ways usage arrives — the
// relay measures it from provider bytes, and a consumer outside the cluster
// reports it from its own accounting — and they must be priced by the same
// rules. Consumers deliberately send QUANTITIES, never money: the moment a
// consumer computes cost, there are two pricing tables to keep in step and a
// rate change means redeploying it.
//
// known=false means no rate exists for the model. Callers must record the row
// anyway: the usage is real, only the price is missing, and booking $0 would
// hide spend that actually happened.
func PriceUsage(prices *pricing.Config, model, modality string, at time.Time, u *extract.Usage) (cost float64, known bool) {
	// Bill in the unit the provider actually reported, not the one its modality
	// suggests: OpenAI's gpt-4o-transcribe is STT billed in tokens, while
	// whisper-1 is STT billed in seconds, and both arrive here as "stt".
	//
	// A price the PROVIDER stated wins outright, and returns before both the
	// rate table and the surcharge below. Two reasons it must return early
	// rather than merely seed `cost`:
	//
	//   - the surcharge multiplier would DOUBLE-COUNT. The stated figure already
	//     contains every surcharge — a 12s clip is 4 credits plain and 5 with a
	//     keyterm — so scaling it again by our own inferred multiplier bills the
	//     entity and speaker-role premiums twice.
	//   - known must be true even for a model no rate covers. That is the point:
	//     scribe_v2_realtime has no pricing.toml entry and would otherwise land
	//     unpriced, when the provider just said what it cost.
	if u.ProviderCostUSD != nil {
		return *u.ProviderCostUSD, true
	}

	switch {
	case modality == extract.ModalityTTS:
		cost, known = prices.CostCharacters(model, at, u.Characters)
	case modality == extract.ModalitySTT && u.InputTokens == 0 && u.OutputTokens == 0:
		cost, known = prices.CostAudioSeconds(model, at, u.AudioSeconds)
	default:
		// llm and image both land here: both are token-billed. An image model's
		// output_per_mtok is its image-output rate, so the same math prices it.
		cost, known = prices.CostTokens(model, at, pricing.Tokens{
			Input: u.InputTokens, Cached: u.CachedInputTokens,
			CacheWrite: u.CacheWriteTokens, CacheWrite1h: u.CacheWrite1hTokens,
			Output: u.OutputTokens,
		})
	}

	// Provider options that bill above the base rate. Applied to cost rather
	// than folded into the quantity, so audio_seconds stays the real measured
	// duration and a row can still be reconciled against an invoice.
	if m := u.SurchargeMultiplier; m > 0 && m != 1 {
		cost *= m
	}
	return cost, known
}

// LegacySessionEntityType is what a legacy session id is recorded as.
const LegacySessionEntityType = "session"

// ResolveEntity settles the (type, id) a row is grouped under.
//
// session is the pre-entity spelling, still sent by consumers deployed before
// the entity pair existed. It maps to ("session", id) so their rows keep
// grouping while they upgrade; delete this alias once none of them sends it.
// An explicit entity always wins over it, and half a pair is dropped: an
// untyped id groups with nothing, and a bare type would only pollute the
// dashboard's type list.
func ResolveEntity(entityType, entityID, session string) (string, string) {
	if entityID == "" && session != "" {
		return LegacySessionEntityType, session
	}
	if entityType == "" || entityID == "" {
		return "", ""
	}
	return entityType, entityID
}
