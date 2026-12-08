// Package relay is the AI-aware reverse proxy: it forwards each provider's
// native protocol untouched, injects the real upstream credential, and tees the
// (streaming or not) response to extract token usage and price it. Traefik sits
// in front for TLS/routing/WS passthrough; all AI awareness lives here.
package relay

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/rwrz/ai-cost-proxy/internal/auth"
	"github.com/rwrz/ai-cost-proxy/internal/extract"
	"github.com/rwrz/ai-cost-proxy/internal/meter"
	"github.com/rwrz/ai-cost-proxy/internal/pricing"
)

// Relay routes /v1/relay/<provider>/… to the matching Provider.
type Relay struct {
	providers map[string]*Provider
	keyring   *auth.Keyring
	// sockets is shared by every provider, so a drain waits on all of them
	// rather than per-provider.
	sockets *activeSockets
}

// Keyring exposes the caller keyring so the usage-ingest endpoint can
// authenticate the same consumers with the same credentials. One key per
// consumer, whether it relays its calls or reports them.
func (r *Relay) Keyring() *auth.Keyring { return r.keyring }

// RouteOpenRouter is the path segment the OpenRouter provider is mounted on:
// /v1/relay/openrouter/... . The Go backend hard-codes the matching path when it
// builds its base URL, so this is a cross-repo contract — renaming one side
// stops metering that provider rather than failing a build.
const RouteOpenRouter = "openrouter"

// openRouterTarget is the bare host. OpenRouter serves under /api/v1/..., and
// the Director forwards whatever follows the route prefix verbatim.
const openRouterTarget = "https://openrouter.ai"

// Keys holds the upstream credentials the relay injects. A struct rather than
// positional arguments because provider count only grows, and swapping two
// same-typed keys at a call site is a mistake the compiler cannot catch.
// An empty field means that provider is unconfigured and will refuse requests.
type Keys struct {
	OpenAI     string
	Google     string
	OpenRouter string
	Deepgram   string
	ElevenLabs string
	Inworld    string
	Anthropic  string
	// AuthKeys is the caller keyring spec, "key:tenant,key:tenant". Empty
	// leaves the relay unauthenticated.
	AuthKeys string
	// AuthMode is AuthEnforce (default) or AuthShadow. See package auth: shadow
	// serves unauthenticated callers while naming them, so keys can be rolled
	// out to consumers without the relay failing their calls in the meantime.
	AuthMode string
	// Targets overrides a provider's upstream base URL by name ("gemini" ->
	// "http://fake-google:8080"). For end-to-end tests against a fake provider
	// with no paid call; an unknown name is an error, not a silent no-op.
	Targets map[string]string
}

// staticExtract adapts a single extractor to the per-path selector, for
// providers where every endpoint bills the same way.
func staticExtract(e extract.Extractor) func(string) extract.Extractor {
	return func(string) extract.Extractor { return e }
}

// openAIExtractorFor picks between OpenAI's billing shapes by path. The
// non-LLM endpoints must be matched FIRST: gpt-4o-transcribe and gpt-image-1
// both return a `usage` object with input_tokens/output_tokens that OpenAIExtract
// would accept and record as an LLM call, hiding STT/image spend inside LLM
// numbers — and image output tokens bill at $40/1M, so mislabelling them is
// expensive as well as wrong.
func openAIExtractorFor(path string) extract.Extractor {
	switch {
	case strings.Contains(path, "/audio/transcriptions") || strings.Contains(path, "/audio/translations"):
		return extract.OpenAITranscriptionExtract
	case strings.Contains(path, "/images/generations") || strings.Contains(path, "/images/edits"):
		return extract.OpenAIImageExtract
	default:
		return extract.OpenAIExtract
	}
}

// elevenLabsExtractorFor returns a response extractor only for Scribe. TTS is
// billed from its request, so returning nil here keeps the relay from buffering
// a synthesised audio body looking for usage that does not exist.
func elevenLabsExtractorFor(path string) extract.Extractor {
	if strings.Contains(path, "/speech-to-text") {
		return extract.ElevenLabsSTTExtract
	}
	return nil
}

// elevenLabsRequestExtract meters TTS from the submitted text, and ONLY on the
// TTS paths. Without the guard a Scribe upload — multipart audio, potentially
// megabytes — would be buffered and JSON-parsed on every request just to fail.
func elevenLabsRequestExtract(path string) extract.RequestExtractor {
	if strings.Contains(path, "/text-to-speech") {
		return extract.ElevenLabsTTSRequest
	}
	return nil
}

// elevenLabsStatedCost returns the header reader only for Scribe, the one
// ElevenLabs path that quotes a price in money.
//
// Text-to-speech returns character-cost but no fiat-cost-before-overages, and a
// credit count alone is not a price: converting it would need this account's
// per-credit rate, which is exactly the kind of hidden second rate table the
// cost engine exists to avoid. So TTS keeps being priced from pricing.toml.
func elevenLabsStatedCost(path string) func(http.Header) (float64, bool) {
	if strings.Contains(path, "/speech-to-text") {
		return extract.ElevenLabsStatedCost
	}
	return nil
}

// deepgramRequestExtract meters Deepgram's HTTP synthesis endpoint from the
// text submitted. Transcription (/v1/listen) reports its own duration and must
// not be routed here — an audio upload would be buffered for nothing.
func deepgramRequestExtract(path string) extract.RequestExtractor {
	if strings.Contains(path, "/speak") {
		return extract.DeepgramSpeakRequest
	}
	return nil
}

// inworldRequestExtract meters Inworld synthesis from the text submitted.
// Inworld answers with a stream of JSON carrying base64 audio and no usage of
// any kind, so the request is the only place the bill is visible.
func inworldRequestExtract(path string) extract.RequestExtractor {
	if strings.Contains(path, "/voice") {
		return extract.InworldTTSRequest
	}
	return nil
}

// anthropicUnbilled is the free token counter, which answers {"input_tokens":n}
// for a prompt that was never run.
func anthropicUnbilled(path string) bool {
	return strings.HasSuffix(path, "/messages/count_tokens")
}

// credential returns an injector that sets the relay's own key, or nil when no
// key is configured. A nil injector marks an unconfigured provider: the relay
// holds the real credentials — callers' keys are dropped in the Director — so
// an absent key means that provider cannot serve anyone.
func credential(header, scheme, key string) func(*http.Request) {
	if key == "" {
		return nil
	}
	return func(req *http.Request) { req.Header.Set(header, scheme+key) }
}

// New builds a Relay for every configured provider.
func New(prices *pricing.Config, sink meter.Sink, log *slog.Logger, keys Keys) (*Relay, error) {
	r := &Relay{providers: map[string]*Provider{}}

	injectOpenAI := credential("Authorization", "Bearer ", keys.OpenAI)
	injectGemini := credential("x-goog-api-key", "", keys.Google)
	injectOpenRouter := credential("Authorization", "Bearer ", keys.OpenRouter)
	injectDeepgram := credential("Authorization", "Token ", keys.Deepgram)
	injectElevenLabs := credential("xi-api-key", "", keys.ElevenLabs)
	// Inworld issues a base64 "Basic" key that is used verbatim, so what the
	// deploy supplies is the whole credential rather than a secret to wrap.
	injectInworld := credential("Authorization", "Basic ", keys.Inworld)
	// The official SDK refuses to send a request without a key, so callers send
	// a placeholder in this same header; Set replaces it with ours.
	injectAnthropic := credential("x-api-key", "", keys.Anthropic)

	keyring, err := auth.ParseKeyring(keys.AuthKeys)
	if err != nil {
		return nil, err
	}
	authMode, err := auth.ParseAuthMode(keys.AuthMode)
	if err != nil {
		return nil, err
	}
	r.keyring = keyring
	if keyring.Enabled() {
		log.Info("caller authentication enabled",
			"tenants", keyring.Tenants(), "mode", authMode)
		if authMode == auth.AuthShadow {
			// Worth its own line: this is a temporary state for rolling keys
			// out, and a relay left in it is an open proxy to paid accounts.
			log.Warn("auth mode is SHADOW: unauthenticated callers are SERVED, not rejected")
		}
	} else {
		// The relay holds every provider key. Unauthenticated is only tenable
		// while nothing outside the cluster can reach it.
		log.Warn("caller authentication DISABLED; do not expose this service externally")
	}

	specs := []ProviderConfig{
		{
			Name:       "openai",
			Target:     "https://api.openai.com",
			Extract:    openAIExtractorFor,
			InjectAuth: injectOpenAI,
		},
		{
			Name:       "gemini",
			Target:     "https://generativelanguage.googleapis.com",
			Extract:    staticExtract(extract.GeminiExtract),
			InjectAuth: injectGemini,
		},
		{
			Name:    "deepgram",
			Target:  "https://api.deepgram.com",
			Extract: staticExtract(extract.DeepgramExtract),
			// Synthesis bills the text sent, transcription the audio returned.
			ExtractRequest: deepgramRequestExtract,
			// Live transcription and streaming synthesis are both WebSocket,
			// and live transcription is the highest-volume audio path we have.
			StreamMeter: extract.DeepgramStreamMeterFor,
			InjectAuth:  injectDeepgram,
		},
		{
			Name:   "elevenlabs",
			Target: "https://api.elevenlabs.io",
			// Scribe (STT) answers with JSON; TTS answers with audio and is
			// metered from its request instead.
			Extract:        elevenLabsExtractorFor,
			ExtractRequest: elevenLabsRequestExtract,
			StreamMeter:    extract.ElevenLabsStreamMeterFor,
			// Scribe quotes its own price; take it over our reconstruction.
			StatedCost: elevenLabsStatedCost,
			InjectAuth: injectElevenLabs,
		},
		{
			// The voice agent's primary TTS, and until now entirely unmetered. Inworld
			// streams synthesised audio back as base64 JSON with no usage
			// payload, so the submitted text is the only billable signal.
			Name:    "inworld",
			Target:  "https://api.inworld.ai",
			Extract: func(string) extract.Extractor { return nil },
			// Two paths, and the WebSocket one is the one that matters: the
			// LiveKit agent pipeline uses SynthesizeStream, which speaks
			// /tts/v1/voice:streamBidirectional. Only the one-shot synthesize()
			// call takes the HTTP route. Registering just the request extractor
			// would have metered nothing for the primary voice while relaying
			// its audio perfectly.
			ExtractRequest: inworldRequestExtract,
			StreamMeter:    extract.InworldStreamMeterFor,
			InjectAuth:     injectInworld,
		},
		{
			// A gateway, not a vendor: one credential fronts many models, which
			// is what makes it usable for evaluating candidates without opening
			// an account per vendor.
			//
			// Its API is OpenAI Chat Completions verbatim, so OpenAIExtract
			// reads its usage unchanged. That is the CHAT shape specifically —
			// prompt_tokens/completion_tokens. The Responses API names the same
			// numbers input_tokens/output_tokens, and the wrong reader returns a
			// silent zero rather than an error, billing every call as free.
			//
			// Unlike openAIExtractorFor there is no per-path switch: this route
			// is LLM-only. OpenRouter's audio and image endpoints would need
			// their own extractors before being relayed here, or their spend
			// would be recorded as LLM tokens.
			//
			// Target is the bare host — OpenRouter serves under /api/v1/... where
			// OpenAI serves under /v1/... — so callers address
			// /v1/relay/openrouter/api/v1/chat/completions.
			Name:       RouteOpenRouter,
			Target:     openRouterTarget,
			Extract:    staticExtract(extract.OpenAIExtract),
			InjectAuth: injectOpenRouter,
		},
		{
			// The Messages API. anthropic-version and anthropic-beta pass
			// through untouched: they choose the response shape the caller's
			// SDK expects, and are the caller's to set.
			Name:   "anthropic",
			Target: "https://api.anthropic.com",
			// A fresh extractor per call: a stream's usage arrives in pieces.
			Extract:    func(string) extract.Extractor { return extract.NewAnthropicExtractor() },
			Unbilled:   anthropicUnbilled,
			InjectAuth: injectAnthropic,
		},
	}
	known := map[string]bool{}
	for i := range specs {
		known[specs[i].Name] = true
		if t := keys.Targets[specs[i].Name]; t != "" {
			if u, err := url.Parse(t); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return nil, fmt.Errorf("target override for %s: %q is not an http(s) base URL", specs[i].Name, t)
			}
			// Loud on purpose: a production relay pointed anywhere but the real
			// provider is metering traffic nobody pays for.
			log.Warn("provider target OVERRIDDEN", "provider", specs[i].Name, "target", t)
			specs[i].Target = t
		}
	}
	for name := range keys.Targets {
		if !known[name] {
			return nil, fmt.Errorf("target override for unknown provider %q", name)
		}
	}
	r.sockets = &activeSockets{}
	for i := range specs {
		specs[i].Keyring = keyring
		specs[i].AuthMode = authMode
		specs[i].Sockets = r.sockets
	}

	for _, s := range specs {
		p, err := newProvider(s, prices, sink, log)
		if err != nil {
			return nil, err
		}
		// Say so at boot. A missing key is a deploy-time mistake, and the only
		// other signal is a 403 from the upstream at first use.
		if s.InjectAuth == nil {
			log.Warn("provider has no API key; requests to it will be refused",
				"provider", s.Name)
		}
		r.providers[s.Name] = p
	}
	return r, nil
}

// Register mounts every route the relay serves on mux.
//
// It registers itself rather than returning a handler for the caller to mount,
// because the relay does not serve a single prefix: Inworld has to live at the
// ROOT (see below). A caller that mounted a returned handler under
// "/v1/relay/" would leave that route permanently unreachable, and the symptom
// is a 404 only on the one provider — which is exactly what happened before
// this was a Register.
func (r *Relay) Register(mux *http.ServeMux) {
	// Inworld is mounted at the root, which is an exception worth
	// explaining. Its SDK builds request URLs with
	// urljoin(base_url, "/tts/v1/voice:stream") — a LEADING slash, which makes
	// urljoin discard the base URL's path entirely and keep only scheme+host.
	// A "/v1/relay/inworld" prefix therefore cannot survive, however the client
	// is configured.
	//
	// Since the SDK does preserve the host, serving Inworld's own path at our
	// root is the one arrangement that works without patching the plugin.
	// Attribution then has to travel in headers, which Inworld's client does
	// support via an injected http_session. "/tts/" is Inworld's own namespace
	// and collides with nothing the relay serves.
	if p, ok := r.providers["inworld"]; ok {
		mux.Handle("/tts/", p)
	}

	mux.HandleFunc("/v1/relay/", func(w http.ResponseWriter, req *http.Request) {
		// /v1/relay/<provider>/...
		rest := strings.TrimPrefix(req.URL.Path, "/v1/relay/")
		name, _, _ := strings.Cut(rest, "/")
		p, ok := r.providers[name]
		if !ok {
			relayError(w, http.StatusNotFound, RelayErrUnknownProvider, "unknown provider: "+name)
			return
		}
		p.ServeHTTP(w, req)
	})
}
