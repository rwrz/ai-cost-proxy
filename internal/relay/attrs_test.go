package relay

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/rwrz/ai-cost-proxy/internal/meter"
)

// Attrs arrive by all three channels and never reach the provider.
func TestAttrsChannelsAndStripping(t *testing.T) {
	seg := EncodeAttributionSegment(url.Values{"usage_attrs": {"location=from-path"}})
	for name, req := range map[string]*http.Request{
		"header": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/relay/gemini/v1beta/m", nil)
			r.Header.Set("X-Usage-Attrs", "location=L1")
			return r
		}(),
		"query": httptest.NewRequest("GET", "/v1/relay/gemini/v1beta/m?usage_attrs=location%3DL1&alt=sse", nil),
		"path":  httptest.NewRequest("GET", "/v1/relay/gemini/"+seg+"/v1beta/m", nil),
	} {
		a := readAttribution(req, "/v1/relay/gemini")
		attrs, _ := meter.ParseAttrs(a.attrsRaw)
		if attrs["location"] == "" {
			t.Errorf("%s: no location in %q", name, a.attrsRaw)
		}
		if req.Header.Get("X-Usage-Attrs") != "" || strings.Contains(req.URL.RawQuery, "usage_attrs") ||
			strings.Contains(req.URL.Path, "~") {
			t.Errorf("%s: attrs left on the request: %v %q", name, req.Header, req.URL.String())
		}
	}
}

func TestRelayRecordsAttrs(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Usage-Attrs") != "" {
			t.Error("attrs header forwarded to the provider")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(geminiBody))
	}))
	defer fake.Close()

	mux, sink := relayTo(t, Keys{Google: "g", AuthKeys: "secret:acme"}, fake.URL, discard())
	req := httptest.NewRequest(http.MethodPost, geminiPath, strings.NewReader("{}"))
	req.Header.Set("X-Relay-Key", "secret")
	req.Header.Set("X-Usage-Attrs", "location=loc-1,bad key=x")
	serve(mux, req)

	if len(sink.events) != 1 {
		t.Fatalf("%d events", len(sink.events))
	}
	if got := sink.events[0].Attrs; !reflect.DeepEqual(got, meter.Attrs{"location": "loc-1"}) {
		t.Errorf("attrs = %v; the bad pair is dropped, the good one kept", got)
	}
}
