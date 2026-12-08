package meter

import (
	"math"
	"testing"
	"time"

	"github.com/rwrz/ai-cost-proxy/internal/extract"
	"github.com/rwrz/ai-cost-proxy/internal/pricing"
)

// TestStatedCostOutranksTheRateTable pins the ElevenLabs Scribe pricing path.
//
// Scribe is the one relayed call where the provider quotes its own price, and
// where our reconstruction is measurably wrong: ElevenLabs bills whole ~2.9752s
// credits and adds an invisible 20% for keyterms, neither of which a duration
// times a rate can express. Measured on a live session the reconstruction ran
// about 27% under.
func TestStatedCostOutranksTheRateTable(t *testing.T) {
	prices := &pricing.Config{Models: map[string]pricing.ModelPrice{
		"scribe_v2": {PerAudioHour: 0.22},
	}}
	stated := func(v float64) *float64 { return &v }

	// 10s of audio at $0.22/hour is $0.000611 by the rate table. The provider
	// says $0.001 — quantised into credits, and 4 credits not 3.
	t.Run("the quoted price wins", func(t *testing.T) {
		cost, known := PriceUsage(prices, "scribe_v2", extract.ModalitySTT, time.Time{}, &extract.Usage{
			Modality: extract.ModalitySTT, AudioSeconds: 10, ProviderCostUSD: stated(0.001),
		})
		if !known || cost != 0.001 {
			t.Errorf("cost = %v (known=%v), want 0.001, true", cost, known)
		}
	})

	// The regression this guards: the stated figure ALREADY includes keyterms
	// and entity/speaker surcharges. Scaling it again by our inferred multiplier
	// would bill those premiums twice.
	t.Run("the surcharge is not applied twice", func(t *testing.T) {
		cost, _ := PriceUsage(prices, "scribe_v2", extract.ModalitySTT, time.Time{}, &extract.Usage{
			Modality: extract.ModalitySTT, AudioSeconds: 10,
			SurchargeMultiplier: 1.3, ProviderCostUSD: stated(0.001),
		})
		if cost != 0.001 {
			t.Errorf("cost = %v, want 0.001 — the surcharge was applied on top", cost)
		}
	})

	// A quoted price makes a model priceable that the rate table cannot cover.
	// scribe_v2_realtime has no pricing.toml entry and bills at a higher tier;
	// without this it lands unpriced while the provider is stating the number.
	t.Run("an unlisted model is priced, not dropped", func(t *testing.T) {
		cost, known := PriceUsage(prices, "scribe_v2_realtime", extract.ModalitySTT, time.Time{}, &extract.Usage{
			Modality: extract.ModalitySTT, AudioSeconds: 10, ProviderCostUSD: stated(0.002),
		})
		if !known || cost != 0.002 {
			t.Errorf("cost = %v (known=%v), want 0.002, true", cost, known)
		}
	})

	// Zero is a quoted price. Sub-credit audio genuinely costs nothing, and
	// treating that as "no quote" would silently fall back to the rate table
	// and bill for it.
	t.Run("a quoted zero is honoured, not treated as absent", func(t *testing.T) {
		cost, known := PriceUsage(prices, "scribe_v2", extract.ModalitySTT, time.Time{}, &extract.Usage{
			Modality: extract.ModalitySTT, AudioSeconds: 0.5, ProviderCostUSD: stated(0),
		})
		if !known || cost != 0 {
			t.Errorf("cost = %v (known=%v), want 0, true", cost, known)
		}
	})

	// Providers that quote nothing must be untouched by any of this.
	t.Run("no quote falls back to the rate table", func(t *testing.T) {
		cost, known := PriceUsage(prices, "scribe_v2", extract.ModalitySTT, time.Time{}, &extract.Usage{
			Modality: extract.ModalitySTT, AudioSeconds: 3600,
		})
		// rate/3600*3600 does not land exactly on the rate in binary floating point.
		if !known || math.Abs(cost-0.22) > 1e-9 {
			t.Errorf("cost = %v (known=%v), want ~0.22, true", cost, known)
		}
	})
}

// TestPriceUsageBillsInTheUnitTheProviderReported pins the routing between the
// three rate units. Getting it wrong prices a call at a rate for a quantity it
// never had, which books $0 or a wild figure without any error.
func TestPriceUsageBillsInTheUnitTheProviderReported(t *testing.T) {
	prices := &pricing.Config{Models: map[string]pricing.ModelPrice{
		"tts-voice":         {Per1kCharacters: 0.03},
		"whisper-1":         {PerAudioSecond: 0.0001},
		"gpt-4o-transcribe": {InputPerMtok: 2.5, OutputPerMtok: 10},
		"chat-model":        {InputPerMtok: 1, OutputPerMtok: 4},
	}}
	cases := []struct {
		name, model, modality string
		u                     extract.Usage
		want                  float64
	}{
		{"tts by characters", "tts-voice", extract.ModalityTTS, extract.Usage{Characters: 1000}, 0.03},
		{"stt by seconds", "whisper-1", extract.ModalitySTT, extract.Usage{AudioSeconds: 100}, 0.01},
		// gpt-4o-transcribe is STT billed in tokens: either count moves it off
		// the seconds rate, which this model does not have.
		{"stt by input tokens", "gpt-4o-transcribe", extract.ModalitySTT, extract.Usage{InputTokens: 1_000_000, AudioSeconds: 60}, 2.5},
		{"stt by output tokens", "gpt-4o-transcribe", extract.ModalitySTT, extract.Usage{OutputTokens: 1_000_000, AudioSeconds: 60}, 10},
		{"llm by tokens", "chat-model", extract.ModalityLLM, extract.Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cost, known := PriceUsage(prices, c.model, c.modality, time.Time{}, &c.u)
			if !known || math.Abs(cost-c.want) > 1e-9 {
				t.Errorf("cost = %v (known=%v), want %v, true", cost, known, c.want)
			}
		})
	}
}

// TestPriceUsageAppliesTheSurcharge: a provider option billed above the base
// rate (ElevenLabs keyterms) scales the cost, and an unset multiplier leaves
// it alone. Multipliers below 1 never occur, so m>0 and m>1 behave the same.
func TestPriceUsageAppliesTheSurcharge(t *testing.T) {
	prices := &pricing.Config{Models: map[string]pricing.ModelPrice{"whisper-1": {PerAudioSecond: 0.01}}}
	for _, c := range []struct {
		multiplier, want float64
	}{{1.2, 1.2}, {0, 1}, {1, 1}} {
		cost, _ := PriceUsage(prices, "whisper-1", extract.ModalitySTT, time.Time{}, &extract.Usage{AudioSeconds: 100, SurchargeMultiplier: c.multiplier})
		if math.Abs(cost-c.want) > 1e-9 {
			t.Errorf("multiplier %v: cost = %v, want %v", c.multiplier, cost, c.want)
		}
	}
}

// TestPriceUsageKeepsAnUnpricedModelUnknown: no rate means known=false, so the
// row is booked as unpriced rather than as a free call.
func TestPriceUsageKeepsAnUnpricedModelUnknown(t *testing.T) {
	_, known := PriceUsage(&pricing.Config{}, "nobody-priced-me", extract.ModalityLLM, time.Time{}, &extract.Usage{InputTokens: 10})
	if known {
		t.Error("known = true for a model with no rate")
	}
}

func TestSourceOfDefaultsToRelayed(t *testing.T) {
	for in, want := range map[string]string{"": SourceRelayed, SourceRelayed: SourceRelayed, SourceReported: SourceReported} {
		if got := SourceOf(Event{Source: in}); got != want {
			t.Errorf("SourceOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// The legacy session header is an alias for consumers not yet upgraded, never
// a second grouping: a caller mid-migration may send both, and the explicit
// entity is the one it meant.
func TestResolveEntity(t *testing.T) {
	tests := []struct {
		name                       string
		entityType, entityID, sess string
		wantType, wantID           string
	}{
		{"explicit entity", "channel", "ch-1", "", "channel", "ch-1"},
		{"legacy session only", "", "", "sess-7", "session", "sess-7"},
		{"explicit wins over legacy", "channel", "ch-1", "sess-7", "channel", "ch-1"},
		{"neither", "", "", "", "", ""},
		{"type without id is dropped", "channel", "", "", "", ""},
		{"id without type is dropped", "", "ch-1", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotType, gotID := ResolveEntity(tt.entityType, tt.entityID, tt.sess)
			if gotType != tt.wantType || gotID != tt.wantID {
				t.Errorf("got (%q, %q), want (%q, %q)", gotType, gotID, tt.wantType, tt.wantID)
			}
		})
	}
}
