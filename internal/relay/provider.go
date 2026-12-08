package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rwrz/ai-cost-proxy/internal/auth"
	"github.com/rwrz/ai-cost-proxy/internal/extract"
	"github.com/rwrz/ai-cost-proxy/internal/meter"
	"github.com/rwrz/ai-cost-proxy/internal/pricing"
)

type metaKey struct{}

// reqUsageKey carries usage read from the request body (TTS) forward to
// modifyResponse, so it is only billed once the call is known to have succeeded.
type reqUsageKey struct{}

// Provider is one upstream (openai, gemini, ...) fronted by a reverse proxy.
type Provider struct {
	name           string
	extract        func(path string) extract.Extractor
	extractRequest func(path string) extract.RequestExtractor
	streamMeter    extract.StreamMeterFor
	statedCost     func(path string) func(http.Header) (float64, bool)
	unbilled       func(path string) bool
	pricing        *pricing.Config
	sink           meter.Sink
	log            *slog.Logger
	proxy          *httputil.ReverseProxy
	credential     bool // an upstream key was configured for this provider
	keyring        *auth.Keyring
	authMode       string // auth.AuthEnforce or auth.AuthShadow
	sockets        *activeSockets

	// WebSocket relaying bypasses the ReverseProxy and dials the upstream
	// itself, so it needs the same three facts the Director closes over.
	target     *url.URL
	prefix     string
	injectAuth func(*http.Request)
}

// ProviderConfig configures a Provider.
type ProviderConfig struct {
	Name   string
	Target string // e.g. https://api.openai.com
	// Extract selects the response extractor for an upstream path. It is a
	// function of the path because one host can bill several ways: OpenAI's
	// /v1/chat/completions is tokens-as-LLM while /v1/audio/transcriptions is
	// seconds-as-STT, and gpt-4o-transcribe returns a token payload the LLM
	// extractor would happily mis-read as a chat completion. Use staticExtract
	// for a provider with a single shape.
	Extract func(path string) extract.Extractor
	// ExtractRequest selects a REQUEST-body extractor for a path, for TTS
	// providers whose cost is the text submitted. Path-selected like Extract,
	// so a Scribe audio upload on the same host is never buffered and parsed as
	// a TTS payload. Optional; nil for everything else.
	ExtractRequest func(path string) extract.RequestExtractor
	// StreamMeter selects a meter for a WebSocket conversation on a path. Nil
	// means this provider has no sockets; a nil RESULT means this path has none.
	// Either way the socket is still relayed, just unmetered — a provider whose
	// audio the relay cannot price should still carry the caller's audio.
	StreamMeter extract.StreamMeterFor
	// StatedCost reads a price the provider put in its own response headers,
	// which outranks anything priced from pricing.toml (see Usage.ProviderCostUSD).
	//
	// Path-selected like the extractors because one host does not answer the
	// same way everywhere: ElevenLabs states a fiat cost on Scribe but only a
	// credit count on text-to-speech, and a credit count is not money until you
	// also know the account's rate. Optional; nil for every provider that quotes
	// no price, which is most of them — Deepgram's socket carries no cost field
	// at all.
	StatedCost func(path string) func(http.Header) (float64, bool)
	// Unbilled names paths the provider does not charge for (Anthropic's
	// count_tokens). Their answers carry no usage, and without this every one
	// would raise the unmetered alarm, which exists to catch a usage shape the
	// extractor stopped understanding. Optional.
	Unbilled func(path string) bool
	// InjectAuth sets the real upstream credential. A nil value means no key was
	// configured, and the provider refuses requests rather than forwarding an
	// empty credential — the upstream would otherwise answer with its own auth
	// error, which reads at the caller like a broken relay. Deriving this from
	// the injector itself keeps it from drifting out of sync with a separate flag.
	InjectAuth func(*http.Request)
	// Keyring authenticates callers. A disabled keyring lets every request
	// through, which is only safe while the relay is unreachable from outside.
	Keyring *auth.Keyring
	// AuthMode is AuthEnforce (default) or AuthShadow.
	AuthMode string
	// Sockets counts in-flight WebSocket relays so shutdown can wait for them.
	Sockets *activeSockets
}

func newProvider(cfg ProviderConfig, prices *pricing.Config, sink meter.Sink, log *slog.Logger) (*Provider, error) {
	target, err := url.Parse(cfg.Target)
	if err != nil {
		return nil, err
	}
	prefix := "/v1/relay/" + cfg.Name
	p := &Provider{
		name:           cfg.Name,
		extract:        cfg.Extract,
		extractRequest: cfg.ExtractRequest,
		streamMeter:    cfg.StreamMeter,
		statedCost:     cfg.StatedCost,
		unbilled:       cfg.Unbilled,
		pricing:        prices,
		sink:           sink,
		log:            log.With("provider", cfg.Name),
		credential:     cfg.InjectAuth != nil,
		keyring:        cfg.Keyring,
		authMode:       cfg.AuthMode,
		sockets:        cfg.Sockets,
		target:         target,
		prefix:         prefix,
		injectAuth:     cfg.InjectAuth,
	}
	if p.streamMeter == nil {
		p.streamMeter = func(*url.URL) extract.StreamMeter { return nil }
	}
	p.proxy = &httputil.ReverseProxy{
		FlushInterval: -1, // stream SSE chunks immediately
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.Host = target.Host
			req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
			req.Header.Del("Authorization") // drop caller/virtual credential

			// Drop the caller's Accept-Encoding so OUR transport owns
			// compression. Go only decompresses transparently when it added the
			// header itself; forwarding the caller's (every SDK sends
			// "gzip") hands modifyResponse a gzipped body that fails to parse —
			// metering silently records nothing while the caller, decompressing
			// on its own end, still sees a perfectly good response.
			req.Header.Del("Accept-Encoding")

			// Guarded in ServeHTTP; checked again so a Provider driven directly
			// cannot silently forward an unauthenticated request.
			if cfg.InjectAuth != nil {
				cfg.InjectAuth(req)
			}
		},
		ModifyResponse: p.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// A caller that hangs up mid-stream is not an upstream failure, and
			// on a voice path it is routine: every barge-in cancels the
			// in-flight generation. Logging it at ERROR trains whoever reads
			// these logs to skip the level that matters.
			//
			// Usage is not lost when this happens — the SSE tee records what it
			// parsed when the body is closed. Gemini and OpenAI report usage
			// cumulatively per chunk, so an interrupted generation is billed for
			// what it produced; Anthropic sends output only in message_delta, so
			// one cut before it is billed for the prompt and the token or two of
			// output message_start reports.
			if errors.Is(err, context.Canceled) {
				p.log.Debug("caller cancelled request", "path", r.URL.Path)
				return
			}
			reason := RelayErrUpstream
			if isDialError(err) {
				reason = RelayErrUpstreamDial
			}
			p.log.Error("upstream error", "err", err, "path", r.URL.Path, "relay_error", reason)
			w.Header().Set(HeaderRelayError, reason)
			// Only meaningful before the response has begun. Once bytes are
			// streaming, the status is long since sent and this would be a
			// "superfluous WriteHeader" on the way out.
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return p, nil
}

// ServeHTTP injects attribution into the request context, strips the X-Usage-*
// headers so they never reach the provider, and proxies.
func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Fail here rather than forwarding an empty credential. Upstreams answer
	// that with their own auth error (Gemini: "Method doesn't allow unregistered
	// callers"), which surfaces at the caller as an opaque 403 and sends whoever
	// is debugging looking at the wrong end of the connection.
	if !p.credential {
		p.log.Error("no upstream credential configured; refusing to relay",
			"module", r.Header.Get("X-Usage-Module"), "path", r.URL.Path)
		relayError(w, http.StatusServiceUnavailable, RelayErrNoCredential,
			"relay: no credential configured for provider "+p.name)
		return
	}

	// Read identity and credential through whichever channel carries them, and
	// strip both from the request, before anything else touches a provider
	// credential. See attribution.go for why there are three channels.
	a := readAttribution(r, p.prefix)
	authTenant, authed := p.keyring.Lookup(a.credential)
	if p.keyring.Enabled() && !authed {
		if p.authMode == auth.AuthShadow {
			// Named here, unlike the enforcing branch, because shadow mode
			// exists precisely to find these callers: the module and tenant it
			// declares are what tell you which deployment still needs a key.
			p.log.Warn("unauthenticated request served (auth mode: shadow)",
				"path", r.URL.Path, "remote", r.RemoteAddr,
				"declared_tenant", a.meta.Tenant, "declared_module", a.meta.Module,
				"presented_credential", a.credential != "")
			authed = false // fall through to the caller-declared attribution
		} else {
			// Deliberately terse: distinguishing "no credential" from "wrong
			// credential" tells an attacker whether a guess was well-formed.
			p.log.Warn("rejected unauthenticated request", "path", r.URL.Path,
				"remote", r.RemoteAddr, "presented_credential", a.credential != "")
			relayError(w, http.StatusUnauthorized, RelayErrUnauthorized, "unauthorized")
			return
		}
	}

	meta := a.meta
	meta.Provider = p.name
	if a.attrsRaw != "" {
		var dropped []string
		meta.Attrs, dropped = meter.ParseAttrs(a.attrsRaw)
		if len(dropped) > 0 {
			// Keys and reasons only: a rejected value may be exactly the free
			// text that must not be stored, so it is not logged either.
			p.log.Warn("usage attrs dropped", "dropped", dropped,
				"module", meta.Module, "path", r.URL.Path)
		}
	}
	// An authenticated key decides the tenant, overriding whatever the caller
	// claimed. Without this a leaked key could book its spend against another
	// consumer, and per-consumer limits would mean nothing.
	if authed {
		meta.Tenant = authTenant
	}

	// Audio arrives over WebSocket, which the ReverseProxy cannot meter: it
	// forwards a 101 and copies bytes with no way to read frames.
	if isWebSocketUpgrade(r) {
		p.serveWebSocket(w, r, meta)
		return
	}

	// Before anything reads the body: give the transport a way to replay this
	// request, so a connection dying under it is retried instead of failing the
	// call. ReverseProxy's Clone carries GetBody through to the outbound
	// request. See rewind.go — this is the fix for both the HTTP/2 GOAWAY and
	// the HTTP/1.1 stale-keep-alive failures on Deepgram's long-lived calls.
	makeRewindable(r)

	ctx := context.WithValue(r.Context(), metaKey{}, meta)
	if u := p.usageFromRequest(r); u != nil {
		ctx = context.WithValue(ctx, reqUsageKey{}, u)
	}
	p.proxy.ServeHTTP(w, r.WithContext(ctx))
}

// maxRequestExtractBytes caps how much of a request body is buffered to read
// usage from it. TTS payloads are small JSON — the text being synthesised — so
// this only has to be generous, not large. Audio UPLOADS (STT) are megabytes and
// are never extracted from, so they never reach this path.
const maxRequestExtractBytes = 1 << 20 // 1 MiB

// usageFromRequest reads billable quantities out of the request body for TTS
// providers, restoring the body so the upstream still receives it intact.
//
// Returns nil unless this provider bills on the request. The result is stashed
// for modifyResponse rather than recorded here: a request that the provider then
// rejects must not be billed for synthesis that never happened.
func (p *Provider) usageFromRequest(r *http.Request) *extract.Usage {
	if p.extractRequest == nil || r.Body == nil {
		return nil
	}
	ex := p.extractRequest(r.URL.Path)
	if ex == nil {
		return nil
	}
	// Read one byte past the cap so an oversized body is detectable.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestExtractBytes+1))
	if err != nil {
		// Put back what was read; the upstream will surface any real failure.
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
		p.log.Error("could not read request body for usage extraction", "err", err)
		return nil
	}
	if len(body) > maxRequestExtractBytes {
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
		p.log.Error("request body too large to meter; call will be unmetered",
			"limit_bytes", maxRequestExtractBytes)
		return nil
	}

	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))

	u, ok := ex(body)
	if !ok {
		return nil
	}
	return u
}

// maxErrorBodyBytes bounds how much of a rejected response is read for logging.
// Provider error envelopes are a few hundred bytes; this only has to be
// generous enough to hold one, not to hold a response.
const maxErrorBodyBytes = 2 << 10 // 2 KiB

// prefixedBody re-serves an already-read prefix ahead of the rest of a body,
// while still closing the ORIGINAL body. io.NopCloser would drop that Close and
// leak the upstream connection.
type prefixedBody struct {
	io.Reader
	io.Closer
}

// errorDetail reads a bounded prefix of a rejected response for the log line
// and puts it back, so the caller still receives the provider's error payload
// intact — the SDKs parse it.
//
// Nothing here may fail the response: this runs on an error path that is
// already degraded, and turning a provider's 400 into a relay-level failure
// would hide the very thing being logged.
func (p *Provider) errorDetail(resp *http.Response) string {
	if resp.Body == nil {
		return ""
	}
	// A read error is deliberately ignored: whatever arrived before it still
	// usually names the problem, and the caller's copy fails on its own terms
	// either way.
	prefix, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if len(prefix) > 0 {
		// MultiReader rather than replacing the body outright: the remainder
		// may still be arriving, and this leaves Content-Length and every other
		// header describing exactly the bytes the caller ends up receiving.
		resp.Body = prefixedBody{
			Reader: io.MultiReader(bytes.NewReader(prefix), resp.Body),
			Closer: resp.Body,
		}
	}
	return strings.TrimSpace(string(prefix))
}

func (p *Provider) modifyResponse(resp *http.Response) error {
	reqCtx := resp.Request.Context()
	meta, _ := reqCtx.Value(metaKey{}).(meter.Meta)
	if resp.StatusCode != http.StatusOK {
		// A non-200 carries no usage, but staying silent about it means an
		// upstream rejection (bad key, quota, malformed request) is invisible
		// here and only visible to the caller — the relay looks idle while every
		// call fails.
		//
		// The status alone is not enough. On 2026-08-04 this line repeated
		// status=400 for two and a half hours without ever saying why, and the
		// cause had to be found by replaying the backend's outbound body
		// against a local server. OpenAI had been answering with the reason in
		// plain text the whole time:
		//
		//	{"error":{"message":"Unrecognized request argument supplied:
		//	 reasoning_effort", ...}}
		//
		// So log a bounded prefix of the body. The cap is small on purpose: an
		// error envelope is a few hundred bytes, and some providers quote the
		// offending request back, which is caller content that does not belong
		// in our logs wholesale.
		p.log.Error("upstream rejected request",
			"status", resp.StatusCode, "path", resp.Request.URL.Path,
			"tenant", meta.Tenant, "module", meta.Module, "feature", meta.Feature,
			"detail", p.errorDetail(resp))
		return nil
	}
	// TTS: the billable quantity was read from the request, and the response is
	// audio. Record it now that the call is known to have succeeded, and return
	// WITHOUT touching the body — buffering a synthesised MP3 into memory would
	// be pure waste, and there is nothing in it to read anyway.
	if u, ok := reqCtx.Value(reqUsageKey{}).(*extract.Usage); ok && u != nil {
		p.stampStatedCost(resp, u)
		p.record(meta, u)
		return nil
	}

	if p.unbilled != nil && p.unbilled(resp.Request.URL.Path) {
		return nil
	}

	// Which extractor applies depends on the endpoint; nil means this path has
	// no usage to read (e.g. a TTS call whose request body did not parse). That
	// is deliberately a no-op rather than a body read, so a non-JSON response is
	// never buffered.
	ex := p.extract(resp.Request.URL.Path)
	if ex == nil {
		p.log.Warn("no usage extractor for path; call is unmetered",
			"path", resp.Request.URL.Path, "module", meta.Module)
		return nil
	}

	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		path := resp.Request.URL.Path
		resp.Body = extract.NewSSETee(resp.Body, ex, func(u *extract.Usage) {
			if u == nil {
				p.logUnmetered(path, meta, true)
				return
			}
			p.stampStatedCost(resp, u)
			p.record(meta, u)
		})
		return nil
	}
	// Non-streaming: buffer the (complete) JSON body, extract, restore.
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	if u, ok := ex(body); ok {
		p.stampStatedCost(resp, u)
		p.record(meta, u)
	} else {
		p.logUnmetered(resp.Request.URL.Path, meta, false)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// stampStatedCost records a price the provider quoted in its own response
// headers, for the providers that quote one.
//
// Applied to all three metering paths rather than only the one that needs it
// today: a provider that states a cost on a streamed or request-metered call
// would otherwise be silently ignored, and the failure would look exactly like
// having no header at all. The hook is nil for every provider but ElevenLabs,
// so this is a nil check on every other path.
func (p *Provider) stampStatedCost(resp *http.Response, u *extract.Usage) {
	if u == nil || p.statedCost == nil || resp == nil || resp.Request == nil {
		return
	}
	read := p.statedCost(resp.Request.URL.Path)
	if read == nil {
		return
	}
	if cost, ok := read(resp.Header); ok {
		u.ProviderCostUSD = &cost
	}
}

func (p *Provider) record(meta meter.Meta, u *extract.Usage) {
	if u == nil {
		return
	}
	// Fold in what the caller declared before pricing. Hints can only fill gaps
	// the provider left or replace a relay-side inference — never overwrite a
	// measured quantity — so this cannot inflate a bill.
	meta.Hints.Apply(u)

	// Nothing to bill and nobody quoting a price: there is no row here to write.
	//
	// This is not the "unpriced" case below, which is a real quantity missing a
	// rate and must be recorded. It is a call that yielded no measurable
	// quantity at all — a Scribe transcript with no timed words, which is what
	// a VAD segment of noise rather than speech comes back as, since Scribe
	// reports no duration and the relay reconstructs one from those timings.
	// The ledger cannot price it, cannot reconcile it, and cannot show anything
	// about it; a forwarding sidecar could only ship it to a centre that
	// rejects it. Dropping it here keeps that out of both.
	//
	// It has to come AFTER Hints.Apply: a caller that declares the real audio
	// duration turns exactly this row into a billable one, and checking first
	// would discard the call before its quantity arrived.
	//
	// A stated provider cost keeps the row regardless of the counts, INCLUDING
	// a stated zero. "The provider says this cost nothing" is a measurement;
	// "we found nothing to measure" is not, and collapsing the two would hide
	// the difference in a table meant to be reconciled against an invoice.
	//
	// Dropping quietly does cost a signal, and it is worth naming: the centre's
	// rejection was — accidentally — how an extractor that stopped finding
	// quantities would have announced itself. Debug keeps it reachable for
	// whoever goes looking, and a counter is the right home for it once this
	// service has metrics. A Warn is not: it would fire on every noise-only
	// segment and be muted inside a day.
	if u.ProviderCostUSD == nil && u.InputTokens == 0 && u.OutputTokens == 0 &&
		u.CachedInputTokens == 0 && u.Characters == 0 && u.AudioSeconds == 0 {
		p.log.Debug("call carried no billable quantity; not recording",
			"modality", u.Modality, "module", meta.Module, "provider", meta.Provider)
		return
	}

	// The provider's own model id wins; the caller's hint only fills a gap.
	// Whisper's verbose_json and every TTS response name no model at all.
	model := pricing.NormalizeModel(u.Model)
	if model == "" {
		model = pricing.NormalizeModel(meta.ModelHint)
	}

	modality := u.Modality
	if modality == "" {
		modality = extract.ModalityLLM
	}

	occurredAt := time.Now()
	cost, known := meter.PriceUsage(p.pricing, model, modality, occurredAt, u)
	if !known {
		// Unpriced is recorded, never dropped and never silently zeroed — the
		// call happened and the usage is real; only the rate is missing.
		p.log.Warn("no price for model; recording usage as unpriced",
			"model", model, "modality", modality, "module", meta.Module)
	}

	ev := meter.Event{
		Meta:                meta,
		Modality:            modality,
		Model:               model,
		InputTokens:         u.InputTokens,
		CachedInputTokens:   u.CachedInputTokens,
		CacheWriteTokens:    u.CacheWriteTokens,
		CacheWrite1hTokens:  u.CacheWrite1hTokens,
		OutputTokens:        u.OutputTokens,
		TotalTokens:         u.TotalTokens,
		AudioSeconds:        u.AudioSeconds,
		Characters:          u.Characters,
		SurchargeMultiplier: u.SurchargeMultiplier,
		ProviderCostUSD:     u.ProviderCostUSD,
		CostUSD:             cost,
		CostKnown:           known,
		OccurredAt:          occurredAt,
	}
	p.sink.Record(context.Background(), ev)
}
