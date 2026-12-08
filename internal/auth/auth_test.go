package auth

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseKeyring(t *testing.T) {
	t.Run("empty spec disables auth", func(t *testing.T) {
		kr, err := ParseKeyring("  ")
		if err != nil || kr.Enabled() {
			t.Fatalf("kr.Enabled()=%v err=%v, want disabled and no error", kr.Enabled(), err)
		}
	})

	t.Run("maps keys to tenants", func(t *testing.T) {
		kr, err := ParseKeyring(" k1:backend , k2:voice_agent ")
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := kr.Lookup("k1"); !ok || got != "backend" {
			t.Errorf("k1 -> %q,%v want backend", got, ok)
		}
		if got, ok := kr.Lookup("k2"); !ok || got != "voice_agent" {
			t.Errorf("k2 -> %q,%v want voice_agent", got, ok)
		}
		if _, ok := kr.Lookup("nope"); ok {
			t.Error("unknown key authenticated")
		}
		if _, ok := kr.Lookup(""); ok {
			t.Error("empty credential authenticated")
		}
	})

	// A malformed entry must fail loudly at boot. Skipping it would silently
	// leave a consumer unable to authenticate, or worse, leave auth "on" with
	// fewer keys than intended.
	t.Run("malformed entries are rejected", func(t *testing.T) {
		for _, spec := range []string{"noseparator", "k1:", ":tenant", "k1:t,bad"} {
			if _, err := ParseKeyring(spec); err == nil {
				t.Errorf("ParseKeyring(%q) accepted a malformed spec", spec)
			}
		}
	})

	// The error must not echo the credential — boot errors get logged.
	t.Run("errors never contain the key", func(t *testing.T) {
		_, err := ParseKeyring("supersecret")
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), "supersecret") {
			t.Errorf("error leaks the credential: %v", err)
		}
	})
}

func TestParseAuthMode(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "", want: AuthEnforce}, // saying nothing gets the safe mode
		{in: "enforce", want: AuthEnforce},
		{in: "shadow", want: AuthShadow},
		{in: "  SHADOW  ", want: AuthShadow}, // an env var pasted with whitespace
		{in: "off", wantErr: true},           // plausible, and NOT a silent pass-through
		{in: "true", wantErr: true},
	} {
		got, err := ParseAuthMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseAuthMode(%q) = %q, want an error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseAuthMode(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseAuthMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestCredentialFromStripsBothChannels: the credential is removed from the
// header and the query alike, so it can never reach a provider, and the header
// wins when both carry one.
func TestCredentialFromStripsBothChannels(t *testing.T) {
	r := httptest.NewRequest("GET", "/x?"+QueryKey+"=from-query&keep=1", nil)
	r.Header.Set(Header, "from-header")
	if got := CredentialFrom(r); got != "from-header" {
		t.Errorf("credential = %q, want the header's", got)
	}
	if r.Header.Get(Header) != "" || r.URL.Query().Has(QueryKey) {
		t.Errorf("credential left on the request: header %q, query %q", r.Header.Get(Header), r.URL.RawQuery)
	}
	if r.URL.Query().Get("keep") != "1" {
		t.Errorf("other query parameters lost: %q", r.URL.RawQuery)
	}

	r = httptest.NewRequest("GET", "/x?"+QueryKey+"=from-query", nil)
	if got := CredentialFrom(r); got != "from-query" {
		t.Errorf("credential = %q, want the query's", got)
	}
}

// TestKeyringErrorsNameTheEntryNotTheKey: the position is the only safe way to
// point at a malformed entry, so it has to be the right one.
func TestKeyringErrorsNameTheEntryNotTheKey(t *testing.T) {
	_, err := ParseKeyring("k1:a,secret-no-tenant")
	if err == nil || !strings.Contains(err.Error(), "entry 2 ") || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v, want entry 2 named and the key withheld", err)
	}
}

func TestKeyringEnabledOnlyWithKeys(t *testing.T) {
	empty, _ := ParseKeyring("")
	one, _ := ParseKeyring("k1:a")
	var none *Keyring
	if empty.Enabled() || none.Enabled() || !one.Enabled() {
		t.Errorf("Enabled: empty=%v nil=%v one=%v, want false false true", empty.Enabled(), none.Enabled(), one.Enabled())
	}
}
